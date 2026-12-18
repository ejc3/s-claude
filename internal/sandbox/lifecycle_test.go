package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/config"
	"github.com/ejc3/s-claude/internal/registry"
)

// fakeAPI is a minimal Archil: a list of sandboxes, and a fork that answers forkStatus.
type fakeAPI struct {
	existing   []string // names Archil already has
	forkStatus int
	forks      int
	status     string            // what GET /api/sandboxes/{id} reports
	statuses   map[string]string // per sandbox id, ahead of status
	stopStatus int               // how POST .../stop answers (default 200)
	minted     []string          // port tokens made, "sandbox/id"
	revoked    []string          // port tokens deleted, "sandbox/id"
	timeouts   []string          // timeouts set, "sandbox idle"
	labels     map[string]string // what the list reports as each sandbox's labels
	forkBody   map[string]any    // the last fork request
	stops      int               // POST .../stop calls; each one that succeeds stops the sandbox
	deleted    map[string]bool   // sandboxes deleted; their port tokens can no longer be revoked
	forgot     []string          // what the keeper was told to forget (forgetStandby)
}

func (f *fakeAPI) client(t *testing.T) *archil.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(code int, data any) {
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": code < 300, "data": data, "error": http.StatusText(code)})
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/sandboxes":
			// Two pages, one sandbox each, as Archil pages a long list.
			var list []map[string]any
			for _, n := range f.existing {
				list = append(list, map[string]any{"sandbox_id": "sbx-" + n, "name": n, "status": "running", "labels": f.labels})
			}
			i := 0
			if r.URL.Query().Get("cursor") == "page2" {
				i = 1
			}
			if i >= len(list) {
				reply(200, map[string]any{"sandboxes": []any{}})
				return
			}
			w.WriteHeader(200)
			env := map[string]any{"success": true, "data": map[string]any{"sandboxes": list[i : i+1]}}
			if i == 0 && len(list) > 1 {
				env["nextCursor"] = "page2"
			}
			_ = json.NewEncoder(w).Encode(env)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/port-tokens"):
			sid := strings.Split(r.URL.Path, "/")[3]
			id := fmt.Sprintf("pt-%d", len(f.minted)+1)
			f.minted = append(f.minted, sid+"/"+id)
			reply(200, map[string]any{"id": id, "token": "tok-" + id, "hostname": "8443-" + sid + ".ingress.test", "port": 8443})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/timeout"):
			var b map[string]int
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.timeouts = append(f.timeouts, fmt.Sprintf("%s %d", strings.Split(r.URL.Path, "/")[3], b["idle_ttl_seconds"]))
			reply(200, nil)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/port-tokens/") && f.deleted[strings.Split(r.URL.Path, "/")[3]]:
			reply(400, nil)
		case r.Method == http.MethodDelete && strings.Count(r.URL.Path, "/") == 3:
			if f.deleted == nil {
				f.deleted = map[string]bool{}
			}
			f.deleted[strings.Split(r.URL.Path, "/")[3]] = true
			w.WriteHeader(204)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/port-tokens/"):
			parts := strings.Split(r.URL.Path, "/")
			f.revoked = append(f.revoked, parts[3]+"/"+parts[5])
			w.WriteHeader(204)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			code := f.stopStatus
			if code == 0 {
				code = 200
			}
			f.stops++
			if id := strings.Split(r.URL.Path, "/")[3]; code < 300 && f.statuses[id] != "" {
				f.statuses[id] = "stopped"
			}
			reply(code, map[string]string{"status": "stopping"})
		case r.Method == http.MethodGet && f.statuses[strings.TrimPrefix(r.URL.Path, "/api/sandboxes/")] != "":
			id := strings.TrimPrefix(r.URL.Path, "/api/sandboxes/")
			reply(200, map[string]string{"sandbox_id": id, "status": f.statuses[id]})
		case r.Method == http.MethodGet && f.status != "":
			reply(200, map[string]string{"sandbox_id": "sbx", "status": f.status})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/fork"):
			f.forks++
			f.forkBody = nil
			_ = json.NewDecoder(r.Body).Decode(&f.forkBody)
			reply(f.forkStatus, map[string]string{"sandbox_id": "sbx-new", "status": "pending"})
		default:
			reply(404, nil)
		}
	}))
	t.Cleanup(srv.Close)
	return archil.New(srv.URL, "key-test")
}

