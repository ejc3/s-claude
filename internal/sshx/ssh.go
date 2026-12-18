// Package sshx runs ssh to sandboxes through the archil CLI's ssh-proxy.
//
// The proxy resumes a paused sandbox (and starts a stopped one) before it connects, so any ssh
// to a sandbox wakes it. Callers that must not wake one check its status first.
package sshx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ejc3/s-claude/internal/config"
)

// Host is the ssh host name of a sandbox.
func Host(name string) string { return name + ".archil" }

var (
	cfgOnce sync.Once
	cfgPath string
	cfgErr  error
)

// ArchilCLI finds the archil sandbox CLI (npm package `archil`). /usr/bin/archil is usually the
// older Archil filesystem client, so `archil-cloud` and $S_CLAUDE_ARCHIL_CLI are tried first.
func ArchilCLI() (string, error) {
	if v := os.Getenv("S_CLAUDE_ARCHIL_CLI"); v != "" {
		return v, nil
	}
	for _, n := range []string{"archil-cloud", "archil"} {
		p, err := exec.LookPath(n)
		if err != nil {
			continue
		}
		out, _ := exec.Command(p, "sandbox", "--help").CombinedOutput()
		if bytes.Contains(out, []byte("ssh-proxy")) {
			return p, nil
		}
	}
	return "", fmt.Errorf("the archil sandbox CLI was not found: install it with `pnpm add -g archil` (or npm) and link it as archil-cloud, or set S_CLAUDE_ARCHIL_CLI")
}

// ConfigFile writes (once per process) an ssh config for *.archil hosts from `archil sandbox
// ssh-config`, plus keepalives, and returns its path.
func ConfigFile(c *config.Config) (string, error) {
	cfgOnce.Do(func() {
		cli, err := ArchilCLI()
		if err != nil {
			cfgErr = err
			return
		}
		args := []string{"sandbox"}
		if c.ArchilProfile != "" {
			args = append(args, "--profile", c.ArchilProfile)
		}
		args = append(args, "ssh-config")
		out, err := exec.Command(cli, args...).Output()
		if err != nil {
			cfgErr = fmt.Errorf("archil sandbox ssh-config: %w", err)
			return
		}
		block := string(out)
		if !strings.Contains(block, "ProxyCommand") {
			cfgErr = fmt.Errorf("archil sandbox ssh-config printed no ProxyCommand")
			return
		}
		block = strings.Replace(block, "Host *.archil\n",
			"Host *.archil\n  ServerAliveInterval 15\n  ServerAliveCountMax 3\n  LogLevel ERROR\n", 1)
		dir, err := config.Dir()
		if err != nil {
			cfgErr = err
			return
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			cfgErr = err
			return
		}
		p := filepath.Join(dir, "ssh_config")
		if err := writeConfig(p, block); err != nil {
			cfgErr = err
			return
		}
		cfgPath = p
	})
	return cfgPath, cfgErr
}

// Command builds an ssh command to a sandbox. extra goes before the host (options such as -t
// or -R); remote is the remote command, passed as one string.
func Command(ctx context.Context, c *config.Config, name string, extra []string, remote string) (*exec.Cmd, error) {
	cfg, err := ConfigFile(c)
	if err != nil {
		return nil, err
	}
	args := append([]string{"-F", cfg}, extra...)
	args = append(args, "--", Host(name))
	if remote != "" {
		args = append(args, remote)
	}
	return exec.CommandContext(ctx, "ssh", args...), nil
}

// Run runs a remote shell command non-interactively, feeding stdin, and returns stdout. On
// failure the error carries the tail of stderr.
func Run(ctx context.Context, c *config.Config, name, remote string, stdin io.Reader) ([]byte, error) {
	cmd, err := Command(ctx, c, name, []string{"-T", "-o", "BatchMode=yes"}, remote)
	if err != nil {
		return nil, err
	}
	var out, errb bytes.Buffer
	cmd.Stdin = stdin
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(errb.String())
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		return out.Bytes(), fmt.Errorf("ssh %s: %w: %s", name, err, tail)
	}
	return out.Bytes(), nil
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// writeConfig replaces the ssh config at p with block, through a temporary file of its own:
// other s-claude commands may be writing the same config at the same time.
func writeConfig(p, block string) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".ssh_config.tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.WriteString(block)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), p)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
	}
	return werr
}
