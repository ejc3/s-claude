// s-claude-proxy: runs in the keeper sandbox, the only place the Claude login lives.
//
// Session sandboxes reach it through Archil's port ingress (a per-session port token) and send it
// HTTP CONNECTs for Anthropic's hosts. It terminates their TLS with a certificate from its own CA,
// which only the sessions' Claude trusts. Requests to the API hosts are forwarded upstream, and one
// that carries the sessions' placeholder token is sent with the real one instead. Requests to the
// token hosts are answered here and never forwarded: only this proxy renews the login.
//
// While a session's sandbox is paused, the proxy stands in for its Remote Control connection (see
// "standby" below), so the Claude app still shows it connected, and wakes it when the app sends
// something.
//
// Logs say method, host, path and status. Never a header value or a body.
import { execFile } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import https from "node:https";
import tls from "node:tls";

const PLACEHOLDER = "sk-ant-oat01-s-claude-placeholder";
const ENV = process.env;
const PORT = Number(ENV.S_CLAUDE_PROXY_PORT ?? 8443);
const HOST = ENV.S_CLAUDE_PROXY_HOST ?? "0.0.0.0";
const DIR = ENV.S_CLAUDE_PROXY_DIR ?? "/etc/s-claude/keeper"; // ca.pem, ca.key, leaf certs
const LOGIN = ENV.S_CLAUDE_LOGIN ?? "/root/.s-claude-login/.credentials.json";
const RENEW = (ENV.S_CLAUDE_RENEW ?? "/usr/local/bin/s-claude-keeper").split(" ");
const RENEW_BEFORE = Number(ENV.S_CLAUDE_RENEW_BEFORE_MS ?? 30 * 60 * 1000);
const FORCED_EVERY = Number(ENV.S_CLAUDE_FORCED_RENEW_MS ?? 10 * 60 * 1000);
const RETRY_AFTER = Number(ENV.S_CLAUDE_RENEW_RETRY_MS ?? 60 * 1000);
// Tests send every upstream connection to one local server: "host:port".
const UPSTREAM = ENV.S_CLAUDE_UPSTREAM;
const INGRESS_PORT = Number(ENV.S_CLAUDE_INGRESS_PORT ?? 443); // tests use a local one
const INGRESS_HOST = ENV.S_CLAUDE_INGRESS_HOST; // tests: where every ingress name connects
// Archil's port ingress names: the only hosts a wake or the keeper's own hold goes to.
const INGRESS_SUFFIX = ENV.S_CLAUDE_INGRESS_SUFFIX ?? ".archil.app";
const BEAT = Number(ENV.S_CLAUDE_STANDBY_BEAT_MS ?? 20 * 1000);
const GRACE = Number(ENV.S_CLAUDE_STANDBY_GRACE_MS ?? 10 * 1000);
const STANDBY_MAX = Number(ENV.S_CLAUDE_STANDBY_MAX_MS ?? 24 * 3600 * 1000);
const WAKE_WAIT = Number(ENV.S_CLAUDE_STANDBY_WAKE_WAIT_MS ?? 3 * 60 * 1000);
const MAX_STANDBYS = 64;

// The hosts Claude uses with its login. The token goes only to the API hosts; the token hosts are
// answered here. Anything else is refused, so a port token is not a way to anywhere else.
const API_HOSTS = new Set(["api.anthropic.com", "mcp-proxy.anthropic.com"]);
const TOKEN_HOSTS = new Set(["platform.claude.com", "console.anthropic.com"]);

const log = (...a) => console.log(new Date().toISOString().slice(0, 19), ...a);

// ---- the login ------------------------------------------------------------------------------

function readLogin() {
  try {
    const o = JSON.parse(fs.readFileSync(LOGIN, "utf8")).claudeAiOauth;
    if (typeof o?.accessToken === "string" && o.accessToken && typeof o.expiresAt === "number") return o;
  } catch {}
  return null;
}

let renewing = null; // the renewal under way, if any: every request waits for it
let lastFailed = 0; // when the last renewal failed: the next waits RETRY_AFTER
let lastForced = 0;

