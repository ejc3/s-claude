package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/config"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

// ProxyPort is the keeper's proxy port, reached only through Archil's port ingress.
const ProxyPort = 8443

// Placeholder is the access token sessions hold; the keeper's proxy swaps it for the real one.
const Placeholder = "sk-ant-oat01-s-claude-placeholder"

// ErrNotSignedIn: the keeper has no Claude login yet.
var ErrNotSignedIn = errors.New("the keeper is not signed in to Claude: run `s-claude login`")

// KeeperInfo is what sessions need from the keeper, cached on this machine: the placeholder login
// (the real login's subscription, scopes and account, with fake tokens) and the proxy's CA
// certificate. Neither is secret. Keeper is the id of the keeper sandbox it came from: a cache from
// a keeper since replaced is never used.
type KeeperInfo struct {
	Keeper  string          `json:"keeper"`
	Profile json.RawMessage `json:"profile"`
	CA      string          `json:"ca"`
}

func keeperInfoPath() (string, error) {
	d, err := registry.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "keeper.json"), nil
}

// oauthFields are the only fields a placeholder login may carry in claudeAiOauth.
var oauthFields = map[string]bool{"accessToken": true, "refreshToken": true, "expiresAt": true,
	"scopes": true, "subscriptionType": true, "rateLimitTier": true}

// profileFields are the only top-level fields of a placeholder profile.
var profileFields = map[string]bool{"claudeAiOauth": true, "oauthAccount": true, "userID": true}

// anthropicToken finds a string anywhere in v that looks like an Anthropic token other than the
// placeholder.
func anthropicToken(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.HasPrefix(x, "sk-ant-") && x != Placeholder
	case map[string]any:
		for _, e := range x {
			if anthropicToken(e) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if anthropicToken(e) {
				return true
			}
		}
	}
	return false
}

// check refuses a profile that carries anything but the placeholder tokens and the fields above,
// or anything that looks like an Anthropic token anywhere in it.
func (k *KeeperInfo) check() error {
	var all map[string]any
	if err := json.Unmarshal(k.Profile, &all); err != nil {
		return fmt.Errorf("the keeper's profile: %w", err)
	}
	for f := range all {
		if !profileFields[f] {
			return fmt.Errorf("the keeper's profile carries an unexpected field %q; refusing it", f)
		}
	}
	if anthropicToken(all) {
		return errors.New("the keeper's profile carries a real token; refusing it")
	}
	var p struct {
		OAuth   map[string]json.RawMessage `json:"claudeAiOauth"`
		Account json.RawMessage            `json:"oauthAccount"`
	}
	if err := json.Unmarshal(k.Profile, &p); err != nil {
		return fmt.Errorf("the keeper's profile: %w", err)
	}
	var access, refresh string
	_ = json.Unmarshal(p.OAuth["accessToken"], &access)
	_ = json.Unmarshal(p.OAuth["refreshToken"], &refresh)
	if access != Placeholder || !strings.HasPrefix(refresh, "s-claude-") {
		return errors.New("the keeper's profile carries a real token; refusing it")
	}
	for f := range p.OAuth {
		if !oauthFields[f] {
			return fmt.Errorf("the keeper's profile carries an unexpected field %q; refusing it", f)
		}
	}
	if len(p.Account) == 0 || p.Account[0] != '{' {
		return errors.New("the keeper's profile has no account")
	}
	if !strings.Contains(k.CA, "BEGIN CERTIFICATE") {
		return errors.New("the keeper sent no CA certificate")
	}
	return nil
}

// keeperInfo returns the cached KeeperInfo for keeper kid, reading it from the keeper (which wakes
// it) if this machine has none for that keeper.
func (e *Env) keeperInfo(ctx context.Context, kid string) (*KeeperInfo, error) {
	p, err := keeperInfoPath()
	if err != nil {
		return nil, err
	}
	if raw, err := os.ReadFile(p); err == nil {
		var k KeeperInfo
		if json.Unmarshal(raw, &k) == nil && k.Keeper == kid && k.check() == nil {
			return &k, nil
		}
	}
	return e.fetchKeeper(ctx, kid)
}

