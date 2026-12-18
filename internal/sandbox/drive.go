package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

// Up makes a live session ready to use: its sandbox running and Claude running in it. A sandbox
// that was cold-started, or whose Claude had exited, gets Claude back, resuming the conversation.
// It takes the session's lock while it does that.
func (e *Env) Up(ctx context.Context, s *registry.Session) error {
	unlock, err := e.hold(ctx, s, false)
	if err != nil {
		return err
	}
	defer unlock()
	return e.up(ctx, s)
}

// up is Up for a caller that holds the session's lock.
func (e *Env) up(ctx context.Context, s *registry.Session) error {
	if err := Usable(s); err != nil {
		return err
	}
	cold, err := e.Wake(ctx, s)
	if err != nil {
		return err
	}
	if !cold {
		running, err := e.ClaudeRunning(ctx, s)
		if err != nil || running {
			return err
		}
	}
	return e.StartClaude(ctx, s, true)
}

// Peek returns the last n lines of the session's screen (waking the sandbox).
func (e *Env) Peek(ctx context.Context, s *registry.Session, n int) (string, error) {
	if err := e.Up(ctx, s); err != nil {
		return "", err
	}
	out, err := sshx.Run(ctx, e.Cfg, s.Name, fmt.Sprintf(`screen=$(tmux capture-pane -p -J -t claude -S -%d) || { echo "no Claude screen in this sandbox" >&2; exit 1; }
printf '%%s\n' "$screen" | sed -e :a -e '/^\n*$/{$d;N;ba' -e '}' | tail -n %d`, n+50, n), nil)
	return string(out), err
}

// Send types text into the session's Claude and presses Enter, once Claude's input box is on the
// screen (a send right after `new` would otherwise be typed before Claude takes input, and lost).
// The typing holds a lock in the sandbox, so two sends never mix their text in Claude's input.
//
// With wait > 0 it first waits until Claude is not busy, types, then waits until Claude has taken
// the prompt and finished it (its Stop hook, or a prompt for permission or input, marks it idle),
// and returns the end of the screen. Sends with a wait take turns, under a second lock in the
// sandbox, so the turn each one waits for is its own. Nothing holds the session's lock here
// meanwhile: peek and attach work. Each wait gives up after wait.
func (e *Env) Send(ctx context.Context, s *registry.Session, text string, wait time.Duration) (string, error) {
	if s.State == registry.Archived {
		if err := e.Revive(ctx, s); err != nil {
			return "", err
		}
	}
	if err := e.Up(ctx, s); err != nil {
		return "", err
	}
	out, err := sshx.Run(ctx, e.Cfg, s.Name, sendCommand(runDir, wait), strings.NewReader(text))
	return string(out), err
}

// runDir holds what the s-claude-state hook records: state (whether Claude is working, read by
// the watcher) and turns (one line per hook call, "working" or "idle", appended in order).
const runDir = "/run/s-claude"

// inputBox reads a capture of Claude's screen and succeeds when its last ❯ line is the input box:
// a ❯ line right after a horizontal rule and right before another. Any later ❯ (a menu's) undoes it.
const inputBox = `sed -e :a -e '/^\n*$/{$d;N;ba' -e '}' | tail -n 12 |
  awk '/❯/ { ok = 0; box = rule && /^ *❯/; rule = 0; next } /^─/ { if (box) ok = 1; box = 0; rule = 1; next } { rule = 0; box = 0 } END { exit !ok }'`

// busyLine reads a capture of Claude's screen and succeeds while its status line, below the input
// box, offers "esc to interrupt", which it does exactly while Claude works. Text higher up (an
// earlier prompt) does not count. The state file is no guide here: a permission prompt writes
// "idle", and Claude works on once it is answered; an interrupt leaves "working".
const busyLine = `awk '/^─/ { s = ""; next } { s = s $0 "\n" } END { printf "%s", s }' | grep -q 'esc to interrupt'`

// sendCommand is the script Send runs in the sandbox, with the text on stdin.
//
// Typing is one critical section under type.lock, for every send: check on one capture of the
// screen that Claude's input box is up (and, with --wait, that Claude is not busy), letting go of
// the lock between looks; note
// how long the turns log is; type; and hold the lock until Claude has taken the prompt (a
// "working" in the log past that point), so the next send's offset comes after it. A plain send
// gives up that wait after ten seconds; a send with --wait fails then, since it could not tell its
// turn from another's. A send with --wait also takes wait.lock for its whole run (they take
// turns), and after typing waits for the first "idle" after a "working" past its offset. Every wait loop checks that
// Claude's tmux session still exists, so a closed Claude ends it at once.
func sendCommand(dir string, wait time.Duration) string {
	return sendScript(dir, "/usr/local/bin/s-claude-state", wait)
}

