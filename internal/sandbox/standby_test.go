package sandbox

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests run the keeper's proxy with a fake Anthropic Remote Control endpoint and a fake
// Archil ingress, and act out a session: its worker opens the event stream and sends a heartbeat,
// its watcher says it is pausing, and its sandbox pauses (the stream drops).

const (
	sessionHost = "8444-sbx-s.ingress.test"
	keeperHost  = "8443-keeper.ingress.test"
	streamPath  = "/v1/code/sessions/cse_t1/worker/events/stream"
	beatPath    = "/v1/code/sessions/cse_t1/worker/heartbeat"
	beatBody    = `{"session_id":"cse_t1","worker_epoch":1}`
)

// rcStream is one event stream opened with the fake Anthropic.
type rcStream struct {
	auth string
	send chan string   // an event to write
	end  chan struct{} // closed: Anthropic ends the stream
	gone chan struct{} // closed when the client went away
}

// rcFake is Anthropic's side of Remote Control: event streams and heartbeats.
type rcFake struct {
	streams   chan *rcStream
	beats     chan string // "auth body"
	mu        sync.Mutex
	beatCode  int
	stall     bool          // heartbeats are never answered
	stallBody bool          // heartbeats get their headers, then nothing
	stalled   chan struct{} // a heartbeat is being held, unanswered
	open      int           // event streams open now
	inFlight  int           // heartbeats being answered now
	maxBeats  int           // the most heartbeats ever in flight at once
}

func (rc *rcFake) openStreams() int { rc.mu.Lock(); defer rc.mu.Unlock(); return rc.open }

func newRCFake(f *proxyFixture) *rcFake {
	rc := &rcFake{streams: make(chan *rcStream, 16), beats: make(chan string, 64), beatCode: 200, stalled: make(chan struct{}, 1)}
	f.up.mu.Lock()
	f.up.code = func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == streamPath:
			s := &rcStream{auth: r.Header.Get("Authorization"), send: make(chan string, 4), end: make(chan struct{}), gone: make(chan struct{})}
			rc.mu.Lock()
			rc.open++
			rc.mu.Unlock()
			defer func() { rc.mu.Lock(); rc.open--; rc.mu.Unlock() }()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, ": keepalive\n\n")
			w.(http.Flusher).Flush()
			rc.streams <- s
			for {
				select {
				case ev := <-s.send:
					if ev == "CUT" {
						panic(http.ErrAbortHandler) // the connection breaks mid-stream
					}
					fmt.Fprint(w, ev)
					w.(http.Flusher).Flush()
				case <-s.end:
					return
				case <-r.Context().Done():
					close(s.gone)
					return
				}
			}
		case r.Method == "POST" && r.URL.Path == beatPath:
			b, _ := io.ReadAll(r.Body)
			rc.mu.Lock()
			code, stall := rc.beatCode, rc.stall
			rc.inFlight++
			rc.maxBeats = max(rc.maxBeats, rc.inFlight)
			rc.mu.Unlock()
			defer func() { rc.mu.Lock(); rc.inFlight--; rc.mu.Unlock() }()
			select { // a record nobody reads must not hold the answer up
			case rc.beats <- r.Header.Get("Authorization") + " " + string(b):
			default:
			}
			rc.mu.Lock()
			stallBody := rc.stallBody
			rc.mu.Unlock()
			if stall {
				select {
				case rc.stalled <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
			if stallBody {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			w.WriteHeader(code)
			fmt.Fprint(w, "{}")
		default:
			w.WriteHeader(404)
		}
	}
	f.up.mu.Unlock()
	return rc
}

func (rc *rcFake) setBeatCode(c int) { rc.mu.Lock(); rc.beatCode = c; rc.mu.Unlock() }

// fakeArchilIngress answers the wake (on the session's name) and the keeper's own hold (on the
// keeper's), telling reqs "host path token" for each.
type fakeArchilIngress struct {
	reqs     chan string
	mu       sync.Mutex
	wakeCode int
	holdCode int
	wakeDrop bool // a wake's connection is cut, with no answer
	port     string
	caFile   string
	closed   chan string // the host of each connection that closed
}

