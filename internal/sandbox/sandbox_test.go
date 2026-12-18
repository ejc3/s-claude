package sandbox

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSessionName(t *testing.T) {
	re := regexp.MustCompile(`^sc-[a-z0-9-]+-[0-9a-f]{4}$`)
	for _, in := range []string{"/home/u/My_App", "/x/" + strings.Repeat("long", 30), "/", "/tmp/---"} {
		n := SessionName(in)
		if !re.MatchString(n) || len(n) > 63 || strings.Contains(n, "--") {
			t.Errorf("%q -> %q", in, n)
		}
	}
}

func TestNewUUID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if u := NewUUID(); !re.MatchString(u) {
		t.Fatal(u)
	}
}

func TestSummarize(t *testing.T) {
	raw := `{"type":"user","isMeta":true,"message":{"content":"<command>x</command>"}}
{"type":"user","message":{"content":"<local-command-stdout>hi</local-command-stdout>"}}
{"type":"user","message":{"content":"Fix the   flaky\nlogin test"}}
{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"..."},{"type":"text","text":"Looking."}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Fixed: the test now awaits the event."}]}}
not json
`
	title, last := Summarize([]byte(raw))
	if title != "Fix the flaky login test" || last != "Fixed: the test now awaits the event." {
		t.Fatalf("%q / %q", title, last)
	}
}

func TestAssetsTarIsComplete(t *testing.T) {
	b, err := assetsTar()
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(b))
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("archive is truncated: %v", err)
		}
		seen[h.Name] = true
	}
	for _, want := range []string{"setup-template.sh", "s-claude-run", "s-claude-state", "settings.json", "CLAUDE.md"} {
		if !seen[want] {
			t.Errorf("missing %s", want)
		}
	}
	// A tar archive ends with two zero blocks.
	if len(b) < 1024 || !bytes.Equal(b[len(b)-1024:], make([]byte, 1024)) {
		t.Fatal("archive has no end-of-archive marker")
	}
}

func TestRunCommand(t *testing.T) {
	dir := t.TempDir()
	sh := func(args ...string) string {
		out, err := exec.Command("bash", "-c", RunCommand(dir, args)).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return string(out)
	}
	if got := sh("printf", `%s\n`, "two words", "$HOME;x"); got != "two words\n$HOME;x\n" {
		t.Errorf("arguments not kept apart: %q", got)
	}
	if got := sh("echo a | tr a b"); got != "b\n" {
		t.Errorf("shell expression: %q", got)
	}
	if got := sh("pwd"); strings.TrimSpace(got) != dir {
		t.Errorf("ran in %q, want %q", got, dir)
	}
	for _, args := range [][]string{{"touch", "x"}, {"true; touch x"}, {"false || touch x"}} {
		cmd := exec.Command("bash", "-c", RunCommand(dir+"/missing", args))
		cmd.Dir = dir
		if err := cmd.Run(); err == nil {
			t.Errorf("%q: succeeded although the folder is missing", args)
		}
		if _, err := os.Stat(dir + "/x"); err == nil {
			t.Fatalf("%q ran outside the missing folder", args)
		}
	}
}

func TestSendCommandBuffersAreUnique(t *testing.T) {
	if sendCommand(runDir, 0) == sendCommand(runDir, 0) {
		t.Fatal("two sends share a tmux buffer")
	}
}

// sendRig runs sendCommand against a fake tmux in dir d. The fake's screen is "starting", then
// an earlier input box with a menu below it (capture 2: after a question; capture 3: right after
// the box's rule), then Claude's input box under a history that mentions "esc to interrupt",
// with "● the reply" once reply exists; while the file busy exists, it shows the input box with
// "esc to interrupt", as Claude does while it works. Every
// tmux call is logged to d/log; has-session fails once gone exists; the final capture fails once
// failfinal exists. The test plays Claude's hooks by writing d/state and appending to d/turns.
type sendRig struct {
	t    *testing.T
	d    string
	hook string // the state hook the script checks: this s-claude's, unless a test changes it
	env  []string
}

