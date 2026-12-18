package sshx

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Several s-claude commands may write the ssh config at once: every write succeeds and the file
// ends whole.
func TestWriteConfigConcurrently(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ssh_config")
	block := "Host *.archil\n  User root\n"
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- writeConfig(p, block) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent write failed: %v", err)
		}
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != block {
		t.Fatalf("config %q, %v", b, err)
	}
}