func newFakeArchilIngress(t *testing.T) *fakeArchilIngress {
	t.Helper()
	ca := newTestCA(t)
	in := &fakeArchilIngress{reqs: make(chan string, 256), wakeCode: 204, holdCode: 204, closed: make(chan string, 64)}
	var hosts sync.Map // connection -> the Host of its requests
	in.caFile = filepath.Join(t.TempDir(), "ingress-ca.pem")
	must(t, os.WriteFile(in.caFile, ca.pem, 0o644))
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, sessionHost, keeperHost)}})
	must(t, err)
	type connKey struct{}
	srv := &http.Server{
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
		ConnState: func(c net.Conn, st http.ConnState) {
			if st == http.StateClosed {
				if h, ok := hosts.LoadAndDelete(c); ok {
					in.closed <- h.(string)
				}
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hosts.Store(r.Context().Value(connKey{}), r.Host)
			in.reqs <- r.Host + " " + r.URL.Path + " " + r.Header.Get("X-Archil-Token")
			in.mu.Lock()
			code, drop := in.holdCode, in.wakeDrop && r.URL.Path == "/wake"
			if r.URL.Path == "/wake" {
				code = in.wakeCode
			}
			in.mu.Unlock()
			if drop {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(code)
		}),
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	_, in.port, _ = strings.Cut(l.Addr().String(), ":")
	return in
}

// waitFor reads ch until want arrives (other values are skipped), failing after a hang guard.
func waitString(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	deadline := time.After(120 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("never saw %q", want)
		}
	}
}

func nextStream(t *testing.T, rc *rcFake) *rcStream {
	t.Helper()
	select {
	case s := <-rc.streams:
		return s
	case <-time.After(120 * time.Second):
		t.Fatal("no event stream was opened")
	}
	return nil
}

func closed(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(120 * time.Second):
		t.Fatalf("%s was never closed", what)
	}
}

func fakeJWT(exp time.Time) string {
	claims, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "session_id": "cse_t1"})
	return "Bearer eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
}

// standbyFixture is the proxy with short standby timings, a fake Anthropic and a fake ingress.
type standbyFixture struct {
	*proxyFixture
	rc  *rcFake
	in  *fakeArchilIngress
	jwt string
	c   *http.Client // the session's Claude, through its relay (which names the session)
}

func newStandbyFixture(t *testing.T, jwtExp time.Time, env ...string) *standbyFixture {
	t.Helper()
	in := newFakeArchilIngress(t)
	f := newProxyFixture(t, append([]string{"extraCA=" + in.caFile, "S_CLAUDE_INGRESS_HOST=127.0.0.1",
		"S_CLAUDE_INGRESS_PORT=" + in.port, "S_CLAUDE_INGRESS_SUFFIX=.ingress.test",
		"S_CLAUDE_STANDBY_BEAT_MS=200", "S_CLAUDE_STANDBY_GRACE_MS=100"}, env...)...)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	pu, _ := url.Parse("http://" + f.addr)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: f.keeper.pool()},
		ProxyConnectHeader: http.Header{"X-S-Claude-Session": {sessionHost}}, DisableKeepAlives: true}}
	return &standbyFixture{proxyFixture: f, rc: newRCFake(f), in: in, jwt: fakeJWT(jwtExp), c: c}
}

// openStream is the session's worker opening its event stream; cancel is its sandbox pausing.
func (f *standbyFixture) openStream() (s *rcStream, cancel func()) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.anthropic.com"+streamPath, nil)
	req.Header.Set("Authorization", f.jwt)
	go func() {
		resp, err := f.c.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, bufio.NewReader(resp.Body))
			resp.Body.Close()
		}
	}()
	return nextStream(f.t, f.rc), cancel
}

func (f *standbyFixture) heartbeat() {
	f.t.Helper()
	req, _ := http.NewRequest("POST", "https://api.anthropic.com"+beatPath, strings.NewReader(beatBody))
	req.Header.Set("Authorization", f.jwt)
	resp, err := f.c.Do(req)
	must(f.t, err)
	resp.Body.Close()
	waitString(f.t, f.rc.beats, f.jwt+" "+beatBody)
}

func (f *standbyFixture) control(path, body string) int {
	f.t.Helper()
	resp, err := http.Post("http://"+f.addr+path, "application/json", strings.NewReader(body))
	must(f.t, err)
	resp.Body.Close()
	return resp.StatusCode
}

const armBody = `{"wake":{"hostname":"` + sessionHost + `","token":"tok-hold"},"keeper":{"hostname":"` + keeperHost + `","token":"tok-link"},"unarms":true}`

