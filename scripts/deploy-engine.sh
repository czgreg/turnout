#!/usr/bin/env bash
# scripts/deploy-engine.sh — replace only the data-plane binary on a node.
#
# `make deploy` swaps the gateway binary and `make redeploy` reinstalls the
# whole node. This is the step in between: it installs either this
# repository's forwarder or the stock mihomo release as /usr/local/bin/mihomo
# and restarts turnout-mihomo. The gateway, gateway.yaml, the rendered engine
# configuration, nft rules and sysctls are not touched.
#
# Usage:
#   ENGINE=embedded REMOTE_USER=ops scripts/deploy-engine.sh [--dry-run] <host>
#   ENGINE=official REMOTE_USER=ops scripts/deploy-engine.sh [--dry-run] <host>   # going back
#
# Restarting the data plane drops every connection through the node. Pick a
# quiet moment.
#
# Environment:
#   ENGINE           embedded | official (REQUIRED — no default)
#   REMOTE_USER      SSH user (REQUIRED — no default)
#   GOARCH           node architecture (default amd64)
#   MIHOMO_VERSION   engine version (default 1.19.26); ENGINE=embedded refuses
#                    to build when go.mod links a different one
#   STAGE_CACHE      cache dir for the stock release (default ./.cache)
#   ALLOW_UNRELEASED=1  build from a branch other than main or a dirty tree
#                    (lab nodes only)

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

ENGINE="${ENGINE:?set ENGINE=embedded or ENGINE=official}"
REMOTE_USER="${REMOTE_USER:?set REMOTE_USER (e.g. REMOTE_USER=ops)}"
GOARCH="${GOARCH:-amd64}"
MIHOMO_VERSION="${MIHOMO_VERSION:-1.19.26}"
STAGE_CACHE="${STAGE_CACHE:-./.cache}"
DRY_RUN=0
HOST=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run) DRY_RUN=1; shift ;;
    -*) echo "Unknown flag: $1" >&2; exit 1 ;;
    *) [ -z "$HOST" ] || { echo "one host at a time" >&2; exit 1; }; HOST="$1"; shift ;;
  esac
done
[ -n "$HOST" ] || { echo "Usage: ENGINE=embedded|official REMOTE_USER=<user> $0 [--dry-run] <host>" >&2; exit 1; }

log()  { printf '\033[1;34m[engine]\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m[engine]\033[0m %s\n' "$*"; }
fail() { printf '\033[1;31m[engine][FAIL]\033[0m %s\n' "$*" >&2; exit 1; }

mkdir -p build "$STAGE_CACHE"
BIN="build/engine-$ENGINE-linux-$GOARCH"
case "$ENGINE" in
  embedded)
    if [ "${ALLOW_UNRELEASED:-0}" != 1 ]; then
      [ "$(git rev-parse --abbrev-ref HEAD)" = main ] \
        || fail "the forwarder is deployed from main only (ALLOW_UNRELEASED=1 for a lab node)"
      [ -z "$(git status --porcelain)" ] \
        || fail "working tree is dirty; the forwarder is deployed from a clean main (ALLOW_UNRELEASED=1 for a lab node)"
    fi
    linked=$(go list -m -f '{{.Version}}' github.com/metacubex/mihomo)
    [ "$linked" = "v$MIHOMO_VERSION" ] \
      || fail "forwarder links mihomo $linked but MIHOMO_VERSION is $MIHOMO_VERSION; they must match"
    VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
    log "building forwarder (linux/$GOARCH, engine $linked, version=$VERSION)"
    GOOS=linux GOARCH="$GOARCH" GOAMD64=v1 CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X github.com/turnout-gateway/turnout-gateway/internal/forwarder.Version=$VERSION" \
      -o "$BIN" ./cmd/forwarder
    ;;
  official)
    pkg="mihomo-linux-${GOARCH}-compatible-v${MIHOMO_VERSION}"
    gz="$STAGE_CACHE/$pkg.gz"
    if [ ! -f "$gz" ]; then
      url="https://github.com/MetaCubeX/mihomo/releases/download/v${MIHOMO_VERSION}/$pkg.gz"
      log "downloading $url"
      curl -fsSL "$url" -o "$gz" || fail "could not download mihomo"
    fi
    gunzip -c "$gz" > "$BIN"
    ;;
  *) fail "ENGINE must be embedded or official, got '$ENGINE'" ;;
esac
chmod 0755 "$BIN"
ok "$BIN — $(ls -lh "$BIN" | awk '{print $5}')"

if [ "$DRY_RUN" -eq 1 ]; then
  log "DRY-RUN: would copy $BIN to $REMOTE_USER@$HOST:/tmp/turnout-engine.new and run scripts/engine-swap.sh $MIHOMO_VERSION there"
  exit 0
fi

SSH_OPTS=(-o ConnectTimeout=10 -o StrictHostKeyChecking=no)
ssh "${SSH_OPTS[@]}" "$REMOTE_USER@$HOST" "echo CONN_OK" >/dev/null \
  || fail "$HOST: SSH connection failed"
log "pushing binary → $HOST:/tmp/turnout-engine.new"
scp -O "${SSH_OPTS[@]}" "$BIN" "$REMOTE_USER@$HOST:/tmp/turnout-engine.new"
log "swapping on the node (connections through the node drop now)"
# sudo bash: the deploy sudoers drop-in allows /bin/bash only.
ssh "${SSH_OPTS[@]}" "$REMOTE_USER@$HOST" "sudo -n bash -s -- $MIHOMO_VERSION" < scripts/engine-swap.sh \
  || fail "$HOST: engine swap failed — read the lines above; the node reports whether the previous binary is back"
ok "$HOST: data plane is ENGINE=$ENGINE. Check 'make watchdog NODE=$REMOTE_USER@$HOST' and /api/takeover/status next."
