#!/usr/bin/env bash
# scripts/forwarder-lab.sh — run the forwarder lab (internal/forwarder/lab).
#
# The lab starts the stock mihomo binary and this repository's forwarder side
# by side against relays and origins on loopback, breaks the relays on purpose
# and compares what a client sees. It runs in a container with no network, as
# an unprivileged user, so nothing it does can reach a real line.
#
# Usage:
#   scripts/forwarder-lab.sh <stock-mihomo-linux-binary> [test-pattern] [KEY=VALUE ...]
#
#   <stock-mihomo-linux-binary>  an unpacked official release for the
#                                container's architecture, same version as the
#                                engine in go.mod
#   [test-pattern]               go test -run pattern (default: all tests)
#   [KEY=VALUE ...]              passed into the container, e.g.
#                                FORWARDER_LAB_ONLY=stall,mute
#
# Env:
#   LAB_IMAGE    container image, must already be present (default alpine:latest)
#   LAB_ARCH     target architecture (default: the Docker server's)
#   LAB_CPUS     CPU limit (default 2)
#   LAB_TIMEOUT  go test timeout (default 3000s)
#   LAB_RACE=1   build the forwarder with the race detector. Needs `zig` as
#                the C cross compiler and a glibc image, e.g.
#                LAB_IMAGE=python:3.12-slim-bookworm. The engine process logs
#                are kept and every "DATA RACE" report is counted by the lab.
#   LAB_PKG      test package to run (default ./internal/forwarder/lab). The
#                controller's real-engine tests live in ./internal/takeover:
#                  LAB_PKG=./internal/takeover scripts/forwarder-lab.sh <stock> \
#                    'TestIsolated' TAKEOVER_TEST_MIHOMO=/tmp/forwarder \
#                    TAKEOVER_TEST_FORWARDER=/tmp/forwarder

set -euo pipefail

[ $# -ge 1 ] || { sed -n '2,33p' "$0"; exit 2; }
OFFICIAL="$1"; shift
PATTERN="."
if [ $# -ge 1 ]; then PATTERN="$1"; shift; fi
[ -f "$OFFICIAL" ] || { echo "stock engine binary not found: $OFFICIAL" >&2; exit 2; }
case "$PATTERN" in *"'"*) echo "test pattern must not contain a single quote" >&2; exit 2 ;; esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE="${LAB_IMAGE:-alpine:latest}"
ARCH="${LAB_ARCH:-$(docker version -f '{{.Server.Arch}}')}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$ROOT"
if [ "${LAB_RACE:-0}" = 1 ]; then
  case "$ARCH" in arm64) ZARCH=aarch64 ;; amd64) ZARCH=x86_64 ;; *) echo "LAB_RACE: unsupported arch $ARCH" >&2; exit 2 ;; esac
  GOOS=linux GOARCH="$ARCH" CGO_ENABLED=1 CC="zig cc -target $ZARCH-linux-gnu" \
    go build -race -trimpath -o "$TMP/forwarder" ./cmd/forwarder
else
  GOOS=linux GOARCH="$ARCH" CGO_ENABLED=0 go build -trimpath -o "$TMP/forwarder" ./cmd/forwarder
fi
GOOS=linux GOARCH="$ARCH" CGO_ENABLED=0 go test -c -o "$TMP/lab" "${LAB_PKG:-./internal/forwarder/lab}"
cp "$OFFICIAL" "$TMP/mihomo"

ENVS=(-e GOMAXPROCS="${LAB_CPUS:-2}" -e FORWARDER_LAB_OFFICIAL=/tmp/mihomo -e FORWARDER_LAB_FORWARDER=/tmp/forwarder)
for kv in "$@"; do ENVS+=(-e "$kv"); done

tar -C "$TMP" -cf - mihomo forwarder lab | docker run --pull never --rm -i \
  --network none --cpus "${LAB_CPUS:-2}" --cap-drop ALL --security-opt no-new-privileges \
  --user 65534:65534 --read-only --tmpfs /tmp:rw,exec,nosuid,size=768m,mode=1777 \
  "${ENVS[@]}" "$IMAGE" sh -ec \
  "cd /tmp; tar xf -; chmod 700 lab mihomo forwarder; ./mihomo -v | head -1; ./forwarder -v; exec ./lab -test.v -test.timeout=${LAB_TIMEOUT:-3000s} -test.run='$PATTERN'"