// renew runs the keeper script (it locks, so a manual `s-claude renew` and this never overlap).
// due: renew only if the token is still due once the lock is held.
function renew(why, due) {
  if (renewing) return renewing;
  const args = due ? [...RENEW.slice(1), "renew-if-due", String(Math.floor(RENEW_BEFORE / 1000))] : [...RENEW.slice(1), "renew"];
  log("renewing the login:", why);
  renewing = new Promise((resolve) => {
    execFile(RENEW[0], args, { timeout: 5 * 60 * 1000, killSignal: "SIGKILL" }, (err, stdout, stderr) => {
      if (err) {
        lastFailed = Date.now();
        log("renewal failed:", String(stderr).trim().split("\n").pop()?.slice(0, 200) || err.code || err.message);
      } else {
        lastFailed = 0;
        log("renewal done:", String(stdout).trim().split("\n").pop());
      }
      renewing = null;
      resolve();
    });
  });
  return renewing;
}

// current returns the login to send, renewing first when it is about to expire. A request takes
// part in at most one renewal, and after a failed one the next waits RETRY_AFTER: meanwhile the
// current token is used while it lasts.
async function current() {
  if (renewing) await renewing;
  let o = readLogin();
  if (o && o.expiresAt - Date.now() < RENEW_BEFORE && Date.now() - lastFailed > RETRY_AFTER) {
    await renew("it expires soon", true);
    o = readLogin();
  }
  if (!o || o.expiresAt <= Date.now()) return null;
  return o;
}

// ---- answers made here ----------------------------------------------------------------------

function reply(res, code, body) {
  res.writeHead(code, { "content-type": "application/json", "content-length": Buffer.byteLength(body) });
  res.end(body);
}

const errorBody = (type, message) => JSON.stringify({ type: "error", error: { type, message } });

// Claude refreshes with its placeholder refresh token when it thinks its token expired. It never
// holds a real one, so it gets the placeholder back. Only this proxy renews the real login.
function answerRefresh(res) {
  reply(res, 200, JSON.stringify({
    token_type: "Bearer",
    access_token: PLACEHOLDER,
    refresh_token: "s-claude-placeholder",
    expires_in: 365 * 24 * 3600,
    scope: "user:file_upload user:inference user:mcp_servers user:plugins user:privacy_consents:write user:profile user:sessions:claude_code",
  }));
}

const notSignedIn = errorBody("authentication_error", "The s-claude keeper has no working Claude login: run `s-claude login` on your machine.");

// ---- forwarding -----------------------------------------------------------------------------

function upstreamTarget(host) {
  if (!UPSTREAM) return { host, port: 443 };
  const [h, p] = UPSTREAM.split(":");
  return { host: h, port: Number(p) };
}

// pathOf is the request's path, normalised (".." and "." resolved, slashes collapsed, percent
// escapes of unreserved characters decoded), or null if the request target is not a plain path.
function pathOf(url) {
  if (typeof url !== "string" || !url.startsWith("/")) return null;
  try {
    return new URL(url.replace(/\/{2,}/g, "/"), "https://x").pathname.replace(/%([0-9a-f]{2})/gi, (m, h) => {
      const c = String.fromCharCode(parseInt(h, 16));
      return /[A-Za-z0-9._~-]/.test(c) ? c : m;
    });
  } catch {
    return null;
  }
}

// sameHost: the Host header names the host the CONNECT was for.
function sameHost(req, host) {
  const h = String(req.headers.host ?? "").toLowerCase();
  return h === host || h === `${host}:443`;
}

// swap returns the headers to send upstream, with the real token in place of the placeholder,
// and which token went (to tell, on a 401, whether it is still the current one).
async function swap(headers) {
  const out = { ...headers };
  if (out.authorization !== `Bearer ${PLACEHOLDER}`) return { headers: out, used: null };
  const o = await current();
  if (!o) return null;
  out.authorization = `Bearer ${o.accessToken}`;
  return { headers: out, used: o.accessToken };
}

// refused: Anthropic answered 401 to a swapped token. If that token is still the current one it
// was revoked elsewhere: renew (at most once per FORCED_EVERY). Claude retries after its own
// refresh, which is answered here, and the retry gets the new token.
function refused(used) {
  if (readLogin()?.accessToken !== used || Date.now() - lastForced < FORCED_EVERY) return;
  lastForced = Date.now();
  renew("Anthropic refused the token", false);
}