func newSendRig(t *testing.T, state string) *sendRig {
	t.Helper()
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "state"), []byte(state+"\n"), 0o644))
	fake := `#!/bin/sh
d=` + d + `
echo "$1" >> $d/log
case "$1" in
  has-session) [ ! -e $d/gone ] ;;
  capture-pane)
    case "$*" in *-S*) [ -e $d/failfinal ] && exit 1 ;; esac
    if [ -e $d/flip ]; then # a permission prompt being answered: the menu, then Claude working on
      f=$(cat $d/flips 2>/dev/null || echo 0); f=$((f+1)); echo $f > $d/flips
      if [ $((f % 2)) = 1 ]; then printf 'Allow this command?\n❯ 1. Yes\n  2. No\n'; exit 0; fi
      printf '✻ Working…\n────\n❯ \n────\n  ⏵⏵ auto mode on · esc to interrupt\n'; exit 0
    fi
    [ -e $d/busy ] && { printf '✻ Working…\n────\n❯ \n────\n  ⏵⏵ auto mode on · esc to interrupt\n'; exit 0; }
    n=$(cat $d/captures 2>/dev/null || echo 0); n=$((n+1)); echo $n > $d/captures
    if [ $n -lt 2 ]; then echo "starting"
    elif [ $n -lt 3 ]; then printf '────\n❯ earlier\n────\nTrust this folder?\n❯ 1. Yes\n  2. No\n'
    elif [ $n -lt 4 ]; then printf '────\n❯ earlier\n────\n❯ 1. Yes\n  2. No\n'
    else
      echo "● you asked about esc to interrupt"
      [ -e $d/reply ] && echo "● the reply"
      printf '────\n❯ \n────\n'
      echo "  ⏵⏵ auto mode on"
    fi ;;
  load-buffer) cat > $d/pasted ;;
  paste-buffer) echo "paste after $(cat $d/captures) captures" >> $d/log ;;
esac
`
	must(t, os.MkdirAll(filepath.Join(d, "bin"), 0o755))
	must(t, os.WriteFile(filepath.Join(d, "bin", "tmux"), []byte(fake), 0o755))
	return &sendRig{t, d, "assets/s-claude-state", append(os.Environ(), "PATH="+filepath.Join(d, "bin")+":"+os.Getenv("PATH"))}
}

func (r *sendRig) touch(name string) { must(r.t, os.WriteFile(filepath.Join(r.d, name), nil, 0o644)) }

