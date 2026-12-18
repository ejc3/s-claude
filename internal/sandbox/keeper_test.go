package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// keeperFixture runs the embedded s-claude-keeper against a temporary private folder, with a fake
// `claude` on PATH.
type keeperFixture struct {
	t            *testing.T
	dir, private string
	script, bin  string
}

// fakeClaude: `auth login` writes a login; `-p` rotates the login it finds (unless
// FAKE_NO_ROTATE is set), the way a real refresh does.
const fakeClaude = `#!/bin/bash
set -e
c=$CLAUDE_CONFIG_DIR/.credentials.json
exp=$(( ($(date +%s) + 28800) * 1000 ))
case $1 in
auth)
  # FAKE_LOGIN_READY / FAKE_LOGIN_GATE: FIFOs; the sign-in says it is waiting for the person,
  # then waits until the test lets it go on.
  if [ -n "${FAKE_LOGIN_GATE:-}" ]; then echo waiting > "$FAKE_LOGIN_READY"; cat "$FAKE_LOGIN_GATE" >/dev/null; fi
  # FAKE_LOGIN_TTY: read the code from the terminal, as the real sign-in does.
  if [ -n "${FAKE_LOGIN_TTY:-}" ]; then echo "Paste code here:"; read -r code < /dev/tty; [ "$code" = the-code ] || exit 1; fi
  echo '{"claudeAiOauth":{"accessToken":"at-login","refreshToken":"'${FAKE_LOGIN_RT:-rt-login}'","expiresAt":'$exp',"scopes":["user:inference"],"subscriptionType":"max","idToken":"secret-id"}}' > $c
  [ -n "${FAKE_LOGIN_NO_ACCOUNT:-}" ] || echo '{"oauthAccount":{"emailAddress":"'${FAKE_LOGIN_EMAIL:-x}'"}}' > $CLAUDE_CONFIG_DIR/.claude.json ;;
-p)
  [ -n "${FAKE_NO_ROTATE:-}" ] && { echo "refresh failed"; exit 1; }
  if [ -n "${FAKE_ACCESS_ONLY:-}" ]; then
    jq --arg a "at-fresh" --argjson e $exp '.claudeAiOauth.accessToken=$a | .claudeAiOauth.expiresAt=$e' $c > $c.t && mv $c.t $c
    echo OK; exit 0
  fi
  n=$(( $(jq -r .claudeAiOauth.refreshToken $c | tr -dc 0-9 || true) + 1 ))
  jq --arg a "at-$n" --arg r "rt-$n" --argjson e $exp '.claudeAiOauth.accessToken=$a | .claudeAiOauth.refreshToken=$r | .claudeAiOauth.expiresAt=$e' $c > $c.t && mv $c.t $c
  echo OK ;;
esac
`

// fakeCp fails the copy that moves a login into place when FAKE_FAIL_ADOPT is set, the way a disk
// that stopped taking writes would (a read-only folder would not stop root).
const fakeCp = `#!/bin/bash
if [ -n "${FAKE_FAIL_ADOPT:-}" ] && [ "${@: -1}" = "$S_CLAUDE_PRIVATE/.credentials.json.new" ]; then
  echo "cp: cannot create: Input/output error" >&2; exit 1
fi
exec /bin/cp "$@"
`

func newKeeperFixture(t *testing.T) *keeperFixture {
	t.Helper()
	for _, tool := range []string{"jq", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is needed for this test: %v", tool, err)
		}
	}
	d := t.TempDir()
	f := &keeperFixture{t: t, dir: d, private: filepath.Join(d, "private"),
		script: filepath.Join(d, "s-claude-keeper"), bin: filepath.Join(d, "bin")}
	src, err := assets.ReadFile("assets/s-claude-keeper")
	if err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(f.script, src, 0o755))
	must(t, os.MkdirAll(f.bin, 0o755))
	must(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(fakeClaude), 0o755))
	must(t, os.WriteFile(filepath.Join(f.bin, "cp"), []byte(fakeCp), 0o755))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *keeperFixture) run(env []string, args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{f.script}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+f.bin+":"+os.Getenv("PATH"),
		"S_CLAUDE_PRIVATE="+f.private)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

type oauth struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
}