function forward(host, req, res) {
  const path = pathOf(req.url);
  if (path === null || !sameHost(req, host)) {
    req.resume();
    log(req.method, host, "-", 400, "not a plain request for this host");
    return reply(res, 400, errorBody("invalid_request_error", "s-claude keeper: request target or Host does not match"));
  }
  if (path === "/v1/oauth/token" || TOKEN_HOSTS.has(host)) {
    req.resume();
    if (req.method === "POST" && path === "/v1/oauth/token") {
      log("POST", host, path, 200, "refresh answered with the placeholder");
      return answerRefresh(res);
    }
    log(req.method, host, path, 404, "not forwarded from a session");
    return reply(res, 404, errorBody("not_found_error", "s-claude keeper: not available from a session"));
  }
  // The session may go away at any point, also while a renewal is under way (Claude was
  // interrupted, or its sandbox paused): then nothing is sent upstream, or what was is cancelled,
  // so Anthropic stops generating.
  let up = null;
  let gone = false;
  res.on("close", () => {
    if (res.writableFinished) return;
    gone = true;
    up?.destroy();
  });
  swap(req.headers).then((s) => {
    if (gone) return req.resume();
    if (!s) {
      req.resume();
      log(req.method, host, path, 401, "no login");
      return reply(res, 401, notSignedIn);
    }
    const t = upstreamTarget(host);
    const session = req.socket.sClaudeSession ?? "";
    if (host === "api.anthropic.com" && req.method === "POST" && BEAT_RE.test(path)) sessionBeat(BEAT_RE.exec(path)[1], session, req);
    up = https.request({ host: t.host, port: t.port, servername: host, method: req.method, path: req.url, headers: s.headers }, (ur) => {
      log(req.method, host, path, ur.statusCode, s.used ? "swapped" : "as sent");
      if (ur.statusCode === 401 && s.used) refused(s.used);
      if (host === "api.anthropic.com" && req.method === "GET" && ur.statusCode === 200 && STREAM_RE.test(path)) {
        sessionStream(STREAM_RE.exec(path)[1], session, req, res);
      }
      res.writeHead(ur.statusCode, ur.rawHeaders);
      ur.pipe(res);
    });
    up.on("error", (e) => {
      log(req.method, host, path, "upstream error", e.code);
      if (!res.headersSent) reply(res, 502, errorBody("api_error", "s-claude keeper: upstream error"));
      else res.destroy();
    });
    req.pipe(up);
  }).catch((e) => {
    log(req.method, host, path, 500, e.message);
    if (!res.headersSent) reply(res, 500, errorBody("api_error", "s-claude keeper: internal error"));
  });
}

// A WebSocket upgrade to an API host goes upstream the same way, and becomes a raw pipe only once
// upstream has agreed (101). Anything else that asks to upgrade is refused.
function upgrade(host, req, sock, head) {
  sock.on("error", () => {});
  const path = pathOf(req.url);
  const ws = String(req.headers.upgrade ?? "").toLowerCase() === "websocket";
  if (!ws || req.method !== "GET" || path === null || !sameHost(req, host) || !API_HOSTS.has(host)) {
    log("UPGRADE", host, path ?? "-", 400, "refused");
    return sock.end("HTTP/1.1 400 Bad Request\r\ncontent-length: 0\r\n\r\n");
  }
  swap(req.headers).then((s) => {
    if (!s) return sock.end("HTTP/1.1 401 Unauthorized\r\ncontent-length: 0\r\n\r\n");
    const t = upstreamTarget(host);
    const up = https.request({ host: t.host, port: t.port, servername: host, method: "GET", path: req.url, headers: s.headers });
    up.on("upgrade", (ur, usock, uhead) => {
      log("UPGRADE", host, path, 101, s.used ? "swapped" : "as sent");
      let h = `HTTP/1.1 101 ${ur.statusMessage}\r\n`;
      for (let i = 0; i < ur.rawHeaders.length; i += 2) h += `${ur.rawHeaders[i]}: ${ur.rawHeaders[i + 1]}\r\n`;
      sock.write(h + "\r\n");
      if (uhead?.length) sock.write(uhead);
      if (head?.length) usock.write(head);
      usock.on("error", () => sock.destroy());
      sock.on("close", () => usock.destroy());
      usock.pipe(sock).pipe(usock);
    });
    up.on("response", (ur) => {
      log("UPGRADE", host, path, ur.statusCode, "not upgraded");
      if (ur.statusCode === 401 && s.used) refused(s.used);
      let h = `HTTP/1.1 ${ur.statusCode} ${ur.statusMessage}\r\n`;
      for (let i = 0; i < ur.rawHeaders.length; i += 2) {
        if (!/^(connection|transfer-encoding)$/i.test(ur.rawHeaders[i])) h += `${ur.rawHeaders[i]}: ${ur.rawHeaders[i + 1]}\r\n`;
      }
      const chunks = [];
      ur.on("data", (c) => chunks.push(c));
      ur.on("end", () => {
        const body = Buffer.concat(chunks);
        sock.end(Buffer.concat([Buffer.from(`${h}content-length: ${body.length}\r\nconnection: close\r\n\r\n`), body]));
      });
    });
    up.on("error", () => sock.destroy());
    up.end();
  }).catch(() => sock.destroy());
}

