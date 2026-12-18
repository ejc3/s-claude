package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests run the keeper's proxy and the sessions' relay (node programs) against fakes: an
// "Anthropic" TLS server with certificates for Anthropic's names, and a fake Archil port ingress.

type testCA struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	cert, err := x509.ParseCertificate(der)
	must(t, err)
	return &testCA{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]},
		DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (ca *testCA) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

func needNode(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"node", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is needed for this test: %v", tool, err)
		}
	}
}

// nodeProc runs an embedded node program and collects what it prints.
type nodeProc struct {
	mu   sync.Mutex
	out  bytes.Buffer
	addr chan string
}

func (p *nodeProc) log() string { p.mu.Lock(); defer p.mu.Unlock(); return p.out.String() }

var listeningRE = regexp.MustCompile(`listening on (\S+)`)

func startNode(t *testing.T, asset string, env ...string) (*nodeProc, string) {
	t.Helper()
	src, err := assets.ReadFile("assets/" + asset)
	must(t, err)
	file := filepath.Join(t.TempDir(), asset)
	must(t, os.WriteFile(file, src, 0o644))
	cmd := exec.Command("node", file)
	cmd.Env = append(os.Environ(), env...)
	r, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); w.Close() })
	p := &nodeProc{addr: make(chan string, 1)}
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			p.mu.Lock()
			p.out.WriteString(sc.Text() + "\n")
			p.mu.Unlock()
			if m := listeningRE.FindStringSubmatch(sc.Text()); m != nil {
				p.addr <- m[1]
			}
		}
	}()
	select {
	case a := <-p.addr:
		return p, a
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not start:\n%s", asset, p.log())
	}
	return nil, ""
}

// upstream is a fake Anthropic: it records the Authorization header of each request and answers
// 401 to the token "revoked".
type upstream struct {
	mu    sync.Mutex
	auths []string
	addr  string
	hold  func() // if set, runs before a 401 is answered
	// cancelled is told when a streamed answer's client went away (/v1/stream).
	cancelled chan struct{}
	// code, if set, answers Remote Control's /v1/code/ requests (standby tests).
	code  http.HandlerFunc
	paths []string // the path of every request, in order
	conns int      // connections opened to it
}

func (u *upstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.auths...)
}

func newUpstream(t *testing.T, ca *testCA) *upstream {
	t.Helper()
	u := &upstream{cancelled: make(chan struct{}, 4)}
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{
		ca.leaf(t, "api.anthropic.com", "mcp-proxy.anthropic.com", "platform.claude.com")}})
	must(t, err)
	srv := &http.Server{ConnState: func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			u.mu.Lock()
			u.conns++
			u.mu.Unlock()
		}
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := r.Header.Get("Authorization")
		u.mu.Lock()
		u.auths = append(u.auths, r.Host+" "+a)
		u.paths = append(u.paths, r.URL.Path)
		u.mu.Unlock()
		u.mu.Lock()
		code := u.code
		u.mu.Unlock()
		if code != nil && strings.HasPrefix(r.URL.Path, "/v1/code/") {
			code(w, r)
			return
		}
		if a == "Bearer revoked" {
			u.mu.Lock()
			h := u.hold
			u.mu.Unlock()
			if h != nil {
				h()
			}
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Upgrade") == "websocket" {
			hj, _ := w.(http.Hijacker)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n') // an echo, standing in for frames
			fmt.Fprint(rw, "echo "+line)
			_ = rw.Flush()
			return
		}
		if r.URL.Path == "/v1/stream" {
			// A long answer: the first part, then nothing until the client goes away.
			fmt.Fprint(w, "first part\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			u.cancelled <- struct{}{}
			return
		}
		fmt.Fprintf(w, "hello from %s", r.Host)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	u.addr = l.Addr().String()
	return u
}

type proxyFixture struct {
	t       *testing.T
	dir     string
	login   string
	renews  string // the fake renewal's log: one line per run
	keeper  *testCA
	up      *upstream
	proc    *nodeProc
	addr    string
	upstrCA *testCA
}

// fakeRenew writes a new login (access token real-N) each time it runs, after a pause so that
// requests arriving meanwhile overlap it.
const fakeRenew = `#!/bin/bash
set -e
echo "$*" >> "$RENEWS"
n=$(wc -l < "$RENEWS")
sleep 0.5
exp=$(( ($(date +%s) + 28800) * 1000 ))
echo '{"claudeAiOauth":{"accessToken":"real-'$n'","refreshToken":"r","expiresAt":'$exp'}}' > "$LOGIN.new"
mv "$LOGIN.new" "$LOGIN"
echo "expires_at $exp"
`