// oldArmBody is a standby request from a watcher that never sends /unarm.
const oldArmBody = `{"wake":{"hostname":"` + sessionHost + `","token":"tok-hold"},"keeper":{"hostname":"` + keeperHost + `","token":"tok-link"}}`

// pause acts out a session going idle and pausing, and returns the stream the keeper opened.
func (f *standbyFixture) pause() *rcStream {
	f.t.Helper()
	s, cancel := f.openStream()
	if s.auth != f.jwt {
		f.t.Fatalf("the session's stream went with %q", s.auth)
	}
	f.heartbeat()
	if code := f.control("/standby", armBody); code != 204 {
		f.t.Fatalf("POST /standby = %d", code)
	}
	cancel()
	closed(f.t, s.gone, "the session's stream")
	k := nextStream(f.t, f.rc)
	if k.auth != f.jwt {
		f.t.Fatalf("the keeper's stream went with %q, want the session's credential", k.auth)
	}
	return k
}

// The keeper stands in while the session is paused: it holds the event stream with the session's
// own credential, repeats its heartbeat, holds itself up, and wakes the session on an event. When
// the session opens its own stream, the keeper steps back.
func TestStandbyStandsInAndWakesTheSession(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour))
	k := f.pause()
	for i := 0; i < 3; i++ { // the keeper repeats the session's heartbeat, and holds itself up, again and again
		waitString(t, f.rc.beats, f.jwt+" "+beatBody)
		waitString(t, f.in.reqs, keeperHost+" /hold tok-link")
	}

	k.send <- "event: client_event\ndata: {\"event_type\":\"user\",\"payload\":{\"text\":\"secret words\"}}\n\n"
	waitString(t, f.in.reqs, sessionHost+" /wake tok-hold")
	f.waitLog("woke the session")

	// The session is back: it opens its own stream, and the keeper lets go of its own.
	s, cancel := f.openStream()
	defer cancel()
	if s.auth != f.jwt {
		t.Fatalf("the session's stream went with %q", s.auth)
	}
	closed(t, k.gone, "the keeper's stream")
	f.waitLog("ended: the session is back")
	f.waitLog("none left; the keeper may pause")
	waitString(t, f.in.closed, keeperHost) // the keeper's hold on itself is let go
	for _, secret := range []string{"tok-hold", "tok-link", "real-0", f.jwt[7:], "secret words"} {
		if strings.Contains(f.proc.log(), secret) {
			t.Fatalf("the proxy logged %q:\n%s", secret, f.proc.log())
		}
	}
}

// Without the watcher saying the session is pausing, a dropped stream starts no standby (Claude
// exited, or the network blinked).
func TestStandbyNeedsTheSessionToSayItIsPausing(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour))
	s, cancel := f.openStream()
	f.heartbeat()
	cancel()
	closed(t, s.gone, "the session's stream")
	f.waitLog("not started: the session did not say it was pausing")
	select {
	case <-f.rc.streams:
		t.Fatal("the keeper opened the stream anyway")
	default:
	}
}

// Anthropic ends event streams every few minutes: the keeper opens it again.
func TestStandbyReopensTheStream(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour))
	k := f.pause()
	close(k.end)
	k2 := nextStream(t, f.rc)
	if k2.auth != f.jwt {
		t.Fatalf("the reopened stream went with %q", k2.auth)
	}
}