func testEnv(t *testing.T, api *archil.Client) *Env {
	t.Helper()
	return &Env{Cfg: &config.Config{}, API: api, Reg: &registry.Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}, Out: io.Discard}
}

// rm of an unfinished session finds its sandbox by name, so create must never reserve a name that
// already belongs to some other sandbox.
func TestCreateRefusesANameArchilHas(t *testing.T) {
	api := &fakeAPI{existing: []string{"mine"}, forkStatus: 200}
	e := testEnv(t, api.client(t))
	err := e.create(context.Background(), &registry.Session{Name: "mine", ClaudeID: "c1"}, "tpl")
	if err == nil || !strings.Contains(err.Error(), "already has a sandbox named") {
		t.Fatalf("create = %v", err)
	}
	if api.forks != 0 {
		t.Fatal("forked anyway")
	}
	if s, _ := e.Reg.Get("mine"); s != nil {
		t.Fatalf("left a record: %+v", s)
	}
}

// A fork Archil refused made nothing: the record goes. A fork whose answer was lost may have made
// a sandbox: the record stays, so the sandbox is never outside the registry.
func TestCreateKeepsTheRecordWhenTheForkIsAmbiguous(t *testing.T) {
	for _, c := range []struct {
		status int
		kept   bool
	}{{409, false}, {500, true}, {502, true}} {
		api := &fakeAPI{forkStatus: c.status}
		e := testEnv(t, api.client(t))
		err := e.create(context.Background(), &registry.Session{Name: "s", ClaudeID: "c1"}, "tpl")
		if err == nil {
			t.Fatalf("%d: create succeeded", c.status)
		}
		s, _ := e.Reg.Get("s")
		if (s != nil) != c.kept {
			t.Errorf("fork answered %d: record kept = %v, want %v", c.status, s != nil, c.kept)
		}
		if s != nil && s.State != registry.Creating {
			t.Errorf("fork answered %d: state %q", c.status, s.State)
		}
	}
}

func TestLockSession(t *testing.T) {
	reg := &registry.Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}
	unlock, err := reg.LockSession(context.Background(), "s", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.LockSession(context.Background(), "s", true); !errors.Is(err, registry.ErrBusy) {
		t.Fatalf("second holder: %v, want ErrBusy", err)
	}
	if u, err := reg.LockSession(context.Background(), "other", true); err != nil {
		t.Fatalf("another session's lock: %v", err)
	} else {
		u()
	}
	unlock()
	if u, err := reg.LockSession(context.Background(), "s", true); err != nil {
		t.Fatalf("after unlock: %v", err)
	} else {
		u()
	}
}

// resume must not start Claude in a session that is still being made.
func TestReviveRefusesAnUnfinishedSession(t *testing.T) {
	e := testEnv(t, (&fakeAPI{}).client(t))
	s := &registry.Session{Name: "s", ClaudeID: "c1", State: registry.Creating}
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["s"] = s; return nil }))
	if err := e.Revive(context.Background(), s); err == nil || !strings.Contains(err.Error(), "not finished") {
		t.Fatalf("Revive = %v", err)
	}
}

// A command that waited for the lock while its session was removed and the name reused must not
// act on the newcomer.
func TestRemoveLeavesASessionThatReusedTheName(t *testing.T) {
	e := testEnv(t, (&fakeAPI{}).client(t))
	stale := &registry.Session{Name: "s", ClaudeID: "old", SandboxID: "sbx-old", State: registry.Live}
	must(t, e.Reg.Update(func(f *registry.File) error {
		f.Sessions["s"] = &registry.Session{Name: "s", ClaudeID: "new", SandboxID: "sbx-new", State: registry.Live}
		return nil
	}))
	if err := e.Remove(context.Background(), stale); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if cur, _ := e.Reg.Get("s"); cur == nil || cur.ClaudeID != "new" {
		t.Fatalf("the session that reused the name was removed: %+v", cur)
	}
}

func TestSessionNamesAreFileNames(t *testing.T) {
	for _, n := range []string{"../sessions.json", "a/b", "", "UPPER", "-x", strings.Repeat("a", 64)} {
		if checkName(n) == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if err := checkName(SessionName("/home/u/proj")); err != nil {
		t.Errorf("a generated name was refused: %v", err)
	}
}

// fork A --name A would lock A, then wait for A's lock to borrow it: refused up front.
func TestForkRefusesATakenName(t *testing.T) {
	e := testEnv(t, (&fakeAPI{existing: []string{"tpl"}}).client(t))
	e.Cfg.Template, e.Cfg.TemplateAssets = "tpl", AssetsVersion()
	src := &registry.Session{Name: "a", ClaudeID: "c1", State: registry.Live}
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["a"] = src; return nil }))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := e.Fork(ctx, src, "a"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Fork onto its own name: %v", err)
	}
}

