#!/usr/bin/env bash
# Log in to the control plane and keep the session cookie in a jar.
#
#   api-login.sh <base-url> <cookie-jar> [curl args...]
#
# Credentials come from TURNOUT_USER / TURNOUT_PASSWORD and default to the
# built-in turnout / turnout account. There is no bearer token any more: the
# server hands out an HttpOnly session cookie (12h), and every later request
# reuses it with `curl -b <jar>`.
#
# Extra arguments are passed to curl, so callers on a laptop can keep their
# `-k --pinnedpubkey "sha256//..."` posture; callers on the node don't need it.
set -euo pipefail

if [ "$#" -lt 2 ]; then
  echo "usage: $0 <base-url> <cookie-jar> [curl args...]" >&2
  exit 2
fi

base=${1%/}
jar=$2
shift 2

user=${TURNOUT_USER:-turnout}
pass=${TURNOUT_PASSWORD:-turnout}

# The body must be JSON-escaped: a password with a quote or backslash is the
# operator's business, not a reason for a confusing 400.
body=$(USER="$user" PASS="$pass" python3 -c \
  'import json,os;print(json.dumps({"username":os.environ["USER"],"password":os.environ["PASS"]}))')

mkdir -p "$(dirname "$jar")"
rm -f "$jar"
err=$(mktemp)
trap 'rm -f "$err"' EXIT

code=$(curl -s -o "$err" -w '%{http_code}' -c "$jar" \
  -H 'Content-Type: application/json' --data "$body" \
  "$@" "$base/api/auth/login" || true)

case "$code" in
  200) ;;
  401) echo "login failed: username/password rejected (TURNOUT_USER/TURNOUT_PASSWORD)" >&2; exit 1 ;;
  429) echo "login blocked: too many attempts from this address, wait 10 minutes" >&2; exit 1 ;;
  000|"") echo "login failed: $base unreachable" >&2; exit 1 ;;
  *) echo "login failed: HTTP $code $(head -c 200 "$err" 2>/dev/null)" >&2; exit 1 ;;
esac