// sendScript is sendCommand with the state hook's path, which a test replaces.
func sendScript(dir, hook string, wait time.Duration) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	buf := "s-claude-" + hex.EncodeToString(b)
	steps := int(wait / (200 * time.Millisecond))
	var w strings.Builder
	fmt.Fprintf(&w, `set -u
d=%[1]s
mkdir -p $d
gone() { tmux has-session -t claude 2>/dev/null || { echo "Claude is not running in this session: see s-claude peek" >&2; exit 1; }; }
busy() { cat >/dev/null; false; }
free() { s=$(tmux capture-pane -p -t claude 2>/dev/null) || return 1; ! printf '%%s\n' "$s" | busy && printf '%%s\n' "$s" | %[2]s; }
`, shellQuote(dir), inputBox)
	if wait > 0 {
		fmt.Fprintf(&w, `grep -q turns %[1]s 2>/dev/null || { echo "this session was made by an older s-claude, whose hook cannot tell when Claude is done: send without --wait, and check with peek" >&2; exit 2; }
exec 8>$d/wait.lock
flock -w %[2]d 8 || { echo "another send --wait was still waiting after %[3]s" >&2; exit 2; }
busy() { %[4]s; }
`, shellQuote(hook), int(wait.Seconds()), wait, busyLine)
	}
	limit, why, untaken := 600, "Claude's input box did not appear within two minutes", "break"
	if wait > 0 {
		limit = max(steps, 1)
		why = fmt.Sprintf("Claude was busy, or showed no input box, for %s", wait)
		untaken = `{ echo "Claude did not take the prompt within ten seconds (a command that runs no hook, such as /model?): send it without --wait, and check with peek" >&2; exit 2; }`
	}
	fmt.Fprintf(&w, `exec 9>$d/type.lock
i=0
while :; do
  flock -w 120 9 || { echo "another send was still typing after two minutes" >&2; exit 1; }
  if free; then break; fi
  flock -u 9
  gone; i=$((i+1)); [ $i -lt %[2]d ] || { echo "%[3]s: see s-claude peek" >&2; exit 2; }
  sleep 0.2
done
off=$(cat $d/turns 2>/dev/null | wc -l)
tmux load-buffer -b %[1]s - && tmux paste-buffer -b %[1]s -d -t claude && sleep 0.5 && tmux send-keys -t claude Enter || exit 1
i=0
until tail -n +$((off+1)) $d/turns 2>/dev/null | grep -q '^working'; do
  gone; i=$((i+1)); [ $i -lt 50 ] || %[4]s
  sleep 0.2
done
flock -u 9
`, buf, limit, why, untaken)
	if wait <= 0 {
		return w.String()
	}
	fmt.Fprintf(&w, `i=0
until tail -n +$((off+1)) $d/turns 2>/dev/null | awk '/^working/ { w = 1 } /^idle/ && w { f = 1 } END { exit !f }'; do
  gone; i=$((i+1)); [ $i -lt %[1]d ] || { echo "Claude was still working after %[2]s: see s-claude peek" >&2; exit 2; }
  sleep 0.2
done
screen=$(tmux capture-pane -p -J -t claude -S -90) || { echo "could not read Claude's screen" >&2; exit 1; }
printf '%%s\n' "$screen" | sed -e :a -e '/^\n*$/{$d;N;ba' -e '}' | tail -n 40
`, steps, wait)
	return w.String()
}

