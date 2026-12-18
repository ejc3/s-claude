// Package sandbox builds templates and creates, wakes, archives and removes session sandboxes.
package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/config"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

//go:embed assets/*
var assets embed.FS

// Env is what every s-claude operation needs.
type Env struct {
	Cfg *config.Config
	API *archil.Client
	Reg *registry.Registry
	Out io.Writer // progress lines
}

// Open loads config, the Archil client and the registry.
func Open() (*Env, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	api, _, err := archil.FromCLIProfile(cfg.ArchilProfile)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Default()
	if err != nil {
		return nil, err
	}
	return &Env{Cfg: cfg, API: api, Reg: reg, Out: os.Stderr}, nil
}

func (e *Env) say(format string, a ...any) {
	if e.Out != nil {
		fmt.Fprintf(e.Out, "s-claude: "+format+"\n", a...)
	}
}

// AssetsVersion identifies the sandbox scripts built into this s-claude: a template built with
// other scripts is refused, since sessions run the template's copies.
func AssetsVersion() string {
	h := sha256.New()
	_ = fs.WalkDir(assets, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := assets.ReadFile(p)
		fmt.Fprintf(h, "%s %d\n", p, len(b))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// checkTemplate refuses a template built with other sandbox scripts than this s-claude's.
func (e *Env) checkTemplate() error {
	if e.Cfg.TemplateAssets != AssetsVersion() {
		return fmt.Errorf("template %s was built by another version of s-claude: run `s-claude setup` (it updates the template and the keeper)", e.Cfg.Template)
	}
	return nil
}

func assetsTar() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := fs.WalkDir(assets, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := assets.ReadFile(p)
		if err != nil {
			return err
		}
		mode := int64(0o644)
		if strings.HasPrefix(filepath.Base(p), "s-claude-") || strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.Base(p), Mode: mode, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gitConfig(key string) string {
	out, _ := exec.Command("git", "config", "--global", key).Output()
	return strings.TrimSpace(string(out))
}

// RefreshHosts are the hosts that refresh a Claude login. Session sandboxes hold no real login,
// and they are kept from reaching these hosts directly anyway: only the keeper renews.
var RefreshHosts = []string{"platform.claude.com", "console.anthropic.com"}

// build creates a sandbox, installs Claude Code and the s-claude scripts in it (mode template or
// keeper), and leaves it running.
func (e *Env) build(ctx context.Context, req archil.CreateSandbox, mode string) (*archil.Sandbox, error) {
	e.say("creating %s %s from %s", mode, req.Name, req.BaseImage)
	sb, err := e.API.CreateSandbox(ctx, req)
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := e.API.WaitStatus(wctx, sb.ID, archil.StatusRunning); err != nil {
		return nil, err
	}
	return sb, e.install(ctx, req.Name, mode)
}

// install copies this build's sandbox scripts into a running sandbox and runs the setup script
// in mode template or keeper.
func (e *Env) install(ctx context.Context, name, mode string) error {
	// The first ssh to a new sandbox makes the archil proxy install sshd, and that connection
	// drops its stdin; connect once with nothing to send.
	if _, err := sshx.Run(ctx, e.Cfg, name, "true", nil); err != nil {
		return err
	}
	tarball, err := assetsTar()
	if err != nil {
		return err
	}
	if _, err := sshx.Run(ctx, e.Cfg, name, "rm -rf /tmp/s-claude-assets && mkdir -p /tmp/s-claude-assets && tar -x -C /tmp/s-claude-assets", bytes.NewReader(tarball)); err != nil {
		return err
	}
	gitName, gitEmail := gitConfig("user.name"), gitConfig("user.email")
	if gitName == "" {
		gitName = "s-claude"
	}
	if gitEmail == "" {
		gitEmail = "s-claude@localhost"
	}
	e.say("installing Claude Code, git and tmux (a few minutes)")
	script := fmt.Sprintf("MODE=%s VERSION=%s GIT_NAME=%s GIT_EMAIL=%s bash /tmp/s-claude-assets/setup-template.sh",
		mode, AssetsVersion(), sshx.Quote(gitName), sshx.Quote(gitEmail))
	out, err := sshx.Run(ctx, e.Cfg, name, script, nil)
	if err != nil {
		return fmt.Errorf("%s setup failed (sandbox %s is left running: `s-claude`'s log is /var/log/s-claude-setup.log there): %w", mode, name, err)
	}
	e.say("%s", strings.TrimSpace(string(out)))
	return nil
}

func (e *Env) stopAndWait(ctx context.Context, id string) error {
	if err := e.API.Stop(ctx, id); err != nil && !archil.IsStatus(err, 409) {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	_, err := e.API.WaitStatus(wctx, id, archil.StatusStopped)
	return err
}

// BuildTemplate makes a new template sandbox, leaves it stopped, and makes it the one new
// sessions fork from. Forks keep its egress policy.
// The template it replaces is deleted, unless a session was made from it (retireTemplate).
func (e *Env) BuildTemplate(ctx context.Context) (string, error) {
	name := "s-claude-tpl-" + time.Now().UTC().Format("20060102-150405")
	idle := 3600
	sb, err := e.build(ctx, archil.CreateSandbox{
		Name: name, BaseImage: e.Cfg.BaseImage, VCPUCount: e.Cfg.VCPU, MemSizeMiB: e.Cfg.MemMiB,
		MaxTTLSeconds: 86400, IdleTTLSeconds: &idle,
	}, "template")
	if err != nil {
		return "", err
	}
	if err := e.API.SetEgress(ctx, sb.ID, archil.Egress{Default: "allow", Deny: RefreshHosts}); err != nil {
		return "", fmt.Errorf("setting the template's egress policy: %w", err)
	}
	probe, err := sshx.Run(ctx, e.Cfg, name, egressProbe(), nil)
	if err != nil {
		return "", fmt.Errorf("egress policy check: %w", err)
	}
	if err := checkEgress(string(probe)); err != nil {
		return "", fmt.Errorf("egress policy check on %s: %w; refusing to use it", name, err)
	}
	if err := e.stopAndWait(ctx, sb.ID); err != nil {
		return "", err
	}
	old, oldID := e.Cfg.Template, e.Cfg.TemplateID
	e.Cfg.Template, e.Cfg.TemplateID = name, sb.ID
	e.Cfg.TemplateAssets = AssetsVersion()
	if err := e.Cfg.Save(); err != nil {
		return "", err
	}
	e.say("template %s is ready and is now the default", name)
	e.retireTemplate(ctx, old, oldID, name)
	return name, nil
}

// retireTemplate deletes the template a new one replaced, unless a session was made from it. It
// deletes only the sandbox with the id setup recorded for it, never another one given its name.
// Failing to is only reported: the old template is a stopped sandbox, which costs storage.
func (e *Env) retireTemplate(ctx context.Context, old, oldID, current string) {
	if old == "" || old == current {
		return
	}
	f, err := e.Reg.Load()
	if err != nil {
		e.say("kept the old template %s: %v", old, err)
		return
	}
	n := 0
	for _, s := range f.Sessions {
		if s.Template == old {
			n++
		}
	}
	if n > 0 {
		e.say("kept the old template %s: %d session(s) were made from it", old, n)
		return
	}
	sb, err := e.API.FindByName(ctx, old)
	if err == nil && sb != nil && sb.ID != oldID {
		e.say("kept %s: it is not the template setup recorded (no id, or another sandbox has its name)", old)
		return
	}
	if err == nil && sb != nil {
		err = e.API.DeleteSandbox(ctx, sb.ID)
	}
	if err != nil {
		e.say("could not delete the old template %s: %v", old, err)
		return
	}
	if sb != nil {
		e.say("deleted the old template %s", old)
	}
}

// egressControl is a host the sandboxes must reach: it tells a blocked refresh host apart from a
// sandbox with no network at all.
const egressControl = "github.com"

// egressProbe prints "<host> <HTTP code>" for each refresh host and the control host.
func egressProbe() string {
	var b strings.Builder
	for _, h := range append(append([]string{}, RefreshHosts...), egressControl) {
		fmt.Fprintf(&b, "printf '%%s %%s\\n' %[1]s \"$(curl -s -o /dev/null -w '%%{http_code}' -m 10 https://%[1]s/ || true)\"\n", h)
	}
	return b.String()
}

// checkEgress reads egressProbe's output: every refresh host blocked (no HTTP answer), the
// control host answering.
func checkEgress(out string) error {
	got := map[string]string{}
	for _, ln := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(ln); len(f) == 2 {
			got[f[0]] = f[1]
		}
	}
	if c := got[egressControl]; c == "" || c == "000" {
		return fmt.Errorf("the control host %s is unreachable too (%q), so the check proves nothing", egressControl, c)
	}
	for _, h := range RefreshHosts {
		c, ok := got[h]
		if !ok {
			return fmt.Errorf("no result for %s", h)
		}
		if c != "000" {
			return fmt.Errorf("%s answered HTTP %s", h, c)
		}
	}
	return nil
}

var nameRE = regexp.MustCompile(`[^a-z0-9-]+`)

// hold takes s's lifecycle lock and rereads its record under it. The record must still be the
// same session (same Claude id): a name can be removed and reused while a command waits for the
// lock, and acting on the newcomer would, say, delete it. The caller must call unlock.
func (e *Env) hold(ctx context.Context, s *registry.Session, try bool) (unlock func(), err error) {
	unlock, err = e.Reg.LockSession(ctx, s.Name, try)
	if err != nil {
		return nil, err
	}
	cur, err := e.Reg.Get(s.Name)
	if err == nil && (cur == nil || cur.ClaudeID != s.ClaudeID) {
		err = fmt.Errorf("%w: %s", errGone, s.Name)
	}
	if err != nil {
		unlock()
		return nil, err
	}
	*s = *cur
	return unlock, nil
}

// errGone: the session was removed (or its name reused) while a command waited for it.
var errGone = errors.New("the session was removed meanwhile")

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// checkName refuses names Archil would not take, and any that is not a plain file name (the name
// is also a lock file's name).
func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("bad session name %q: use lowercase letters, digits and -, at most 63", name)
	}
	return nil
}

// SessionName makes a sandbox name from a folder: <folder>-<4 hex>, at most 63 characters.
func SessionName(folder string) string {
	base := strings.Trim(nameRE.ReplaceAllString(strings.ToLower(filepath.Base(folder)), "-"), "-")
	if base == "" {
		base = "session"
	}
	if len(base) > 40 {
		base = strings.TrimRight(base[:40], "-")
	}
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return "sc-" + base + "-" + hex.EncodeToString(b)
}

// NewUUID returns a random (version 4) UUID.
func NewUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// NewOptions are the inputs of New.
type NewOptions struct {
	Folder string // local folder to copy; must exist
	Name   string // optional sandbox name
	Prompt string // optional first prompt (not yet used)
}

// New forks the template into a session sandbox, copies the folder's code in, starts Claude in
// tmux, and records the session. The sandbox is left running.
func (e *Env) New(ctx context.Context, o NewOptions) (*registry.Session, error) {
	if e.Cfg.Template == "" {
		return nil, errors.New("no template yet: run `s-claude setup` (or `s-claude template build`) first")
	}
	if err := e.checkTemplate(); err != nil {
		return nil, err
	}
	tpl, err := e.API.FindByName(ctx, e.Cfg.Template)
	if err != nil {
		return nil, err
	}
	if tpl == nil {
		return nil, fmt.Errorf("template %s no longer exists in Archil: run `s-claude setup`", e.Cfg.Template)
	}
	folder, err := filepath.Abs(o.Folder)
	if err != nil {
		return nil, err
	}
	src, err := describeFolder(folder)
	if err != nil {
		return nil, err
	}
	name := o.Name
	if name == "" {
		name = SessionName(src.top)
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	s := &registry.Session{
		Name: name, ClaudeID: NewUUID(), Folder: folder, Repo: filepath.Base(src.top), Branch: src.branch,
		BaseCommit: src.commit, Template: e.Cfg.Template, Created: time.Now().UTC(),
	}
	unlock, err := e.Reg.LockSession(ctx, name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	e.say("forking %s into %s", e.Cfg.Template, name)
	if err := e.create(ctx, s, tpl.ID); err != nil {
		return s, err
	}
	e.say("copying %s into the sandbox", src.top)
	if err := e.sendCode(ctx, s, src); err != nil {
		return s, failed(s, fmt.Errorf("copying the code: %w", err))
	}
	if err := e.startClaude(ctx, s, "new"); err != nil {
		return s, failed(s, err)
	}
	return s, e.setState(s, registry.Live)
}

// SessionLabel is the Archil label every session sandbox carries: the session's Claude id, which
// is how rm knows a sandbox found by name is this session's.
const SessionLabel = "s-claude-session"

// create records s as creating before anything exists in Archil, forks the template into it,
// binds the sandbox id, and waits for the sandbox to run. The caller holds the session's lock. A
// session left in creating failed part way; `s-claude rm` removes it, finding the sandbox by name
// if its id was never recorded and the sandbox carries this session's label.
func (e *Env) create(ctx context.Context, s *registry.Session, templateID string) error {
	if sb, err := e.API.FindByName(ctx, s.Name); err != nil {
		return err
	} else if sb != nil {
		return fmt.Errorf("Archil already has a sandbox named %s; choose another name", s.Name)
	}
	s.State = registry.Creating
	if err := e.Reg.Update(func(f *registry.File) error {
		if _, dup := f.Sessions[s.Name]; dup {
			return fmt.Errorf("a session named %s already exists", s.Name)
		}
		f.Sessions[s.Name] = s
		return nil
	}); err != nil {
		return err
	}
	sb, err := e.API.Fork(ctx, templateID, s.Name, map[string]string{SessionLabel: s.ClaudeID})
	if err != nil {
		// Only an answer from Archil refusing the fork proves nothing was made. After a timeout
		// or a garbled answer the sandbox may exist: keep the record, so rm can find it.
		if refused(err) {
			_ = e.Reg.Update(func(f *registry.File) error { delete(f.Sessions, s.Name); return nil })
			return err
		}
		return failed(s, err)
	}
	s.SandboxID = sb.ID
	if err := e.Reg.Update(func(f *registry.File) error {
		cur := f.Sessions[s.Name]
		if cur == nil || cur.ClaudeID != s.ClaudeID {
			return fmt.Errorf("the record of %s changed while it was being made", s.Name)
		}
		cur.SandboxID = sb.ID
		return nil
	}); err != nil {
		return failed(s, err)
	}
	wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if _, err := e.API.WaitStatus(wctx, sb.ID, archil.StatusRunning); err != nil {
		return failed(s, err)
	}
	return nil
}

// refused reports whether err is Archil answering a request with a 4xx: the request was refused
// and did nothing.
func refused(err error) bool {
	var ae *archil.Error
	return errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500
}

// failed explains a session left in creating.
func failed(s *registry.Session, err error) error {
	return fmt.Errorf("%w\n%s was not finished; `s-claude rm %s` removes it", err, s.Name, s.Name)
}

// setState records a session's state.
func (e *Env) setState(s *registry.Session, state string) error {
	s.State = state
	return e.Reg.Update(func(f *registry.File) error {
		if cur := f.Sessions[s.Name]; cur != nil {
			cur.State = state
		}
		return nil
	})
}

// RemoteDir is where a session's code lives in its sandbox.
func RemoteDir(s *registry.Session) string { return "/root/" + s.Repo }

// StartClaude starts Claude in tmux session "claude" unless one is running, and waits until
// Claude is up. resume continues the session's conversation (after a cold start).
func (e *Env) StartClaude(ctx context.Context, s *registry.Session, resume bool) error {
	mode := "new"
	if resume {
		mode = "resume"
	}
	return e.startClaude(ctx, s, mode)
}

// startClaude runs s-claude-run in tmux with mode (new, resume, or "fork SRC_ID") and waits for
// Claude to be the pane's program, or for the launcher to report why it could not start it.
func (e *Env) startClaude(ctx context.Context, s *registry.Session, mode string) error {
	if err := e.link(ctx, s); err != nil {
		return err
	}
	run := fmt.Sprintf("/usr/local/bin/s-claude-run %s %s %s %s", sshx.Quote(s.ClaudeID), sshx.Quote(RemoteDir(s)), sshx.Quote(s.Name), mode)
	cmd := fmt.Sprintf(`tmux has-session -t claude 2>/dev/null || { rm -f /run/s-claude/start-error; tmux new-session -d -s claude -x 200 -y 50 %s; }
for i in $(seq 1 120); do
  if [ "$(tmux display -p -t claude: '#{pane_current_command}' 2>/dev/null)" = claude ]; then echo ready; exit 0; fi
  if [ -s /run/s-claude/start-error ]; then cat /run/s-claude/start-error; exit 3; fi
  tmux has-session -t claude 2>/dev/null || { echo "Claude exited as it started"; exit 3; }
  sleep 0.5
done
echo "Claude did not start within a minute"; exit 3`, sshx.Quote(run))
	out, err := sshx.Run(ctx, e.Cfg, s.Name, cmd, nil)
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("starting Claude in %s: %s", s.Name, msg)
		}
		return fmt.Errorf("starting Claude in %s: %w", s.Name, err)
	}
	return nil
}

// ClaudeRunning reports whether the session's tmux session exists. It wakes a paused sandbox:
// callers check the status first.
func (e *Env) ClaudeRunning(ctx context.Context, s *registry.Session) (bool, error) {
	out, err := sshx.Run(ctx, e.Cfg, s.Name, "tmux has-session -t claude 2>/dev/null && echo yes || echo no", nil)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "yes", nil
}

// Wake makes a session's sandbox running: resume if paused, start if stopped. It returns
// whether the sandbox was cold-started (its processes are gone).
func (e *Env) Wake(ctx context.Context, s *registry.Session) (cold bool, err error) {
	wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// A sandbox on its way to paused or stopped is let get there first.
	sb, err := e.API.WaitSettled(wctx, s.SandboxID)
	if err != nil {
		return false, err
	}
	switch sb.Status {
	case archil.StatusRunning:
		return false, nil
	case archil.StatusPaused:
		e.say("resuming %s", s.Name)
		if err := e.API.Resume(ctx, s.SandboxID); err != nil && !archil.IsStatus(err, 409) {
			return false, err
		}
	default: // stopped, exited, failed
		e.say("starting %s (cold start: running programs were not kept)", s.Name)
		if err := e.API.Start(ctx, s.SandboxID); err != nil && !archil.IsStatus(err, 409) {
			return false, err
		}
		cold = true
	}
	_, err = e.API.WaitStatus(wctx, s.SandboxID, archil.StatusRunning)
	return cold, err
}

// Remove stops and deletes a session's sandbox and forgets the session.
func (e *Env) Remove(ctx context.Context, s *registry.Session) error {
	unlock, err := e.hold(ctx, s, false)
	if errors.Is(err, errGone) {
		return nil // already removed
	}
	if err != nil {
		return err
	}
	defer unlock()
	if s.SandboxID == "" {
		// Interrupted between the fork and recording its id: find it by name.
		sb, err := e.API.FindByName(ctx, s.Name)
		if err != nil {
			return err
		}
		if sb == nil {
			return e.Reg.Update(func(f *registry.File) error { delete(f.Sessions, s.Name); return nil })
		}
		// The name may have been taken since by someone else: only a sandbox with this session's
		// label is its own.
		if s.ClaudeID == "" || sb.Labels[SessionLabel] != s.ClaudeID {
			return fmt.Errorf("Archil's sandbox %s (%s) was not made by this session (it lacks the label %s=%s): delete it yourself if it is yours; `s-claude rm` leaves it",
				s.Name, sb.ID, SessionLabel, s.ClaudeID)
		}
		s.SandboxID = sb.ID
	}
	// The keeper stops standing in for it, then the tokens go, while the sandbox they belong to
	// still exists.
	e.forget(ctx, s)
	if err := e.unlink(ctx, s); err != nil {
		return fmt.Errorf("revoking %s's port tokens: %w", s.Name, err)
	}
	sb, err := e.API.GetSandbox(ctx, s.SandboxID)
	switch {
	case archil.IsStatus(err, 404):
	case err != nil:
		return err
	default:
		if sb.Status == archil.StatusRunning || sb.Status == archil.StatusPaused || sb.Status == archil.StatusPending {
			if err := e.API.Stop(ctx, s.SandboxID); err != nil && !archil.IsStatus(err, 409) {
				return err
			}
			wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			_, _ = e.API.WaitStatus(wctx, s.SandboxID, archil.StatusStopped)
			cancel()
		}
		if err := e.API.DeleteSandbox(ctx, s.SandboxID); err != nil && !archil.IsStatus(err, 404) {
			return err
		}
	}
	// Its saved transcript goes too: a new session may take the name.
	if p, err := TranscriptPath(s.Name); err == nil {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing %s's transcript: %w", s.Name, err)
		}
	}
	return e.Reg.Update(func(f *registry.File) error { delete(f.Sessions, s.Name); return nil })
}