// When stopping an archived sandbox again fails, the caller must hear of it: the sandbox is left
// running, as an archived session's should not be.
func TestBorrowReportsAFailedStop(t *testing.T) {
	e := testEnv(t, (&fakeAPI{status: "running", stopStatus: 500}).client(t))
	src := &registry.Session{Name: "a", ClaudeID: "c1", SandboxID: "sbx", State: registry.Archived}
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["a"] = src; return nil }))
	err := e.Borrow(context.Background(), src, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "stopping archived") {
		t.Fatalf("Borrow = %v, want the failed stop", err)
	}
}

func TestArchiveRefusesAnUnfinishedSession(t *testing.T) {
	e := testEnv(t, (&fakeAPI{}).client(t))
	s := &registry.Session{Name: "s", ClaudeID: "c1", State: registry.Creating}
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["s"] = s; return nil }))
	if err := e.Archive(context.Background(), s); err == nil || !strings.Contains(err.Error(), "not finished") {
		t.Fatalf("Archive = %v, want the unfinished-session refusal", err)
	}
}

// Sessions run the template's copies of the sandbox scripts: a template built by another version
// of s-claude is refused before anything is made.
func TestNewRefusesATemplateFromAnotherVersion(t *testing.T) {
	api := &fakeAPI{existing: []string{"tpl"}, forkStatus: 200}
	e := testEnv(t, api.client(t))
	e.Cfg.Template, e.Cfg.TemplateAssets = "tpl", "older"
	_, err := e.New(context.Background(), NewOptions{Folder: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "s-claude setup") {
		t.Fatalf("New = %v", err)
	}
	if api.forks != 0 {
		t.Fatal("forked anyway")
	}
	if v := AssetsVersion(); len(v) != 12 || v != AssetsVersion() {
		t.Fatalf("AssetsVersion = %q", v)
	}
}

// linkEnv is an Env with a keeper sandbox, a cached keeper profile, one session, and sendLink
// replaced by a recorder.
func linkEnv(t *testing.T, api *fakeAPI) (*Env, *registry.Session, *[][]byte) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := testEnv(t, api.client(t))
	e.Cfg.Keeper = "s-claude-keeper"
	k := &KeeperInfo{Keeper: "sbx-s-claude-keeper", Profile: json.RawMessage(`{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"s-claude-placeholder"},"oauthAccount":{"emailAddress":"x"}}`),
		CA: "-----BEGIN CERTIFICATE-----\nx\n-----END CERTIFICATE-----\n"}
	raw, _ := json.Marshal(k)
	p, err := keeperInfoPath()
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(p), 0o700))
	must(t, os.WriteFile(p, raw, 0o600))
	s := &registry.Session{Name: "s", ClaudeID: "c1", SandboxID: "sbx-s", State: registry.Live}
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["s"] = s; return nil }))
	var sent [][]byte
	old := sendLink
	sendLink = func(ctx context.Context, c *config.Config, name string, body []byte) error {
		sent = append(sent, body)
		return nil
	}
	t.Cleanup(func() { sendLink = old })
	oldForget := forgetStandby
	forgetStandby = func(ctx context.Context, keeper *registry.Link, session string) error {
		if err := ctx.Err(); err != nil {
			return err // as the real request would fail
		}
		api.forgot = append(api.forgot, fmt.Sprintf("%s %s %s after %d revoked", keeper.Hostname, keeper.Token, session, len(api.revoked)))
		return nil
	}
	t.Cleanup(func() { forgetStandby = oldForget })
	return e, s, &sent
}

