// s-claude-watch: keeps this session's sandbox running while it is in use, and lets Archil pause it
// when it is not. Nothing on the user's machine has to run for that.
//
// Archil pauses a sandbox that has had no inbound connection for its idle timeout (a minute).
// Claude's own traffic goes out, so it does not count. While someone typed, a hook ran or Claude
// drew within the idle pause (15 minutes by default; a working Claude draws every second), this
// holds a connection to the sandbox's own port through Archil's port ingress (a port token minted
// for it), so the sandbox stays up. Once the session is idle it lets go and detaches any tmux client still attached (its
// ssh would otherwise count as a connection); a minute later Archil pauses the sandbox. The next
// ssh or ingress request resumes it. When Claude has exited it lets go at once.
//
// When it lets go because the session is idle (not because Claude exited), it first tells the
// keeper's proxy how to wake this sandbox (POST /standby: this sandbox's ingress name and the
// port token that reaches only this watcher), and takes that back (POST /unarm) when the session
// is in use again or Claude exits. While it stands, the keeper stands in for Claude's Remote
// Control connection whenever the sandbox is paused and, when the Claude app sends something,
// wakes it with GET /wake here, which counts as activity: the session stays up for the idle pause.
import { execFile } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import https from "node:https";

const ENV = process.env;
const PORT = Number(ENV.S_CLAUDE_WATCH_PORT ?? 8444);
const LINK = ENV.S_CLAUDE_LINK ?? "/etc/s-claude/link.json";
const EVERY = Number(ENV.S_CLAUDE_WATCH_EVERY_MS ?? 10 * 1000);
const PING = Number(ENV.S_CLAUDE_HOLD_PING_MS ?? 20 * 1000);
// A failed keeper request is sent again after this: well inside the minute before a sandbox with
// no hold pauses, so a /standby that failed once still gets there.
const RETRY = Number(ENV.S_CLAUDE_WATCH_RETRY_MS ?? 10 * 1000);
const INGRESS_PORT = Number(ENV.S_CLAUDE_INGRESS_PORT ?? 443);
const PROBE = ENV.S_CLAUDE_WATCH_PROBE ?? `s=$(cat /run/s-claude/state 2>/dev/null); echo "state \${s:-none 0}"
if tmux has-session -t claude 2>/dev/null; then echo claude yes; else echo claude no; fi
tmux list-clients -F 'act #{client_activity}' 2>/dev/null
tmux display -p -t claude 'act #{window_activity}' 2>/dev/null
echo "now $(date +%s)"`;
// Detaching ends the client with exit status 43, which tells s-claude attach the session went idle.
const DETACH = ENV.S_CLAUDE_WATCH_DETACH ?? "tmux detach-client -s claude -E 'exit 43' 2>/dev/null; true";

const log = (...a) => console.log(new Date().toISOString().slice(0, 19), ...a);

// parse reads PROBE's output.
export function parse(out) {
  const p = { state: "", stateAt: 0, claude: false, activity: 0, now: 0 };
  for (const line of String(out).split("\n")) {
    const f = line.trim().split(/\s+/);
    if (f.length < 2) continue;
    const n = Number(f[1]);
    if (f[0] === "state") {
      p.state = f[1];
      p.stateAt = Number(f[2]) || 0;
    } else if (f[0] === "claude") p.claude = f[1] === "yes";
    else if (f[0] === "act" && Number.isFinite(n) && n > p.activity) p.activity = n;
    else if (f[0] === "now") p.now = Number.isFinite(n) ? n : 0;
  }
  p.activity = Math.max(p.activity, p.stateAt);
  return p;
}

// inUse: Claude is running and its session was active within idle seconds: keys from a client,
// a hook, or output in Claude's window. While Claude works its window changes every second (its
// timer), so a "working" state alone never holds the sandbox: after an interrupt, when no Stop
// hook runs, the window goes still and the session counts as idle.
export function inUse(p, idle) {
  if (!p.now || !p.claude) return false;
  return p.activity > 0 && p.now - p.activity < idle;
}

function readLink() {
  try {
    const l = JSON.parse(fs.readFileSync(LINK, "utf8"));
    if (typeof l?.hold?.hostname === "string" && typeof l?.hold?.token === "string") {
      const keeper = typeof l.hostname === "string" && typeof l.token === "string" ? { hostname: l.hostname, token: l.token } : null;
      return { hostname: l.hold.hostname, token: l.hold.token, idle: Number(l.idle) > 0 ? Number(l.idle) : 900, keeper };
    }
  } catch {}
  return null;
}

const sh = (cmd) => new Promise((ok) => execFile("sh", ["-c", cmd], { timeout: 20 * 1000 }, (e, out) => ok(e ? "" : String(out))));

// ---- the held connection --------------------------------------------------------------------

let agent = null; // while holding: a keep-alive agent with the one held connection
let lastPing = 0;

function ping(link) {
  lastPing = Date.now();
  const req = https.request({
    host: link.hostname, port: INGRESS_PORT, servername: link.hostname, path: "/hold", method: "GET", agent,
    headers: { "x-archil-token": link.token },
  }, (res) => {
    res.resume();
    if (res.statusCode !== 204) log("the hold was answered", res.statusCode);
  });
  req.on("error", (e) => {
    log("the hold dropped:", e.code ?? e.message);
    agent?.destroy();
    agent = holding ? new https.Agent({ keepAlive: true, maxSockets: 1 }) : null;
    lastPing = 0; // try again on the next round
  });
  req.end();
}