func newProxyFixture(t *testing.T, env ...string) *proxyFixture {
	t.Helper()
	needNode(t)
	d := t.TempDir()
	f := &proxyFixture{t: t, dir: d, login: filepath.Join(d, "login.json"), renews: filepath.Join(d, "renews")}
	f.keeper = newTestCA(t)
	f.upstrCA = newTestCA(t)
	f.up = newUpstream(t, f.upstrCA)
	kd := filepath.Join(d, "keeper")
	must(t, os.MkdirAll(kd, 0o700))
	must(t, os.WriteFile(filepath.Join(kd, "ca.pem"), f.keeper.pem, 0o644))
	kb, err := x509.MarshalPKCS8PrivateKey(f.keeper.key)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(kd, "ca.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600))
	// The proxy trusts the fake Anthropic, and any CA a test adds (a fake ingress): extraCA= in env.
	trust := append([]byte(nil), f.upstrCA.pem...)
	var rest []string
	for _, e := range env {
		if p, ok := strings.CutPrefix(e, "extraCA="); ok {
			b, err := os.ReadFile(p)
			must(t, err)
			trust = append(trust, b...)
			continue
		}
		rest = append(rest, e)
	}
	must(t, os.WriteFile(filepath.Join(d, "upstream-ca.pem"), trust, 0o644))
	must(t, os.WriteFile(filepath.Join(d, "renew"), []byte(fakeRenew), 0o755))
	f.proc, f.addr = startNode(t, "s-claude-proxy.mjs", append([]string{
		"S_CLAUDE_PROXY_PORT=0", "S_CLAUDE_PROXY_HOST=127.0.0.1", "S_CLAUDE_PROXY_DIR=" + kd,
		"S_CLAUDE_LOGIN=" + f.login, "S_CLAUDE_RENEW=" + filepath.Join(d, "renew"),
		"S_CLAUDE_UPSTREAM=" + f.up.addr, "NODE_EXTRA_CA_CERTS=" + filepath.Join(d, "upstream-ca.pem"),
		"RENEWS=" + f.renews, "LOGIN=" + f.login}, rest...)...)
	return f
}

func (f *proxyFixture) setLogin(token string, expires time.Time) {
	raw, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": token, "refreshToken": "r", "expiresAt": expires.UnixMilli()}})
	must(f.t, os.WriteFile(f.login, raw, 0o600))
}

func (f *proxyFixture) renewCount() int {
	raw, err := os.ReadFile(f.renews)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

// client is Claude in a session: it goes through the proxy and trusts only the keeper's CA.
func (f *proxyFixture) client() *http.Client {
	pu, _ := url.Parse("http://" + f.addr)
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: f.keeper.pool()}, DisableKeepAlives: true}}
}

func (f *proxyFixture) do(c *http.Client, method, u, auth string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, u, strings.NewReader("{}"))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v\nproxy log:\n%s", method, u, err, f.proc.log())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestProxySwapsOnlyThePlaceholder(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	c := f.client()
	if code, body := f.do(c, "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder); code != 200 || !strings.Contains(body, "api.anthropic.com") {
		t.Fatalf("placeholder request: %d %s", code, body)
	}
	f.do(c, "GET", "https://mcp-proxy.anthropic.com/v1/x", "Bearer "+Placeholder)
	f.do(c, "GET", "https://api.anthropic.com/v1/code/sessions/x/worker", "Bearer worker-jwt")
	want := []string{"api.anthropic.com Bearer real-0", "mcp-proxy.anthropic.com Bearer real-0",
		"api.anthropic.com Bearer worker-jwt"}
	if got := f.up.seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("upstream saw %q, want %q", got, want)
	}
	if strings.Contains(f.proc.log(), "real-0") || strings.Contains(f.proc.log(), "worker-jwt") {
		t.Fatalf("the proxy logged a token:\n%s", f.proc.log())
	}
}

// Claude's own refresh is answered with the placeholder and never reaches Anthropic.
func TestProxyAnswersRefreshWithThePlaceholder(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	code, body := f.do(f.client(), "POST", "https://platform.claude.com/v1/oauth/token", "")
	if code != 200 || !strings.Contains(body, Placeholder) || strings.Contains(body, "real-0") {
		t.Fatalf("refresh: %d %s", code, body)
	}
	if got := f.up.seen(); len(got) != 0 {
		t.Fatalf("the refresh reached upstream: %q", got)
	}
}

