// Package registry records the sessions s-claude made, in one JSON file replaced atomically.
// Archil's API has no labels, so this file is how a sandbox is tied to its folder, its
// Claude session and its state. Every change goes through Update, under an flock, so commands
// running at the same time can all write it.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Session states.
const (
	Creating = "creating" // being made; one that stays here failed (rm it)
	Live     = "live"     // has a Claude running (or meant to be); paused or running
	Archived = "archived" // Claude exited; sandbox stopped, kept until rm
)

// Session is one s-claude session: a sandbox and the Claude conversation in it.
type Session struct {
	Name       string    `json:"name"`        // also the sandbox name
	SandboxID  string    `json:"sandbox_id"`  // Archil's id; empty while the fork is being made
	ClaudeID   string    `json:"claude_id"`   // Claude's --session-id
	Folder     string    `json:"folder"`      // local folder it was started from
	Repo       string    `json:"repo"`        // directory name inside the sandbox (/root/<repo>)
	Branch     string    `json:"branch"`      // branch checked out in the sandbox
	BaseCommit string    `json:"base_commit"` // local commit the sandbox started from
	State      string    `json:"state"`
	Template   string    `json:"template"`
	ForkOf     string    `json:"fork_of,omitempty"`
	Created    time.Time `json:"created"`
	Archived   time.Time `json:"archived,omitempty"`
	Title      string    `json:"title,omitempty"`      // first prompt, shortened
	LastReply  string    `json:"last_reply,omitempty"` // last assistant text, shortened
	// Link is the session's way to the keeper's proxy: an Archil port token for it. Hold is the
	// port token the session's watcher holds its own sandbox up with. The file holding the
	// registry is private (0600); both tokens are revoked when the session is removed.
	Link *Link `json:"link,omitempty"`
	Hold *Link `json:"hold,omitempty"`
}

// Link is an Archil port token minted for one session.
type Link struct {
	Sandbox  string `json:"sandbox"` // the id of the sandbox the token reaches
	TokenID  string `json:"token_id"`
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
}

// File is the registry's on-disk form.
type File struct {
	Version  int                 `json:"version"`
	Sessions map[string]*Session `json:"sessions"`
}

// Registry is a handle on the registry file.
type Registry struct{ Path string }

// Default returns the registry at $XDG_STATE_HOME/s-claude/sessions.json.
func Default() (*Registry, error) {
	dir, err := StateDir()
	if err != nil {
		return nil, err
	}
	return &Registry{Path: filepath.Join(dir, "sessions.json")}, nil
}

// StateDir is s-claude's private state directory (0700).
func StateDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	dir := filepath.Join(base, "s-claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (r *Registry) read() (*File, error) {
	f := &File{Version: 1, Sessions: map[string]*Session{}}
	raw, err := os.ReadFile(r.Path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, f); err != nil {
		return nil, fmt.Errorf("registry %s is corrupt (left untouched): %w", r.Path, err)
	}
	if f.Sessions == nil {
		f.Sessions = map[string]*Session{}
	}
	return f, nil
}

func (r *Registry) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o700); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(r.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		lf.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN); lf.Close() }, nil
}

// ErrBusy is LockSession's answer when try is set and another s-claude holds the session.
var ErrBusy = errors.New("another s-claude command is working on this session")

// LockSession serialises the commands that change one session's lifecycle (create, rm, resume,
// archive, and a temporary start of an archived sandbox). It is held across the whole operation,
// so the record each one read stays true until it is done. With try it fails at once with ErrBusy
// instead of waiting; otherwise it waits until ctx ends.
func (r *Registry) LockSession(ctx context.Context, name string, try bool) (func(), error) {
	dir := filepath.Join(filepath.Dir(r.Path), "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN); lf.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			lf.Close()
			return nil, err
		}
		if try {
			lf.Close()
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			lf.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Load returns a snapshot of every session.
func (r *Registry) Load() (*File, error) {
	unlock, err := r.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return r.read()
}

// Update runs fn on the current contents under the lock and writes the result atomically
// (temp file, fsync, rename). If fn returns an error nothing is written.
func (r *Registry) Update(fn func(*File) error) error {
	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()
	f, err := r.read()
	if err != nil {
		return err
	}
	if err := fn(f); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(r.Path, raw, 0o600)
}

// Get returns one session, or nil.
func (r *Registry) Get(name string) (*Session, error) {
	f, err := r.Load()
	if err != nil {
		return nil, err
	}
	return f.Sessions[name], nil
}

// Sorted returns the sessions newest first.
func (f *File) Sorted() []*Session {
	out := make([]*Session, 0, len(f.Sessions))
	for _, s := range f.Sessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// Resolve finds a session by exact name, then by unique prefix, then by Claude session id.
func (f *File) Resolve(q string) (*Session, error) {
	if q == "" {
		return nil, errors.New("no session named: give a session's name")
	}
	if s, ok := f.Sessions[q]; ok {
		return s, nil
	}
	var hits []*Session
	for _, s := range f.Sessions {
		if strings.HasPrefix(s.Name, q) || s.ClaudeID == q {
			hits = append(hits, s)
		}
	}
	switch len(hits) {
	case 0:
		return nil, fmt.Errorf("no s-claude session %q (see `s-claude ls`)", q)
	case 1:
		return hits[0], nil
	}
	names := make([]string, len(hits))
	for i, h := range hits {
		names[i] = h.Name
	}
	sort.Strings(names)
	return nil, fmt.Errorf("%q matches several sessions: %s", q, strings.Join(names, ", "))
}

// WriteAtomic writes data to path through a temp file in the same directory, fsyncs it and
// renames it into place, so a reader sees the old file or the new one, never a partial one.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	// The rename is durable only once the folder is written too.
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