// ---- standby --------------------------------------------------------------------------------
//
// Claude's Remote Control worker keeps two things going with Anthropic, both through this proxy:
// an event stream (GET .../worker/events/stream) that brings what the app sends, and a heartbeat
// (POST .../worker/heartbeat) every 20 s. A paused sandbox does neither, and about three minutes
// later the app says it cannot reach the computer (it still queues what is sent).
//
// When the watcher in a session's sandbox lets it pause because it is idle, it tells this proxy
// (POST /standby) how to wake it: the sandbox's own ingress name and the port token that reaches
// only its watcher. That holds until the watcher holds the sandbox up again or Claude exits (POST
// /unarm), or s-claude says the session went (POST /forget, from rm and archive). If that
// session's event stream drops meanwhile, the proxy takes over with the session's own credential
// (a worker JWT, which it already forwards): it repeats the session's last heartbeat and holds the
// event stream itself, reopening it whenever Anthropic closes it. It never acknowledges an event,
// so Anthropic delivers again whatever comes, once Claude is back. On the first event (the app
// opening the session, the owner looking at it, a message) it sends the wake request. When the
// session opens its own stream again, the proxy steps back.
//
// A Standby owns every timer and request it starts, and stop() ends all of them. It ends, and
// the app shows the session offline again, when the session's credential is within a minute of
// expiring or STANDBY_MAX has passed (one deadline, set at the start), when Anthropic answers
// anything but success or a request fails three times running, when a wake is refused, when the
// session has not come back WAKE_WAIT after the first wake (failed wakes count), or on /forget.
// While any session is on standby the keeper holds itself up the same way a session's watcher
// does: a connection to its own port through the ingress.

const STREAM_RE = /^\/v1\/code\/sessions\/([A-Za-z0-9_-]{1,100})\/worker\/events\/stream$/;
const BEAT_RE = /^\/v1\/code\/sessions\/([A-Za-z0-9_-]{1,100})\/worker\/heartbeat$/;
const REQUEST_DEADLINE = Number(ENV.S_CLAUDE_STANDBY_REQUEST_MS ?? 30 * 1000); // a heartbeat, wake or hold that takes longer has failed
const OLD_ARM_LASTS = Number(ENV.S_CLAUDE_STANDBY_OLD_ARM_MS ?? 10 * 60 * 1000); // an arm from a watcher that never takes it back
const WAKE_EVERY = Number(ENV.S_CLAUDE_STANDBY_WAKE_EVERY_MS ?? 60 * 1000); // at most one wake this often
const MAX_WORKERS = Number(ENV.S_CLAUDE_MAX_WORKERS ?? 1024);

const ingressName = (h) => typeof h === "string" && h.length <= 253 && /^[a-z0-9.-]+$/.test(h) && h.endsWith(INGRESS_SUFFIX);
const tokenOk = (t) => typeof t === "string" && t.length > 0 && t.length <= 1024 && !/[\r\n]/.test(t);
const ingress = (name) => ({ host: INGRESS_HOST ?? name, port: INGRESS_PORT, servername: name });

const armed = new Map(); // a session's ingress name -> {wake, keeper}
const workers = new Map(); // a Remote Control session id -> what the proxy knows of its worker
const standbys = new Set(); // the Standbys running now

// jwtExp is a bearer JWT's expiry in ms, or 0 if it has none.
function jwtExp(auth) {
  const m = /^Bearer [A-Za-z0-9_-]+\.([A-Za-z0-9_-]+)\./.exec(auth ?? "");
  try {
    const exp = Number(JSON.parse(Buffer.from(m[1], "base64url").toString()).exp);
    return Number.isFinite(exp) ? exp * 1000 : 0;
  } catch {
    return 0;
  }
}

// worker returns the record for a Remote Control session, making room by dropping the longest
// unseen one that is not on standby.
function worker(sid) {
  let w = workers.get(sid);
  if (w) {
    workers.delete(sid); // re-inserted below: the map is in order of last use
  } else {
    w = { sid, session: "", stream: null, beat: null, gen: 0, standby: null };
    if (workers.size >= MAX_WORKERS) {
      for (const [k, v] of workers) {
        if (!v.standby) {
          workers.delete(k);
          break;
        }
      }
    }
  }
  workers.set(sid, w);
  return w;
}