// A port token holder cannot use the keeper to reach anything but the four hosts Claude uses with
// its login: not other Anthropic names (each would also cost a certificate), not other ports.
func TestProxyRefusesOtherHosts(t *testing.T) {
	f := newProxyFixture(t)
	for _, target := range []string{"example.com:443", "anthropic.com.evil.test:443", "api.anthropic.com:22", "127.0.0.1:443",
		"claude.ai:443", "docs.anthropic.com:443", "x1.api.anthropic.com:443", "status.claude.com:443"} {
		conn, err := net.Dial("tcp", f.addr)
		must(t, err)
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if !strings.Contains(line, " 403 ") {
			t.Errorf("CONNECT %s: %q, want 403", target, line)
		}
	}
}

func TestProxyWithoutALoginSaysSignIn(t *testing.T) {
	f := newProxyFixture(t)
	code, body := f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
	if code != 401 || !strings.Contains(body, "s-claude login") {
		t.Fatalf("no login: %d %s", code, body)
	}
}

// A login about to expire is renewed once, however many requests arrive meanwhile, and they all
// wait for the new token instead of sending the old one.
func TestProxyRenewsOnceAndRequestsWait(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(10*time.Minute))
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
		}()
	}
	wg.Wait()
	if n := f.renewCount(); n != 1 {
		t.Fatalf("renewed %d times, want 1\n%s", n, f.proc.log())
	}
	for _, a := range f.up.seen() {
		if a != "api.anthropic.com Bearer real-1" {
			t.Fatalf("upstream saw %q while a renewal was due: %q", a, f.up.seen())
		}
	}
	raw, _ := os.ReadFile(f.renews)
	if !strings.Contains(string(raw), "renew-if-due") {
		t.Fatalf("the renewal was not asked to check the expiry again: %q", raw)
	}
}

// When Anthropic refuses the real token (revoked elsewhere), the proxy renews, and Claude's
// retry gets the new token.
func TestProxyRenewsAfterARefusedToken(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("revoked", time.Now().Add(8*time.Hour))
	c := f.client()
	if code, _ := f.do(c, "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder); code != 401 {
		t.Fatalf("first request: %d", code)
	}
	f.waitLog("renewal done")
	if code, _ := f.do(c, "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder); code != 200 {
		t.Fatalf("retry: %d", code)
	}
	// A second refusal soon after does not renew again (once per FORCED_EVERY). The proxy decides
	// before it answers, and logs in order: once a later request's line is logged, a renewal
	// started for the refusal would be logged before it.
	f.setLogin("revoked", time.Now().Add(8*time.Hour))
	f.do(c, "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
	f.setLogin("real-9", time.Now().Add(8*time.Hour))
	f.do(c, "GET", "https://api.anthropic.com/v1/marker", "Bearer "+Placeholder)
	f.waitLog("/v1/marker")
	if n := strings.Count(f.proc.log(), "renewing the login"); n != 1 {
		t.Fatalf("started %d renewals, want 1:\n%s", n, f.proc.log())
	}
}

// waitLog waits until the proxy has logged s (a hang guard, not a timing assumption).
func (f *proxyFixture) waitLog(s string) {
	f.t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !strings.Contains(f.proc.log(), s) {
		if time.Now().After(deadline) {
			f.t.Fatalf("the proxy never logged %q:\n%s", s, f.proc.log())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// fakeIngress stands in for Archil's port ingress: TLS for its own name, a token check on the
// first request of each connection, then the bytes go to the proxy unchanged.
func fakeIngress(t *testing.T, ca *testCA, token, proxyAddr string) string {
	return fakeIngressTo(t, ca, token, func() string { return proxyAddr }, nil)
}

// fakeIngressTo is fakeIngress to an address known later, telling events (if not nil) when a
// connection is let through ("open") and when it ends ("closed").
func fakeIngressTo(t *testing.T, ca *testCA, token string, target func() string, events chan<- string) string {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, "localhost")}})
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Header.Get("X-Archil-Token") != token {
					fmt.Fprint(c, "HTTP/1.1 401 Unauthorized\r\ncontent-length: 0\r\n\r\n")
					return
				}
				p, err := net.Dial("tcp", target())
				if err != nil {
					return
				}
				defer p.Close()
				if events != nil {
					// Plain HTTP: every request on the connection is told, and the connection ends
					// when either end closes it (as a real proxy passes a close on).
					events <- "open"
					defer func() { events <- "closed" }()
					go func() { _, _ = io.Copy(c, p); _ = c.Close() }()
					for {
						events <- "req"
						if err := req.Write(p); err != nil {
							return
						}
						if req, err = http.ReadRequest(br); err != nil {
							return
						}
					}
				}
				_ = req.Write(p)
				go func() { _, _ = io.Copy(p, br) }()
				_, _ = io.Copy(c, p)
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func startRelay(t *testing.T, f *proxyFixture, token string) string {
	t.Helper()
	ingressCA := newTestCA(t)
	port := fakeIngress(t, ingressCA, "tok-right", f.addr)
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "ingress-ca.pem"), ingressCA.pem, 0o644))
	link, _ := json.Marshal(map[string]string{"hostname": "localhost", "token": token})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	_, addr := startNode(t, "s-claude-relay.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_RELAY_ADDR=127.0.0.1:0", "S_CLAUDE_INGRESS_PORT="+port,
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ingress-ca.pem"))
	return addr
}

