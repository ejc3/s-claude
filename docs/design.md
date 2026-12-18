# s-claude design

`cd ~/proj && s-claude new` runs Claude Code in an [Archil](https://archil.com) sandbox of its own
and attaches your terminal to it. The sandbox pauses when the session is idle, so a paused session
costs only storage. Typing wakes it. Every session is signed in to Claude and runs with Remote
Control, so it also shows up in the Claude app. Nothing has to run on your machine between commands.

It is modelled on [archil-rex](https://github.com/jhleath/archil-rex), which does the same for the
Rex terminal app. The difference that matters is the login. archil-rex gives each sandbox a
`setup-token`, which Claude Code limits to inference (no Remote Control). s-claude signs in once
with a full claude.ai login and keeps that login in one sandbox, which every session uses through a
proxy.

## Pieces

```text
your machine                 Archil
────────────                 ──────
s-claude ─── ssh ─────────►  session sandbox (one per session, a fork of the template)
  (commands only:              claude --remote-control, in tmux "claude"
   create, attach,              placeholder login: the real one's fields, fake tokens
   archive, rm)                 /etc/hosts: four Anthropic hosts → 127.0.0.1
                                s-claude-watch: holds the sandbox up while it is in use
                                s-claude-relay on 127.0.0.1:443
                                   │ CONNECT api.anthropic.com:443
                                   │ X-Archil-Token: <this session's port token>
                                   ▼
                             Archil port ingress  https://8443-<keeper>.<region>.archil.app
                                   │ (wakes the keeper if it is paused)
                                   ▼
                             keeper sandbox (one)
                                s-claude-proxy on :8443, an Archil service
                                   swaps the placeholder token for the real one ──► Anthropic
                                /root/.s-claude-login  the only real login
```

- **Keeper.** One small sandbox (1 vCPU, 1 GiB) that holds the login, refresh token included, on its
  own disk and nowhere else. It runs `s-claude-proxy` as a supervised Archil service, so the proxy
  starts whenever the sandbox boots. Its idle timeout is 60 seconds: with no connection open it
  pauses, and Archil's port ingress resumes it (about 4 s) or starts it on the next connection.
  `s-claude login` runs `claude auth login` in it.
- **Template.** A stopped sandbox with Claude Code, git, tmux and the session scripts. Every session
  is a fork of it, which boots from its disk in about a second. Its egress policy blocks Claude's
  token hosts (`platform.claude.com`, `console.anthropic.com`); the build checks that.
- **Session sandbox.** Claude runs in tmux session `claude`, in `/root/<repo>`, in auto mode. Its
  credentials file holds a placeholder login: the real login's subscription, scopes and account,
  with fake tokens that never expire. `/etc/hosts` points four names at `s-claude-relay` on
  127.0.0.1:443: `api.anthropic.com`, `mcp-proxy.anthropic.com` and the two token hosts. The relay
  reads the host name from the TLS hello and opens a CONNECT for it through the keeper's ingress; it
  passes bytes and decrypts nothing. Claude trusts the keeper's CA through `NODE_EXTRA_CA_CERTS`.
  The commands Claude runs inherit that variable and see the same `/etc/hosts`: a program among them
  that calls one of those four hosts goes through the keeper too, and a Node program trusts the
  keeper's CA. Everything else they do reaches the internet directly; no proxy variable is set.
- **Your machine.** The `s-claude` CLI. It holds an Archil key (through the Archil CLI's profile or
  `ARCHIL_API_KEY`), the registry of sessions with each session's port tokens, and no Claude
  credential. A port token lets its holder use the Claude account through the keeper until `rm`,
  so the registry is private (mode 0600) and `ls` never prints the tokens. No process of s-claude runs on it between commands, and it need not stay on: sessions
  run, pause and renew without it.
- **Code.** `new` sends the folder's current commit as a git bundle, its working tree's changes
  (staged or not) as a patch and its untracked files that are not ignored, over ssh; for a
  repository with no commit yet, its tracked and untracked files. The index itself is not copied:
  the sandbox gets the working tree as it is. A folder that is not a git repository is copied
  without credential files (`.ssh`, `.claude`, `.env`, keys and the like). A folder, or a
  repository, that holds the home folder is refused. `s-claude pull NAME` fetches the session's
  branch back over ssh. No GitHub credential goes into a sandbox.
- **Registry.** Sessions are recorded in `~/.local/state/s-claude/sessions.json` (flock, atomic
  replace with the folder synced, mode 0600): the folder, the Claude session id, the state and the
  port tokens, none of which Archil keeps. Each session sandbox also carries an Archil label,
  `s-claude-session=<Claude session id>`, so a sandbox found by name is known to be the session's.

## Pausing without a daemon

Archil pauses a sandbox when no connection to it has been open for its idle timeout. Connections the
sandbox makes itself do not count (Claude's traffic to the keeper is outbound), but an ssh session,
or a connection that arrives through Archil's port ingress, does. Session sandboxes get a 60-second
idle timeout, and each one runs `s-claude-watch`, started by `s-claude-run` next to the relay:

- Every 10 seconds it reads the last activity in the session: keys from an attached terminal,
  output in Claude's window, and Claude's hooks (which write `working` or `idle` to
  `/run/s-claude/state`). While Claude works its window changes every second (its timer), so a
  working Claude is always active; after an interrupt, when no hook says it stopped, the window
  goes still. The hooks also append each call to `/run/s-claude/turns`, one line in order,
  under one lock with the state write so the two agree. `s-claude send` types under a lock in the
  sandbox: it waits for Claude's input box, notes the length of `turns`, types, and keeps the lock
  until Claude has taken the prompt (a `working` past that point), so no other send's prompt can
  fall between; a plain send gives up that wait after ten seconds, and a `--wait` send fails then.
  With `--wait` it also checks, under that lock and on the same screen capture as the input box, that Claude is not
  busy: its status line shows "esc to interrupt" exactly while it works (the state file cannot
  say: a permission prompt writes `idle` though Claude works on once it is answered, and an
  interrupt leaves `working`). After typing it is done at the first `idle` after a `working` past
  its point. Sends with `--wait` take turns under a second lock.
- While there was activity within `idle_pause` (15 minutes by default), it holds one connection to
  its own sandbox's port 8444 through the ingress, with a port token minted for that, and sends a
  request on it every 20 seconds. The sandbox stays up.
- When the session is idle, it closes that connection and detaches any terminal still attached
  (exit status 43, which `s-claude attach` reads as "idle": it says so and waits for a key without
  holding a connection). A minute later Archil pauses the sandbox. When Claude has exited, it lets
  go at once.
- The next ssh to the sandbox (any `s-claude` command on it) or request through the ingress resumes
  it, and the watcher, paused with it, carries on.

A command run with `s-claude run` or `shell` holds the sandbox up through its ssh connection for as
long as it runs. An open `shell` left alone keeps it up too, until its 24-hour cap.

## Waking from the Claude app

The Claude app never talks to a session's sandbox. Claude's Remote Control worker in the sandbox
holds an event stream open with Anthropic (`GET /v1/code/sessions/<id>/worker/events/stream`),
which brings what the app sends, and sends a heartbeat every 20 seconds. Both go through the
keeper's proxy, with the worker's own credential (a JWT for that one Remote Control session,
valid about 13 hours), which the proxy forwards unchanged. When the sandbox pauses, both stop;
about three minutes later the app says it cannot reach the computer. It still queues messages,
and Claude gets them once the sandbox wakes.

So the keeper stands in while a session is paused:

1. When the watcher lets the sandbox pause because it is idle (not because Claude exited), it
   first tells the keeper's proxy (`POST /standby`, through the ingress with the session's
   keeper token) how to wake the sandbox: the sandbox's own ingress name and the port token that
   reaches only its watcher. Each relay CONNECT names its session (`X-S-Claude-Session`, the
   same ingress name), so the proxy knows whose event stream and heartbeat are whose. The
   request stands until the watcher takes it back (`POST /unarm`, which also ends a standby
   already running) or s-claude says the session is going; the pause may come much later than
   the request, and every pause while it stands gets a standby. The watcher wants the keeper
   armed exactly while the session is idle with Claude running, and each round it sends what it
   wants until the keeper has said yes: a request that failed, or whose answer was lost, is sent
   again every ten seconds (a refusal is not repeated), and a watcher that starts takes back whatever an earlier run
   may have left. A request from an older watcher, which never takes it back, lapses after ten
   minutes.
2. When that session's event stream then drops (the pause cuts it), the proxy waits 10 seconds
   (a dropped stream that comes straight back is a network blip), then opens the event stream
   itself with the session's headers and repeats the session's last heartbeat every 20 seconds.
   Anthropic closes an event stream every few minutes; the proxy reopens it. The app keeps
   showing the session connected.
3. The proxy reads only the kind of each event and never acknowledges one, so Anthropic delivers
   again whatever comes once Claude is back. On the first event (the app opening the session,
   the owner looking at it, a message) it sends `GET /wake` to the sandbox's watcher through the
   ingress. That request resumes the sandbox (about a second), and the watcher counts it as
   activity, so the session stays up for `idle_pause`. Opening a session in the app is an event,
   so the sandbox is usually awake before the message is typed. Later events wake again at most
   once a minute and three times in all; the three minutes the session has to come back count
   from the first wake.
4. Claude, resumed, opens its own event stream and gets what was sent. The proxy steps back.

While any session is on standby, the keeper holds itself up the way a session's watcher does: a
connection to its own port through the ingress, with the token from the standby request. A
standby ends, and the app shows the session offline again, when:

- the session's credential is within a minute of expiring, or the standby has lasted 24 hours (a
  credential already that close to expiring starts no standby);
- Anthropic answers a heartbeat or the event stream with anything but success, a heartbeat gets
  no answer in 30 seconds three times running, or the stream fails three times running;
- the wake is refused (the token was revoked), or the session does not open its stream within
  three minutes of the first wake;
- the ingress refuses the keeper's hold on itself with that session's token (it was revoked);
- `s-claude rm` or `archive` tells the keeper the session is going (`POST /forget`).

At most 64 standbys run at once. A paused session can still be woken from your machine
(`s-claude wake NAME`, `attach`, `send`). Standby lives in the proxy's memory: if the keeper
restarts, the app shows its sessions offline until something wakes them. If the keeper pauses
anyway (Archil pauses any sandbox that has run 24 hours without a break), its standbys freeze
with it; the next request that wakes the keeper resumes them, or ends those whose time has
passed.

## The login

A subscription login rotates on every refresh, and the previous access token stops working at once.
If two sandboxes refreshed the same login, one would revoke the other's. So one place refreshes it,
and everything else borrows it per request.

- **Four hosts, exactly.** The proxy accepts CONNECT only to `api.anthropic.com`,
  `mcp-proxy.anthropic.com`, `platform.claude.com` and `console.anthropic.com`, on port 443, so a
  port token is not a way to reach anything else, and no other name costs the keeper a certificate.
  Each request must name the host its CONNECT was for in `Host` and use a plain path; anything else
  is refused (400). It logs method, host, path and status, never a header value or a body.
- **The proxy swaps one exact header, for the API hosts only.** A request to `api.anthropic.com` or
  `mcp-proxy.anthropic.com` whose `Authorization` is the placeholder bearer is sent upstream with the
  real access token, read from the login file for each request, so a renewal takes effect at once.
  Every other request to those hosts is passed through unchanged: Remote Control's worker endpoints
  carry their own session token, and some calls carry none. A WebSocket upgrade goes upstream the
  same way and becomes a pipe only once upstream has agreed; no other upgrade is accepted.
- **Only the keeper refreshes.** Requests to the token hosts are never forwarded. Claude in a
  session refreshes with its fake refresh token when it thinks its token has expired: the proxy
  answers `POST /v1/oauth/token` (the path normalised first) itself, with the placeholder, and
  anything else there with 404. The proxy renews the real login itself, by running
  `s-claude-keeper renew` (a one-turn `claude -p` on a staging copy marked expired, which makes
  Claude refresh it the usual way; the result is checked and moved into place):
  - when a request finds less than 30 minutes left. The keeper script takes a lock and checks the
    expiry again before renewing, so a renewal started elsewhere is not repeated;
  - when Anthropic refuses a swapped token that is still the current one (revoked elsewhere), at
    most once in 10 minutes. A refusal of a token already replaced is ignored.

  One renewal runs at a time, and requests that arrive meanwhile wait for it rather than send the
  old token. After a failed renewal the next waits a minute; meanwhile requests go with the current
  token while it lasts.
- **Nothing lost mid-renewal.** The refresh revokes the old token, so the staging copy is on the
  keeper's disk (not a temporary folder): it is written in a folder of its own and renamed to
  `stage.*` only once complete and synced. Every keeper command first finishes what an earlier one
  left: a renewal in staging whose refresh token was rotated, or that has a new access token
  expiring no sooner, is adopted whole (credentials and account file) and checked. Staging it cannot
  read is set aside as `bad.*`, never deleted.
- **Sign-in.** `s-claude login` runs `claude auth login --claudeai` in the keeper over `ssh -t`: you
  open the link and paste the code. With no terminal it starts the sign-in in a tmux session in the
  keeper and prints the link, and `s-claude login --code CODE` finishes it. The sign-in happens in a
  folder of its own (`login.*`, never adopted as a renewal), takes the keeper's lock only to save
  the new login, and gives up after 30 minutes, so an abandoned sign-in holds up nothing. Afterwards
  s-claude reads the placeholder profile (`s-claude-keeper profile`) and the keeper's CA
  certificate, and caches them in `~/.local/state/s-claude/keeper.json` with the keeper's sandbox
  id; neither is secret, and a cache from another keeper is never used.
- **The placeholder is built from a list.** The profile carries `scopes`, `subscriptionType` and
  `rateLimitTier` from the real login, the account, and fake tokens. A field Claude adds to its login
  one day stays in the keeper. s-claude and `s-claude-link` both refuse a profile with any other
  field (at the top or in the login), or with anything that looks like an Anthropic token besides
  the placeholder.
- **A port token per session.** Archil's port ingress lets a request through to the keeper's port
  8443 only with a port token minted for it (`X-Archil-Token`). s-claude mints one for each session
  (and one for its watcher), keeps them in the registry, sends them into the sandbox with the
  keeper's CA and the placeholder login before every Claude start (`s-claude-link`), and revokes
  them on `rm`. If the keeper is replaced, the next start mints a token for the new one. Starts hold
  the session's lock, so two at once never mint twice.
- **How long it lasts.** Access tokens last about 8 hours and are renewed as they are used. The
  refresh token lasts about a month; if nothing used Claude for longer, `s-claude login` again.
- This machine's own Claude login is never involved, and nothing is copied between machines.

### What a session can do with the account

A session holds no Claude token, but code running in it can send requests through the relay, and
the keeper will authorise them, while that session's port token is valid. So a session can use the
account while it exists, and cannot keep anything that works after `rm`. Sessions are one trust
domain with the account: do not run untrusted code in them.

## Lifecycle

| Action | What happens |
| --- | --- |
| `new` | record `creating`, fork the template, record its id, wait for running, send the code, mint the port tokens, send the link and set the idle timeout, start tmux `claude` and wait until Claude runs, record `live`, attach. A failure leaves `creating`, which `rm` removes |
| idle | the watcher lets go after `idle_pause` (default 15m) with no activity and Claude not working; Archil pauses the sandbox a minute later |
| attach, `send`, `peek`, `run`, `wake` | resume (about 1 s). After a cold start, or if Claude had exited, send the link and start Claude again, resuming the conversation |
| Claude exits while attached | archive: save the transcript and a summary here, record `archived`, tell the keeper to forget the session, stop the sandbox. If the transcript cannot be saved, nothing changes. If the stop fails, `ls` still shows the session while its sandbox runs, and archiving it again finishes the stop |
| Claude exits otherwise | the watcher lets go and the sandbox pauses; the next command on it starts Claude again. `s-claude archive NAME` archives it |
| `resume NAME` | start an archived session's sandbox, send the link, run `claude --resume` (or, for a session archived before its first prompt, a new conversation under its id); if that fails, stop it again |
| `pull`, `fork` of an archived session | start its sandbox for the copy and stop it again |
| `fork NAME` | new sandbox from the template, copy the working tree and the conversation, `claude --resume ID --fork-session` |
| paused, the app sends something | the keeper, standing in, wakes the sandbox through its watcher's port; Claude reconnects and gets it ([Waking from the Claude app](#waking-from-the-claude-app)) |
| `rm NAME` | tell the keeper to forget the session, revoke its port tokens, stop and delete the sandbox, delete its saved transcript, drop the record; the only path that deletes |

A session that runs for 24 hours without a break pauses (each Claude start sets that cap again); the
next command resumes it.

Commands that change a session's lifecycle (`new`, `fork`, `rm`, `resume`, `archive`, starting
Claude, `send`, and the temporary start of an archived sandbox for `pull` or `fork`) hold a
per-session lock on this machine for the whole operation and reread the record once they hold it;
if the name now belongs to a different session (removed and reused meanwhile), they leave it alone.
`attach` keeps to the session it started with. Session names are lowercase letters, digits and `-`
(they are also lock file names). `new` refuses a name Archil already has, `fork` a name already in
use, and keeps the `creating` record when a fork's answer is lost (only a refusal from Archil
proves nothing was made).

