#!/usr/bin/env bash
# scripts/engine-swap-test.sh — exercise scripts/engine-swap.sh in a sandbox.
#
# No node, no root: `systemctl` and both engine binaries are stand-ins. Three
# cases: a clean swap, a new binary that cannot load the live configuration
# (nothing may be installed), and a new binary that does not start (the
# previous one must be back and running).

set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BOX="$(mktemp -d)"
trap 'rm -rf "$BOX"' EXIT
pass=0; failed=0
check() { if eval "$2"; then pass=$((pass+1)); else failed=$((failed+1)); echo "FAIL: $1"; fi; }

# A stand-in engine: prints a banner, `-t` succeeds unless told otherwise.
engine() { # path label version test-exit
  cat > "$1" <<SH
#!/usr/bin/env bash
case " \$* " in
  *" -v "*) echo "Mihomo Meta v$3 linux amd64 with go1.22"; echo "$2" ;;
  *" -t "*) exit $4 ;;
esac
SH
  chmod 0755 "$1"
}
# A stand-in systemctl: the unit is "active" only while the installed binary
# carries a label listed in $BOX/starts.
mkdir -p "$BOX/bin"
cat > "$BOX/bin/systemctl" <<SH
#!/usr/bin/env bash
case "\$1" in
  restart) echo restart >> "$BOX/log" ;;
  is-active) grep -q "\$("$BOX/cur" -v | sed -n 2p)" "$BOX/starts" ;;
esac
SH
chmod 0755 "$BOX/bin/systemctl"
swap() { PATH="$BOX/bin:$PATH" ENGINE_SWAP_SETTLE=0 bash "$HERE/engine-swap.sh" "$1" "$BOX/new" "$BOX/cur" "$BOX/dir" "$BOX/keep"; }
reset() { rm -rf "$BOX/keep" "$BOX/dir" "$BOX/log"; mkdir -p "$BOX/keep" "$BOX/dir"; : > "$BOX/log"; engine "$BOX/cur" old 1.19.26 0; printf 'old\nnew\n' > "$BOX/starts"; }

reset; engine "$BOX/new" new 1.19.26 0
check "clean swap exits 0" 'swap 1.19.26 >/dev/null 2>&1'
check "clean swap installs the new binary" '[ "$("$BOX/cur" -v | sed -n 2p)" = new ]'
check "clean swap keeps the previous binary" '[ "$("$BOX"/keep/engine-rollback-*/mihomo -v | sed -n 2p)" = old ]'
check "clean swap restarts once" '[ "$(wc -l < "$BOX/log" | tr -d " ")" = 1 ]'
check "clean swap removes the upload" '[ ! -e "$BOX/new" ]'

reset; engine "$BOX/new" new 1.19.26 1
check "unloadable configuration is refused" '! swap 1.19.26 >/dev/null 2>&1'
check "unloadable configuration installs nothing" '[ "$("$BOX/cur" -v | sed -n 2p)" = old ] && [ ! -s "$BOX/log" ]'

reset; engine "$BOX/new" new 1.19.20 0
check "wrong engine version is refused" '! swap 1.19.26 >/dev/null 2>&1'
check "wrong engine version installs nothing" '[ "$("$BOX/cur" -v | sed -n 2p)" = old ] && [ ! -s "$BOX/log" ]'

reset; engine "$BOX/new" new 1.19.26 0; echo old > "$BOX/starts"
check "a binary that does not start fails the swap" '! swap 1.19.26 >/dev/null 2>&1'
check "the previous binary is back" '[ "$("$BOX/cur" -v | sed -n 2p)" = old ]'
check "and was restarted" '[ "$(wc -l < "$BOX/log" | tr -d " ")" = 2 ]'

echo "engine-swap: $pass passed, $failed failed"
[ "$failed" -eq 0 ]