// Keeper returns the KeeperInfo for the current keeper, from this machine's cache if it is for
// that keeper.
func (e *Env) Keeper(ctx context.Context) (*KeeperInfo, error) {
	kid, err := e.keeperID(ctx)
	if err != nil {
		return nil, err
	}
	return e.keeperInfo(ctx, kid)
}

// RefreshKeeper reads KeeperInfo from the keeper and caches it (after a sign-in, say). It returns
// ErrNotSignedIn when the keeper has no login.
func (e *Env) RefreshKeeper(ctx context.Context) (*KeeperInfo, error) {
	kid, err := e.keeperID(ctx)
	if err != nil {
		return nil, err
	}
	return e.fetchKeeper(ctx, kid)
}

func (e *Env) fetchKeeper(ctx context.Context, kid string) (*KeeperInfo, error) {
	out, err := keeperRun(ctx, e.Cfg, "s-claude-keeper profile && echo && cat /etc/s-claude/keeper/ca.pem")
	if err != nil {
		if strings.Contains(err.Error(), "not signed in") {
			ForgetKeeper()
			return nil, ErrNotSignedIn
		}
		return nil, fmt.Errorf("reading the keeper's profile: %w", err)
	}
	line, ca, _ := strings.Cut(string(out), "\n")
	k := &KeeperInfo{Keeper: kid, Profile: json.RawMessage(strings.TrimSpace(line)), CA: strings.TrimSpace(ca) + "\n"}
	if err := k.check(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return nil, err
	}
	p, err := keeperInfoPath()
	if err != nil {
		return nil, err
	}
	return k, registry.WriteAtomic(p, raw, 0o600)
}

// ForgetKeeper drops the cached KeeperInfo (before a new sign-in).
func ForgetKeeper() {
	if p, err := keeperInfoPath(); err == nil {
		_ = os.Remove(p)
	}
}

// keeperRun runs a command in the keeper over ssh (which wakes or starts it). Replaced in tests.
var keeperRun = func(ctx context.Context, c *config.Config, cmd string) ([]byte, error) {
	return sshx.Run(ctx, c, c.Keeper, cmd, nil)
}

// keeperID returns the keeper sandbox's id.
func (e *Env) keeperID(ctx context.Context) (string, error) {
	sb, err := e.API.FindByName(ctx, e.Cfg.Keeper)
	if err != nil {
		return "", err
	}
	if sb == nil {
		return "", fmt.Errorf("there is no keeper sandbox %s: run `s-claude setup`", e.Cfg.Keeper)
	}
	return sb.ID, nil
}

// WatchPort is the port s-claude-watch listens on in a session's sandbox: the other end of the
// connection that holds the sandbox up.
const WatchPort = 8444

const (
	sessionIdle   = 60    // seconds without a connection before a session's sandbox pauses
	sessionMaxTTL = 86400 // a session running this long without a break pauses (set at every start)
)

