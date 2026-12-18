// s-claude runs Claude Code sessions in Archil cloud sandboxes, one sandbox per session.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ejc3/s-claude/internal/archil"
	"github.com/ejc3/s-claude/internal/login"
	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sandbox"
	"github.com/ejc3/s-claude/internal/sshx"
)

const usage = `s-claude: Claude Code in Archil cloud sandboxes, one sandbox per session, paused when idle.

  s-claude new [--name N] [--detach] [FOLDER]  a session for FOLDER (default .), attached here
  s-claude attach NAME          connect this terminal to a session (detach: tmux prefix, then d)
  s-claude ls [--all] [--json]  sessions (live; --all adds archived)
  s-claude find TEXT            search sessions' titles, replies and saved transcripts
  s-claude peek NAME [-n N]     print the last N lines of the session's screen
  s-claude send [--wait] NAME TEXT  type TEXT into the session's Claude and press Enter (--wait:
                                then wait until Claude has finished and print its screen's end)
  s-claude run NAME -- CMD      run a shell command in the sandbox
  s-claude shell NAME           a root shell in the sandbox
  s-claude pull NAME            fetch the session's branch into the local repo (s-claude/NAME)
  s-claude pause|wake NAME      pause or resume the sandbox
  s-claude archive NAME         stop the sandbox, keep the session (resume brings it back)
  s-claude resume NAME [--detach]  bring an archived session back
  s-claude fork NAME [--name N] [--detach]  a new session with a copy of NAME's conversation and code
  s-claude rm NAME              delete the sandbox and forget the session

  s-claude setup                first-time setup: the template and the keeper sandbox
  s-claude login                sign in to Claude (once; the login stays in the keeper sandbox)
  s-claude login --code CODE    finish a sign-in started without a terminal
  s-claude login --status       when the keeper's current token expires
  s-claude renew                renew the login now (the keeper does this on its own)
  s-claude template build|ls    build a new template / list templates

A session's sandbox pauses on its own once nobody has used it for 15 minutes and Claude is not
working (idle_pause in ~/.config/s-claude/config.json); any command on it wakes it.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "s-claude: %v\n", err)
		os.Exit(1)
	}
}

func session(env *sandbox.Env, q string) (*registry.Session, error) {
	f, err := env.Reg.Load()
	if err != nil {
		return nil, err
	}
	return f.Resolve(q)
}

func needArg(args []string, what string) (string, error) {
	if len(args) < 1 || args[0] == "" {
		return "", fmt.Errorf("missing %s", what)
	}
	return args[0], nil
}

func run(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") { // never a session's name
		fmt.Print(usage)
		return nil
	}
	env, err := sandbox.Open()
	if err != nil {
		return err
	}
	switch cmd {
	case "new":
		if env.Cfg.Template == "" {
			return errors.New("s-claude is not set up: run `s-claude setup` first")
		}
		if _, err := env.Keeper(ctx); err != nil {
			return err
		}
		fs := flag.NewFlagSet("new", flag.ContinueOnError)
		name := fs.String("name", "", "session name")
		detach := fs.Bool("detach", false, "do not attach this terminal")
		if err := fs.Parse(reorder(args)); err != nil {
			return err
		}
		folder := "."
		if fs.NArg() > 0 {
			folder = fs.Arg(0)
		}
		s, err := env.New(ctx, sandbox.NewOptions{Folder: folder, Name: *name})
		if err != nil {
			return err
		}
		return attachOrPrint(ctx, env, s, *detach)
	case "attach":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		return env.Attach(ctx, q)
	case "ls":
		return cmdLs(ctx, env, args)
	case "find":
		return cmdFind(env, args)
	case "peek":
		fs := flag.NewFlagSet("peek", flag.ContinueOnError)
		n := fs.Int("n", 40, "lines")
		if err := fs.Parse(reorder(args)); err != nil {
			return err
		}
		q, err := needArg(fs.Args(), "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		out, err := env.Peek(ctx, s, *n)
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	case "send":
		fs := flag.NewFlagSet("send", flag.ContinueOnError)
		wait := fs.Bool("wait", false, "wait until Claude has finished, then print the end of its screen")
		if err := fs.Parse(args); err != nil {
			return err
		}
		args = fs.Args()
		if len(args) < 2 {
			return errors.New("usage: s-claude send [--wait] NAME TEXT")
		}
		s, err := session(env, args[0])
		if err != nil {
			return err
		}
		var d time.Duration
		if *wait {
			d = 30 * time.Minute
		}
		out, err := env.Send(ctx, s, strings.Join(args[1:], " "), d)
		fmt.Print(out)
		return err
	case "run":
		if len(args) < 1 {
			return errors.New("usage: s-claude run NAME -- CMD")
		}
		s, err := session(env, args[0])
		if err != nil {
			return err
		}
		rest := args[1:]
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return errors.New("usage: s-claude run NAME -- CMD")
		}
		return env.Exec(ctx, s, sandbox.RunCommand(sandbox.RemoteDir(s), rest), false)
	case "shell":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		return env.Exec(ctx, s, sandbox.RunCommand(sandbox.RemoteDir(s), []string{"bash", "-l"}), true)
	case "pull":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		var ref string
		if err := env.Borrow(ctx, s, func() (err error) { ref, err = env.Pull(ctx, s); return err }); err != nil {
			return err
		}
		fmt.Printf("fetched %s's branch %s into %s (git log ..%s; git merge %s)\n", s.Name, s.Branch, ref, ref, ref)
		return nil
	case "pause", "wake":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		if err := sandbox.Usable(s); err != nil {
			return err
		}
		if cmd == "pause" {
			return env.API.Pause(ctx, s.SandboxID)
		}
		return env.Up(ctx, s)
	case "archive":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		return env.Archive(ctx, s)
	case "resume":
		args, detach := takeFlag(args, "--detach")
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		if err := env.Revive(ctx, s); err != nil {
			return err
		}
		return attachOrPrint(ctx, env, s, detach)
	case "fork":
		fs := flag.NewFlagSet("fork", flag.ContinueOnError)
		name := fs.String("name", "", "new session name")
		detach := fs.Bool("detach", false, "do not attach this terminal")
		if err := fs.Parse(reorder(args)); err != nil {
			return err
		}
		q, err := needArg(fs.Args(), "session name")
		if err != nil {
			return err
		}
		src, err := session(env, q)
		if err != nil {
			return err
		}
		s, err := env.Fork(ctx, src, *name)
		if err != nil {
			return err
		}
		return attachOrPrint(ctx, env, s, *detach)
	case "rm":
		q, err := needArg(args, "session name")
		if err != nil {
			return err
		}
		s, err := session(env, q)
		if err != nil {
			return err
		}
		return env.Remove(ctx, s)
	case "template":
		sub, _ := needArg(args, "build|ls")
		switch sub {
		case "build":
			_, err := env.BuildTemplate(ctx)
			return err
		case "ls":
			all, err := env.API.ListSandboxes(ctx)
			if err != nil {
				return err
			}
			for _, sb := range all {
				if strings.HasPrefix(sb.Name, "s-claude-tpl-") {
					mark := " "
					if sb.Name == env.Cfg.Template {
						mark = "*"
					}
					fmt.Printf("%s %s %s\n", mark, sb.Name, sb.Status)
				}
			}
			return nil
		}
		return errors.New("usage: s-claude template build|ls")
	case "setup":
		return cmdSetup(ctx, env)
	case "login":
		return cmdLogin(ctx, env, args)
	case "renew":
		exp, err := login.Renew(ctx, env)
		if err != nil {
			return err
		}
		fmt.Printf("renewed; the access token is valid until %s\n", exp.Local().Format(time.RFC1123))
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", cmd)
}

// reorder moves flags before positional arguments, so `peek NAME -n 5` works.
func reorder(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && a != "-" && a != "--" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && a != "--detach" {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

// withoutTokens is a copy of s without its port tokens, which let anyone use the Claude account:
// ls prints sessions, and its output ends up in logs and transcripts.
func withoutTokens(s *registry.Session) *registry.Session {
	c := *s
	c.Link, c.Hold = nil, nil
	return &c
}

func cmdLs(ctx context.Context, env *sandbox.Env, args []string) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	all := fs.Bool("all", false, "include archived")
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	f, err := env.Reg.Load()
	if err != nil {
		return err
	}
	// Without Archil's list, a sandbox's state is unknown, not missing; ls still lists the
	// sessions and then fails.
	status := map[string]string{}
	sbs, listErr := env.API.ListSandboxes(ctx)
	for _, sb := range sbs {
		status[sb.ID] = sb.Status
	}
	type row struct {
		*registry.Session
		Sandbox string `json:"sandbox_status"`
	}
	var rows []row
	for _, s := range f.Sorted() {
		st := status[s.SandboxID]
		switch {
		case listErr != nil:
			st = "unknown"
		case st == "":
			st = "missing"
		}
		// An archived session is shown without --all only while its sandbox can still run Claude,
		// or its state is unknown (a stop that failed, whether it still runs or has paused since: `s-claude archive NAME`
		// finishes it).
		if s.State == registry.Archived && !*all && st != archil.StatusRunning && st != archil.StatusPaused && st != archil.StatusPending && st != "unknown" {
			continue
		}
		rows = append(rows, row{withoutTokens(s), st})
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(rows); err != nil {
			return err
		}
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATE\tSANDBOX\tFOLDER\tAGE\tTITLE")
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.State, r.Sandbox, tilde(r.Folder), age(r.Created), r.Title)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if listErr != nil {
		return fmt.Errorf("listing sandboxes (their state is shown as unknown): %w", listErr)
	}
	return nil
}

func cmdFind(env *sandbox.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: s-claude find TEXT")
	}
	q := strings.ToLower(strings.Join(args, " "))
	f, err := env.Reg.Load()
	if err != nil {
		return err
	}
	n := 0
	for _, s := range f.Sorted() {
		hay := strings.ToLower(s.Name + " " + s.Folder + " " + s.Title + " " + s.LastReply)
		where := ""
		if strings.Contains(hay, q) {
			where = "summary"
		} else if p, err := sandbox.TranscriptPath(s.Name); err == nil {
			if raw, err := os.ReadFile(p); err == nil && strings.Contains(strings.ToLower(string(raw)), q) {
				where = "transcript"
			}
		}
		if where == "" {
			continue
		}
		n++
		fmt.Printf("%s\t%s\t%s\t(%s) %s\n", s.Name, s.State, tilde(s.Folder), where, s.Title)
	}
	if n == 0 {
		return fmt.Errorf("no session matches %q", q)
	}
	return nil
}

func cmdSetup(ctx context.Context, env *sandbox.Env) error {
	if _, err := sshx.ArchilCLI(); err != nil {
		return err
	}
	current := env.Cfg.Template != "" && env.Cfg.TemplateAssets == sandbox.AssetsVersion()
	if current {
		// The template must still exist in Archil, not only in this machine's config.
		tpl, err := env.API.FindByName(ctx, env.Cfg.Template)
		if err != nil {
			return fmt.Errorf("looking for template %s: %w", env.Cfg.Template, err)
		}
		current = tpl != nil
	}
	if current {
		fmt.Fprintf(os.Stderr, "s-claude: template %s is up to date (s-claude template build makes a new one)\n", env.Cfg.Template)
	} else if _, err := env.BuildTemplate(ctx); err != nil {
		return err
	}
	if err := env.EnsureKeeper(ctx); err != nil {
		return err
	}
	if _, err := env.RefreshKeeper(ctx); errors.Is(err, sandbox.ErrNotSignedIn) {
		fmt.Fprintln(os.Stderr, "s-claude: ready. Next: `s-claude login` (once), then `s-claude new` in a folder.")
		return nil
	} else if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "s-claude: ready, and signed in. Next: `s-claude new` in a folder.")
	return nil
}

// cmdLogin signs the keeper in: in this terminal, or (with no terminal) by printing the link and
// finishing with --code.
func cmdLogin(ctx context.Context, env *sandbox.Env, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	code := fs.String("code", "", "the code from the sign-in page, for a sign-in started without a terminal")
	status := fs.Bool("status", false, "say when the keeper's access token expires")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case *status:
		exp, err := login.Status(ctx, env)
		if err != nil {
			return err
		}
		if time.Until(exp) > 0 {
			fmt.Printf("signed in; the access token is valid until %s (the keeper renews it before then)\n", exp.Local().Format(time.RFC1123))
		} else {
			fmt.Printf("signed in; the access token expired at %s, and the keeper renews it on the next request (or `s-claude renew`)\n", exp.Local().Format(time.RFC1123))
		}
		return nil
	case *code != "":
		return login.Code(ctx, env, *code)
	case isTerminal(os.Stdin) && isTerminal(os.Stdout):
		return login.Login(ctx, env)
	}
	u, err := login.Start(ctx, env)
	if err != nil {
		return err
	}
	fmt.Printf("Open this link, sign in, and copy the code it shows:\n\n  %s\n\nThen run: s-claude login --code CODE\n", u)
	return nil
}

// attachOrPrint connects this terminal to a new or resumed session, or (with --detach, or no
// terminal) prints its name.
func attachOrPrint(ctx context.Context, env *sandbox.Env, s *registry.Session, detach bool) error {
	if detach || !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		fmt.Println(s.Name)
		return nil
	}
	return env.Attach(ctx, s.Name)
}

// takeFlag removes a boolean flag from args, reporting whether it was there.
func takeFlag(args []string, flag string) ([]string, bool) {
	var out []string
	found := false
	for _, a := range args {
		if a == flag {
			found = true
			continue
		}
		out = append(out, a)
	}
	return out, found
}

func tilde(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