// The whole path: Claude → relay (SNI) → ingress (port token) → proxy (swap) → Anthropic.
func TestRelayCarriesClaudeToTheKeeper(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	relay := startRelay(t, f, "tok-right")
	tr := &http.Transport{
		DialContext:     func(_ context.Context, _, _ string) (net.Conn, error) { return net.Dial("tcp", relay) },
		TLSClientConfig: &tls.Config{RootCAs: f.keeper.pool()}, DisableKeepAlives: true}
	c := &http.Client{Timeout: 30 * time.Second, Transport: tr}
	for _, u := range []string{"https://api.anthropic.com/v1/messages", "https://mcp-proxy.anthropic.com/v1/m"} {
		req, _ := http.NewRequest("POST", u, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+Placeholder)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s through the relay: %v\nproxy:\n%s", u, err, f.proc.log())
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", u, resp.StatusCode)
		}
	}
	if got := f.up.seen(); strings.Join(got, "|") != "api.anthropic.com Bearer real-0|mcp-proxy.anthropic.com Bearer real-0" {
		t.Fatalf("upstream saw %q", got)
	}
}

func TestRelayRefusesWithoutTheRightToken(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	relay := startRelay(t, f, "tok-wrong")
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext:     func(_ context.Context, _, _ string) (net.Conn, error) { return net.Dial("tcp", relay) },
		TLSClientConfig: &tls.Config{RootCAs: f.keeper.pool()}, DisableKeepAlives: true}}
	if resp, err := c.Get("https://api.anthropic.com/v1/x"); err == nil {
		resp.Body.Close()
		t.Fatalf("a request went through with the wrong token: %d", resp.StatusCode)
	}
	if len(f.up.seen()) != 0 {
		t.Fatalf("upstream was reached: %q", f.up.seen())
	}
}

// Only Anthropic's names are relayed; anything else is closed before the keeper is contacted.
func TestRelayRefusesOtherNames(t *testing.T) {
	f := newProxyFixture(t)
	relay := startRelay(t, f, "tok-right")
	conn, err := net.Dial("tcp", relay)
	must(t, err)
	defer conn.Close()
	tc := tls.Client(conn, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
	_ = tc.SetDeadline(time.Now().Add(20 * time.Second))
	if err := tc.Handshake(); err == nil {
		t.Fatal("a handshake for example.com went through")
	}
	if strings.Contains(f.proc.log(), "CONNECT") {
		t.Fatalf("the keeper was contacted:\n%s", f.proc.log())
	}
}

// raw sends one request through a CONNECT to host and returns the status line and the rest.
func (f *proxyFixture) raw(host, request string) (string, string) {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.addr)
	must(f.t, err)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", host, host)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		f.t.Fatalf("CONNECT %s: %v %v", host, err, resp)
	}
	tc := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: f.keeper.pool()})
	must(f.t, tc.Handshake())
	fmt.Fprint(tc, request)
	out, _ := io.ReadAll(tc)
	line, rest, _ := strings.Cut(string(out), "\r\n")
	return line, rest
}

