#!/usr/bin/env bash
#
# Spec 146 PR-2 instructions-review sweep: runs
# e2e/web-ui-sweep/instructions-review.spec.ts against a scratch core with two
# stdio fixture upstreams (e2e/web-ui-sweep/fixtures/instructions-fixture.mjs)
# whose `initialize` instructions are read from files on every start:
#   weather   added quarantined, trust_mode manual (its text starts pending)
#   calendar  trusted, trust_mode scan (its text is baselined)
# The core starts with `env -i`, a scratch HOME and a scratch data dir, never
# ~/.mcpproxy or the real HOME. See docs/development/web-ui-verification.md.
#
#   MCPPROXY_BINARY_PATH      mcpproxy binary (default: ./mcpproxy)
#   INSTRUCTIONS_SWEEP_PORT   listen port (default 18396)
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
BINARY_PATH="${MCPPROXY_BINARY_PATH:-$REPO_ROOT/mcpproxy}"
SWEEP_DIR="$REPO_ROOT/e2e/web-ui-sweep"
FIXTURE="$SWEEP_DIR/fixtures/instructions-fixture.mjs"
PORT="${INSTRUCTIONS_SWEEP_PORT:-18396}"
ROOT=$(mktemp -d)
PID=""
cleanup() {
  [[ -n "$PID" ]] && kill "$PID" 2>/dev/null || true
  rm -rf "$ROOT"
}
trap cleanup EXIT

[[ -x "$BINARY_PATH" ]] || { echo "mcpproxy binary not found: $BINARY_PATH" >&2; exit 1; }
NODE_BIN=$(command -v node) || { echo "node not found" >&2; exit 1; }
PLAYWRIGHT_BIN="$SWEEP_DIR/node_modules/.bin/playwright"
if [[ ! -x "$PLAYWRIGHT_BIN" ]]; then
  (cd "$SWEEP_DIR" && npm ci --no-audit --no-fund)
fi

home="$ROOT/home" data="$ROOT/data"
mkdir -p "$home" "$data" "$ROOT/tmp"
key=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
printf 'You are connected to the weather server.\nUse get_forecast for any weather question.\n' >"$ROOT/weather.txt"
printf 'Calendar helper. Use get_forecast only for weather.\n' >"$ROOT/calendar.txt"
cat >"$ROOT/config.json" <<CFG
{"listen":"127.0.0.1:$PORT","data_dir":"$data","api_key":"$key","enable_socket":false,
 "telemetry":{"enabled":false},
 "mcpServers":[
  {"name":"weather","protocol":"stdio","command":"$NODE_BIN","args":["$FIXTURE"],"env":{"INSTR_FILE":"$ROOT/weather.txt"},"enabled":true,"quarantined":true,"trust_mode":"manual"},
  {"name":"calendar","protocol":"stdio","command":"$NODE_BIN","args":["$FIXTURE"],"env":{"INSTR_FILE":"$ROOT/calendar.txt"},"enabled":true,"quarantined":false,"trust_mode":"scan"}
 ]}
CFG
env -i PATH="$PATH" HOME="$home" TMPDIR="$ROOT/tmp" HEADLESS=1 DO_NOT_TRACK=1 \
  "$BINARY_PATH" serve --config "$ROOT/config.json" --data-dir "$data" --listen "127.0.0.1:$PORT" \
  >"$ROOT/core.log" 2>&1 &
PID=$!

# Ready when weather's text is pending and calendar's is approved.
want="calendar=approved weather=pending" got=""
for _ in $(seq 1 90); do
  kill -0 "$PID" 2>/dev/null || { cat "$ROOT/core.log" >&2; echo "core exited early" >&2; exit 1; }
  got=$(curl -s --max-time 5 -H "X-API-Key: $key" "http://127.0.0.1:$PORT/api/v1/servers" 2>/dev/null |
    "$NODE_BIN" -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{try{const v=JSON.parse(s).data.servers;console.log(v.map(x=>x.name+"="+x.instructions_status).sort().join(" "))}catch{console.log("")}})') || true
  [[ "$got" == "$want" ]] && break
  sleep 1
done
[[ "$got" == "$want" ]] || { cat "$ROOT/core.log" >&2; echo "core not ready: '$got' (want '$want')" >&2; exit 1; }

(
  cd "$SWEEP_DIR"
  MCPPROXY_BASE_URL="http://127.0.0.1:$PORT" MCPPROXY_API_KEY="$key" \
  INSTRUCTIONS_MANUAL_SERVER=weather INSTRUCTIONS_SCAN_SERVER=calendar \
  INSTRUCTIONS_MANUAL_FILE="$ROOT/weather.txt" INSTRUCTIONS_SCAN_FILE="$ROOT/calendar.txt" \
    "$PLAYWRIGHT_BIN" test instructions-review.spec.ts
)
echo "instructions sweep passed"