// A session gets one port token for the keeper and one for its own watcher, kept in the registry,
// minted once and sent with every start, and its sandbox gets the short idle timeout.
func TestLinkMintsOncePerSession(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}}
	e, s, sent := linkEnv(t, api)
	for range 2 {
		must(t, e.link(context.Background(), s))
	}
	if strings.Join(api.minted, ",") != "sbx-s-claude-keeper/pt-1,sbx-s/pt-2" {
		t.Fatalf("minted %v, want one token for the keeper and one for the session's watcher", api.minted)
	}
	cur, _ := e.Reg.Get("s")
	if cur.Link == nil || cur.Link.Token != "tok-pt-1" || cur.Link.Sandbox != "sbx-s-claude-keeper" {
		t.Fatalf("registry link: %+v", cur.Link)
	}
	if cur.Hold == nil || cur.Hold.Token != "tok-pt-2" || cur.Hold.Sandbox != "sbx-s" {
		t.Fatalf("registry hold: %+v", cur.Hold)
	}
	if len(*sent) != 2 {
		t.Fatalf("sent %d links, want 2", len(*sent))
	}
	var body map[string]any
	must(t, json.Unmarshal((*sent)[1], &body))
	hold, _ := body["hold"].(map[string]any)
	if body["token"] != "tok-pt-1" || body["hostname"] != "8443-sbx-s-claude-keeper.ingress.test" || body["ca"] == nil ||
		body["profile"] == nil || hold["token"] != "tok-pt-2" || body["idle"] != float64(900) {
		t.Fatalf("link body: %v", body)
	}
	if strings.Join(api.timeouts, ",") != "sbx-s 60,sbx-s 60" {
		t.Fatalf("timeouts set: %v", api.timeouts)
	}
}

// A session linked to a keeper that has since been replaced gets a token for the new one, and
// the old token is revoked. Its cached profile and CA, from the old keeper, are not used.
func TestLinkFollowsANewKeeper(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}}
	e, s, _ := linkEnv(t, api)
	s.Link = &registry.Link{Sandbox: "sbx-gone", TokenID: "pt-old", Token: "tok-old", Hostname: "old.test"}
	s.Hold = &registry.Link{Sandbox: "sbx-s", TokenID: "pt-hold", Token: "tok-hold", Hostname: "hold.test"}
	must(t, e.link(context.Background(), s))
	if len(api.minted) != 1 || strings.Join(api.revoked, ",") != "sbx-gone/pt-old" {
		t.Fatalf("minted %v, revoked %v", api.minted, api.revoked)
	}

	// The cache is for a keeper that no longer exists: it is read again from the new keeper.
	p, _ := keeperInfoPath()
	raw, _ := os.ReadFile(p)
	must(t, os.WriteFile(p, []byte(strings.Replace(string(raw), "sbx-s-claude-keeper", "sbx-gone", 1)), 0o600))
	fetched := 0
	old := keeperRun
	keeperRun = func(ctx context.Context, c *config.Config, cmd string) ([]byte, error) {
		fetched++
		return []byte(`{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"s-claude-placeholder"},"oauthAccount":{"emailAddress":"new"}}` +
			"\n-----BEGIN CERTIFICATE-----\nnew\n-----END CERTIFICATE-----\n"), nil
	}
	t.Cleanup(func() { keeperRun = old })
	k, err := e.Keeper(context.Background())
	must(t, err)
	if fetched != 1 || !strings.Contains(k.CA, "new") || k.Keeper != "sbx-s-claude-keeper" {
		t.Fatalf("a replaced keeper's cache was used (fetched %d): %+v", fetched, k)
	}
}

// rm revokes the session's port tokens and deletes its saved transcript (a new session may take
// the name).
func TestRemoveRevokesThePortTokens(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}, statuses: map[string]string{"sbx-s": "stopped"}} // the session's sandbox exists, so rm deletes it
	e, s, _ := linkEnv(t, api)
	must(t, e.link(context.Background(), s))
	tp, err := TranscriptPath("s")
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(tp), 0o700))
	must(t, os.WriteFile(tp, []byte("{}"), 0o600))
	cur, _ := e.Reg.Get("s")
	must(t, e.Remove(context.Background(), cur))
	if strings.Join(api.revoked, ",") != "sbx-s-claude-keeper/pt-1,sbx-s/pt-2" {
		t.Fatalf("revoked %v, want the session's two tokens", api.revoked)
	}
	// The keeper was told first, with the session's token for it, so it stops standing in.
	if strings.Join(api.forgot, "|") != "8443-sbx-s-claude-keeper.ingress.test tok-pt-1 8443-sbx-s.ingress.test after 0 revoked" {
		t.Fatalf("forget calls %q, want one for the session before its tokens are revoked", api.forgot)
	}
	if cur, _ := e.Reg.Get("s"); cur != nil {
		t.Fatalf("session still recorded: %+v", cur)
	}
	if _, err := os.Stat(tp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transcript left behind: %v", err)
	}
}