// The session opened its event stream: remember how, step back if on standby, and once the stream
// ends early (the sandbox paused, or Claude went away), maybe stand in.
function sessionStream(sid, session, req, res) {
  const w = worker(sid);
  if (session) w.session = session;
  const headers = { ...req.headers };
  delete headers["content-length"];
  delete headers["transfer-encoding"];
  w.stream = { path: req.url, headers, exp: jwtExp(req.headers.authorization) };
  const gen = ++w.gen;
  w.standby?.stop("the session is back");
  res.on("close", () => {
    if (!res.writableFinished) setTimeout(() => maybeStandby(w, gen), GRACE);
  });
}

function sessionBeat(sid, session, req) {
  const w = worker(sid);
  if (session) w.session = session;
  const chunks = [];
  let n = 0;
  req.on("data", (c) => { n += c.length; if (n <= 16384) chunks.push(c); });
  req.on("end", () => {
    if (n > 16384) return;
    const headers = { ...req.headers };
    delete headers["transfer-encoding"];
    w.beat = { path: req.url, headers, body: Buffer.concat(chunks) };
  });
}

function maybeStandby(w, gen) {
  if (w.gen !== gen || w.standby || workers.get(w.sid) !== w) return;
  const a = armed.get(w.session);
  if (!a || a.lapses <= Date.now()) return log("standby", w.sid, "not started: the session did not say it was pausing");
  if (!w.stream || !w.beat) return log("standby", w.sid, "not started: no stream or heartbeat seen");
  const deadline = Math.min(w.stream.exp ? w.stream.exp - 60 * 1000 : Infinity, Date.now() + STANDBY_MAX);
  if (deadline <= Date.now()) return log("standby", w.sid, "not started: its Remote Control credential expires");
  if (standbys.size >= MAX_STANDBYS) return log("standby", w.sid, "not started: too many");
  new Standby(w, a, deadline);
}

class Standby {
  constructor(w, a, deadline) {
    this.w = w;
    this.wake = a.wake;
    this.keeper = a.keeper;
    this.live = new Set(); // every request this standby has open
    this.timers = new Set();
    this.beating = false;
    this.beatFails = 0;
    this.streamFails = 0;
    this.firstWake = 0; // when the first wake went out; fixed until the session is back
    this.lastWake = 0;
    this.wakes = 0;
    this.stopped = false;
    w.standby = this;
    standbys.add(this);
    log("standby", w.sid, "started");
    this.deadline = deadline;
    this.expiring = w.stream.exp && deadline === w.stream.exp - 60 * 1000;
    this.after(deadline - Date.now(), () => this.timeUp());
    // Each beat also reads the wall clock: if the keeper was paused, a timer may not have counted
    // the time it was frozen.
    this.every(BEAT, () => this.timeUp() || this.beat());
    this.open();
    this.beat();
    selfHold.update();
  }

  // timeUp ends the standby if one of its time limits has passed, and says whether it did.
  timeUp() {
    const now = Date.now();
    if (now >= this.deadline) this.stop(this.expiring ? "its Remote Control credential expires" : "it lasted the longest a standby may");
    else if (this.firstWake && now - this.firstWake >= WAKE_WAIT) this.stop("the session did not come back after a wake");
    return this.stopped;
  }

  after(ms, f) {
    const t = setTimeout(() => { this.timers.delete(t); if (!this.stopped) f(); }, Math.max(0, Math.min(ms, 2 ** 31 - 1)));
    this.timers.add(t);
  }

  every(ms, f) {
    const t = setInterval(() => { if (!this.stopped) f(); }, ms);
    this.timers.add(t);
  }

  stop(why) {
    if (this.stopped) return;
    this.stopped = true;
    for (const t of this.timers) { clearTimeout(t); clearInterval(t); }
    for (const r of this.live) r.destroy();
    this.live.clear();
    if (this.w.standby === this) this.w.standby = null;
    standbys.delete(this);
    log("standby", this.w.sid, "ended:", why);
    selfHold.update();
  }