func (f *keeperFixture) creds(dir string) oauth {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var c struct {
		O oauth `json:"claudeAiOauth"`
	}
	must(f.t, json.Unmarshal(raw, &c))
	return c.O
}

// profile runs `profile` and returns the placeholder login it prints.
func (f *keeperFixture) profile() (map[string]any, map[string]any) {
	f.t.Helper()
	out, err := f.run(nil, "profile")
	if err != nil {
		f.t.Fatalf("profile: %v\n%s", err, out)
	}
	var c struct {
		O    map[string]any `json:"claudeAiOauth"`
		Acct map[string]any `json:"oauthAccount"`
	}
	must(f.t, json.Unmarshal([]byte(out), &c))
	return c.O, c.Acct
}

func (f *keeperFixture) writeCreds(dir string, o oauth) {
	must(f.t, os.MkdirAll(dir, 0o700))
	raw, _ := json.Marshal(map[string]any{"claudeAiOauth": o})
	must(f.t, os.WriteFile(filepath.Join(dir, ".credentials.json"), raw, 0o600))
	must(f.t, os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"oauthAccount":{}}`), 0o600))
}

// Sessions get only placeholders: the profile carries the login's other fields and the account,
// with fake tokens, and none of the real ones.
func TestKeeperProfileHasOnlyPlaceholders(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("private login has refresh token %q", got.RefreshToken)
	}
	o, acct := f.profile()
	if o["accessToken"] != Placeholder || o["refreshToken"] != "s-claude-placeholder" || acct == nil {
		t.Fatalf("profile: %v (account %v)", o, acct)
	}
	if exp, _ := o["expiresAt"].(float64); exp < float64(time.Now().AddDate(10, 0, 0).UnixMilli()) {
		t.Fatalf("placeholder expiry %v is not far off", o["expiresAt"])
	}
	out, _ := f.run(nil, "profile")
	if strings.Contains(out, "at-login") || strings.Contains(out, "rt-login") || strings.Contains(out, "secret-id") {
		t.Fatalf("profile leaks a real token: %s", out)
	}
	if o["subscriptionType"] != "max" || o["scopes"] == nil {
		t.Fatalf("profile lost the login's fields: %v", o)
	}
}

func TestKeeperStatusWithoutALogin(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "status"); err == nil || !strings.Contains(out, "not signed in") {
		t.Fatalf("status with no login: %v %s", err, out)
	}
}

// A renewal that gave a new access token without rotating the refresh token is kept.
func TestKeeperRenewKeepsANewAccessToken(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if out, err := f.run([]string{"FAKE_ACCESS_ONLY=1"}, "renew"); err != nil {
		t.Fatalf("renew: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.AccessToken != "at-fresh" || got.RefreshToken != "rt-login" {
		t.Fatalf("private after renew: %+v", got)
	}
}

func TestKeeperProfileWithoutALogin(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "profile"); err == nil || !strings.Contains(out, "not signed in") {
		t.Fatalf("profile with no login: %v %s", err, out)
	}
}

// renew-if-due renews only a login that expires within the given time.
func TestKeeperRenewIfDue(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil { // valid for 8 hours
		t.Fatalf("login: %v\n%s", err, out)
	}
	if out, err := f.run(nil, "renew-if-due", "1800"); err != nil || !strings.Contains(out, "expires_at") {
		t.Fatalf("renew-if-due (not due): %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("renewed a login that was not due: %+v", got)
	}
	if out, err := f.run(nil, "renew-if-due", "36000"); err != nil || !strings.Contains(out, "expires_at") {
		t.Fatalf("renew-if-due (due): %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-1" {
		t.Fatalf("did not renew a login that was due: %+v", got)
	}
}

func TestKeeperRenewRotates(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	out, err := f.run(nil, "renew")
	if err != nil {
		t.Fatalf("renew: %v\n%s", err, out)
	}
	if !strings.Contains(out, "expires_at ") {
		t.Fatalf("renew printed %q", out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-1" {
		t.Fatalf("private after renew: %+v", got)
	}
	if got := f.creds(f.private); got.AccessToken != "at-1" {
		t.Fatalf("access token after renew: %+v", got)
	}
}

// A renewal that rotated the login but could not move it into place must not lose it: the next
// run recovers the rotated login from staging.
func TestKeeperRecoversARotationThatWasNotAdopted(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if out, err := f.run([]string{"FAKE_FAIL_ADOPT=1"}, "renew"); err == nil {
		t.Fatalf("renew succeeded although the login could not be saved:\n%s", out)
	}
	if m, _ := filepath.Glob(filepath.Join(f.private, "stage.*")); len(m) != 1 {
		t.Fatalf("the rotated login is not in staging: %v", m)
	}
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-1" {
		t.Fatalf("the rotated login was not recovered: private holds %+v", got)
	}
}

// A renewal whose Claude did not rotate leaves the working login as it was.
func TestKeeperRenewFailureKeepsTheLogin(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if out, err := f.run([]string{"FAKE_NO_ROTATE=1"}, "renew"); err == nil {
		t.Fatalf("renew succeeded without a rotation:\n%s", out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("private login changed: %+v", got)
	}
	if m, _ := filepath.Glob(filepath.Join(f.private, "stage.*")); len(m) != 0 {
		t.Fatalf("staging left behind: %v", m)
	}
}

// A staged renewal that cannot be read is set aside, not deleted (it may be the only working
// copy) and not in the way of the next command.
func TestKeeperKeepsAStagedLoginItCannotRead(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	stage := filepath.Join(f.private, "stage.broken")
	must(t, os.MkdirAll(stage, 0o700))
	must(t, os.WriteFile(filepath.Join(stage, ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":`), 0o600))
	must(t, os.WriteFile(filepath.Join(stage, ".claude.json"), []byte(`{}`), 0o600))
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status stopped at an unreadable staged login: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(f.private, "bad.broken", ".credentials.json")); err != nil {
		t.Fatalf("the unreadable staged login was not kept aside: %v", err)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("private login changed: %+v", got)
	}
}