// The fork carries the session's label, which is what rm checks.
func TestCreateLabelsTheFork(t *testing.T) {
	api := &fakeAPI{forkStatus: 200, statuses: map[string]string{"sbx-new": "running"}}
	e := testEnv(t, api.client(t))
	_ = e.create(context.Background(), &registry.Session{Name: "mine", ClaudeID: "c1"}, "tpl")
	if l, _ := api.forkBody["labels"].(map[string]any); l[SessionLabel] != "c1" {
		t.Fatalf("fork body %v, want label %s=c1", api.forkBody, SessionLabel)
	}
}

// Archil pages a long list: a name on the second page is still found.
func TestFindByNameReadsEveryPage(t *testing.T) {
	api := &fakeAPI{existing: []string{"a", "b"}}
	sb, err := api.client(t).FindByName(context.Background(), "b")
	if err != nil || sb == nil || sb.ID != "sbx-b" {
		t.Fatalf("FindByName(b) = %+v, %v", sb, err)
	}
}

// rm of an unfinished session (its sandbox id never recorded) deletes a same-name sandbox only if
// it carries the session's label: any other is someone else's, whenever it was made.
func TestRemoveLeavesASandboxItDidNotMake(t *testing.T) {
	for _, c := range []struct {
		labels  map[string]string
		deleted bool
	}{{map[string]string{SessionLabel: "c1"}, true}, {map[string]string{SessionLabel: "c2"}, false}, {nil, false}} {
		api := &fakeAPI{existing: []string{"s"}, labels: c.labels, status: "stopped"}
		e := testEnv(t, api.client(t))
		s := &registry.Session{Name: "s", ClaudeID: "c1", State: registry.Creating, Created: time.Now()}
		must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["s"] = s; return nil }))
		err := e.Remove(context.Background(), s)
		if c.deleted && err != nil {
			t.Fatalf("Remove of its own sandbox: %v", err)
		}
		if !c.deleted && (err == nil || !strings.Contains(err.Error(), "not made by")) {
			t.Fatalf("Remove of another's sandbox = %v, want a refusal", err)
		}
	}
}

// A profile carrying a real token is never cached or sent.
func TestKeeperInfoRefusesARealToken(t *testing.T) {
	extra := &KeeperInfo{Profile: json.RawMessage(`{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"s-claude-placeholder","idToken":"secret"},"oauthAccount":{}}`),
		CA: "-----BEGIN CERTIFICATE-----"}
	if err := extra.check(); err == nil {
		t.Fatal("a profile with a field outside the allowlist passed")
	}
	k := &KeeperInfo{Profile: json.RawMessage(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-real","refreshToken":"s-claude-placeholder"},"oauthAccount":{}}`),
		CA: "-----BEGIN CERTIFICATE-----"}
	if err := k.check(); err == nil {
		t.Fatal("a profile with a real access token passed")
	}
	k.Profile = json.RawMessage(`{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"sk-ant-ort01-real"},"oauthAccount":{}}`)
	if err := k.check(); err == nil {
		t.Fatal("a profile with a real refresh token passed")
	}
	ok := `{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"s-claude-placeholder"},"oauthAccount":{}`
	for _, bad := range []string{ok + `,"primaryApiKey":"x"}`, `{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"s-claude-placeholder"},"oauthAccount":{"k":"sk-ant-api03-real"}}`} {
		k.Profile = json.RawMessage(bad)
		if err := k.check(); err == nil {
			t.Fatalf("passed: %s", bad)
		}
	}
	k.Profile = json.RawMessage(ok + `,"userID":"u"}`)
	if err := k.check(); err != nil {
		t.Fatalf("a good profile was refused: %v", err)
	}
}

// An archived session whose stop failed is still running: archiving it again finishes the stop.
func TestArchiveFinishesAFailedStop(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}, statuses: map[string]string{"sbx-s": "running"}}
	e, s, _ := linkEnv(t, api)
	must(t, e.link(context.Background(), s))
	must(t, e.Reg.Update(func(f *registry.File) error { f.Sessions["s"].State = registry.Archived; return nil }))
	s, _ = e.Reg.Get("s")
	must(t, e.Archive(context.Background(), s))
	if api.stops != 1 || api.statuses["sbx-s"] != "stopped" {
		t.Fatalf("stops %d, status %s: the running sandbox of an archived session was left running", api.stops, api.statuses["sbx-s"])
	}
	// The keeper was told to forget the session, before and after the stop.
	if len(api.forgot) != 2 {
		t.Fatalf("forget calls %q, want two", api.forgot)
	}
	must(t, e.Archive(context.Background(), s))
	if api.stops != 1 {
		t.Fatalf("stopped an already stopped sandbox again (%d stops)", api.stops)
	}
	if len(api.forgot) != 3 {
		t.Fatalf("forget calls %q: archiving a stopped session again must still tell the keeper", api.forgot)
	}
}