// Each limit ends a standby: the keeper lets go of the stream and stops holding itself up.
func TestStandbyEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		exp  time.Duration
		env  []string
		do   func(f *standbyFixture, k *rcStream)
		why  string
	}{
		{"heartbeat refused", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) { f.rc.setBeatCode(404) }, "Anthropic answered 404 to a heartbeat"},
		{"credential expires", 80 * time.Second, // ends 20 s in (a minute before expiry): time enough to start under load
			nil, func(f *standbyFixture, k *rcStream) {}, "its Remote Control credential expires"},
		{"heartbeats stall", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_REQUEST_MS=300"}, func(f *standbyFixture, k *rcStream) {
			f.rc.mu.Lock()
			f.rc.stall = true
			f.rc.mu.Unlock()
		}, "heartbeats failed: timed out"},
		{"heartbeat answers stall", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_REQUEST_MS=300"}, func(f *standbyFixture, k *rcStream) {
			f.rc.mu.Lock()
			f.rc.stallBody = true
			f.rc.mu.Unlock()
		}, "heartbeats failed: timed out"},
		{"event stream cut short", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) {
			k.send <- "CUT"
			k2 := nextStream(f.t, f.rc) // reopened five seconds after the break
			// One break counts once (a broken stream reports it more than one way).
			if l := f.proc.log(); !strings.Contains(l, "(1 of 3)") || strings.Contains(l, "(2 of 3)") {
				f.t.Fatalf("one break did not count once:\n%s", l)
			}
			k2.send <- "CUT"
			nextStream(f.t, f.rc).send <- "CUT"
		}, "the event stream failed"},
		{"keeper token refused", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) {
			f.in.mu.Lock()
			f.in.holdCode = 401
			f.in.mu.Unlock()
		}, "the ingress refused its keeper token (401)"},
		{"wakes that fail", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_WAKE_WAIT_MS=1000", "S_CLAUDE_STANDBY_WAKE_EVERY_MS=200"}, func(f *standbyFixture, k *rcStream) {
			// A wake that fails on the way still counts: events that keep coming do not keep the
			// standby going.
			f.in.mu.Lock()
			f.in.wakeDrop = true
			f.in.mu.Unlock()
			go func() {
				for {
					select {
					case k.send <- "event: client_event\ndata: {\"event_type\":\"user\"}\n\n":
					case <-k.gone:
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
			}()
		}, "the session did not come back after a wake"},
		{"wakes that never bring the session back", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_WAKE_WAIT_MS=3000", "S_CLAUDE_STANDBY_WAKE_EVERY_MS=2000"}, func(f *standbyFixture, k *rcStream) {
			// Events keep coming: a wake goes out at most every two seconds, and the session has
			// three seconds from the first, so two wakes go out (a deadline that moved with each
			// wake would let a third out, and no spacing would send three at once).
			go func() {
				for {
					select {
					case k.send <- "event: client_event\ndata: {\"event_type\":\"user\"}\n\n":
					case <-k.gone:
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
		}, "the session did not come back after a wake"},
		{"longest standby", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_MAX_MS=300"}, func(f *standbyFixture, k *rcStream) {}, "it lasted the longest a standby may"},
		{"wake refused", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) {
			f.in.mu.Lock()
			f.in.wakeCode = 401
			f.in.mu.Unlock()
			k.send <- "event: client_event\ndata: {\"event_type\":\"user\"}\n\n"
		}, "the wake was refused (401)"},
		{"no return after a wake", 13 * time.Hour, []string{"S_CLAUDE_STANDBY_WAKE_WAIT_MS=300"}, func(f *standbyFixture, k *rcStream) {
			k.send <- "event: ephemeral_event\ndata: {\"event_type\":\"owner_present\"}\n\n"
		}, "the session did not come back after a wake"},
		{"forgotten", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) {
			inFlight(f, k) // a heartbeat is under way when it ends: it is cancelled too
			if code := f.control("/forget", `{"wake":{"hostname":"`+sessionHost+`"}}`); code != 204 {
				f.t.Fatalf("POST /forget = %d", code)
			}
		}, "s-claude says the session went"},
		{"taken back", 13 * time.Hour, nil, func(f *standbyFixture, k *rcStream) {
			inFlight(f, k)
			if code := f.control("/unarm", `{"wake":{"hostname":"`+sessionHost+`"}}`); code != 204 {
				f.t.Fatalf("POST /unarm = %d", code)
			}
		}, "the session is in use again, or Claude exited"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newStandbyFixture(t, time.Now().Add(c.exp), c.env...)
			k := f.pause()
			c.do(f, k)
			f.waitLog("ended: " + c.why)
			f.waitLog("none left; the keeper may pause")
			// Everything the standby had open is closed: no stream left with Anthropic.
			deadline := time.Now().Add(120 * time.Second)
			for f.rc.openStreams() > 0 {
				if time.Now().After(deadline) {
					t.Fatalf("%d event streams still open after the standby ended", f.rc.openStreams())
				}
				time.Sleep(20 * time.Millisecond)
			}
			for {
				f.rc.mu.Lock()
				n := f.rc.inFlight
				f.rc.mu.Unlock()
				if n == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d heartbeats still under way after the standby ended", n)
				}
				time.Sleep(20 * time.Millisecond)
			}
			f.rc.mu.Lock()
			most := f.rc.maxBeats
			f.rc.mu.Unlock()
			if most > 1 { // the session's own was answered before the pause: at most one of the keeper's at a time
				t.Fatalf("%d heartbeats were in flight at once", most)
			}
			if c.name == "wakes that never bring the session back" {
				wakes := 0
				for len(f.in.reqs) > 0 {
					if strings.Contains(<-f.in.reqs, " /wake ") {
						wakes++
					}
				}
				if wakes != 2 {
					t.Fatalf("%d wakes went out, want 2", wakes)
				}
			}
		})
	}
}