// link gives a session's sandbox what it needs before Claude starts: its port token for the
// keeper's proxy (re-minted if the keeper was replaced), the keeper's CA, the placeholder login,
// and the port token its watcher holds the sandbox up with (minted once per sandbox). It sets the
// sandbox's idle timeout too. The caller holds the session's lock, so two starts never mint twice.
func (e *Env) link(ctx context.Context, s *registry.Session) error {
	kid, err := e.keeperID(ctx)
	if err != nil {
		return err
	}
	k, err := e.keeperInfo(ctx, kid)
	if err != nil {
		return err
	}
	var minted []*registry.Link
	revoke := func() {
		for _, l := range minted {
			_ = e.API.DeletePortToken(ctx, l.Sandbox, l.TokenID)
		}
	}
	mint := func(sandbox string, port int, what string) (*registry.Link, error) {
		pt, err := e.API.CreatePortToken(ctx, sandbox, port)
		if err != nil {
			return nil, fmt.Errorf("making %s a port token for %s: %w", s.Name, what, err)
		}
		l := &registry.Link{Sandbox: sandbox, TokenID: pt.ID, Token: pt.Token, Hostname: pt.Hostname}
		minted = append(minted, l)
		return l, nil
	}
	link, hold, old := s.Link, s.Hold, []*registry.Link{}
	if link == nil || link.Sandbox != kid {
		if link != nil {
			old = append(old, link)
		}
		if link, err = mint(kid, ProxyPort, "the keeper"); err != nil {
			return err
		}
	}
	if hold == nil || hold.Sandbox != s.SandboxID {
		if hold != nil {
			old = append(old, hold)
		}
		if hold, err = mint(s.SandboxID, WatchPort, "its watcher"); err != nil {
			revoke()
			return err
		}
	}
	if len(minted) > 0 {
		if err := e.Reg.Update(func(f *registry.File) error {
			cur := f.Sessions[s.Name]
			if cur == nil || cur.ClaudeID != s.ClaudeID {
				return errGone
			}
			cur.Link, cur.Hold = link, hold
			return nil
		}); err != nil {
			revoke()
			return err
		}
		s.Link, s.Hold = link, hold
		for _, l := range old {
			_ = e.API.DeletePortToken(ctx, l.Sandbox, l.TokenID) // a replaced sandbox's; best effort
		}
	}
	if err := e.API.SetTimeout(ctx, s.SandboxID, sessionMaxTTL, sessionIdle); err != nil {
		return fmt.Errorf("setting %s's idle timeout: %w", s.Name, err)
	}
	idle := int(e.Cfg.IdlePause.Seconds())
	if idle <= 0 {
		idle = 900
	}
	body, err := json.Marshal(map[string]any{
		"hostname": link.Hostname, "token": link.Token, "ca": k.CA, "profile": k.Profile,
		"hold": map[string]string{"hostname": hold.Hostname, "token": hold.Token},
		"idle": idle,
	})
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := sendLink(pctx, e.Cfg, s.Name, body); err != nil {
		return fmt.Errorf("giving %s its link to the keeper: %w", s.Name, err)
	}
	return nil
}

// sendLink runs s-claude-link in a session's sandbox with body on stdin (replaced in tests).
var sendLink = func(ctx context.Context, c *config.Config, name string, body []byte) error {
	_, err := sshx.Run(ctx, c, name, "s-claude-link", bytes.NewReader(body))
	return err
}

// forget tells the keeper's proxy that a session is going away (rm, archive): it stops standing in
// for the session's Remote Control connection and will not wake its sandbox. Best effort: if the
// keeper cannot be reached, a standby ends when the wake is refused (rm revokes the token) or the
// session does not come back after one.
func (e *Env) forget(ctx context.Context, s *registry.Session) {
	if s.Link == nil || s.Hold == nil {
		return
	}
	// Told even when the command's context was cancelled (SIGTERM): a keeper left standing in for
	// a session that is going would wake it.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := forgetStandby(fctx, s.Link, s.Hold.Hostname); err != nil {
		e.say("could not tell the keeper %s is going (%v): the Claude app may show it connected for a while", s.Name, err)
	}
}

// forgetStandby sends POST /forget to the keeper's proxy through Archil's port ingress, with the
// session's port token for it (replaced in tests).
var forgetStandby = func(ctx context.Context, keeper *registry.Link, session string) error {
	body, _ := json.Marshal(map[string]any{"wake": map[string]string{"hostname": session}})
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+keeper.Hostname+"/forget", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("X-Archil-Token", keeper.Token)
	req.Header.Set("Content-Type", "application/json")
	// No redirect is followed: the port token must go to the keeper's ingress name only.
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the keeper answered %s", resp.Status)
	}
	return nil
}

