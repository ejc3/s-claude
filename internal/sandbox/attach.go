package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

// Attach connects this terminal to a session's Claude: it wakes the sandbox, attaches to its tmux
// session, and when the session goes idle (its watcher detaches it, and the sandbox pauses) waits
// for a key to wake it again. It returns when Claude exits (the session is then archived), when the
// person detaches (tmux's prefix, then d), or when they press q (or Ctrl-C) at a prompt. It stays
// with the session it started with: if that one is removed meanwhile, it says so and returns.
func (e *Env) Attach(ctx context.Context, name string) error {
	f, err := e.Reg.Load()
	if err != nil {
		return err
	}
	first, err := f.Resolve(name)
	if err != nil {
		return err
	}
	for {
		s, err := e.Reg.Get(first.Name)
		if err != nil {
			return err
		}
		if s == nil || s.ClaudeID != first.ClaudeID {
			fmt.Fprintf(os.Stderr, "\r\n%s was removed meanwhile.\r\n", first.Name)
			return nil
		}
		if s.State == registry.Creating {
			fmt.Fprintf(os.Stderr, "\r\n%v. Press any key.\r\n", Usable(s))
			waitKey()
			return nil
		}
		if s.State == registry.Archived {
			fmt.Fprintf(os.Stderr, "\r\n%s is archived. Press r to resume it, q to leave.\r\n", s.Name)
			if k := waitKey(); k != 'r' && k != 'R' {
				return nil
			}
			if err := e.Revive(ctx, s); err != nil {
				return err
			}
			continue
		}
		if err := e.Up(ctx, s); err != nil {
			return err
		}
		// Keys typed while the sandbox woke are not meant for Claude.
		flushInput()
		cmd, err := sshx.Command(ctx, e.Cfg, s.Name, []string{"-t", "-o", "BatchMode=yes"}, attachCommand(termOr("xterm-256color")))
		if err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		runErr := cmd.Run()
		code := exitCode(runErr)
		if code == idleExit {
			// The watcher detached us: the session is idle and its sandbox pauses in a minute.
			fmt.Fprintf(os.Stderr, "\r\n\x1b[2m%s is idle and pauses shortly (no cost but storage). Press any key to come back, q to leave it.\x1b[0m\r\n", s.Name)
			if quit(waitKey()) {
				return nil
			}
			continue
		}

		// Why did it end? Ask Archil first: any ssh would wake a paused sandbox. A sandbox that
		// is pausing or stopping is waited for.
		sctx, scancel := context.WithTimeout(ctx, 3*time.Minute)
		sb, gerr := e.API.WaitSettled(sctx, s.SandboxID)
		scancel()
		if gerr != nil {
			return gerr
		}
		switch {
		case sb.Status == archil.StatusPaused:
			fmt.Fprintf(os.Stderr, "\r\n\x1b[2m%s is paused (idle, no cost but storage). Press any key to wake it, q to leave it paused.\x1b[0m\r\n", s.Name)
			if quit(waitKey()) {
				return nil
			}
			continue
		case sb.Status != archil.StatusRunning:
			fmt.Fprintf(os.Stderr, "\r\n%s is %s. Press any key to start it, q to leave.\r\n", s.Name, sb.Status)
			if quit(waitKey()) {
				return nil
			}
			continue
		}
		running, err := e.ClaudeRunning(ctx, s)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if !running {
			fmt.Fprintf(os.Stderr, "\r\nClaude exited; archiving %s (s-claude resume %s brings it back).\r\n", s.Name, s.Name)
			return e.Archive(ctx, s)
		}
		if code == 0 {
			// Detached from tmux on purpose: back to the shell. Claude keeps running.
			fmt.Fprintf(os.Stderr, "Detached from %s; Claude keeps running there. `s-claude attach %s` comes back.\n", s.Name, s.Name)
			return nil
		}
		// The connection dropped while the sandbox runs: reconnect.
		fmt.Fprintf(os.Stderr, "\r\n\x1b[2mconnection to %s dropped (ssh exit %d); reconnecting\x1b[0m\r\n", s.Name, code)
		time.Sleep(time.Second)
	}
}

// attachCommand attaches to tmux session claude in the sandbox. It passes on a clean detach (0)
// and the watcher's idle detach (idleExit), and turns any other failure into 42.
func attachCommand(term string) string {
	return fmt.Sprintf("export TERM=%s; tmux attach -t claude; c=$?; case $c in 0|%d) exit $c;; esac; exit 42", sshx.Quote(term), idleExit)
}

// idleExit is the exit status s-claude-watch gives an attached client it detaches because the
// session went idle.
const idleExit = 43

// quit: the key means leave (q, Ctrl-C, Ctrl-D, or no terminal).
func quit(k byte) bool { return k == 'q' || k == 'Q' || k == 3 || k == 4 }

func termOr(def string) string {
	if t := os.Getenv("TERM"); t != "" {
		return t
	}
	return def
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// waitKey reads one key from the terminal in raw mode. With no terminal it returns 'q'.
func waitKey() byte {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return 'q'
	}
	defer tty.Close()
	stty := func(args ...string) {
		c := exec.Command("stty", args...)
		c.Stdin = tty
		_ = c.Run()
	}
	saved, _ := func() (string, error) {
		c := exec.Command("stty", "-g")
		c.Stdin = tty
		out, err := c.Output()
		return strings.TrimSpace(string(out)), err
	}()
	stty("raw", "-echo")
	defer func() {
		if saved != "" {
			stty(saved)
		} else {
			stty("sane")
		}
	}()
	b := make([]byte, 1)
	if _, err := tty.Read(b); err != nil {
		return 'q'
	}
	return b[0]
}

// Exec runs a command in a session's sandbox (waking it, and Claude with it) and streams its
// output. The ssh connection holds the sandbox up while the command runs.
func (e *Env) Exec(ctx context.Context, s *registry.Session, remote string, tty bool) error {
	if err := e.Up(ctx, s); err != nil {
		return err
	}
	opts := []string{"-o", "BatchMode=yes"}
	if tty {
		opts = append(opts, "-t")
	} else {
		opts = append(opts, "-T")
	}
	cmd, err := sshx.Command(ctx, e.Cfg, s.Name, opts, remote)
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
