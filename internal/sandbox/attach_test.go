package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The watcher's idle detach makes tmux exit 43; attach must see 43, not a dropped connection.
func TestAttachCommandPassesTheIdleExit(t *testing.T) {
	for _, c := range []struct{ tmux, want int }{{0, 0}, {idleExit, idleExit}, {1, 42}} {
		bin := t.TempDir()
		must(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit "+itoa(c.tmux)+"\n"), 0o755))
		cmd := exec.Command("sh", "-c", attachCommand("xterm"))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		err := cmd.Run()
		got := 0
		if ee, ok := err.(*exec.ExitError); ok {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("tmux exit %d: attach exit %d, want %d", c.tmux, got, c.want)
		}
	}
}

func itoa(n int) string { return fmt.Sprint(n) }