// The token hosts are answered by the keeper and never reached from a session, whatever the path
// looks like; nothing there gets the real token.
func TestProxyNeverForwardsToTheTokenHosts(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	for _, req := range []string{
		"GET /v1/oauth/profile HTTP/1.1\r\nHost: platform.claude.com\r\nAuthorization: Bearer " + Placeholder + "\r\nConnection: close\r\n\r\n",
		"POST //v1/oauth/token HTTP/1.1\r\nHost: platform.claude.com\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		"POST /v1/%6fauth/token HTTP/1.1\r\nHost: platform.claude.com\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		"GET /v1/oauth/token HTTP/1.1\r\nHost: platform.claude.com\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n",
	} {
		line, rest := f.raw("platform.claude.com", req)
		if strings.Contains(rest, "real-0") || strings.Contains(line, " 200 ") && !strings.Contains(rest, Placeholder) {
			t.Errorf("%q: %s %s", req, line, rest)
		}
	}
	// The refresh at a path written differently is still answered here, with the placeholder.
	if line, rest := f.raw("platform.claude.com", "POST /v1/./oauth/token HTTP/1.1\r\nHost: platform.claude.com\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"); !strings.Contains(line, " 200 ") || !strings.Contains(rest, Placeholder) {
		t.Errorf("refresh at /v1/./oauth/token: %s %s", line, rest)
	}
	if got := f.up.seen(); len(got) != 0 {
		t.Fatalf("a token host request reached upstream: %q", got)
	}
}

// A request whose Host is not the host the CONNECT was for is refused: the real token would go
// wherever that Host header pointed.
func TestProxyRefusesAMismatchedHost(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	for _, req := range []string{
		"GET /v1/x HTTP/1.1\r\nHost: evil.test\r\nAuthorization: Bearer " + Placeholder + "\r\nConnection: close\r\n\r\n",
		"GET https://evil.test/v1/x HTTP/1.1\r\nHost: api.anthropic.com\r\nAuthorization: Bearer " + Placeholder + "\r\nConnection: close\r\n\r\n",
	} {
		if line, _ := f.raw("api.anthropic.com", req); !strings.Contains(line, " 400 ") {
			t.Errorf("%q: %s, want 400", req, line)
		}
	}
	if got := f.up.seen(); len(got) != 0 {
		t.Fatalf("upstream was reached: %q", got)
	}
}

// A WebSocket upgrade to an API host goes through with the real token and becomes a pipe only
// after upstream agreed; any other upgrade is refused.
func TestProxyUpgradesOnlyWebSockets(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	if line, _ := f.raw("api.anthropic.com", "GET /v1/x HTTP/1.1\r\nHost: api.anthropic.com\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); !strings.Contains(line, " 400 ") {
		t.Fatalf("an h2c upgrade: %s, want 400", line)
	}
	line, rest := f.raw("api.anthropic.com", "GET /v1/ws HTTP/1.1\r\nHost: api.anthropic.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer "+Placeholder+"\r\n\r\nping\n")
	if !strings.Contains(line, " 101 ") || !strings.Contains(rest, "echo ping") {
		t.Fatalf("websocket: %s %q", line, rest)
	}
	if got := f.up.seen(); strings.Join(got, "|") != "api.anthropic.com Bearer real-0" {
		t.Fatalf("upstream saw %q", got)
	}
}

// A renewal that fails is not retried by every request that waited for it: the next attempt waits
// a while, and meanwhile requests go with the current token while it lasts.
func TestProxyBacksOffAfterAFailedRenewal(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(10*time.Minute))
	must(t, os.WriteFile(filepath.Join(f.dir, "renew"), []byte("#!/bin/bash\necho \"$*\" >> \"$RENEWS\"\nsleep 0.5\necho failed >&2\nexit 1\n"), 0o755))
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
		}()
	}
	wg.Wait()
	f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
	if n := f.renewCount(); n != 1 {
		t.Fatalf("tried to renew %d times, want 1\n%s", n, f.proc.log())
	}
	for _, a := range f.up.seen() {
		if a != "api.anthropic.com Bearer real-0" {
			t.Fatalf("upstream saw %q", a)
		}
	}
}

// A 401 for a token that has since been replaced (a manual renewal finished meanwhile) does not
// start another renewal.
func TestProxyIgnoresARefusalOfAReplacedToken(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("revoked", time.Now().Add(8*time.Hour))
	// Before upstream answers 401 to "revoked", the login is replaced, as a manual renewal would.
	f.up.mu.Lock()
	f.up.hold = func() { f.setLogin("real-5", time.Now().Add(8*time.Hour)) }
	f.up.mu.Unlock()
	f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder)
	f.do(f.client(), "GET", "https://api.anthropic.com/v1/marker", "Bearer "+Placeholder)
	f.waitLog("/v1/marker")
	if strings.Contains(f.proc.log(), "renewing the login") {
		t.Fatalf("renewed after a refusal of a token already replaced:\n%s", f.proc.log())
	}
}