// Contracts of the keeper upgrade that need a real sandbox to run, pinned in the source: an
// interrupted upgrade's retry keeps the known-good proxy (.old), the service swap holds the
// login's lock (so no renewal is cut off), and the keeper's timeout is set on every setup, not
// only after an install that finished.
func TestKeeperUpgradeContracts(t *testing.T) {
	setup, err := assets.ReadFile("assets/setup-template.sh")
	must(t, err)
	if !strings.Contains(string(setup), "if [ ! -s $L/s-claude-proxy.mjs.old ] && [ -s $L/s-claude-proxy.mjs ]; then") {
		t.Error("setup-template.sh replaces an existing s-claude-proxy.mjs.old (the known-good proxy) on a retry")
	}
	if !strings.Contains(string(setup), "mv $L/s-claude-proxy.mjs.old.tmp $L/s-claude-proxy.mjs.old \\\n      || die ") {
		t.Error("setup-template.sh must keep the old proxy through a temporary file and stop if it cannot")
	}
	if lock, swap := strings.Index(string(setup), "flock 8"), strings.Index(string(setup), `if ! serve "${VERSION`); lock < 0 || lock > swap {
		t.Error("setup-template.sh replaces the proxy service without holding the login's lock")
	}
	src, err := os.ReadFile("keeper.go")
	must(t, err)
	body := string(src)
	body = body[strings.Index(body, "func (e *Env) EnsureKeeper"):]
	if st, ver := strings.Index(body, "e.API.SetTimeout(ctx, sb.ID"), strings.Index(body, "/etc/s-claude/installed"); st < 0 || st > ver {
		t.Error("EnsureKeeper sets the keeper's timeout only after the version check")
	}
}

// Contracts of s-claude-run (it writes /etc/hosts and /root, so it runs only in a sandbox): a
// resume or fork of a session with no conversation yet starts a new one under the session's id
// rather than failing, and a new Claude starts idle, not with a dead one's "working".
func TestRunScriptContracts(t *testing.T) {
	run, err := assets.ReadFile("assets/s-claude-run")
	must(t, err)
	s := string(run)
	for _, want := range []string{
		`resume) if has "$id"; then exec claude --resume "$id"`,
		`fork) if has "$src"; then exec claude --resume "$src" --fork-session`,
		`printf 'idle %s\n' "$(date +%s)" > "$t" && mv "$t" $R/state`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("s-claude-run lacks %q", want)
		}
	}
	if strings.Index(s, "$R/state") > strings.Index(s, "exec claude") {
		t.Error("s-claude-run resets the state only after starting Claude")
	}
}

// archive tells the keeper to forget the session before the stop (so the stream the stop ends
// starts no standby) and again after it (in case the watcher said it was pausing in between).
// Archive's full path needs a sandbox, so the order is pinned in the source.
func TestArchiveForgetsAroundTheStop(t *testing.T) {
	src, err := os.ReadFile("archive.go")
	must(t, err)
	if !strings.Contains(string(src), "\te.forget(ctx, s)\n\terr := e.stopAndWait(ctx, s.SandboxID)\n\te.forget(ctx, s)\n\treturn err\n}") {
		t.Fatal("stopForgotten must forget the session before and after the stop, whether or not it worked")
	}
	if strings.Count(string(src), "e.stopForgotten(ctx, s)") != 2 {
		t.Fatal("both of Archive's stops must go through stopForgotten")
	}
}

