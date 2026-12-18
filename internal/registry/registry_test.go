package registry

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestUpdateIsAtomicAndConcurrent(t *testing.T) {
	r := &Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "s" + string(rune('a'+i))
			if err := r.Update(func(f *File) error {
				f.Sessions[name] = &Session{Name: name, Created: time.Now()}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	f, err := r.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Sessions) != 20 {
		t.Fatalf("lost updates: %d sessions", len(f.Sessions))
	}
	st, _ := os.Stat(r.Path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestCorruptRegistryIsNotOverwritten(t *testing.T) {
	r := &Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}
	os.WriteFile(r.Path, []byte("{not json"), 0o600)
	err := r.Update(func(f *File) error { f.Sessions["x"] = &Session{Name: "x"}; return nil })
	if err == nil {
		t.Fatal("update over a corrupt file succeeded")
	}
	b, _ := os.ReadFile(r.Path)
	if string(b) != "{not json" {
		t.Fatalf("corrupt file was replaced: %q", b)
	}
}

func TestResolve(t *testing.T) {
	f := &File{Sessions: map[string]*Session{
		"sc-app-1a2b": {Name: "sc-app-1a2b", ClaudeID: "u1"},
		"sc-app-3c4d": {Name: "sc-app-3c4d", ClaudeID: "u2"},
		"sc-web-0000": {Name: "sc-web-0000", ClaudeID: "u3"},
	}}
	if s, err := f.Resolve("sc-web"); err != nil || s.Name != "sc-web-0000" {
		t.Fatalf("prefix: %v %v", s, err)
	}
	if _, err := f.Resolve("sc-app"); err == nil {
		t.Fatal("ambiguous prefix resolved")
	}
	if s, err := f.Resolve("u2"); err != nil || s.Name != "sc-app-3c4d" {
		t.Fatalf("by claude id: %v %v", s, err)
	}
	if _, err := f.Resolve("nope"); err == nil {
		t.Fatal("missing resolved")
	}
}