// A standby only wakes and holds Archil ingress names, with a token each.
func TestStandbyRefusesOtherHosts(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour))
	for _, body := range []string{
		`{"wake":{"hostname":"evil.example.com","token":"t"},"keeper":{"hostname":"` + keeperHost + `","token":"t"}}`,
		`{"wake":{"hostname":"` + sessionHost + `","token":"t"},"keeper":{"hostname":"x.ingress.test.evil.com","token":"t"}}`,
		`{"wake":{"hostname":"` + sessionHost + `"},"keeper":{"hostname":"` + keeperHost + `","token":"t"}}`,
		`{"wake":{"hostname":"` + sessionHost + `","token":"a\r\nb"},"keeper":{"hostname":"` + keeperHost + `","token":"t"}}`,
		`not json`,
	} {
		if code := f.control("/standby", body); code != 400 {
			t.Errorf("POST /standby %s = %d, want 400", body, code)
		}
	}
	if code := f.control("/forget", `{"wake":{"hostname":"evil.example.com"}}`); code != 400 {
		t.Errorf("POST /forget of another host = %d, want 400", code)
	}
}

// A credential already inside its last minute starts no standby.
func TestStandbyNeedsATimelyCredential(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(50*time.Second))
	s, cancel := f.openStream()
	f.heartbeat()
	if code := f.control("/standby", armBody); code != 204 {
		t.Fatalf("POST /standby = %d", code)
	}
	cancel()
	closed(t, s.gone, "the session's stream")
	f.waitLog("not started: its Remote Control credential expires")
	if n := f.rc.openStreams(); n != 0 {
		t.Fatalf("%d streams open", n)
	}
}

// Once the watcher says the session is in use again, a later dropped stream starts no standby.
func TestStandbyUnarmed(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour))
	s, cancel := f.openStream()
	f.heartbeat()
	if code := f.control("/standby", armBody); code != 204 {
		t.Fatalf("POST /standby = %d", code)
	}
	if code := f.control("/unarm", `{"wake":{"hostname":"`+sessionHost+`"}}`); code != 204 {
		t.Fatalf("POST /unarm = %d", code)
	}
	cancel()
	closed(t, s.gone, "the session's stream")
	f.waitLog("not started: the session did not say it was pausing")
}

// A full table of workers never drops one that is on standby: when the session comes back, the
// keeper still steps back.
func TestStandbySurvivesAFullWorkerTable(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour), "S_CLAUDE_MAX_WORKERS=2")
	k := f.pause()
	for _, sid := range []string{"cse_a", "cse_b", "cse_c"} {
		req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/code/sessions/"+sid+"/worker/heartbeat", strings.NewReader("{}"))
		req.Header.Set("Authorization", f.jwt)
		resp, err := f.c.Do(req)
		must(t, err)
		resp.Body.Close()
	}
	// The session comes back: the keeper still knows it is standing in for it, and steps back.
	s, cancel := f.openStream()
	defer cancel()
	if s.auth != f.jwt {
		t.Fatalf("the session's stream went with %q", s.auth)
	}
	f.waitLog("ended: the session is back")
	closed(t, k.gone, "the keeper's stream")
}

// inFlight makes the next heartbeat hang, and returns once the keeper has sent it.
func inFlight(f *standbyFixture, k *rcStream) {
	f.rc.mu.Lock()
	f.rc.stall = true
	f.rc.mu.Unlock()
	select {
	case <-f.rc.stalled:
	case <-time.After(120 * time.Second):
		f.t.Fatal("no heartbeat was held")
	}
}

// An arm from a watcher that never sends /unarm lapses (after ten minutes; here, at once).
func TestStandbyOldArmsLapse(t *testing.T) {
	f := newStandbyFixture(t, time.Now().Add(13*time.Hour), "S_CLAUDE_STANDBY_OLD_ARM_MS=1")
	s, cancel := f.openStream()
	f.heartbeat()
	if code := f.control("/standby", oldArmBody); code != 204 {
		t.Fatalf("POST /standby = %d", code)
	}
	cancel()
	closed(t, s.gone, "the session's stream")
	f.waitLog("not started: the session did not say it was pausing")
}
