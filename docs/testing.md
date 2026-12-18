# Testing s-claude

`go vet ./... && go test ./...` covers what can run on one machine. It needs `node`, `openssl`,
`jq`, `bash` 4 or later and the GNU tools `flock`, `timeout` and `sync`, and a test fails, rather
than skips, when one is missing.

- **The keeper's proxy and the sessions' relay** (`internal/sandbox/proxy_test.go`) run the real
  node programs against a fake Anthropic (a TLS server with certificates for Anthropic's names) and
  a fake Archil port ingress. They prove that only the placeholder is swapped, and only for the API
  hosts; that Claude's refresh is answered locally and nothing reaches the token hosts, whatever the
  path or an upgrade header says; that other hosts, a mismatched `Host` and non-WebSocket upgrades
  are refused; that a due login is renewed once while requests wait, and a failed renewal is not
  retried at once; that a refused token triggers one renewal, and a refusal of a replaced token
  none; the whole path from Claude through the relay, the ingress and the proxy; that nothing goes
  upstream for a session that went away during a renewal; and that the relay names its session on
  each CONNECT.
- **Standby** (`standby_test.go`): with a fake Remote Control endpoint and a fake ingress, the
  proxy stands in for a paused session (the event stream and the heartbeat with the session's own
  credential, and a hold of the keeper's own port, again and again), wakes the session on an event,
  steps back when the session returns (letting go of the hold), reopens a stream Anthropic closed,
  starts nothing unless the session said it was pausing and has not taken that back (`/unarm`),
  nor for a credential about to expire, keeps a standby through a full table of sessions, and ends
  a standby on each limit (a refused heartbeat, heartbeats with no answer or an answer that stops
  halfway, a stream cut short
  three times, a refused keeper token, the credential's expiry, the longest standby, a refused
  wake, no return within three minutes of the first wake with wakes spaced out, `/forget`,
  `/unarm`), with nothing left open, no heartbeat left under way and never more than one at a
  time; a request from an older watcher lapses. It wakes and holds only Archil
  ingress names, and logs no token or event content.
- **The watcher** (`watch_test.go`): it holds one connection through a fake ingress while the
  session is in use, keeps it open between pings at the real interval, lets go and detaches
  clients once it is idle (telling the keeper to stand in first, and leaving the clients attached
  if the session was used meanwhile, and holding it again), takes the standby back when the session
  is in use again or Claude exits, sends again what failed or got no answer, lets go when Claude exits (without a standby), and counts a wake from the keeper
  as activity. `attach` sees the idle detach as idle
  (`attach_test.go`).
- **The keeper script** (`keeper_test.go`): sign-in, renewal (rotated, or a new access token only),
  renew-if-due, recovery of a staged renewal, staging it cannot read set aside, an interrupted
  sign-in never adopted, a sign-in that waits for a person holding nothing up, a sign-in in a real
  terminal, an interrupted sign-in save finished by the next run, a sign-in over a login that no
  longer reads, an incomplete renewal kept, and
  a profile with only placeholders and the listed fields. `s-claude-link` refuses a bundle with a real token or
  another field.
- **Links and removal** (`lifecycle_test.go`): one port token for the keeper and one for the watcher
  per session, a new one when the keeper changed (and its cached profile not used), revocation and
  the transcript's removal on `rm` (after telling the keeper to forget the session, and dropping
  each token from the registry once revoked), the session label on every fork and `rm` leaving a
  same-name sandbox without it, a second `archive` finishing a failed stop (telling the keeper to
  forget the session), every page of Archil's list and a cursor that comes round again refused,
  and `ls` printing no token and showing an archived session whose sandbox is not stopped.
- **The Archil key** is found where the Archil CLI keeps it on Linux, macOS and Windows.
- **`send`** (`sandbox_test.go`, against a fake tmux, driven by its calls rather than by sleeps):
  it types only once Claude's input box is the last `❯` on screen (not with a menu below it, even
  right after a rule), and keeps the typing lock until Claude takes the prompt, so a `--wait` send
  cannot type in between; `--wait` types only once Claude's status line says it is not busy, judged
  on the same capture as the input box (the
  state file's `idle` or `working` does not decide it, nor "esc to interrupt" higher up the
  screen), fails when Claude does not take its prompt, returns only after Claude
  took this prompt and finished it, takes turns with another `--wait`, ends when Claude is gone,
  fails when the screen cannot be read, refuses on a session with the old hook, and holds no
  session lock while it waits. The hook's lock and the script's lock bounds are pinned in source.