// A revoked token leaves the registry at once: if rm fails after it, the session is not left with
// a dead token that a later start would reuse.
func TestRemoveDropsEachRevokedToken(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}, statuses: map[string]string{"sbx-s": "running"}}
	e, s, _ := linkEnv(t, api)
	must(t, e.link(context.Background(), s))
	api.deleted = map[string]bool{"sbx-s": true} // its hold token can no longer be revoked
	cur, _ := e.Reg.Get("s")
	if err := e.Remove(context.Background(), cur); err == nil {
		t.Fatal("rm succeeded although a token could not be revoked")
	}
	cur, _ = e.Reg.Get("s")
	if cur == nil || cur.Link != nil || cur.Hold == nil {
		t.Fatalf("after a failed rm the record is %+v: want the revoked keeper token gone, the other kept", cur)
	}
}

// forget sends the session's keeper token to the keeper's ingress name only: no redirect.
func TestForgetFollowsNoRedirect(t *testing.T) {
	src, err := os.ReadFile("keeper.go")
	must(t, err)
	i := strings.Index(string(src), "var forgetStandby = func")
	if i < 0 || !strings.Contains(string(src)[i:i+1200], "http.ErrUseLastResponse") {
		t.Fatal("forgetStandby must not follow redirects")
	}
}

// The keeper is told a session is going even when the command was interrupted.
func TestForgetSurvivesAnInterrupt(t *testing.T) {
	api := &fakeAPI{existing: []string{"s-claude-keeper"}, statuses: map[string]string{"sbx-s": "running"}}
	e, s, _ := linkEnv(t, api)
	must(t, e.link(context.Background(), s))
	s, _ = e.Reg.Get("s")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Ctrl-C
	before := len(api.forgot)
	e.forget(ctx, s)
	if len(api.forgot) != before+1 {
		t.Fatalf("forget after an interrupt sent %d requests", len(api.forgot)-before)
	}
}

// A new template replaces the old one: setup deletes the old one, unless a session was made from
// it, and never the new one.
func TestSetupRetiresTheOldTemplate(t *testing.T) {
	f := &fakeAPI{existing: []string{"tpl-old", "tpl-new"}}
	e := testEnv(t, f.client(t))
	e.retireTemplate(context.Background(), "tpl-old", "sbx-tpl-old", "tpl-new")
	if !f.deleted["sbx-tpl-old"] || f.deleted["sbx-tpl-new"] {
		t.Fatalf("deleted %v, want only the old template", f.deleted)
	}

	f = &fakeAPI{existing: []string{"tpl-old", "tpl-new"}}
	e = testEnv(t, f.client(t))
	must(t, e.Reg.Update(func(r *registry.File) error {
		r.Sessions["s"] = &registry.Session{Name: "s", Template: "tpl-old", State: registry.Archived}
		return nil
	}))
	e.retireTemplate(context.Background(), "tpl-old", "sbx-tpl-old", "tpl-new")
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v, a template a session was made from", f.deleted)
	}
	e.retireTemplate(context.Background(), "", "", "tpl-new") // the first setup
	e.retireTemplate(context.Background(), "tpl-new", "sbx-tpl-new", "tpl-new")
	e.retireTemplate(context.Background(), "tpl-old", "", "tpl-new") // recorded before ids were
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v on a first or repeated setup, or with no id recorded", f.deleted)
	}
	// Another sandbox now has the old template's name: it is not deleted.
	f = &fakeAPI{existing: []string{"tpl-old", "tpl-new"}}
	e = testEnv(t, f.client(t))
	e.retireTemplate(context.Background(), "tpl-old", "sbx-the-real-old-one", "tpl-new")
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v: a sandbox that only has the old template's name", f.deleted)
	}
}

// BuildTemplate (which needs a real sandbox) retires the old template once the new one is saved.
func TestBuildTemplateRetiresTheOldOne(t *testing.T) {
	src, err := os.ReadFile("sandbox.go")
	must(t, err)
	body := string(src)
	i := strings.Index(body, "func (e *Env) BuildTemplate(")
	j := strings.Index(body[i:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatal("BuildTemplate not found")
	}
	b := body[i : i+j]
	save, retire := strings.Index(b, "e.Cfg.Save()"), strings.Index(b, "e.retireTemplate(ctx, old, oldID, name)")
	if save < 0 || retire < save || !strings.Contains(b, "old, oldID := e.Cfg.Template, e.Cfg.TemplateID") || !strings.Contains(b, "e.Cfg.TemplateID = name, sb.ID") {
		t.Fatal("BuildTemplate must note the old template and retire it after saving the new one")
	}
}
