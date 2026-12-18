package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/config"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sandbox"
)

// /dev/null, a pipe and a file are not terminals: s-claude must not try to attach or sign in
// interactively on them.
func TestIsTerminalRefusesNonTerminals(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for name, file := range map[string]*os.File{"/dev/null": null, "a pipe": r, "a file": f} {
		if isTerminal(file) {
			t.Errorf("%s was taken for a terminal", name)
		}
	}
}

// ls (table and --json) prints no port token, which gives use of the Claude account, and shows an
// archived session whose sandbox is not stopped (a stop that failed).
func TestLsPrintsNoToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"sandboxes": []any{
			map[string]any{"sandbox_id": "sbx-s", "name": "s", "status": "running"},
			map[string]any{"sandbox_id": "sbx-a", "name": "a", "status": "paused"},
			map[string]any{"sandbox_id": "sbx-z", "name": "z", "status": "stopped"},
			map[string]any{"sandbox_id": "sbx-x", "name": "x", "status": "exited"},
		}}})
	}))
	defer srv.Close()
	env := &sandbox.Env{Cfg: &config.Config{}, API: archil.New(srv.URL, "k"), Out: io.Discard,
		Reg: &registry.Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}}
	tok := func(n string) *registry.Link { return &registry.Link{Token: "tok-" + n, Hostname: "h"} }
	if err := env.Reg.Update(func(f *registry.File) error {
		f.Sessions["s"] = &registry.Session{Name: "s", SandboxID: "sbx-s", State: registry.Live, Link: tok("s1"), Hold: tok("s2")}
		f.Sessions["a"] = &registry.Session{Name: "a", SandboxID: "sbx-a", State: registry.Archived, Link: tok("a1"), Hold: tok("a2")}
		f.Sessions["z"] = &registry.Session{Name: "z", SandboxID: "sbx-z", State: registry.Archived, Link: tok("z1"), Hold: tok("z2")}
		f.Sessions["x"] = &registry.Session{Name: "x", SandboxID: "sbx-x", State: registry.Archived}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--json"}, {"--all", "--json"}} {
		out := captureStdout(t, func() error { return cmdLs(context.Background(), env, args) })
		if strings.Contains(out, "tok-") {
			t.Fatalf("ls %v printed a token:\n%s", args, out)
		}
		listed := func(name string) bool {
			if strings.Contains(out, `"name":"`+name+`"`) {
				return true
			}
			for _, l := range strings.Split(out, "\n") {
				if f := strings.Fields(l); len(f) > 0 && f[0] == name {
					return true
				}
			}
			return false
		}
		if !listed("s") || !listed("a") {
			t.Fatalf("ls %v hides a live session, or an archived one whose sandbox is paused:\n%s", args, out)
		}
		for _, name := range []string{"z", "x"} {
			if strings.Contains(strings.Join(args, " "), "--all") != listed(name) {
				t.Fatalf("ls %v: the archived session %s, whose sandbox cannot run, should show only with --all:\n%s", args, name, out)
			}
		}
	}
}

func captureStdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	ferr := f()
	os.Stdout = old
	w.Close()
	out := <-done
	if ferr != nil {
		t.Fatalf("%v\n%s", ferr, out)
	}
	return out
}

// When Archil's list fails, an archived session is still shown (its sandbox may be running), and
// ls fails.
func TestLsShowsArchivedWhenTheListFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	env := &sandbox.Env{Cfg: &config.Config{}, API: archil.New(srv.URL, "k"), Out: io.Discard,
		Reg: &registry.Registry{Path: filepath.Join(t.TempDir(), "sessions.json")}}
	if err := env.Reg.Update(func(f *registry.File) error {
		f.Sessions["a"] = &registry.Session{Name: "a", SandboxID: "sbx-a", State: registry.Archived}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err := cmdLs(context.Background(), env, nil)
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	if err == nil {
		t.Fatal("ls succeeded although Archil's list failed")
	}
	if !strings.Contains(string(out), "unknown") || !strings.Contains(string(out), "a ") {
		t.Fatalf("ls hid the archived session whose state is unknown:\n%s", out)
	}
}