// tell sends the keeper's proxy one standby request and returns whether the keeper agreed (204):
// POST /standby says this sandbox is about to pause and how to wake it (this sandbox's ingress
// name and the port token that reaches only this watcher); POST /unarm takes that back and ends
// any standby already running for it. It returns "yes" (204), "refused" (a 4xx: the keeper
// understood and said no, as an older keeper does to /unarm) or "failed".
function tell(link, path) {
  const body = JSON.stringify(path === "/standby"
    ? { wake: { hostname: link.hostname, token: link.token }, keeper: link.keeper, unarms: true }
    : { wake: { hostname: link.hostname } });
  return new Promise((resolve) => {
    // Settled exactly once, however the request ends: an answer read to its end, an error, a
    // connection closed halfway, or the deadline.
    let settled = false;
    const done = (answer, why) => {
      if (settled) return;
      settled = true;
      clearTimeout(deadline);
      if (why) log(`could not reach the keeper for ${path}:`, why);
      resolve(answer);
    };
    const req = https.request({
      host: link.keeper.hostname, port: INGRESS_PORT, servername: link.keeper.hostname, path, method: "POST",
      headers: { "x-archil-token": link.keeper.token, "content-type": "application/json", "content-length": Buffer.byteLength(body) },
    }, (res) => {
      res.resume();
      res.on("end", () => {
        if (res.statusCode !== 204) log(`the keeper answered ${res.statusCode} to ${path}`);
        else log(path === "/standby" ? "the keeper will stand in while paused" : "the keeper will not stand in");
        done(res.statusCode === 204 ? "yes" : res.statusCode >= 400 && res.statusCode < 500 ? "refused" : "failed");
      });
    });
    const deadline = setTimeout(() => req.destroy(new Error("timed out")), 30 * 1000);
    req.on("error", (e) => done("failed", e.code ?? e.message));
    req.on("close", () => done("failed", "the connection closed before the answer ended"));
    req.end(body);
  });
}

// What the keeper holds for this sandbox: "armed", "unarmed", or "unknown" (a request whose answer
// was lost, or a fresh start: an earlier run may have armed it). Each round the watcher says what
// it wants until the keeper has agreed, so a lost message is sent again rather than left wrong.
// After a failure the same request is sent again after RETRY; after a refusal, not until the
// watcher wants something else.
let keeperHolds = "unknown";
let failed = { want: "", at: 0, refused: false };
async function reconcile(link, want) {
  if (!link?.keeper || keeperHolds === want) return;
  if (failed.want === want && (failed.refused || Date.now() - failed.at < RETRY)) return;
  keeperHolds = "unknown";
  const answer = await tell(link, want === "armed" ? "/standby" : "/unarm");
  if (answer === "yes") {
    keeperHolds = want;
    failed = { want: "", at: 0, refused: false };
  } else {
    failed = { want, at: Date.now(), refused: answer === "refused" };
  }
}

let holding = false;
let wokenAt = 0; // when the keeper last woke this sandbox (the Claude app sent something)
const started = Math.floor(Date.now() / 1000);

async function probe() {
  const p = parse(await sh(PROBE));
  p.activity = Math.max(p.activity, started, wokenAt); // a fresh start or a wake counts as activity
  return p;
}

function hold(link) {
  holding = true;
  agent = new https.Agent({ keepAlive: true, maxSockets: 1 });
  log("in use: holding the sandbox up");
  ping(link);
}

async function round() {
  const link = readLink();
  let p = await probe();
  let want = !!link && inUse(p, link.idle);
  if (!want && holding) {
    holding = false;
    agent?.destroy();
    agent = null;
    log(p.claude ? `idle for ${p.now - p.activity}s: letting the sandbox pause` : "Claude has exited: letting the sandbox pause");
    if (p.claude && link) {
      await reconcile(link, "armed");
      // The hand-off can take a while: if the session was used meanwhile, hold it again.
      p = await probe();
      want = inUse(p, link.idle);
    }
    if (want) {
      log("in use again: leaving attached clients");
    } else {
      await sh(DETACH);
      log("attached clients detached");
    }
  }
  if (want && !holding) hold(link);
  else if (want && Date.now() - lastPing >= PING) ping(link);
  // The keeper stands by for this sandbox only while it is idle with Claude running.
  if (link) await reconcile(link, !want && p.claude ? "armed" : "unarmed");
}

const server = http.createServer((req, res) => {
  req.resume();
  if (req.url === "/wake") {
    wokenAt = Math.floor(Date.now() / 1000);
    log("woken by the keeper: the Claude app sent something");
    tick();
  }
  res.writeHead(204).end();
});
// Keep the held connection open between pings (Node closes an idle one after 5 s by default).
server.keepAliveTimeout = Math.max(65_000, 3 * PING);
server.headersTimeout = server.keepAliveTimeout + 5_000;
server.listen(PORT, ENV.S_CLAUDE_WATCH_HOST ?? "0.0.0.0", () => log("watching; listening on", `${server.address().address}:${server.address().port}`));

// A timer, not a sleep loop: after a pause and resume the next round simply runs late. A round
// still under way when the next is due lets that one go.
let busy = false;
let again = false; // a tick came during a round: run another right after
const tick = () => {
  if (busy) {
    again = true;
    return;
  }
  busy = true;
  round().catch((e) => log("round failed:", e.message)).finally(() => {
    busy = false;
    if (again) {
      again = false;
      tick();
    }
  });
};
setInterval(tick, EVERY);
tick();