  // request makes an https request owned by this standby: destroyed on stop, failed after
  // deadline ms without an answer (0: none), and done(err, res) called at most once.
  //
  // The deadline (0: none) counts from the start until the answer has been read to its end, the
  // connection included; whatever happens, r.sClaudeError says why a request failed, if it did.
  request(opts, body, deadline, done) {
    let finished = false;
    const finish = (err, res) => {
      if (finished) return;
      finished = true;
      if (!this.stopped) done(err, res);
    };
    const timer = deadline ? setTimeout(() => r.destroy(new Error("timed out")), deadline) : null;
    const r = https.request(opts, (res) => {
      res.on("end", () => { clearTimeout(timer); r.sClaudeDone = true; });
      finish(null, res);
    });
    r.on("error", (e) => {
      r.sClaudeError ??= e;
      finish(e);
    });
    r.on("close", () => {
      clearTimeout(timer);
      this.live.delete(r);
      finish(new Error("closed"));
    });
    this.live.add(r);
    r.end(body);
    return r;
  }

  upstream(method, path, headers) {
    const t = upstreamTarget("api.anthropic.com");
    return { host: t.host, port: t.port, servername: "api.anthropic.com", method, path, headers };
  }

  // beat repeats the session's last heartbeat: one at a time, each with a deadline.
  beat() {
    if (this.beating) return;
    this.beating = true;
    const b = this.w.beat;
    // A heartbeat counts as answered once its answer has been read to the end, within the deadline.
    const r = this.request(this.upstream("POST", b.path, { ...b.headers, "content-length": String(b.body.length) }), b.body, REQUEST_DEADLINE, (err, res) => {
      if (err) return;
      res.resume();
      if (res.statusCode < 200 || res.statusCode >= 300) this.stop(`Anthropic answered ${res.statusCode} to a heartbeat`);
    });
    r.on("close", () => {
      this.beating = false;
      if (this.stopped) return;
      if (r.sClaudeDone) this.beatFails = 0;
      else if (++this.beatFails >= 3) this.stop(`heartbeats failed: ${r.sClaudeError?.code ?? r.sClaudeError?.message ?? "no answer"}`);
    });
  }

  // open holds the session's event stream and reads only what kind of event comes. Each attempt
  // ends once and schedules at most one more: a clean end (Anthropic closed it) reopens at once,
  // a failure (refused, broken, or cut short) counts, and three in a row end the standby.
  open() {
    let ended = false;
    const end = (failure) => {
      if (ended || this.stopped) return;
      ended = true;
      if (!failure) {
        this.streamFails = 0;
        return this.after(1000, () => this.open());
      }
      if (++this.streamFails >= 3) return this.stop(`the event stream failed: ${failure}`);
      log("standby", this.w.sid, `the event stream broke (${this.streamFails} of 3): ${failure}`);
      this.after(5000, () => this.open());
    };
    this.request(this.upstream("GET", this.w.stream.path, this.w.stream.headers), undefined, 0, (err, res) => {
      if (err) return end(err.code ?? err.message);
      if (res.statusCode !== 200) {
        res.resume();
        return this.stop(`Anthropic answered ${res.statusCode} to the event stream`);
      }
      let buf = "";
      res.setEncoding("utf8");
      res.on("data", (c) => {
        if (this.stopped) return;
        buf += c;
        if (buf.length > 4 * 1024 * 1024) return res.destroy(new Error("an event too large"));
        let i;
        while ((i = buf.search(/\r?\n\r?\n/)) >= 0) {
          const ev = buf.slice(0, i);
          buf = buf.slice(i).replace(/^\r?\n\r?\n/, "");
          if (ev.split(/\r?\n/).some((l) => l.startsWith("data:"))) this.event(ev);
        }
      });
      res.on("end", () => end(null));
      res.on("error", (e) => end(e.code ?? e.message));
      res.on("close", () => end(res.complete ? null : "cut short"));
    });
  }