// play plays one of Claude's hook calls: the state file and a line in turns.
func (r *sendRig) play(state string) {
	must(r.t, os.WriteFile(filepath.Join(r.d, "state"), []byte(state+" 1\n"), 0o644))
	f, err := os.OpenFile(filepath.Join(r.d, "turns"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	must(r.t, err)
	_, err = f.WriteString(state + "\n")
	must(r.t, err)
	must(r.t, f.Close())
}

func (r *sendRig) count(what string) int {
	b, _ := os.ReadFile(filepath.Join(r.d, "log"))
	return strings.Count(string(b), what+"\n")
}

// awaitCalls waits until the fake tmux has seen n more calls of what than now.
func (r *sendRig) awaitCalls(what string, n int) {
	r.t.Helper()
	want := r.count(what) + n
	deadline := time.Now().Add(60 * time.Second)
	for r.count(what) < want {
		if time.Now().After(deadline) {
			r.t.Fatalf("tmux %s was called %d times, waited for %d", what, r.count(what), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type sendResult struct {
	out string
	err error
}

func (r *sendRig) start(wait time.Duration, text string) chan sendResult {
	ch := make(chan sendResult, 1)
	go func() {
		cmd := exec.Command("sh", "-c", sendScript(r.d, r.hook, wait))
		cmd.Env = r.env
		cmd.Stdin = strings.NewReader(text)
		b, err := cmd.CombinedOutput()
		ch <- sendResult{string(b), err}
	}()
	return ch
}

func (r *sendRig) result(ch chan sendResult) sendResult {
	r.t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(60 * time.Second):
		r.t.Fatal("send did not finish")
		return sendResult{}
	}
}

// A send types only once Claude's input box is the last ❯ on screen (an earlier box with a menu
// below it does not count). A "working" left by an interrupt, with "esc to interrupt" only in the
// history and not in the status line, does not hold it up.
func TestSendWaitsForTheInputBox(t *testing.T) {
	r := newSendRig(t, "working 1")
	ch := r.start(0, "hello")
	r.awaitCalls("send-keys", 1)
	r.play("working") // Claude takes the prompt
	res := r.result(ch)
	if res.err != nil {
		t.Fatalf("send: %v\n%s", res.err, res.out)
	}
	if r.count("paste after 4 captures") != 1 {
		b, _ := os.ReadFile(filepath.Join(r.d, "log"))
		t.Fatalf("typed before Claude's input box showed:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(r.d, "pasted")); string(b) != "hello" {
		t.Fatalf("pasted %q", b)
	}
	r = newSendRig(t, "working 1")                                               // the same with --wait: a stale "working" is not busy
	must(t, os.WriteFile(filepath.Join(r.d, "captures"), []byte("10\n"), 0o644)) // Claude's screen is up
	ch = r.start(30*time.Second, "hello")
	r.awaitCalls("send-keys", 1)
	r.play("working")
	r.play("idle")
	if res := r.result(ch); res.err != nil {
		t.Fatalf("send --wait after an interrupt: %v %q", res.err, res.out)
	}
}

// send --wait on a busy Claude types only once it is free, and returns only once Claude has
// taken this prompt ("working") and finished it ("idle"); an idle before that (Claude's
// idle-prompt notification) does not count. Busy is what the screen says: here the state file
// says "idle" (a permission prompt, since answered) while Claude works on.
func TestSendWaitWaitsForItsOwnTurn(t *testing.T) {
	r := newSendRig(t, "idle 1")
	r.touch("busy")
	ch := r.start(30*time.Second, "hello")
	r.awaitCalls("has-session", 3)
	if r.count("send-keys") != 0 {
		t.Fatal("typed while Claude was busy")
	}
	must(t, os.Remove(filepath.Join(r.d, "busy")))
	r.play("idle")
	r.awaitCalls("send-keys", 1)
	r.play("idle")    // a notification, not this prompt's end
	r.play("working") // Claude takes the prompt
	r.awaitCalls("has-session", 3)
	select {
	case res := <-ch:
		t.Fatalf("returned at an idle from before Claude took the prompt: %v %q", res.err, res.out)
	default:
	}
	r.touch("reply")
	r.play("idle")
	if res := r.result(ch); res.err != nil || !strings.Contains(res.out, "the reply") {
		t.Fatalf("answer: %v %q", res.err, res.out)
	}
	// A quick turn, taken and done before the next look, also counts.
	r = newSendRig(t, "idle 1")
	ch = r.start(30*time.Second, "again")
	r.awaitCalls("send-keys", 1)
	r.touch("reply")
	r.play("working")
	r.play("idle")
	res := r.result(ch)
	if res.err != nil || !strings.Contains(res.out, "the reply") {
		t.Fatalf("answer: %v %q", res.err, res.out)
	}
}

// Two sends with --wait take turns: the second types only after the first's answer.
func TestSendWaitsTakeTurns(t *testing.T) {
	r := newSendRig(t, "idle 1")
	first := r.start(30*time.Second, "one")
	r.awaitCalls("send-keys", 1)
	r.play("working") // taken; the screen does not look busy, so only the lock holds the second
	second := r.start(30*time.Second, "two")
	r.awaitCalls("has-session", 5) // the first goes on waiting; the second is held at the lock
	if r.count("send-keys") != 1 {
		t.Fatal("the second send typed during the first's turn")
	}
	r.play("idle")
	if res := r.result(first); res.err != nil {
		t.Fatalf("first: %v %q", res.err, res.out)
	}
	r.awaitCalls("send-keys", 1)
	r.play("working")
	r.awaitCalls("has-session", 3) // the first's turn, already in the log, is not the second's
	select {
	case res := <-second:
		t.Fatalf("the second returned the first's turn: %v %q", res.err, res.out)
	default:
	}
	r.play("idle")
	if res := r.result(second); res.err != nil {
		t.Fatalf("second: %v %q", res.err, res.out)
	}
}

// A plain send keeps the typing lock until Claude has taken its prompt, so a --wait send cannot
// type in between and take that prompt's turn for its own; it then waits for Claude to be free.
func TestSendHoldsTheTypingLockUntilTaken(t *testing.T) {
	r := newSendRig(t, "idle 1")
	plain := r.start(0, "one")
	r.awaitCalls("send-keys", 1)
	waiter := r.start(30*time.Second, "two")
	r.awaitCalls("has-session", 3) // the plain send waits for Claude to take its prompt
	if r.count("send-keys") != 1 {
		t.Fatal("the --wait send typed before Claude took the plain send's prompt")
	}
	r.touch("busy")
	r.play("working") // Claude takes "one" and works on it
	if res := r.result(plain); res.err != nil {
		t.Fatalf("plain: %v %q", res.err, res.out)
	}
	r.awaitCalls("has-session", 3) // the waiter waits while Claude is busy
	if r.count("send-keys") != 1 {
		t.Fatal("the --wait send typed while Claude was busy")
	}
	must(t, os.Remove(filepath.Join(r.d, "busy")))
	r.play("idle") // "one" is done
	r.awaitCalls("send-keys", 1)
	r.awaitCalls("has-session", 3)
	select {
	case res := <-waiter:
		t.Fatalf("the --wait send returned the plain send's turn: %v %q", res.err, res.out)
	default:
	}
	r.play("working")
	r.play("idle")
	if res := r.result(waiter); res.err != nil {
		t.Fatalf("waiter: %v %q", res.err, res.out)
	}
}

// Busy and the input box are judged on one capture of the screen: a permission menu (no busy
// line, no box) followed by Claude working on (a box, and busy) never looks free.
func TestSendJudgesOneScreen(t *testing.T) {
	r := newSendRig(t, "idle 1")
	r.touch("flip")
	ch := r.start(30*time.Second, "hello")
	r.awaitCalls("has-session", 5)
	if r.count("send-keys") != 0 {
		t.Fatal("typed while Claude went on working after a permission prompt")
	}
	must(t, os.Remove(filepath.Join(r.d, "flip")))
	must(t, os.WriteFile(filepath.Join(r.d, "captures"), []byte("10\n"), 0o644))
	r.awaitCalls("send-keys", 1)
	r.play("working")
	r.play("idle")
	if res := r.result(ch); res.err != nil {
		t.Fatalf("send: %v %q", res.err, res.out)
	}
}

// A --wait prompt Claude does not take (no hook runs for it) fails after ten seconds rather than
// let go of the typing lock and read another prompt's turn as its own.
func TestSendWaitFailsWhenThePromptIsNotTaken(t *testing.T) {
	r := newSendRig(t, "idle 1")
	ch := r.start(30*time.Second, "/model")
	r.awaitCalls("send-keys", 1)
	res := r.result(ch)
	if res.err == nil || !strings.Contains(res.out, "did not take the prompt") {
		t.Fatalf("an untaken --wait prompt: %v %q", res.err, res.out)
	}
	plain := r.start(0, "next") // and the typing lock is free again
	r.awaitCalls("send-keys", 1)
	r.play("working")
	if res := r.result(plain); res.err != nil {
		t.Fatalf("a send after it: %v %q", res.err, res.out)
	}
}

// The hook writes the state and its turns line under one lock, so they agree in order; and every
// lock the send script takes has a bound and a failure path.
func TestSendLocksAreBoundedAndTheHookIsOrdered(t *testing.T) {
	hook, err := os.ReadFile("assets/s-claude-state")
	must(t, err)
	h := string(hook)
	if l, st, tu := strings.Index(h, "flock -w 5 7"), strings.Index(h, "mv \"$t\" /run/s-claude/state"), strings.Index(h, ">> /run/s-claude/turns"); l < 0 || st < l || tu < l {
		t.Fatal("the hook must take its lock before writing the state and the turns line")
	}
	script := sendCommand(runDir, time.Minute)
	for _, want := range []string{"flock -w 120 9 || {", "flock -w 60 8 || {"} {
		if !strings.Contains(script, want) {
			t.Fatalf("the send script lacks %q", want)
		}
	}
}

// A closed Claude ends the wait at once; a session whose hook logs no turns refuses --wait before
// typing; and a screen that cannot be read is an error, not an empty answer.
func TestSendWaitFails(t *testing.T) {
	r := newSendRig(t, "idle 1")
	ch := r.start(30*time.Second, "hello")
	r.awaitCalls("send-keys", 1)
	r.play("working")
	r.touch("gone")
	if res := r.result(ch); res.err == nil || !strings.Contains(res.out, "not running") {
		t.Fatalf("Claude gone: %v %q", res.err, res.out)
	}
	r = newSendRig(t, "idle 1")
	r.hook = filepath.Join(r.d, "old-hook") // a session made before the hook logged turns
	must(t, os.WriteFile(r.hook, []byte("#!/bin/sh\necho \"$1\" > /run/s-claude/state\n"), 0o755))
	if res := r.result(r.start(30*time.Second, "hello")); res.err == nil || !strings.Contains(res.out, "older s-claude") || r.count("send-keys") != 0 {
		t.Fatalf("an old session's send --wait: %v %q", res.err, res.out)
	}
	r = newSendRig(t, "idle 1")
	r.touch("failfinal")
	ch = r.start(30*time.Second, "hello")
	r.awaitCalls("send-keys", 1)
	r.play("working")
	r.play("idle")
	if res := r.result(ch); res.err == nil {
		t.Fatalf("succeeded without a screen: %q", res.out)
	}
}

// Send holds the session's lock only to bring the session up, never while it waits.
func TestSendWaitsWithoutTheLock(t *testing.T) {
	src, err := os.ReadFile("drive.go")
	must(t, err)
	body := string(src)
	i := strings.Index(body, "func (e *Env) Send(")
	j := strings.Index(body[i:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatal("Send not found")
	}
	if send := body[i : i+j]; strings.Contains(send, "e.hold(") || !strings.Contains(send, "e.Up(ctx, s)") {
		t.Fatal("Send must take the session's lock only through Up, not across the ssh command")
	}
}

func TestParseTranscript(t *testing.T) {
	if raw, ok, err := parseTranscript(nil); ok || err != nil || raw != nil {
		t.Errorf("empty: %q %v %v", raw, ok, err)
	}
	if raw, ok, err := parseTranscript([]byte(transcriptMark + "{}\n")); !ok || err != nil || string(raw) != "{}\n" {
		t.Errorf("marked: %q %v %v", raw, ok, err)
	}
	if _, _, err := parseTranscript([]byte("cat: permission denied")); err == nil {
		t.Error("unmarked output accepted as a transcript")
	}
}

func TestCheckEgress(t *testing.T) {
	ok := "platform.claude.com 000\nconsole.anthropic.com 000\ngithub.com 200\n"
	if err := checkEgress(ok); err != nil {
		t.Errorf("blocked hosts with a reachable control: %v", err)
	}
	for name, out := range map[string]string{
		"no network at all":    "platform.claude.com 000\nconsole.anthropic.com 000\ngithub.com 000\n",
		"second host open":     "platform.claude.com 000\nconsole.anthropic.com 302\ngithub.com 200\n",
		"second host untested": "platform.claude.com 000\ngithub.com 200\n",
	} {
		if checkEgress(out) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The probe itself runs and prints one line per host (curl prints 000 when it gets no answer).
	out, err := exec.Command("bash", "-c", "curl() { printf 000; return 7; }\n"+egressProbe()).CombinedOutput()
	if err != nil || strings.Count(string(out), " 000\n") != len(RefreshHosts)+1 {
		t.Errorf("probe output %q, %v", out, err)
	}
}

func TestTranscriptScript(t *testing.T) {
	root := t.TempDir()
	get := func(projects string) (string, error) {
		out, err := exec.Command("bash", "-c", transcriptScript(projects, "abc")).Output()
		return string(out), err
	}
	if out, err := get(root + "/missing"); err != nil || out != "" {
		t.Errorf("no projects folder: %q, %v; want no transcript", out, err)
	}
	must(t, os.MkdirAll(root+"/p/-root-x", 0o700))
	if out, err := get(root + "/p"); err != nil || out != "" {
		t.Errorf("no transcript: %q, %v", out, err)
	}
	must(t, os.WriteFile(root+"/p/-root-x/abc.jsonl", []byte("{}\n"), 0o600))
	if out, err := get(root + "/p"); err != nil || out != transcriptMark+"{}\n" {
		t.Errorf("transcript: %q, %v", out, err)
	}
	// A projects path that cannot be listed is an error, not "no transcript".
	must(t, os.WriteFile(root+"/file", nil, 0o600))
	if out, err := get(root + "/file"); err == nil {
		t.Errorf("unlistable projects folder reported as no transcript: %q", out)
	}
}
