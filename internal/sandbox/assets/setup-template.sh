#!/bin/bash
# Builds an s-claude template or keeper sandbox, or brings a keeper's scripts up to date. Run as
# root over ssh; running it again is safe (the keeper's CA and login are kept).
# Inputs (environment): MODE (template | keeper), VERSION (this build's assets), GIT_NAME, GIT_EMAIL.
# Files in /tmp/s-claude-assets/. When it finishes it writes VERSION to /etc/s-claude/installed, so
# an interrupted run is never taken for a finished one. Failures are explained on stderr.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
A=/tmp/s-claude-assets
MODE=${MODE:-template}
LOG=/var/log/s-claude-setup.log
die() { echo "s-claude setup ($MODE): $1" >&2; [ -s $LOG ] && tail -n 15 $LOG >&2; exit 1; }
rm -f /etc/s-claude/installed

: > $LOG
apt-get update -qq >>$LOG 2>&1 || die "apt-get update failed"
apt-get install -y -qq --no-install-recommends tmux git curl ca-certificates jq ripgrep less procps \
  openssh-server iproute2 python3 openssl build-essential >>$LOG 2>&1 || die "installing packages failed"
npm install -g --silent @anthropic-ai/claude-code@latest >>$LOG 2>&1 || die "installing Claude Code failed"
command -v claude >/dev/null || die "Claude Code installed, but claude is not on PATH"

install -d -m 755 /etc/s-claude
cat > /etc/s-claude/env.sh <<'ENV'
# Written by s-claude.
export DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1
ENV
install -d -m 755 /usr/local/lib/s-claude
install -d -m 700 /root/.claude
if [ "$MODE" = template ]; then
  install -m 755 $A/s-claude-run $A/s-claude-state $A/s-claude-link /usr/local/bin/
  install -m 644 $A/s-claude-relay.mjs $A/s-claude-watch.mjs /usr/local/lib/s-claude/
  install -m 600 $A/settings.json /root/.claude/settings.json
  install -m 644 $A/CLAUDE.md /root/.claude/CLAUDE.md
else
  install -m 755 $A/s-claude-keeper /usr/local/bin/
fi
[ -s /root/.claude.json ] || {
  jq -n '{hasCompletedOnboarding:true, hasSeenAutoDefaultNudge:true, autoUpdates:false, projects:{}}' > /root/.claude.json
  chmod 600 /root/.claude.json
}

if [ "$MODE" = keeper ]; then
  # The proxy's CA. Sessions trust its certificate; the key never leaves this sandbox. Kept when
  # this runs again, so existing sessions keep working.
  K=/etc/s-claude/keeper
  install -d -m 700 $K
  if [ ! -s $K/ca.pem ] || [ ! -s $K/ca.key ]; then
    rm -rf $K/hosts
    openssl req -x509 -newkey rsa:2048 -nodes -keyout $K/ca.key -out $K/ca.pem -days 3650 \
      -subj "/CN=s-claude keeper proxy" -addext "basicConstraints=critical,CA:TRUE" \
      -addext "keyUsage=critical,keyCertSign" 2>/dev/null
    chmod 600 $K/ca.key
  fi
  # The proxy is a supervised service: Archil starts it whenever the sandbox boots, and its port
  # ingress holds a connection until the port answers. archil-sandbox wants the suffix of the
  # sandbox's public host name, which Archil sets for its own exec API but not over ssh; it is used
  # only to print host names, so a placeholder does.
  #
  # An upgrade checks the new proxy first and keeps the old one: if the new service does not
  # listen, the old proxy goes back and the upgrade fails, so sessions never lose the keeper.
  export ARCHIL_SANDBOX_ENDPOINT_SUFFIX=${ARCHIL_SANDBOX_ENDPOINT_SUFFIX:-s-claude.invalid}
  L=/usr/local/lib/s-claude
  node --check $A/s-claude-proxy.mjs 2>>$LOG || die "the new proxy does not parse"
  # The known-good proxy is kept as .old until an upgrade succeeds. One left by an interrupted
  # upgrade is the known-good one (what is in place may be that upgrade's candidate): keep it.
  # The copy goes through a temporary file, so a copy cut short never becomes .old, and a failed
  # copy stops the upgrade.
  if [ ! -s $L/s-claude-proxy.mjs.old ] && [ -s $L/s-claude-proxy.mjs ]; then
    cp -p $L/s-claude-proxy.mjs $L/s-claude-proxy.mjs.old.tmp && sync $L/s-claude-proxy.mjs.old.tmp \
      && mv $L/s-claude-proxy.mjs.old.tmp $L/s-claude-proxy.mjs.old \
      || die "could not keep a copy of the running proxy"
  fi
  install -m 644 $A/s-claude-proxy.mjs $L/s-claude-proxy.mjs.new && mv $L/s-claude-proxy.mjs.new $L/s-claude-proxy.mjs
  serve() {
    archil-sandbox services delete s-claude-proxy >/dev/null 2>&1 || true
    archil-sandbox services create s-claude-proxy --tcp-port 8443 --dir /root \
      --env HOME=/root --env PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
      --env "S_CLAUDE_VERSION=$1" -- node $L/s-claude-proxy.mjs >>$LOG 2>&1 || return 1
    # Up means this version answers (it says which it is), not merely that something listens.
    for _ in $(seq 1 100); do
      curl -s --max-time 2 http://127.0.0.1:8443/ 2>/dev/null | jq -e --arg v "$1" '.version == $v' >/dev/null && return 0
      sleep 0.2
    done
    return 1
  }
  # Replacing the service stops the old proxy and any renewal it is running. Hold the login's lock
  # (s-claude-keeper's) meanwhile, so a renewal is never cut off between Anthropic rotating the
  # token and the new one being saved.
  mkdir -p -m 700 /root/.s-claude-login
  exec 8>/root/.s-claude-login/.lock
  flock 8
  if ! serve "${VERSION:-unknown}"; then
    archil-sandbox services logs s-claude-proxy >>$LOG 2>&1 || true
    if [ -s $L/s-claude-proxy.mjs.old ]; then
      mv $L/s-claude-proxy.mjs.old $L/s-claude-proxy.mjs
      serve "$(cat /etc/s-claude/proxy-version 2>/dev/null || echo unknown)" || echo "s-claude setup: the old proxy did not come back either" >&2
    fi
    die "the proxy service did not start"
  fi
  exec 8>&-
  rm -f $L/s-claude-proxy.mjs.old
  echo "${VERSION:-unknown}" > /etc/s-claude/proxy-version
fi

git config --global user.name "${GIT_NAME:-s-claude}"
git config --global user.email "${GIT_EMAIL:-s-claude@localhost}"
git config --global init.defaultBranch main
git config --global --add safe.directory '*'

cat > /etc/tmux.conf <<'TMUX'
set -g history-limit 50000
set -g mouse on
set -g status off
set -g default-terminal "tmux-256color"
set -ga terminal-overrides ",*256col*:Tc"
set -g escape-time 10
set -g focus-events on
TMUX
rm -rf $A
echo "${VERSION:-unknown}" > /etc/s-claude/installed
echo "$MODE ready: claude $(claude --version 2>/dev/null | head -1)"