// Fork makes a new session from the template with a copy of src's code (its working tree,
// committed or not) and its conversation, which Claude continues under a new session id.
// The copy goes through this box.
func (e *Env) Fork(ctx context.Context, src *registry.Session, name string) (*registry.Session, error) {
	if e.Cfg.Template == "" {
		return nil, errors.New("no template: run `s-claude setup`")
	}
	if err := e.checkTemplate(); err != nil {
		return nil, err
	}
	tpl, err := e.API.FindByName(ctx, e.Cfg.Template)
	if err != nil || tpl == nil {
		return nil, fmt.Errorf("template %s not found: %v", e.Cfg.Template, err)
	}
	if name == "" {
		name = SessionName(src.Repo)
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	// The new name is locked while the source is borrowed: refuse a name that is taken (or is the
	// source) before taking any lock, so two forks cannot wait on each other.
	if cur, err := e.Reg.Get(name); err != nil {
		return nil, err
	} else if cur != nil || name == src.Name {
		return nil, fmt.Errorf("a session named %s already exists", name)
	}
	s := &registry.Session{
		Name: name, ClaudeID: NewUUID(), Folder: src.Folder, Repo: src.Repo, Branch: src.Branch,
		BaseCommit: src.BaseCommit, Template: e.Cfg.Template, ForkOf: src.Name,
		Created: time.Now().UTC(), Title: src.Title,
	}
	unlock, err := e.Reg.LockSession(ctx, name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	err = e.Borrow(ctx, src, func() error {
		e.say("forking %s into %s", src.Name, name)
		if err := e.create(ctx, s, tpl.ID); err != nil {
			return err
		}
		// The source's code directory and its conversation, tar'd there and untar'd here.
		pack := fmt.Sprintf(`set -e; cd /root; f=$(ls .claude/projects/*/%s.jsonl 2>/dev/null | head -1); tar -cf - -- %s ${f:+"$f"}`, sshx.Quote(src.ClaudeID), sshx.Quote(src.Repo))
		out, err := sshx.Command(ctx, e.Cfg, src.Name, []string{"-T", "-o", "BatchMode=yes"}, pack)
		if err != nil {
			return failed(s, err)
		}
		in, err := sshx.Command(ctx, e.Cfg, s.Name, []string{"-T", "-o", "BatchMode=yes"}, "set -e; cd /root; tar -xf -")
		if err != nil {
			return failed(s, err)
		}
		if err := pipeTo(out, in); err != nil {
			return failed(s, fmt.Errorf("copying %s into %s: %w", src.Name, s.Name, err))
		}
		return nil
	})
	if err != nil {
		return s, err
	}
	if err := e.startClaude(ctx, s, "fork "+src.ClaudeID); err != nil {
		return s, failed(s, err)
	}
	return s, e.setState(s, registry.Live)
}

// Borrow runs fn with src's sandbox running, holding src's lock so it cannot be resumed, archived
// or removed meanwhile. An archived session's sandbox is started for fn and stopped again after
// (also when starting it failed part way): nothing would hold it up, but nothing should keep it
// running either.
func (e *Env) Borrow(ctx context.Context, src *registry.Session, fn func() error) (err error) {
	unlock, err := e.hold(ctx, src, false)
	if err != nil {
		return err
	}
	defer unlock()
	if src.State == registry.Creating {
		return Usable(src)
	}
	if src.State == registry.Archived {
		defer func() {
			if serr := e.stopAndWait(context.WithoutCancel(ctx), src.SandboxID); serr != nil {
				err = errors.Join(err, fmt.Errorf("stopping archived %s again: %w", src.Name, serr))
			}
		}()
	}
	if _, err := e.Wake(ctx, src); err != nil {
		return err
	}
	return fn()
}

// RunCommand is the remote command for `s-claude run`: one argument is a shell expression (pipes
// and all); several are a command and its arguments, each passed as it is. Either runs in the
// session's folder, and not at all if that folder is missing.
func RunCommand(dir string, args []string) string {
	var cmd string
	if len(args) == 1 {
		cmd = args[0]
	} else {
		q := make([]string, len(args))
		for i, a := range args {
			q[i] = sshx.Quote(a)
		}
		cmd = "exec " + strings.Join(q, " ")
	}
	// On its own line after the guard, so no part of a compound expression (a; b, a || b) can run
	// outside the folder.
	return "cd " + sshx.Quote(dir) + " || exit 1\n" + cmd
}

// Usable says why a command that needs a live session cannot use s, or nil.
func Usable(s *registry.Session) error {
	switch s.State {
	case registry.Archived:
		return fmt.Errorf("%s is archived: `s-claude resume %s` first", s.Name, s.Name)
	case registry.Creating:
		return fmt.Errorf("%s was not finished: `s-claude rm %s` removes it", s.Name, s.Name)
	}
	return nil
}

// shellQuote quotes s as one sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
