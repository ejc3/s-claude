# s-claude

Claude Code in [Archil](https://archil.com) cloud sandboxes: one sandbox per session, paused when it
is idle (so an idle session costs only storage), each one in the Claude app through Remote Control.

```sh
cd ~/proj && s-claude new      # copy the repo into a new sandbox and attach this terminal
s-claude ls                    # sessions and their sandbox state
s-claude pull sc-proj-1a2b     # fetch the sandbox's branch here as s-claude/sc-proj-1a2b
```

Claude Code can drive it too (see [skill/SKILL.md](skill/SKILL.md)): `s-claude new --detach`, then
`send`, `peek`, `run` and `pull`.

## How the login works

You sign in to Claude once. That login lives only in one sandbox, the **keeper**, which runs a small
proxy. Session sandboxes hold a placeholder login. Their requests to Anthropic go through the keeper,
which puts in the real token, and only the keeper renews it. The keeper pauses a minute after its last
request, and Archil wakes it on the next one. Your machine holds no Claude credential and does not
need to stay on. The details, and why it is safe: [docs/design.md](docs/design.md).

## Install

You need:

- **An Archil account on the Developer plan or above.** The free plan ends sandbox sessions after 30
  minutes and has no egress policies, which s-claude uses.
- **On this machine (Linux or macOS):** Go 1.22 or later, `git`, `ssh` and `ssh-keygen` (OpenSSH),
  `bash` and `tar`, and Node.js 22.19 or later with `npm` for the Archil CLI.
- **The Archil CLI:** `npm install -g archil`. If that fails with `EACCES` (npm's global folder
  belongs to root), install it in your home instead: `npm install -g --prefix ~/.local archil`, with
  `~/.local/bin` on your PATH. It provides `archil sandbox ssh-proxy`, which s-claude uses to reach
  sandboxes. s-claude finds it by itself: it tries `archil-cloud`, then `archil`, and takes the
  first whose `sandbox --help` lists `ssh-proxy`, so Archil's filesystem client (also called
  `archil`, at `/usr/bin/archil`) is skipped. Only if that client comes first on your PATH, link
  this one as `archil-cloud` or set `S_CLAUDE_ARCHIL_CLI` to its path. To check:
  `archil sandbox --help | grep ssh-proxy`.
- **A Claude subscription** (Pro or Max) to sign in with.

Put `~/.local/bin` on your PATH first (s-claude is linked there, and so is the Archil CLI if you
installed it with `--prefix ~/.local`). Then:

```sh
git clone https://github.com/ejc3/s-claude && cd s-claude
go build -o bin/s-claude ./cmd/s-claude
mkdir -p ~/.local/bin && ln -sf "$PWD/bin/s-claude" ~/.local/bin/s-claude

# Your Archil key: either sign in through the browser...
archil login
# ...or, with no browser, make a key in the Archil console and export both:
#   export ARCHIL_API_KEY=...  ARCHIL_REGION=aws-us-east-1

s-claude setup     # builds the session template and the keeper sandbox (a minute or a few)
s-claude login     # sign in to Claude once: open the link, sign in, paste the code back
```

`s-claude login` notices when it has no terminal (from a script or an agent): it prints the link
and exits. The link is short (`https://claude.ai/oauth/authorize?z-…`). Finish with
`s-claude login --code 'CODE'`, with the code from the page in quotes: it contains a `#`, which an
unquoted shell argument would cut off as a comment. `s-claude login --status` says whether the
keeper is signed in.

From a script or an agent, start a session without attaching and talk to it:

```sh
name=$(s-claude new --detach)          # prints only the name on stdout; progress goes to stderr
s-claude send --wait "$name" "reply with the word pong"   # waits for Claude, prints its screen's end
s-claude peek "$name" -n 60            # the last 60 lines of its screen, at any time
```

`send` waits for Claude's prompt before typing, so it is safe right after `new`.

To let Claude Code on this machine use s-claude, link the skill:
`mkdir -p ~/.claude/skills && ln -sf "$PWD/skill" ~/.claude/skills/s-claude`.

## Using it

- `s-claude new [FOLDER]` copies FOLDER (default `.`) into a new sandbox, starts Claude there and
  attaches this terminal to it. For a git repository it copies the current commit with its history,
  the working tree's changes and untracked files that are not ignored. No git credentials go with
  it.