// A login staged with its account file is recovered whole.
func TestKeeperRecoversTheWholeLogin(t *testing.T) {
	f := newKeeperFixture(t)
	exp := time.Now().Add(8 * time.Hour).UnixMilli()
	stage := filepath.Join(f.private, "stage.login")
	f.writeCreds(stage, oauth{AccessToken: "at-s", RefreshToken: "rt-s", ExpiresAt: exp})
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(f.private, ".claude.json")); err != nil {
		t.Fatalf("account file not recovered: %v", err)
	}
	if got := f.creds(f.private); got.AccessToken != "at-s" {
		t.Fatalf("login after recovery: %+v", got)
	}
}

// A sign-in interrupted part way (credentials for another account, no account file) is never
// taken for a renewal: the current login and its account stay as they are.
func TestKeeperNeverAdoptsAnInterruptedSignIn(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	half := filepath.Join(f.private, "login.half")
	must(t, os.MkdirAll(half, 0o700))
	raw, _ := json.Marshal(map[string]any{"claudeAiOauth": oauth{AccessToken: "at-b", RefreshToken: "rt-b", ExpiresAt: time.Now().Add(8 * time.Hour).UnixMilli()}})
	must(t, os.WriteFile(filepath.Join(half, ".credentials.json"), raw, 0o600))
	for _, cmd := range []string{"status", "profile"} {
		if out, err := f.run(nil, cmd); err != nil {
			t.Fatalf("%s: %v\n%s", cmd, err, out)
		}
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("an interrupted sign-in was adopted: %+v", got)
	}
	if out, err := f.run([]string{"FAKE_LOGIN_NO_ACCOUNT=1", "FAKE_LOGIN_RT=rt-b"}, "login"); err == nil {
		t.Fatalf("a sign-in without an account file was saved:\n%s", out)
	}
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status after a failed sign-in: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("a failed sign-in changed the login: %+v", got)
	}
}