  event(ev) {
    if (this.timeUp()) return; // a keeper just resumed may read events before its timers run
    let kind = /^event: ?(.*)$/m.exec(ev)?.[1] ?? "message";
    try {
      const d = JSON.parse(ev.split(/\r?\n/).filter((l) => l.startsWith("data:")).map((l) => l.slice(5).trim()).join("\n"));
      if (typeof d?.event_type === "string") kind = `${kind} ${d.event_type.slice(0, 40)}`;
    } catch {}
    const now = Date.now();
    if (this.lastWake && now - this.lastWake < WAKE_EVERY) return;
    if (this.wakes >= 3) return;
    this.lastWake = now;
    this.wakes++;
    if (!this.firstWake) {
      this.firstWake = now;
      this.after(WAKE_WAIT, () => this.timeUp());
    }
    log("standby", this.w.sid, "an event came:", kind.replace(/[^\w .:-]/g, "?"), "- waking the session");
    this.request({ ...ingress(this.wake.hostname), path: "/wake", method: "GET",
      headers: { host: this.wake.hostname, "x-archil-token": this.wake.token } }, undefined, REQUEST_DEADLINE, (err, res) => {
      if (err) return log("standby", this.w.sid, "the wake failed:", err.code ?? err.message);
      res.resume();
      if (res.statusCode >= 200 && res.statusCode < 300) log("standby", this.w.sid, "woke the session");
      else this.stop(`the wake was refused (${res.statusCode})`);
    });
  }
}

// While any session is on standby the keeper holds a connection to its own port through the
// ingress (Archil pauses a sandbox with no inbound connection; its own outbound ones do not count),
// with a standby's keeper token: one ping at a time, each with a deadline. A refused token ends
// that standby, and the next one's is used.
const selfHold = {
  agent: null,
  timer: null,
  req: null,
  update() {
    if (standbys.size === 0) {
      if (!this.agent) return;
      clearInterval(this.timer);
      this.req?.destroy();
      this.agent.destroy();
      this.agent = this.timer = this.req = null;
      log("standby: none left; the keeper may pause");
      return;
    }
    if (this.agent) return;
    this.agent = new https.Agent({ keepAlive: true, maxSockets: 1 });
    this.timer = setInterval(() => this.ping(), BEAT);
    this.ping();
  },
  ping() {
    if (this.req || !this.agent) return;
    const st = standbys.values().next().value;
    if (!st) return;
    const k = st.keeper;
    const r = https.request({ ...ingress(k.hostname), path: "/hold", method: "GET", agent: this.agent,
      headers: { host: k.hostname, "x-archil-token": k.token } }, (res) => {
      res.resume();
      res.on("end", () => {
        clearTimeout(deadline);
        if (this.req === r) this.req = null;
      });
      if (res.statusCode === 401 || res.statusCode === 403) st.stop(`the ingress refused its keeper token (${res.statusCode})`);
    });
    const deadline = setTimeout(() => r.destroy(new Error("timed out")), REQUEST_DEADLINE);
    r.on("error", (e) => log("standby: the keeper's hold dropped:", e.code ?? e.message));
    r.on("close", () => {
      clearTimeout(deadline);
      if (this.req === r) this.req = null;
    });
    this.req = r;
    r.end();
  },
};

// The outer server's own requests: /standby, /unarm and /forget from sessions and s-claude, /hold
// from the keeper itself. Archil's ingress has already checked a port token for this sandbox.
function control(req, res) {
  const path = pathOf(req.url);
  if (req.method === "GET" && path === "/hold") {
    req.resume();
    return res.writeHead(204).end();
  }
  if (req.method !== "POST" || !["/standby", "/unarm", "/forget"].includes(path)) {
    req.resume();
    return reply(res, 405, JSON.stringify({ error: "CONNECT only", version: ENV.S_CLAUDE_VERSION ?? "" }));
  }
  const chunks = [];
  let n = 0;
  req.on("data", (c) => { n += c.length; if (n <= 8192) chunks.push(c); });
  req.on("end", () => {
    let b = null;
    try { b = n <= 8192 ? JSON.parse(Buffer.concat(chunks).toString()) : null; } catch {}
    const wake = b?.wake;
    if (!ingressName(wake?.hostname)) return reply(res, 400, errorBody("invalid_request_error", "not a session's ingress name"));
    if (path === "/unarm") {
      armed.delete(wake.hostname);
      for (const st of [...standbys]) if (st.w.session === wake.hostname) st.stop("the session is in use again, or Claude exited");
      log("standby: a session takes its standby back");
      return res.writeHead(204).end();
    }
    if (path === "/forget") {
      armed.delete(wake.hostname);
      for (const st of [...standbys]) if (st.w.session === wake.hostname) st.stop("s-claude says the session went");
      log("standby: forgot a session");
      return res.writeHead(204).end();
    }
    const keeper = b.keeper;
    if (!tokenOk(wake.token) || !ingressName(keeper?.hostname) || !tokenOk(keeper?.token)) {
      return reply(res, 400, errorBody("invalid_request_error", "a standby needs wake and keeper, each a hostname and token"));
    }
    armed.delete(wake.hostname);
    if (armed.size >= 1024) armed.delete(armed.keys().next().value); // the longest-held arm goes
    // A watcher that never sends /unarm (one from before it existed) gets an arm that lapses.
    armed.set(wake.hostname, { wake: { hostname: wake.hostname, token: wake.token }, keeper: { hostname: keeper.hostname, token: keeper.token },
      lapses: b.unarms === true ? Infinity : Date.now() + OLD_ARM_LASTS });
    log("standby: a session says it is pausing");
    res.writeHead(204).end();
  });
}

