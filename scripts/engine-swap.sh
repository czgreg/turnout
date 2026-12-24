#!/usr/bin/env bash
# scripts/engine-swap.sh — runs ON THE NODE, as root, fed over ssh by
# scripts/deploy-engine.sh. Replaces the data-plane binary and nothing else.
#
#   bash -s -- <engine-version> [new-binary] [installed-binary] [engine-dir] [rollback-root]
#
# Order matters: the new binary has to report the expected engine version and
# load the node's live configuration BEFORE the installed one is touched, and
# the installed one is kept so a failed start is undone here, not by hand.
# Restarting the data plane drops every connection through the node.

set -euo pipefail

WANT="${1:?engine version, e.g. 1.19.26}"
NEW="${2:-/tmp/turnout-engine.new}"
CUR="${3:-/usr/local/bin/mihomo}"
DIR="${4:-/var/lib/turnout/mihomo}"
KEEP="${5:-/var/lib/turnout}"

say() { printf '[engine-swap] %s\n' "$*"; }
die() { printf '[engine-swap][FAIL] %s\n' "$*" >&2; exit 1; }
up()  { systemctl is-active --quiet turnout-mihomo && systemctl is-active --quiet turnout-nft; }

[ -f "$NEW" ] || die "no new binary at $NEW"
[ -x "$CUR" ] || die "no installed engine at $CUR"
chmod 0755 "$NEW"

# `|| true`: -v can exit 141 when the reader closes early; the text decides.
banner=$("$NEW" -v 2>&1 || true)
first=${banner%%$'\n'*}
case "$first" in
  *"v$WANT "*) ;;
  *) die "new binary reports '$first', expected engine v$WANT; nothing installed" ;;
esac
"$NEW" -d "$DIR" -t >/dev/null 2>&1 \
  || die "the node's live configuration does not load in the new binary; nothing installed"
say "new binary: $(printf '%s' "$banner" | tr '\n' ' ')"

before=$("$CUR" -v 2>&1 || true)
BAK=$(mktemp -d "$KEEP/engine-rollback-XXXXXX")
cp -p "$CUR" "$BAK/mihomo"
say "previous binary kept at $BAK/mihomo (${before%%$'\n'*})"

install -m 0755 "$NEW" "$CUR"
systemctl restart turnout-mihomo || true
# A unit that starts and then dies still reads "active" for a moment.
sleep "${ENGINE_SWAP_SETTLE:-6}"
if ! up; then
  say "data plane did not come up; restoring the previous binary"
  install -m 0755 "$BAK/mihomo" "$CUR"
  systemctl restart turnout-mihomo || true
  sleep "${ENGINE_SWAP_SETTLE:-6}"
  up || die "previous binary restored but the data plane is still down — check 'journalctl -u turnout-mihomo'"
  die "new binary failed to start; previous binary restored and running"
fi
rm -f "$NEW"
say "running: $("$CUR" -v 2>&1 | head -2 | tr '\n' ' ' || true)"
