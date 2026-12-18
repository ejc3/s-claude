---
name: s-claude
description: Run Claude Code sessions in Archil cloud sandboxes with s-claude, one sandbox per session, paused when idle. Use to start work in a sandbox instead of on this machine, to hand a task to a sandboxed Claude and read its result, to list, search, resume, fork or remove sandbox sessions, or to bring a sandbox's commits back.
---

# s-claude

`s-claude` runs each Claude Code session in an Archil sandbox of its own. The session shows up in
the Claude app through Remote Control. Sessions run in auto mode, signed in through one shared login
(`s-claude login`, done once), which lives in the keeper sandbox. A session whose Claude is not
working and that nobody has typed in for 15 minutes pauses on its own: its processes are frozen, and
it costs only storage. Anything that touches it (`attach`, `send`, `peek`, `run`) resumes it in
about a second. Nothing needs to run on this machine for that.

## Starting work

- `s-claude new [FOLDER]` copies FOLDER (default `.`) into a new sandbox, starts Claude there and
  attaches the terminal (when there is one).
  For a git repository it copies the current commit with history, uncommitted changes and
  untracked files that are not ignored. No credentials go with it: the sandbox cannot push.
- Add `--detach` when you drive the session yourself rather than for the person. Without a
  terminal, s-claude does not attach anyway.
- `s-claude new` prints the session name. Commands take a name or a unique prefix of one.

## Driving a session from here

```sh
name=$(s-claude new --detach ~/proj)
s-claude send "$name" "Fix the failing test in pkg/auth and commit the fix"
s-claude peek "$name" -n 60      # the last 60 lines of its screen
s-claude send --wait "$name" "Which tests did you change?"   # waits for the answer
s-claude run "$name" -- git log --oneline -5
s-claude pull "$name"            # fetch its branch here as s-claude/<name>
```

- `send` waits for Claude's prompt (so it is safe right after `new`), types the text and presses
  Enter. `new --detach` prints only the session's name on stdout.
- `send --wait` waits until Claude is not busy, types, then waits until Claude has finished this
  prompt (or stops to ask for permission or input) and prints the end of its screen; each wait
  gives up after 30 minutes. Two `--wait` sends to one session take turns. `peek` works meanwhile.
  Run a long one in the background. A slash command that starts no model turn (such as `/model`)
  makes `--wait` fail after ten seconds: send those without it.
  Otherwise check progress with `peek`; wait between checks with a background command or Monitor,
  never a tight polling loop. Each `peek` wakes a paused session for about a minute.
- `run NAME -- CMD` runs a shell command in the session's code directory and prints its output.
- `pull NAME` fetches the sandbox's branch into the local repository as `s-claude/NAME`. Review it
  (`git log ..s-claude/NAME`, `git diff ...s-claude/NAME`) before merging; it is never merged for you.

## Finding and managing sessions

- `s-claude ls` lists live sessions with their sandbox state (running, paused). `--all` adds
  archived ones; `--json` for scripts.
- `s-claude find TEXT` searches session names, folders, first prompts, last replies and the saved
  transcripts of archived sessions.
- `s-claude archive NAME` saves a session's transcript and a summary here and stops its sandbox
  (it is also archived when Claude exits while someone is attached). `s-claude resume NAME` starts
  it again and continues the conversation.
- `s-claude fork NAME` makes a new session with a copy of NAME's working tree and conversation.
- `s-claude attach NAME` connects a terminal to the session (tmux; prefix then `d` detaches). Give
  the person this command rather than running it yourself.
- `s-claude rm NAME` deletes the sandbox and forgets the session. It is the only command that
  deletes anything; confirm with the person before removing a session they did not ask you to.

## Rules

- Never copy this machine's Claude login (`~/.claude/.credentials.json`) into a sandbox. Sessions
  hold a placeholder; the keeper sandbox holds the login and renews it itself.
- Signing in is the person's step. Without a terminal, `s-claude login` prints a link: give it to
  them, and run `s-claude login --code CODE` with the code they send back.
- Sandboxes cost money while running. Archive sessions you are done with (`s-claude archive NAME`)
  or pause them (`s-claude pause NAME`); do not leave a loop or an open `shell` that keeps one
  awake.
