package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

// TranscriptPath is where a session's conversation is kept on this box once archived.
func TranscriptPath(name string) (string, error) {
	dir, err := registry.StateDir()
	if err != nil {
		return "", err
	}
	d := filepath.Join(dir, "transcripts")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(d, name+".jsonl"), nil
}

// transcriptMark starts FetchTranscript's output when a transcript exists, so an empty answer
// means "no transcript" and never "the read failed".
const transcriptMark = "s-claude-transcript\n"

// FetchTranscript copies the session's Claude transcript to this box and returns it; nil if the
// session has none. The sandbox must be running.
func (e *Env) FetchTranscript(ctx context.Context, s *registry.Session) ([]byte, error) {
	out, err := sshx.Run(ctx, e.Cfg, s.Name, transcriptScript("/root/.claude/projects", s.ClaudeID), nil)
	if err != nil {
		return nil, err
	}
	raw, ok, err := parseTranscript(out)
	if err != nil || !ok {
		return nil, err
	}
	p, err := TranscriptPath(s.Name)
	if err != nil {
		return nil, err
	}
	return raw, registry.WriteAtomic(p, raw, 0o600)
}

// transcriptScript prints transcriptMark and the transcript of session id under projects, or
// nothing if Claude never wrote one. A projects folder it cannot list is an error, not "none".
func transcriptScript(projects, id string) string {
	return fmt.Sprintf(`set -eu
p=%s
[ -e "$p" ] || exit 0
[ -d "$p" ] && [ -r "$p" ] && [ -x "$p" ] || { echo "cannot read $p" >&2; exit 3; }
for d in "$p"/*/; do
  f="$d"%s.jsonl
  if [ -e "$f" ]; then printf 's-claude-transcript\n'; exec cat "$f"; fi
done`, sshx.Quote(projects), sshx.Quote(id))
}

// parseTranscript reads FetchTranscript's output: ok is false when there is no transcript.
func parseTranscript(out []byte) (raw []byte, ok bool, err error) {
	if len(out) == 0 {
		return nil, false, nil
	}
	if !bytes.HasPrefix(out, []byte(transcriptMark)) {
		return nil, false, fmt.Errorf("unexpected transcript output %q", shorten(string(out), 80))
	}
	return out[len(transcriptMark):], true, nil
}

// Summarize returns the first user prompt and the last assistant text of a transcript.
func Summarize(raw []byte) (title, last string) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var ln struct {
			Type    string `json:"type"`
			IsMeta  bool   `json:"isMeta"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &ln) != nil || ln.IsMeta {
			continue
		}
		text := contentText(ln.Message.Content)
		if text == "" {
			continue
		}
		switch ln.Type {
		case "user":
			if title == "" && !strings.HasPrefix(text, "<") {
				title = text
			}
		case "assistant":
			last = text
		}
	}
	return shorten(title, 120), shorten(last, 240)
}

func contentText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return strings.TrimSpace(s)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(c, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Archive keeps a session: its transcript and a summary are saved here, then its sandbox is
// stopped (storage only). `s-claude resume` brings it back. If the transcript cannot be saved, the
// session is left as it was and the error returned.
func (e *Env) Archive(ctx context.Context, s *registry.Session) (err error) {
	unlock, err := e.hold(ctx, s, false)
	if errors.Is(err, errGone) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	switch s.State {
	case registry.Archived:
		// Archived, but an earlier stop may have failed (Claude may still be working there):
		// finish it.
		sb, err := e.API.GetSandbox(ctx, s.SandboxID)
		if archil.IsStatus(err, 404) || err == nil && sb.Status == archil.StatusStopped {
			e.forget(ctx, s) // an earlier archive may have been cut off before telling the keeper
			return nil
		}
		if err != nil {
			return err
		}
		return e.stopForgotten(ctx, s)
	case registry.Creating:
		return Usable(s)
	}
	// A paused or stopped sandbox is started to read the transcript: it is the only copy. If that
	// fails, it is put back the way it was.
	sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	before, err := e.API.WaitSettled(sctx, s.SandboxID)
	cancel()
	if err != nil {
		return err
	}
	if _, err := e.Wake(ctx, s); err != nil {
		return err
	}
	raw, err := e.FetchTranscript(ctx, s)
	if err != nil {
		bctx := context.WithoutCancel(ctx)
		switch before.Status {
		case archil.StatusPaused:
			_ = e.API.Pause(bctx, s.SandboxID)
		case archil.StatusStopped:
			_ = e.stopAndWait(bctx, s.SandboxID)
		}
		return fmt.Errorf("saving the transcript of %s (left as it was): %w", s.Name, err)
	}
	title, last := Summarize(raw)
	// Recorded before the stop, so an archived session's transcript is never lost. If the stop
	// fails, archiving it again finishes the stop, and `ls` shows it while its sandbox runs.
	if err := e.Reg.Update(func(f *registry.File) error {
		cur := f.Sessions[s.Name]
		if cur == nil {
			return nil
		}
		cur.State = registry.Archived
		cur.Archived = time.Now().UTC()
		if title != "" {
			cur.Title = title
		}
		if last != "" {
			cur.LastReply = last
		}
		*s = *cur
		return nil
	}); err != nil {
		return err
	}
	return e.stopForgotten(ctx, s)
}

// stopForgotten stops an archived session's sandbox. The keeper must not stand in for it or wake
// it, so it is told to forget the session before the stop (the stream the stop ends then starts no
// standby) and after, whether or not the stop worked (the watcher may have said it was pausing in
// between). If the stop failed, the sandbox still runs Claude and may ask for a standby again
// later; `ls` shows it, and archiving it again stops it and tells the keeper again.
func (e *Env) stopForgotten(ctx context.Context, s *registry.Session) error {
	e.forget(ctx, s)
	err := e.stopAndWait(ctx, s.SandboxID)
	e.forget(ctx, s)
	return err
}

// Revive brings an archived session back: the sandbox starts and Claude resumes the conversation.
// If that fails part way, the sandbox is stopped again, as an archived session's is.
func (e *Env) Revive(ctx context.Context, s *registry.Session) (err error) {
	unlock, err := e.hold(ctx, s, false)
	if err != nil {
		return err
	}
	defer unlock()
	if s.State == registry.Creating {
		return Usable(s)
	}
	if s.State == registry.Live {
		return e.up(ctx, s)
	}
	defer func() {
		if err != nil {
			if serr := e.stopAndWait(context.WithoutCancel(ctx), s.SandboxID); serr != nil {
				err = errors.Join(err, fmt.Errorf("stopping %s again: %w", s.Name, serr))
			}
		}
	}()
	if _, err := e.Wake(ctx, s); err != nil {
		return err
	}
	running, err := e.ClaudeRunning(ctx, s)
	if err != nil {
		return err
	}
	if !running {
		if err := e.StartClaude(ctx, s, true); err != nil {
			return err
		}
	}
	return e.Reg.Update(func(f *registry.File) error {
		if cur := f.Sessions[s.Name]; cur != nil {
			cur.State = registry.Live
			cur.Archived = time.Time{}
			*s = *cur
		}
		return nil
	})
}
