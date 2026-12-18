// Package login signs the keeper sandbox in to Claude. The login (with its refresh token) lives
// only in the keeper; its proxy renews it. This machine starts the sign-in and reads its result.
package login

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/sandbox"
	"github.com/ejc3/s-claude/internal/sshx"
)

// Login signs the keeper in, in this terminal: Claude prints a link, the person opens it, signs
// in, and pastes the code back here.
func Login(ctx context.Context, env *sandbox.Env) error {
	if err := env.WakeKeeper(ctx); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "s-claude: signing in to Claude in the keeper sandbox. Open the link, sign in, and paste the code here.")
	cmd, err := sshx.Command(ctx, env.Cfg, env.Cfg.Keeper, []string{"-t", "-o", "BatchMode=yes"}, "s-claude-keeper login")
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("signing in in the keeper: %w", err)
	}
	return finish(ctx, env)
}

// The sign-in started by Start runs in this tmux session in the keeper. Its last line says how
// it ended.
const (
	loginTmux = "s-claude-login"
	exitMark  = "s-claude-login-exit"
)

var urlRE = regexp.MustCompile(`https://\S*(claude\.ai|claude\.com|anthropic\.com)\S*oauth\S*`)

// Start begins a sign-in without a terminal (for scripts and agents): it starts Claude's sign-in
// in the keeper and returns the link to open. Finish it with Code. The sign-in waits at most half
// an hour for the code, and holds up nothing else meanwhile.
func Start(ctx context.Context, env *sandbox.Env) (string, error) {
	if err := env.WakeKeeper(ctx); err != nil {
		return "", err
	}
	// The link is taken once the screen has shown the same one twice in a row: Claude may still
	// be printing it the first time it appears.
	run := fmt.Sprintf(`tmux kill-session -t %[1]s 2>/dev/null
tmux new-session -d -s %[1]s -x 1000 -y 50 's-claude-keeper login; echo %[2]s $?; sleep 600'
prev=
for i in $(seq 1 120); do
  screen=$(tmux capture-pane -p -J -t %[1]s -S -)
  case $screen in *%[2]s*) printf '%%s\n' "$screen"; tmux kill-session -t %[1]s; exit 0 ;; esac
  u=$(printf '%%s\n' "$screen" | grep -oE 'https://[^ ]*oauth[^ ]*' | tail -n 1)
  if [ -n "$u" ] && [ "$u" = "$prev" ]; then printf '%%s\n' "$screen"; exit 0; fi
  prev=$u
  sleep 0.5
done
tmux capture-pane -p -J -t %[1]s -S -; tmux kill-session -t %[1]s; exit 3`, loginTmux, exitMark)
	out, err := sshx.Run(ctx, env.Cfg, env.Cfg.Keeper, run, nil)
	if err != nil {
		return "", fmt.Errorf("starting the sign-in in the keeper: %w: %s", err, tail(string(out), 400))
	}
	if u := urlRE.FindString(string(out)); u != "" {
		return u, nil
	}
	return "", fmt.Errorf("the keeper's sign-in printed no link: %s", tail(string(out), 400))
}

// Code pastes the code from the sign-in page into the sign-in Start began, and waits for it.
func Code(ctx context.Context, env *sandbox.Env, code string) error {
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, " \t\r\n'\"\\$`;") {
		return errors.New("that does not look like a sign-in code")
	}
	run := fmt.Sprintf(`tmux has-session -t %[1]s 2>/dev/null || { echo "no sign-in is waiting: run s-claude login first"; exit 4; }
tmux send-keys -t %[1]s -l -- %[2]s && tmux send-keys -t %[1]s Enter
for i in $(seq 1 240); do
  if tmux capture-pane -p -J -t %[1]s -S - | grep -q '%[3]s'; then
    tmux capture-pane -p -J -t %[1]s -S -; tmux kill-session -t %[1]s; exit 0
  fi
  sleep 0.5
done
echo "the sign-in did not finish within two minutes"; tmux capture-pane -p -J -t %[1]s -S -; exit 5`,
		loginTmux, sshx.Quote(code), exitMark)
	out, err := sshx.Run(ctx, env.Cfg, env.Cfg.Keeper, run, nil)
	if err != nil {
		return fmt.Errorf("finishing the sign-in: %w: %s", err, tail(string(out), 400))
	}
	if !strings.Contains(string(out), exitMark+" 0") {
		return fmt.Errorf("the sign-in failed: %s", tail(string(out), 400))
	}
	return finish(ctx, env)
}

// finish reads the new login's profile into this machine's cache and reports its expiry.
func finish(ctx context.Context, env *sandbox.Env) error {
	exp, err := Status(ctx, env)
	if err != nil {
		return err
	}
	sandbox.ForgetKeeper()
	if _, err := env.RefreshKeeper(ctx); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "s-claude: signed in. The keeper renews the login itself (this token is valid until %s).\n",
		exp.Local().Format("Jan 2 15:04"))
	return nil
}

// Renew renews the keeper's login now (it also renews itself when it is about to expire).
func Renew(ctx context.Context, env *sandbox.Env) (time.Time, error) {
	return keeperExpiry(ctx, env, "s-claude-keeper renew")
}

// Status reports when the keeper's current access token expires.
func Status(ctx context.Context, env *sandbox.Env) (time.Time, error) {
	return keeperExpiry(ctx, env, "s-claude-keeper status")
}

func keeperExpiry(ctx context.Context, env *sandbox.Env, cmd string) (time.Time, error) {
	out, err := sshx.Run(ctx, env.Cfg, env.Cfg.Keeper, cmd, nil)
	if err != nil {
		if strings.Contains(string(out)+err.Error(), "not signed in") {
			return time.Time{}, sandbox.ErrNotSignedIn
		}
		return time.Time{}, fmt.Errorf("%s: %w: %s", cmd, err, tail(string(out), 300))
	}
	return parseExpiry(string(out))
}

func parseExpiry(out string) (time.Time, error) {
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		if len(f) == 2 && f[0] == "expires_at" {
			ms, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil || ms == 0 {
				return time.Time{}, fmt.Errorf("the keeper reported no expiry (%q)", ln)
			}
			return time.UnixMilli(ms), nil
		}
	}
	return time.Time{}, fmt.Errorf("the keeper printed no expiry: %s", tail(out, 300))
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}
