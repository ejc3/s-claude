package sandbox

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitFor waits until p has logged s (a hang guard, not a timing assumption).
func waitFor(t *testing.T, p *nodeProc, s string) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !strings.Contains(p.log(), s) {
		if time.Now().After(deadline) {
			t.Fatalf("never logged %q:\n%s", s, p.log())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitEvent waits for the fake ingress's next connection event (open or closed), and returns how
// many requests came before it.
func waitEvent(t *testing.T, events <-chan string, want string) int {
	t.Helper()
	reqs := 0
	for {
		select {
		case got := <-events:
			if got == "req" {
				reqs++
				continue
			}
			if got != want {
				t.Fatalf("ingress event %q, want %q", got, want)
			}
			return reqs
		case <-time.After(120 * time.Second):
			t.Fatalf("no ingress event %q", want)
		}
	}
}

// waitRequests waits until n requests have come through the held connection, failing if the
// connection was opened or closed meanwhile.
func waitRequests(t *testing.T, events <-chan string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case got := <-events:
			if got != "req" {
				t.Fatalf("after %d pings the ingress saw %q: the held connection was not kept", i, got)
			}
		case <-time.After(120 * time.Second):
			t.Fatalf("only %d pings arrived", i)
		}
	}
}

// The watcher holds a connection to its own sandbox through the ingress while the session is in
// use, and lets go (detaching attached clients) once it is idle, or at once when Claude exits.
func TestWatchHoldsTheSandboxOnlyWhileInUse(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	setProbe := func(state string, claude bool, act, now int64) {
		c := "no"
		if claude {
			c = "yes"
		}
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state %s %d\nclaude %s\nact %d\nnow %d\n", state, act, c, act, now)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	now := time.Now().Unix()
	setProbe("working", true, now, now)

	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	events := make(chan string, 16)
	var watchAddr atomic.Value // set once the watcher listens; the ingress reads it per connection
	port := fakeIngressTo(t, ca, "tok-self", func() string { return watchAddr.Load().(string) }, events)
	link, _ := json.Marshal(map[string]any{"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	detached := filepath.Join(d, "detached")

	p, addr := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=echo detached >> "+detached,
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	watchAddr.Store(addr)

	// Working: one held connection, carrying the pings.
	waitFor(t, p, "in use: holding")
	waitEvent(t, events, "open")
	waitRequests(t, events, 5)

	// Idle well past idle_pause: it lets go and detaches clients.
	setProbe("idle", true, now-5000, now+5000)
	waitFor(t, p, "letting the sandbox pause")
	waitEvent(t, events, "closed")
	waitFor(t, p, "attached clients detached")
	if b, _ := os.ReadFile(detached); strings.Count(string(b), "detached") != 1 {
		t.Fatalf("detached %q, want once", b)
	}

	// Used again: it holds again. Then Claude exits: it lets go at once.
	setProbe("idle", true, now+5000, now+5000)
	waitEvent(t, events, "open")
	setProbe("idle", false, now+5000, now+5000)
	waitFor(t, p, "Claude has exited")
	waitEvent(t, events, "closed")
}

// The held connection stays open between pings at the real interval: the watcher's server must not
// close it as idle (Node closes an idle keep-alive connection after 5 s by default).
func TestWatchKeepsItsConnectionBetweenPings(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	must(t, os.WriteFile(probe, []byte(fmt.Sprintf("state working %d\nclaude yes\nact %d\nnow %d\n", now, now, now)), 0o644))
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	events := make(chan string, 16)
	var watchAddr atomic.Value
	port := fakeIngressTo(t, ca, "tok-self", func() string { return watchAddr.Load().(string) }, events)
	link, _ := json.Marshal(map[string]any{"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, addr := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=6000",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=true",
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	watchAddr.Store(addr)
	waitFor(t, p, "in use: holding")
	waitEvent(t, events, "open")
	waitRequests(t, events, 3) // three pings, 6 s apart, on the one connection
}

// A "working" state whose window has been still past idle_pause (an interrupt, after which no Stop
// hook runs) does not hold the sandbox.
func TestWatchLetsGoOfAStaleWorkingState(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	must(t, os.WriteFile(probe, []byte(fmt.Sprintf("state working %d\nclaude yes\nact %d\n", now-5000, now-5000)), 0o644))
	link, _ := json.Marshal(map[string]any{"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 1})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT=1",
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_WATCH_PROBE=cat "+probe+"; echo now $(date +%s)", "S_CLAUDE_WATCH_DETACH=true")
	// The watcher's own start counts as activity: it holds for idle (1 s), then lets go.
	waitFor(t, p, "letting the sandbox pause")
}

// recordingIngress is a fake ingress that answers 204 to everything, telling reqs
// "method path token body" for each request.
func recordingIngress(t *testing.T, ca *testCA) (port string, reqs chan string) {
	return scriptedIngress(t, ca, func(string, int) int { return 204 })
}

// slowIngress is recordingIngress that answers POST /standby after delay.
func slowIngress(t *testing.T, ca *testCA, delay time.Duration) (port string, reqs chan string) {
	return scriptedIngress(t, ca, func(path string, _ int) int {
		if path == "/standby" {
			time.Sleep(delay)
		}
		return 204
	})
}

// cutShort, as scriptedIngress's answer, sends headers and then closes the connection halfway.
const cutShort = -1

// scriptedIngress is recordingIngress whose answer to the n-th request (from 1) for a path is
// answer(path, n).
func scriptedIngress(t *testing.T, ca *testCA, answer func(path string, n int) int) (port string, reqs chan string) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]int{}
	reqs = make(chan string, 256)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, "localhost")}})
	must(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reqs <- strings.TrimSpace(r.Method + " " + r.URL.Path + " " + r.Header.Get("X-Archil-Token") + " " + string(b))
		mu.Lock()
		seen[r.URL.Path]++
		n := seen[r.URL.Path]
		mu.Unlock()
		code := answer(r.URL.Path, n)
		if code == cutShort { // headers, then the connection closes halfway through the body
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(code)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port, reqs
}

// When the session goes idle the watcher tells the keeper how to wake it, before it detaches
// clients; when Claude has exited it does not (nothing is left to wake).
func TestWatchAsksTheKeeperToStandIn(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	setProbe := func(claude string, act, now int64) {
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state idle %d\nclaude %s\nact %d\nnow %d\n", act, claude, act, now)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	now := time.Now().Unix()
	setProbe("yes", now, now)
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := recordingIngress(t, ca)
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=echo detached",
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "in use: holding")

	setProbe("yes", now-5000, now+5000)
	want := `POST /standby tok-keeper {"wake":{"hostname":"localhost","token":"tok-self"},"keeper":{"hostname":"localhost","token":"tok-keeper"},"unarms":true}`
	waitString(t, reqs, want)
	waitFor(t, p, "the keeper will stand in while paused")
	waitFor(t, p, "attached clients detached")
	if i, j := strings.Index(p.log(), "the keeper will stand in"), strings.Index(p.log(), "attached clients detached"); i > j {
		t.Fatalf("detached before telling the keeper:\n%s", p.log())
	}

	// In use again: the keeper is told to stand down. Then Claude exits: no standby this time.
	setProbe("yes", now+5000, now+5000)
	waitCount(t, p, "in use: holding", 2)
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`)
	setProbe("no", now+5000, now+5000)
	waitFor(t, p, "Claude has exited")
	waitCount(t, p, "attached clients detached", 2)
	for {
		select {
		case r := <-reqs:
			if strings.HasPrefix(r, "POST /standby") {
				t.Fatalf("asked for a standby after Claude exited: %s", r)
			}
			continue
		default:
		}
		break
	}
}

// A wake from the keeper (the Claude app sent something) counts as activity: the watcher holds
// the sandbox up again for the idle pause.
func TestWatchCountsAWakeAsActivity(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	must(t, os.WriteFile(probe, []byte("state idle 1\nclaude yes\nact 1\n"), 0o644))
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, _ := recordingIngress(t, ca)
	link, _ := json.Marshal(map[string]any{"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 2})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, addr := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_WATCH_PROBE=cat "+probe+"; echo now $(date +%s)",
		"S_CLAUDE_WATCH_DETACH=true", "NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	// Its own start holds it for the idle pause (2 s), then it lets go.
	waitFor(t, p, "letting the sandbox pause")
	resp, err := http.Get("http://" + addr + "/wake")
	must(t, err)
	resp.Body.Close()
	waitFor(t, p, "woken by the keeper")
	waitCount(t, p, "in use: holding", 2)
}

// waitCount waits until p has logged s n times (a hang guard, not a timing assumption).
func waitCount(t *testing.T, p *nodeProc, s string, n int) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for strings.Count(p.log(), s) < n {
		if time.Now().After(deadline) {
			t.Fatalf("logged %q fewer than %d times:\n%s", s, n, p.log())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Claude exiting while the sandbox is idle (the keeper standing by for it) takes the standby back.
func TestWatchTakesTheStandbyBackWhenClaudeExits(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	setProbe := func(claude string, act int64) {
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state idle %d\nclaude %s\nact %d\nnow %d\n", act, claude, act, now+5000)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	setProbe("yes", now+5000) // in use
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := recordingIngress(t, ca)
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100", "S_CLAUDE_WATCH_PROBE=cat "+probe,
		"S_CLAUDE_WATCH_DETACH=true", "NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "the keeper will not stand in") // at start: whatever an earlier run left
	setProbe("yes", now-5000)                     // idle
	waitFor(t, p, "the keeper will stand in while paused")
	setProbe("no", now-5000)
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`)
	waitCount(t, p, "the keeper will not stand in", 2)
}

// If the session is used while the hand-off is under way, the watcher leaves attached clients be.
func TestWatchKeepsClientsUsedDuringTheHandOff(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	setProbe := func(act, at int64) {
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state idle %d\nclaude yes\nact %d\nnow %d\n", act, act, at)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	setProbe(now, now)
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := slowIngress(t, ca, 2*time.Second)
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	detached := filepath.Join(d, "detached")
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=echo detached >> "+detached,
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "in use: holding")
	setProbe(now-5000, now+5000) // idle: the hand-off starts
	waitFor(t, p, "letting the sandbox pause")
	for r := range reqs {
		if strings.HasPrefix(r, "POST /standby") {
			break
		}
	}
	setProbe(now+5000, now+5000) // used while the keeper takes its time
	waitFor(t, p, "in use again: leaving attached clients")
	// Then held again, and the standby taken back.
	waitCount(t, p, "in use: holding", 2)
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`)
	if b, _ := os.ReadFile(detached); len(b) != 0 {
		t.Fatalf("detached a client in use: %q", b)
	}
}

// The watcher keeps saying what the keeper should hold until the keeper agrees: a /standby whose
// answer was lost is taken back once the session is in use again, and a failed /unarm is sent
// again.
func TestWatchKeepsTheKeeperInStep(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	setProbe := func(act int64) {
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state idle %d\nclaude yes\nact %d\nnow %d\n", act, act, now+5000)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	setProbe(now + 5000)
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := scriptedIngress(t, ca, func(path string, n int) int {
		switch {
		case path == "/standby":
			return 502 // the keeper may have taken it; the answer is lost
		case path == "/unarm" && n == 2:
			return 502 // the one after the lost /standby fails (the one at start goes through)
		}
		return 204
	})
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100", "S_CLAUDE_WATCH_RETRY_MS=300",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=true",
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "in use: holding")
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`) // a fresh start: whatever an earlier run left
	waitFor(t, p, "the keeper will not stand in")
	setProbe(now - 5000)
	waitFor(t, p, "the keeper answered 502 to /standby")
	setProbe(now + 5000)
	waitCount(t, p, "in use: holding", 2)
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`) // fails
	waitString(t, reqs, `POST /unarm tok-keeper {"wake":{"hostname":"localhost"}}`) // sent again, and taken
	waitCount(t, p, "the keeper will not stand in", 2)
}

// A keeper that refuses /unarm (an older one answers 405) is not asked again and again.
func TestWatchTakesARefusal(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	must(t, os.WriteFile(probe, []byte(fmt.Sprintf("state idle %d\nclaude yes\nact %d\nnow %d\n", now+5000, now+5000, now+5000)), 0o644))
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := scriptedIngress(t, ca, func(path string, n int) int {
		if path == "/unarm" {
			return 405
		}
		return 204
	})
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=50", "S_CLAUDE_HOLD_PING_MS=50", "S_CLAUDE_WATCH_RETRY_MS=50",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=true",
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "the keeper answered 405 to /unarm")
	// Twenty more rounds (each pings the hold), then count.
	unarms, pings := 0, 0
	for pings < 20 {
		r := <-reqs
		switch {
		case strings.HasPrefix(r, "POST /unarm"):
			unarms++
		case strings.HasPrefix(r, "GET /hold"):
			pings++
		}
	}
	if unarms > 1 {
		t.Fatalf("%d /unarm requests to a keeper that refuses them", unarms)
	}
}

// An answer cut off halfway is a failure, not a request left waiting forever: the watcher goes on
// with its rounds, and sends the request again.
func TestWatchSurvivesAnAnswerCutShort(t *testing.T) {
	needNode(t)
	d := t.TempDir()
	probe := filepath.Join(d, "probe")
	now := time.Now().Unix()
	setProbe := func(act int64) {
		must(t, os.WriteFile(probe+".new", []byte(fmt.Sprintf("state idle %d\nclaude yes\nact %d\nnow %d\n", act, act, now+5000)), 0o644))
		must(t, os.Rename(probe+".new", probe))
	}
	setProbe(now + 5000)
	ca := newTestCA(t)
	must(t, os.WriteFile(filepath.Join(d, "ca.pem"), ca.pem, 0o644))
	port, reqs := scriptedIngress(t, ca, func(path string, n int) int {
		if path == "/standby" && n == 1 {
			return cutShort
		}
		return 204
	})
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-keeper",
		"hold": map[string]string{"hostname": "localhost", "token": "tok-self"}, "idle": 900})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	p, _ := startNode(t, "s-claude-watch.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_WATCH_PORT=0", "S_CLAUDE_WATCH_HOST=127.0.0.1", "S_CLAUDE_INGRESS_PORT="+port,
		"S_CLAUDE_WATCH_EVERY_MS=100", "S_CLAUDE_HOLD_PING_MS=100", "S_CLAUDE_WATCH_RETRY_MS=100",
		"S_CLAUDE_WATCH_PROBE=cat "+probe, "S_CLAUDE_WATCH_DETACH=true",
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ca.pem"))
	waitFor(t, p, "the keeper will not stand in")
	setProbe(now - 5000) // idle: the /standby's answer is cut off
	waitFor(t, p, "the connection closed before the answer ended")
	waitFor(t, p, "the keeper will stand in while paused") // sent again, and taken
	setProbe(now + 5000)                                   // and the rounds go on
	waitCount(t, p, "in use: holding", 2)
	_ = reqs
}
