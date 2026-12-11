#!/usr/bin/env bash
# End-to-end smoke test of a built binary against a fake Ollama.
#   scripts/smoke.sh ./ollama-guard
set -euo pipefail
BIN=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(mktemp -d)
export OLLAMA_GUARD_DB="$WORK/guard.db"
UP=127.0.0.1:${FAKE_PORT:-21434}
GUARD=127.0.0.1:${GUARD_PORT:-21435}
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done; rm -rf "$WORK"; }
trap cleanup EXIT
fail() { echo "FAIL: $*"; echo "--- guard output:"; cat "$WORK/guard.log" || true; exit 1; }
expect_code() { # expect_code WANT DESC curl-args...
  local want=$1 desc=$2; shift 2
  local got; got=$(curl -s -o "$WORK/body" -w '%{http_code}' "$@")
  [ "$got" = "$want" ] || fail "$desc: got HTTP $got, want $want ($(cat "$WORK/body"))"
  echo "ok   $desc ($got)"
}

python3 "$ROOT/testdata/fake_ollama.py" "${UP%:*}" "${UP#*:}" & pids+=($!)
for _ in $(seq 50); do curl -s "http://$UP/" >/dev/null && break; sleep 0.1; done
"$BIN" serve --listen "$GUARD" --upstream "http://$UP" > "$WORK/guard.log" 2>&1 & pids+=($!)
for _ in $(seq 50); do curl -s "http://$GUARD/healthz" >/dev/null && break; sleep 0.1; done

ADMIN=$(awk '/Admin API key/ {print $4}' "$WORK/guard.log")
PASS=$(awk '/Login/ {print $4}' "$WORK/guard.log")
[ -n "$ADMIN" ] && [ -n "$PASS" ] || fail "first run did not print an admin key and password"
echo "ok   first run printed admin key and password"

expect_code 403 "no key" "http://$GUARD/api/tags"
expect_code 401 "no key on /v1" "http://$GUARD/v1/models"
expect_code 200 "heartbeat without key" "http://$GUARD/"
expect_code 200 "admin key lists models" "http://$GUARD/api/tags" -H "Authorization: Bearer $ADMIN"

KEY=$("$BIN" keys create alice --rpd 4 --models "llama3*" --expires 7d | sed -n 3p | tr -d ' ')
[[ "$KEY" == og_* ]] || fail "keys create did not print a key"
expect_code 403 "pull without admin" "http://$GUARD/api/pull" -H "Authorization: Bearer $KEY" -d '{"model":"llama3.2"}'
expect_code 403 "model outside allowlist" "http://$GUARD/api/chat" -H "Authorization: Bearer $KEY" -d '{"model":"qwen2.5:7b"}'
expect_code 200 "streamed chat" "http://$GUARD/api/chat" -H "Authorization: Bearer $KEY" -d '{"model":"llama3.2"}'
grep -q '"done": true' "$WORK/body" || fail "stream not passed through"
curl -s "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY" | grep -q qwen && fail "model list not filtered"
echo "ok   model list filtered"
"$BIN" keys list | grep -q "alice.*35/" || fail "tokens not counted: $("$BIN" keys list)"
echo "ok   tokens counted"
expect_code 200 "request 2" "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY"
expect_code 200 "request 3" "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY"
expect_code 429 "daily request limit" "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY"
"$BIN" keys edit alice --rpd 10 > /dev/null
expect_code 200 "same key works after edit" "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY"
expect_code 200 "key in the path (ollama CLI)" "http://$GUARD/$KEY/api/tags"
expect_code 303 "dashboard without login redirects" "http://$GUARD/guard"
expect_code 200 "login page" "http://$GUARD/guard/login"
expect_code 200 "dashboard with login" -u "admin:$PASS" "http://$GUARD/guard"
expect_code 200 "metrics with login" -u "admin:$PASS" "http://$GUARD/metrics"
"$BIN" keys revoke alice > /dev/null
expect_code 403 "revoked key" "http://$GUARD/api/tags" -H "Authorization: Bearer $KEY"
"$BIN" doctor --upstream "http://$UP" > "$WORK/doctor.txt" || true
grep -q "is running" "$WORK/doctor.txt" || fail "doctor: $(cat "$WORK/doctor.txt")"
echo "ok   doctor"
echo "PASS"