// ---- TLS for the sessions' Claude ------------------------------------------------------------

// One certificate per host, made once (concurrent first connections share the making). Serials
// are random, so certificates made at the same time never share one.
const contexts = new Map();
function certFor(host) {
  let ctx = contexts.get(host);
  if (!ctx) {
    ctx = makeCert(host);
    contexts.set(host, ctx);
    ctx.catch(() => contexts.delete(host));
  }
  return ctx;
}

async function makeCert(host) {
  const b = `${DIR}/hosts/${host}`;
  if (!fs.existsSync(`${b}.pem`)) {
    fs.mkdirSync(`${DIR}/hosts`, { recursive: true, mode: 0o700 });
    const run = (args) => new Promise((ok, fail) => execFile("openssl", args, (e) => (e ? fail(e) : ok())));
    await run(["req", "-newkey", "rsa:2048", "-nodes", "-keyout", `${b}.key`, "-out", `${b}.csr`, "-subj", `/CN=${host}`]);
    fs.writeFileSync(`${b}.ext`, `subjectAltName=DNS:${host}\nbasicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\n`);
    await run(["x509", "-req", "-in", `${b}.csr`, "-CA", `${DIR}/ca.pem`, "-CAkey", `${DIR}/ca.key`,
      "-set_serial", `0x${crypto.randomBytes(16).toString("hex")}`, "-out", `${b}.pem.new`, "-days", "825", "-extfile", `${b}.ext`]);
    fs.renameSync(`${b}.pem.new`, `${b}.pem`);
    fs.rmSync(`${b}.csr`, { force: true });
    fs.rmSync(`${b}.ext`, { force: true });
  }
  return tls.createSecureContext({ cert: fs.readFileSync(`${b}.pem`), key: fs.readFileSync(`${b}.key`) });
}

const inner = new Map();
function serverFor(host) {
  let s = inner.get(host);
  if (s) return s;
  s = http.createServer((req, res) => forward(host, req, res));
  s.on("upgrade", (req, sock, head) => upgrade(host, req, sock, head));
  inner.set(host, s);
  return s;
}

function start() {
  const proxy = http.createServer(control);
  // Keep the keeper's own held connection open between pings.
  proxy.keepAliveTimeout = Math.max(65_000, 3 * BEAT);
  proxy.headersTimeout = proxy.keepAliveTimeout + 5_000;
  proxy.on("connect", async (req, sock, head) => {
    sock.on("error", () => {});
    const m = /^([a-z0-9.-]+):(\d+)$/i.exec(req.url);
    const host = m?.[1].toLowerCase();
    if (!m || m[2] !== "443" || !(API_HOSTS.has(host) || TOKEN_HOSTS.has(host))) {
      log("CONNECT", String(req.url).slice(0, 100), 403, "not one of Claude's hosts");
      return sock.end("HTTP/1.1 403 Forbidden\r\ncontent-length: 0\r\n\r\n");
    }
    let ctx;
    try {
      ctx = await certFor(host);
    } catch (e) {
      log("CONNECT", host, 502, "no certificate:", e.message);
      return sock.end("HTTP/1.1 502 Bad Gateway\r\ncontent-length: 0\r\n\r\n");
    }
    sock.write("HTTP/1.1 200 Connection established\r\n\r\n");
    if (head?.length) sock.unshift(head);
    const t = new tls.TLSSocket(sock, { isServer: true, secureContext: ctx, ALPNProtocols: ["http/1.1"] });
    // Which session this is (its sandbox's ingress name, sent by its relay): standby needs it.
    const session = String(req.headers["x-s-claude-session"] ?? "").toLowerCase();
    if (ingressName(session)) t.sClaudeSession = session;
    t.on("error", () => sock.destroy());
    serverFor(host).emit("connection", t);
  });
  proxy.listen(PORT, HOST, () => log("listening on", `${HOST}:${proxy.address().port}`));
  return proxy;
}

start();