## Upgrades

Sessions run the template's copies of the sandbox scripts, and the keeper runs its own. The setup
script writes the version it installed (`/etc/s-claude/installed`) as its last step, and the local
configuration records the template's. `new` and `fork` refuse a template from another version.
`s-claude setup` builds a new template when the configured one is from another version or no longer
exists in Archil, and reads the keeper's version from the keeper: an older or unfinished install is
brought up to date in place, keeping its login and CA (so existing sessions keep trusting it). The
new proxy is checked first and the old one kept: if the new service does not answer with its
version, the old one goes back and the upgrade fails.

## Invariants

- **I1.** The keeper is the only place the login's tokens are stored, and its proxy the only place
  they are used or refreshed. Session sandboxes hold only placeholders, cannot reach the token hosts
  directly (egress policy), and the proxy never forwards to them.
- **I2.** This machine's Claude login is never copied anywhere, and this machine holds no Claude
  token.
- **I3.** Every session s-claude made is in the registry until `rm`: the record is written before
  the fork. `rm` of a record without a sandbox id deletes a sandbox by that name only if it carries
  the session's label.
- **I4.** Only `rm` deletes a session sandbox, and it revokes the session's port tokens.
- **I5.** s-claude never sshes to a paused sandbox it does not mean to wake: the Archil ssh proxy
  resumes any sandbox it connects to, so callers check its status first.