// When the session goes away mid-answer (Claude interrupted, or its sandbox paused), the keeper
// cancels the request upstream rather than let Anthropic generate on.
func TestProxyCancelsUpstreamWhenTheSessionGoesAway(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(8*time.Hour))
	c := f.client()
	req, err := http.NewRequest("POST", "https://api.anthropic.com/v1/stream", nil)
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+Placeholder)
	resp, err := c.Do(req)
	must(t, err)
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "first part\n" {
		t.Fatalf("first part: %q, %v", line, err)
	}
	resp.Body.Close()
	c.CloseIdleConnections()
	select {
	case <-f.up.cancelled:
	case <-time.After(120 * time.Second):
		t.Fatal("upstream was never cancelled after the session went away")
	}
}

// The relay names its session on each CONNECT (the sandbox's own ingress name), so the keeper
// knows whose Remote Control connection it would stand in for.
func TestRelayNamesTheSession(t *testing.T) {
	needNode(t)
	got := make(chan string, 1)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err == nil {
			got <- req.Method + " " + req.Host + " " + req.Header.Get("X-S-Claude-Session")
		}
		fmt.Fprint(c, "HTTP/1.1 403 Forbidden\r\ncontent-length: 0\r\n\r\n")
	}()
	ingressCA := newTestCA(t)
	port := fakeIngress(t, ingressCA, "tok-right", l.Addr().String())
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "ingress-ca.pem"), ingressCA.pem, 0o644))
	link, _ := json.Marshal(map[string]any{"hostname": "localhost", "token": "tok-right",
		"hold": map[string]string{"hostname": "8444-sbx-s.ingress.test", "token": "tok-hold"}})
	must(t, os.WriteFile(filepath.Join(d, "link.json"), link, 0o600))
	_, relay := startNode(t, "s-claude-relay.mjs", "S_CLAUDE_LINK="+filepath.Join(d, "link.json"),
		"S_CLAUDE_RELAY_ADDR=127.0.0.1:0", "S_CLAUDE_INGRESS_PORT="+port,
		"NODE_EXTRA_CA_CERTS="+filepath.Join(d, "ingress-ca.pem"))
	conn, err := net.Dial("tcp", relay)
	must(t, err)
	defer conn.Close()
	tc := tls.Client(conn, &tls.Config{ServerName: "api.anthropic.com", InsecureSkipVerify: true})
	go func() { _ = tc.Handshake() }()
	select {
	case g := <-got:
		if g != "CONNECT api.anthropic.com:443 8444-sbx-s.ingress.test" {
			t.Fatalf("the keeper got %q", g)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("no CONNECT reached the keeper")
	}
}

// A session that goes away while the proxy renews the login gets nothing sent upstream for it.
func TestProxySendsNothingForASessionGoneDuringARenewal(t *testing.T) {
	f := newProxyFixture(t)
	f.setLogin("real-0", time.Now().Add(time.Minute)) // due: the next request renews first (0.5 s)
	ctx, cancel := context.WithCancel(context.Background())
	// A body still arriving: what came of it waits in the proxy until the renewal is done.
	body, bodyW := io.Pipe()
	defer bodyW.Close()
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.anthropic.com/v1/stream", body)
	req.Header.Set("Authorization", "Bearer "+Placeholder)
	go func() { _, _ = bodyW.Write([]byte(`{"part":`)) }()
	done := make(chan struct{})
	go func() {
		if resp, err := f.client().Do(req); err == nil {
			resp.Body.Close()
		}
		close(done)
	}()
	f.waitLog("renewing the login")
	cancel()
	bodyW.CloseWithError(context.Canceled) // the client waits for its body before it returns
	<-done
	f.waitLog("renewal done")
	// A request after the renewal reaches upstream, on the only connection opened to it: the
	// abandoned one never went, nor left a connection open.
	if code, _ := f.do(f.client(), "POST", "https://api.anthropic.com/v1/messages", "Bearer "+Placeholder); code != 200 {
		t.Fatalf("a request after the renewal: %d", code)
	}
	f.up.mu.Lock()
	conns, paths := f.up.conns, append([]string(nil), f.up.paths...)
	f.up.mu.Unlock()
	if conns != 1 || len(paths) != 1 {
		t.Fatalf("%d connections and requests %v upstream: the request of a session that had gone was sent", conns, paths)
	}
}
