// s-claude-relay: runs in a session sandbox, on 127.0.0.1:443.
//
// /etc/hosts points Anthropic's hosts at 127.0.0.1, so Claude's TLS connections to them arrive
// here. The relay reads the host name from the TLS hello (SNI), opens a CONNECT to that host
// through the keeper's proxy (Archil's port ingress, with this session's port token), and then
// passes the bytes through unchanged. It holds no Claude credential and decrypts nothing.
import fs from "node:fs";
import net from "node:net";
import tls from "node:tls";

const ENV = process.env;
const LINK = ENV.S_CLAUDE_LINK ?? "/etc/s-claude/link.json"; // {hostname, token, hold}
const ADDR = ENV.S_CLAUDE_RELAY_ADDR ?? "127.0.0.1:443";
const INGRESS_PORT = Number(ENV.S_CLAUDE_INGRESS_PORT ?? 443); // tests use a local one
// The names s-claude-run points here, and the only ones the keeper's proxy accepts.
const HOSTS = new Set(["api.anthropic.com", "mcp-proxy.anthropic.com", "platform.claude.com", "console.anthropic.com"]);
const MAX_HELLO = 16 * 1024 + 5;

const log = (...a) => console.log(new Date().toISOString().slice(0, 19), ...a);

// sni returns the server name in a TLS ClientHello record, "" if there is none, or null if more
// bytes are needed.
export function sni(b) {
  if (b.length < 5) return null;
  if (b[0] !== 0x16) return ""; // not a TLS handshake
  const end = 5 + b.readUInt16BE(3);
  if (b.length < end) return null;
  let p = 5;
  if (b[p] !== 0x01) return ""; // not a ClientHello
  p += 4 + 2 + 32; // handshake header, version, random
  if (p >= end) return "";
  p += 1 + b[p]; // session id
  if (p + 2 > end) return "";
  p += 2 + b.readUInt16BE(p); // cipher suites
  if (p >= end) return "";
  p += 1 + b[p]; // compression methods
  if (p + 2 > end) return "";
  const extEnd = Math.min(end, p + 2 + b.readUInt16BE(p));
  p += 2;
  while (p + 4 <= extEnd) {
    const type = b.readUInt16BE(p);
    const len = b.readUInt16BE(p + 2);
    p += 4;
    if (type === 0 && p + 5 <= extEnd) {
      // server_name list: total length, then entries of type (0 = host name), length, name
      let q = p + 2;
      const listEnd = Math.min(p + len, extEnd);
      while (q + 3 <= listEnd) {
        const nlen = b.readUInt16BE(q + 1);
        if (b[q] === 0 && q + 3 + nlen <= listEnd) return b.subarray(q + 3, q + 3 + nlen).toString("latin1").toLowerCase();
        q += 3 + nlen;
      }
      return "";
    }
    p += len;
  }
  return "";
}

function link() {
  const l = JSON.parse(fs.readFileSync(LINK, "utf8")); // read each time: a new push takes effect
  if (typeof l.hostname !== "string" || typeof l.token !== "string") throw new Error("link.json is incomplete");
  return l;
}

function handle(client) {
  let buf = Buffer.alloc(0);
  client.on("error", () => {});
  const onData = (c) => {
    buf = Buffer.concat([buf, c]);
    const host = sni(buf);
    if (host === null && buf.length < MAX_HELLO) return;
    client.off("data", onData);
    client.pause();
    if (!host || !HOSTS.has(host)) {
      log("refused a connection for", JSON.stringify(host ?? "?"));
      return client.destroy();
    }
    let l;
    try {
      l = link();
    } catch (e) {
      log("no link to the keeper:", e.message);
      return client.destroy();
    }
    const up = tls.connect({ host: l.hostname, port: INGRESS_PORT, servername: l.hostname });
    up.on("error", (e) => { log(host, "keeper unreachable:", e.code ?? e.message); client.destroy(); });
    client.on("close", () => up.destroy());
    // X-S-Claude-Session names this sandbox (its ingress name, not a secret), so the keeper knows
    // whose Remote Control connection it is when it stands in for a paused session.
    const session = typeof l.hold?.hostname === "string" && /^[a-z0-9.-]+$/i.test(l.hold.hostname) ? `X-S-Claude-Session: ${l.hold.hostname}\r\n` : "";
    up.on("secureConnect", () => up.write(`CONNECT ${host}:443 HTTP/1.1\r\nHost: ${host}:443\r\nX-Archil-Token: ${l.token}\r\n${session}\r\n`));
    let head = Buffer.alloc(0);
    const onHead = (c) => {
      head = Buffer.concat([head, c]);
      const i = head.indexOf("\r\n\r\n");
      if (i < 0) {
        if (head.length > 16384) up.destroy();
        return;
      }
      up.off("data", onHead);
      const status = head.subarray(0, head.indexOf("\r\n")).toString("latin1");
      if (!/^HTTP\/1\.[01] 200/.test(status)) {
        // 401 here is Archil refusing the port token (revoked, or the keeper was replaced).
        log(host, "the keeper refused the connection:", status.slice(0, 80));
        up.destroy();
        return client.destroy();
      }
      const rest = head.subarray(i + 4);
      if (rest.length) client.write(rest);
      up.write(buf);
      client.pipe(up).pipe(client);
      client.resume();
    };
    up.on("data", onHead);
    up.on("close", () => client.destroy());
  };
  client.on("data", onData);
}

const [h, p] = ADDR.split(/:(?=\d+$)/);
net.createServer(handle).listen(Number(p), h, function () {
  log("listening on", `${h}:${this.address().port}`);
});