## Failure states

- **The watcher is not running** (it crashed): the sandbox pauses a minute after its last
  connection, even while Claude works. The next command on the session resumes it; the next Claude
  start starts the watcher again.
- **Archil's list fails:** `s-claude ls` shows each sandbox's state as `unknown` and exits non-zero.
- **Keeper not signed in, or its refresh token expired:** the proxy answers 401 with "run `s-claude
  login`", which Claude shows.
- **Renewal fails:** the proxy logs it and keeps sending the current token while it lasts; a minute
  later a request that finds it due tries again.
- **Keeper replaced or deleted:** the ingress refuses the old port tokens (401) and Claude reports a
  connection error. A new keeper has a new CA, which a running Claude does not trust, so the session
  needs a new Claude: `s-claude archive NAME` then `s-claude resume NAME` mints a token for the new
  keeper and starts Claude again on the same conversation (a cold start does the same). A new
  keeper needs `s-claude login`.
- **A sandbox paused mid-request:** the request fails on resume and Claude retries.
- **The keeper cannot be told a session is going** (`rm`, `archive`): s-claude says so. A standby
  for a removed session ends at the next wake, which Archil refuses (the token is revoked); for an
  archived one, a wake starts nothing that stays up (Claude is not running, so the watcher lets
  go) and the standby ends three minutes later.
- **The keeper restarts while sessions are on standby:** the app shows them offline; messages
  queue at Anthropic until something wakes the session. A keeper that pauses freezes its standbys
  instead, and the app shows those sessions offline until the keeper is woken.