// unlink revokes a session's port tokens, and drops each from the registry once revoked: if a
// later step fails and the session is used again, it gets new ones rather than dead ones.
func (e *Env) unlink(ctx context.Context, s *registry.Session) error {
	for _, which := range []string{"link", "hold"} {
		l := s.Link
		if which == "hold" {
			l = s.Hold
		}
		if l == nil {
			continue
		}
		if err := e.API.DeletePortToken(ctx, l.Sandbox, l.TokenID); err != nil {
			return err
		}
		if err := e.Reg.Update(func(f *registry.File) error {
			if cur := f.Sessions[s.Name]; cur != nil && cur.ClaudeID == s.ClaudeID {
				if which == "link" {
					cur.Link = nil
				} else {
					cur.Hold = nil
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if which == "link" {
			s.Link = nil
		} else {
			s.Hold = nil
		}
	}
	return nil
}

// EnsureKeeper makes the keeper sandbox, or brings an existing one's scripts and proxy up to date
// (its login and CA are kept). Whether it is up to date is read from the keeper itself (the setup
// script writes its version last), so an interrupted install is finished next time. The keeper
// pauses a minute after its last connection closes; Archil's port ingress wakes it (or starts it)
// for the next one.
func (e *Env) EnsureKeeper(ctx context.Context) error {
	sb, err := e.API.FindByName(ctx, e.Cfg.Keeper)
	if err != nil {
		return err
	}
	idle := keeperIdle
	if sb == nil {
		ForgetKeeper()
		_, err := e.build(ctx, archil.CreateSandbox{
			Name: e.Cfg.Keeper, BaseImage: e.Cfg.BaseImage, VCPUCount: 1, MemSizeMiB: 1024,
			MaxTTLSeconds: keeperMaxTTL, IdleTTLSeconds: &idle,
		}, "keeper")
		return err
	}
	if err := e.wakeSandbox(ctx, sb.ID); err != nil {
		return err
	}
	// Set every time, not only on an upgrade: a setup that failed after installing is finished.
	if err := e.API.SetTimeout(ctx, sb.ID, keeperMaxTTL, keeperIdle); err != nil {
		return fmt.Errorf("setting the keeper's idle timeout: %w", err)
	}
	out, err := keeperRun(ctx, e.Cfg, "cat /etc/s-claude/installed 2>/dev/null || true")
	if err != nil {
		return fmt.Errorf("reading the keeper's version: %w", err)
	}
	if strings.TrimSpace(string(out)) == AssetsVersion() {
		return nil
	}
	e.say("bringing keeper %s up to date (its login is kept)", e.Cfg.Keeper)
	return e.install(ctx, e.Cfg.Keeper, "keeper")
}

const (
	keeperIdle   = 60    // seconds without a connection before the keeper pauses
	keeperMaxTTL = 86400 // a keeper running this long without a break pauses; the next request wakes it
)

// wakeSandbox makes a sandbox running, by id.
func (e *Env) wakeSandbox(ctx context.Context, id string) error {
	wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	sb, err := e.API.WaitSettled(wctx, id)
	if err != nil {
		return err
	}
	switch sb.Status {
	case archil.StatusRunning:
		return nil
	case archil.StatusPaused:
		err = e.API.Resume(ctx, id)
	default:
		err = e.API.Start(ctx, id)
	}
	if err != nil && !archil.IsStatus(err, 409) {
		return err
	}
	_, err = e.API.WaitStatus(wctx, id, archil.StatusRunning)
	return err
}

// WakeKeeper makes the keeper sandbox running (for a sign-in, which keeps a connection open).
func (e *Env) WakeKeeper(ctx context.Context) error {
	id, err := e.keeperID(ctx)
	if err != nil {
		return err
	}
	return e.wakeSandbox(ctx, id)
}