// A sign-in waiting for the person holds nothing up: status (and renewals) run meanwhile.
func TestKeeperSignInDoesNotHoldTheLock(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	ready, gate := filepath.Join(f.dir, "ready"), filepath.Join(f.dir, "gate")
	for _, p := range []string{ready, gate} {
		must(t, exec.Command("mkfifo", p).Run())
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.run([]string{"FAKE_LOGIN_READY=" + ready, "FAKE_LOGIN_GATE=" + gate}, "login")
		done <- err
	}()
	// Opening the FIFO waits until the sign-in has reached "waiting for the person".
	r, err := os.ReadFile(ready)
	must(t, err)
	if strings.TrimSpace(string(r)) != "waiting" {
		t.Fatalf("ready: %q", r)
	}
	st := make(chan error, 1)
	go func() { _, err := f.run(nil, "renew-if-due", "60"); st <- err }()
	select {
	case err := <-st:
		if err != nil {
			t.Fatalf("renew-if-due during a sign-in: %v", err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("renew-if-due waited on a sign-in that waits for a person")
	}
	must(t, os.WriteFile(gate, []byte("go\n"), 0o600))
	if err := <-done; err != nil {
		t.Fatalf("the sign-in: %v", err)
	}
}

// The sign-in reads the code from the terminal: it must run in the terminal's foreground, or it
// is stopped the moment it reads (seen live: a sign-in that printed nothing).
func TestKeeperSignInReadsTheTerminal(t *testing.T) {
	f := newKeeperFixture(t)
	if _, err := exec.LookPath("script"); err != nil {
		t.Fatalf("script (util-linux) is needed for this test: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second) // a hang guard
	defer cancel()
	cmd := exec.CommandContext(ctx, "script", "-qfec", "bash "+f.script+" login", "/dev/null")
	cmd.Env = append(os.Environ(), "PATH="+f.bin+":"+os.Getenv("PATH"), "S_CLAUDE_PRIVATE="+f.private, "FAKE_LOGIN_TTY=1")
	in, err := cmd.StdinPipe()
	must(t, err)
	out := &lockedBuf{}
	cmd.Stdout, cmd.Stderr = out, out
	must(t, cmd.Start())
	// Type the code once the sign-in asks for it.
	for !strings.Contains(out.String(), "Paste code") {
		if ctx.Err() != nil {
			t.Fatalf("the sign-in never asked for the code:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, _ = io.WriteString(in, "the-code\r")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("sign-in in a terminal: %v\n%s", err, out.String())
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-login" {
		t.Fatalf("private login: %+v", got)
	}
}

// lockedBuf is a buffer a command writes to while the test reads it.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// Signing in again replaces the login whole, even one it would not count as a rotation.
func TestKeeperLoginReplacesTheLogin(t *testing.T) {
	f := newKeeperFixture(t)
	exp := time.Now().Add(8 * time.Hour).UnixMilli()
	f.writeCreds(f.private, oauth{AccessToken: "at-old", RefreshToken: "rt-login", ExpiresAt: exp})
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.AccessToken != "at-login" {
		t.Fatalf("the new login was not taken: %+v", got)
	}
}

// A sign-in replaces a login that no longer reads (signing in is how to repair it).
func TestKeeperLoginRepairsAnUnreadableLogin(t *testing.T) {
	f := newKeeperFixture(t)
	f.writeCreds(f.private, oauth{AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: time.Now().Add(8 * time.Hour).UnixMilli()})
	must(t, os.WriteFile(filepath.Join(f.private, ".credentials.json"), []byte("{not json"), 0o600))
	if out, err := f.run(nil, "login"); err != nil {
		t.Fatalf("login over an unreadable login: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.AccessToken != "at-login" {
		t.Fatalf("the new login was not taken: %+v", got)
	}
}

// s-claude-link keeps the link and the keeper's CA, and refuses a bundle with a real token.
func TestLinkScript(t *testing.T) {
	for _, tool := range []string{"jq", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is needed for this test: %v", tool, err)
		}
	}
	d := t.TempDir()
	src, err := assets.ReadFile("assets/s-claude-link")
	must(t, err)
	script := filepath.Join(d, "s-claude-link")
	must(t, os.WriteFile(script, src, 0o755))
	etc := filepath.Join(d, "etc")
	run := func(access string) (string, error) {
		oauth := map[string]any{"accessToken": access, "refreshToken": "s-claude-placeholder"}
		if access == "extra" {
			oauth = map[string]any{"accessToken": Placeholder, "refreshToken": "s-claude-placeholder", "idToken": "secret"}
		}
		profile := map[string]any{"claudeAiOauth": oauth, "oauthAccount": map[string]any{"emailAddress": "x"}}
		switch access {
		case "top":
			oauth["accessToken"] = Placeholder
			profile["primaryApiKey"] = "x"
		case "deep":
			oauth["accessToken"] = Placeholder
			profile["oauthAccount"] = map[string]any{"k": "sk-ant-api03-real"}
		}
		body, _ := json.Marshal(map[string]any{"hostname": "h.test", "token": "tok", "ca": "-----BEGIN CERTIFICATE-----\nx\n",
			"profile": profile,
			"hold":    map[string]any{"hostname": "self.test", "token": "tok-self"}, "idle": 900})
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(), "S_CLAUDE_ETC="+etc)
		cmd.Stdin = strings.NewReader(string(body))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run("sk-ant-oat01-real-token"); err == nil {
		t.Fatalf("a bundle with a real token was taken: %s", out)
	}
	for _, c := range []string{"extra", "top", "deep"} {
		if out, err := run(c); err == nil {
			t.Fatalf("a bundle with a field outside the allowlist, or a token in it (%s), was taken: %s", c, out)
		}
	}
	if _, err := os.Stat(filepath.Join(etc, "link.json")); err == nil {
		t.Fatal("link.json written from a refused bundle")
	}
	if out, err := run(Placeholder); err != nil {
		t.Fatalf("link: %v %s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(etc, "link.json"))
	must(t, err)
	var l map[string]any
	must(t, json.Unmarshal(raw, &l))
	if l["hostname"] != "h.test" || l["token"] != "tok" || l["profile"] == nil || l["ca"] != nil || l["hold"] == nil || l["idle"] != float64(900) {
		t.Fatalf("link.json: %s", raw)
	}
	if fi, _ := os.Stat(filepath.Join(etc, "link.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("link.json mode %v", fi.Mode().Perm())
	}
	if ca, _ := os.ReadFile(filepath.Join(etc, "keeper-ca.pem")); !strings.Contains(string(ca), "BEGIN CERTIFICATE") {
		t.Fatalf("keeper-ca.pem: %q", ca)
	}
}

// account reads the private login's account address.
func (f *keeperFixture) account() string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.private, ".claude.json"))
	must(f.t, err)
	var a struct {
		O struct {
			Email string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	must(f.t, json.Unmarshal(raw, &a))
	return a.O.Email
}

// A sign-in whose save is interrupted (the credentials copy fails after the account file was
// replaced) is finished by the next run: the account and the credentials never stay from two
// different logins, and the new login is not lost.
func TestKeeperFinishesAnInterruptedSignInSave(t *testing.T) {
	f := newKeeperFixture(t)
	if out, err := f.run([]string{"FAKE_LOGIN_EMAIL=a"}, "login"); err != nil {
		t.Fatalf("first sign-in: %v\n%s", err, out)
	}
	if out, err := f.run([]string{"FAKE_LOGIN_EMAIL=b", "FAKE_LOGIN_RT=rt-b", "FAKE_FAIL_ADOPT=1"}, "login"); err == nil {
		t.Fatalf("a sign-in whose save failed reported success:\n%s", out)
	}
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status after the failed save: %v\n%s", err, out)
	}
	if got, acct := f.creds(f.private).RefreshToken, f.account(); got != "rt-b" || acct != "b" {
		t.Fatalf("after recovery: refresh token %q, account %q; want rt-b and b", got, acct)
	}
}

// Staging whose rotated login is incomplete (no access token) is never adopted and never deleted:
// its refresh token may be the only one that still works.
func TestKeeperKeepsAnIncompleteRenewal(t *testing.T) {
	f := newKeeperFixture(t)
	exp := time.Now().Add(8 * time.Hour).UnixMilli()
	f.writeCreds(f.private, oauth{AccessToken: "at-1", RefreshToken: "rt-1", ExpiresAt: exp})
	f.writeCreds(filepath.Join(f.private, "stage.x"), oauth{RefreshToken: "rt-2", ExpiresAt: exp})
	if out, err := f.run(nil, "status"); err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if got := f.creds(f.private); got.RefreshToken != "rt-1" {
		t.Fatalf("adopted an incomplete login: %+v", got)
	}
	if got := f.creds(filepath.Join(f.private, "bad.x")); got.RefreshToken != "rt-2" {
		t.Fatalf("the incomplete staging was not kept: %+v", got)
	}
}