- Detach with tmux's prefix, then `d` (Claude keeps running); `s-claude attach NAME` comes back.
  Every session also appears in the Claude app (desktop, web and phone) under its name. While a
  session is paused the keeper stands in for it, so the app still shows it connected, and opening
  it or sending a message wakes the sandbox in about a second
  ([docs/design.md](docs/design.md#waking-from-the-claude-app)).
- A session pauses on its own once Claude is not working and nobody has typed in it for 15 minutes
  (`idle_pause` in `~/.config/s-claude/config.json`). Attaching, `send`, `peek` or `run` resumes it
  in about a second. Nothing runs on your machine for this: each sandbox keeps itself up while it is
  in use ([docs/design.md](docs/design.md#pausing-without-a-daemon)).
- When Claude exits while you are attached, the session is archived: its transcript is saved here
  and the sandbox stopped. `s-claude resume NAME` brings it back. `s-claude archive NAME` archives a
  session yourself.
- `s-claude rm NAME` deletes the sandbox and forgets the session.

Run `s-claude help` for every command.

## Costs

- A running session sandbox (2 vCPU, 4 GiB by default) is billed by Archil while it runs. A paused
  one costs only its storage. The keeper (1 vCPU, 1 GiB) runs while sessions talk to Anthropic and
  while any paused session is on standby for the app: up to 24 hours after it paused, less if its
  Remote Control credential expires first (about 13 hours after Claude started).
- An open `s-claude shell` keeps its sandbox running until you close it.
- Every session uses the one Claude login, so they all count against that subscription's usage
  limits.

## Limitations

- **One Claude account.** The keeper holds one login, and every session uses it. There is no way
  to give one session another account.
- **Trust.** Code running in a session can use your Claude account through the keeper while the
  session exists, and Claude runs in auto permission mode. Do not run untrusted code in a session.
  Sandboxes can reach the whole internet except Claude's sign-in hosts, which are blocked so no
  sandbox can renew or replace the login.
- **No git credentials in sandboxes.** Claude commits there; you fetch the work with
  `s-claude pull NAME` and push it yourself. Code goes to and from a sandbox through your machine
  (`new`, `fork`, `pull`).
- **Pausing freezes everything.** A paused sandbox's processes stop: a server Claude started there
  is unreachable until the sandbox resumes. A sandbox that runs 24 hours without a break pauses
  (Archil's limit); the next command resumes it.
- **Nothing runs on a schedule.** Archil has no cron, and s-claude runs no daemon on your machine.
  A paused session wakes only when you use it (any command) or when the Claude app sends it
  something while the keeper stands in for it.
- **The Claude app and paused sessions.** While a session is paused, the keeper keeps it showing
  as connected in the app for at most 24 hours, and only until its Remote Control credential
  expires (about 13 hours after Claude started). After that, or if the keeper restarts, the app
  shows it offline: messages sent then wait at Anthropic until you wake the session from your
  machine. The stand-in covers a session that paused on its own: one you pause with
  `s-claude pause` within `idle_pause` of its last use shows offline in the app until you use it
  again. This stand-in follows Remote Control's protocol as observed, which Anthropic does not
  document; a change on their side can break it (sessions then just show offline while paused).
- **Sign-in needs a person.** `s-claude login` needs you to open a link and paste a code back. A
  login's refresh token lasts about a month: if nothing used Claude for that long, sign in again.
  The keeper renews the login whenever it is within 30 minutes of expiring.
- **`send --wait`** relies on Claude's hooks to know when it took the prompt and when it is done.
  A slash command Claude runs itself, without a model turn (such as `/model`), may run no hook:
  then `--wait` fails after ten seconds, having typed it. Send those without `--wait` and check
  with `peek`. Sessions made before `--wait` existed refuse it.
- **Your machine:** Linux or macOS. The tests need GNU tools; see below.

## Removing it

1. `s-claude ls --all` (archived sessions too), then `s-claude rm NAME` for each. This deletes its
   sandbox and revokes its port tokens.
2. Delete the keeper and the template, which hold the Claude login and the session image. Their
   names are `keeper` (by default `s-claude-keeper`) and `template` in
   `~/.config/s-claude/config.json`: `archil sandbox stop KEEPER` (Archil deletes only a stopped
   sandbox), `archil sandbox delete KEEPER`, then `archil sandbox delete TEMPLATE`, adding
   `--profile P` to each if the file sets `archil_profile`.
   (`s-claude setup` deletes a template it replaces, unless a session was made from it;
   `archil sandbox list` shows any left over.)
3. Delete the local files: `~/.config/s-claude` (settings and the ssh config for sandboxes),
   `~/.local/state/s-claude` (the session list) and `~/.local/bin/s-claude`.

## Tests

`go vet ./... && go test ./...` runs everything that needs no Archil account. It needs `node`,
`openssl`, `jq`, `bash` 4 or later and the GNU tools `flock`, `timeout` and `sync` (standard on
Linux; on macOS, `brew install bash coreutils flock` and put them first on PATH). A test fails,
rather than skips, when one is missing. The end-to-end checks in [docs/testing.md](docs/testing.md)
need an Archil account and a Claude login.

## License

MIT; see [LICENSE](LICENSE).