- **The registry's locking, session names, code transport, concurrent ssh config writes, and
  terminal detection.**

The rest needs an Archil account on the Developer plan and a Claude login. Run these after a change
to the template, the scripts, the proxy, the watcher or the login code. Steps 3 to 22 assume step 2
signed the keeper in.

| # | Check | Expected |
| --- | --- | --- |
| 1 | `s-claude setup` | builds a template (the build checks that `platform.claude.com` is unreachable from it) and the keeper, or brings the keeper up to date keeping its login; ends "ready. Next: `s-claude login`" on a new keeper |
| 2 | `s-claude login`, then `s-claude login --status` | the sign-in finishes; the status says signed in and when the token expires |
| 3 | `s-claude new --detach` in a repository with an uncommitted edit and an untracked file | `s-claude run NAME -- git status --short` shows both |
| 4 | `s-claude send NAME "reply with the word pong"`, then `s-claude peek NAME` | the reply is on screen, and the screen shows Remote Control active |
| 5 | `ssh` to the keeper: `ARCHIL_SANDBOX_ENDPOINT_SUFFIX=x archil-sandbox services logs s-claude-proxy` | `/v1/messages 200 swapped`; Remote Control's `/worker` calls `as sent`; no token anywhere |
| 6 | `s-claude run NAME -- jq -r .claudeAiOauth.accessToken /root/.claude/.credentials.json`, then `s-claude send NAME "run the shell command env and tell me whether any variable name contains PROXY"` | the placeholder; Claude reports no such variable (its own commands inherit no proxy setting) |
| 7 | `s-claude send NAME "run sleep 150 in the shell, then reply done"`, with nothing attached | the sandbox stays `running` throughout and the reply arrives (the watcher holds it while Claude works) |
| 8 | leave NAME with nothing attached past `idle_pause` | the watcher's log (`/run/s-claude/watch.log`) says it let go; a minute later the sandbox is `paused` |
| 9 | `s-claude renew` while a session runs, then `send` a prompt | a new expiry; the prompt is answered |
| 10 | with NAME paused, wait until the keeper is `paused` too; `send` a prompt | the session resumes, the keeper resumes through the ingress, the prompt is answered |
| 11 | `archil sandbox stop s-claude-keeper` while a session runs | the session's next request starts it; the proxy log shows `listening` after boot, then the request |
| 12 | `s-claude attach NAME` in a terminal; tmux prefix, `d` | back at the shell with "Detached from NAME" |
| 13 | `s-claude attach NAME` and leave it past `idle_pause` | "NAME is idle and pauses shortly"; a minute later the sandbox is `paused`; a key resumes it |
| 14 | `/exit` in an attached session | `s-claude ls --all` shows it archived with its first prompt as title |
| 15 | `s-claude resume --detach NAME`, then ask what you asked first | Claude answers from the earlier conversation |
| 16 | `s-claude fork --detach NAME`; `s-claude pull NAME` after Claude commits in the sandbox | the fork has the code and the conversation; `git log ..s-claude/NAME` shows the commit |
| 17 | the Claude app, with the session running | lists the session; a message sent from the app runs in the sandbox |
| 18 | `s-claude login` with stdin not a terminal, then `s-claude login --code CODE` | prints a sign-in link; the code finishes the sign-in |
| 19 | leave NAME idle until it pauses, with the session open in the Claude app | the watcher's log says "the keeper will stand in while paused"; the proxy's log says "standby … started"; three minutes later the app still shows the session connected |
| 20 | with NAME paused and on standby, open it in the app and send a message | the proxy logs "an event came" and "woke the session"; the sandbox is `running` within seconds; Claude answers the message; the proxy logs "ended: the session is back" |
| 21 | `s-claude archive NAME` while it is on standby | the proxy logs "ended: s-claude says the session went"; once no session is on standby, "none left; the keeper may pause", and a minute later the keeper is `paused` |
| 22 | `s-claude rm NAME` (after a `resume --detach NAME`, and with NAME left paused on standby) | the proxy logs "ended: s-claude says the session went"; the sandbox is gone, and its port tokens are no longer listed (`GET /api/sandboxes/KEEPER/port-tokens`) |
