#!/usr/bin/env bash
#
# Spec 137 PR-4 tool listing sweep: runs
# e2e/web-ui-sweep/tool-listing-fields.spec.ts against a scratch core with two
# stdio fixture upstreams (e2e/web-ui-sweep/fixtures/listing-fixture.mjs) whose
# tools set every listing field (titles, icons, defer_loading, taskSupport):
#   trusted   trusted, trust_mode manual (its titles wait for review)
#   fresh     added quarantined, trust_mode manual
# The core starts with `env -i`, a scratch HOME and a scratch data dir, never
# ~/.mcpproxy or the real HOME. See docs/development/web-ui-verification.md.
#
#   MCPPROXY_BINARY_PATH   mcpproxy binary (default: ./mcpproxy)
#   LISTING_SWEEP_PORT     listen port (default 18397)
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
BINARY_PATH="${MCPPROXY_BINARY_PATH:-$REPO_ROOT/mcpproxy}"
SWEEP_DIR="$REPO_ROOT/e2e/web-ui-sweep"
FIXTURE="$SWEEP_DIR/fixtures/listing-fixture.mjs"
PORT="${LISTING_SWEEP_PORT:-18397}"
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
cat >"$ROOT/config.json" <<CFG
{"listen":"127.0.0.1:$PORT","data_dir":"$data","api_key":"$key","enable_socket":false,
 "telemetry":{"enabled":false},
 "mcpServers":[
  {"name":"trusted","protocol":"stdio","command":"$NODE_BIN","args":["$FIXTURE"],"enabled":true,"quarantined":false,"trust_mode":"manual"},
  {"name":"fresh","protocol":"stdio","command":"$NODE_BIN","args":["$FIXTURE"],"enabled":true,"quarantined":true,"trust_mode":"manual"}
 ]}
CFG
env -i PATH="$PATH" HOME="$home" TMPDIR="$ROOT/tmp" HEADLESS=1 DO_NOT_TRACK=1 \
  "$BINARY_PATH" serve --config "$ROOT/config.json" --data-dir "$data" --listen "127.0.0.1:$PORT" \
  >"$ROOT/core.log" 2>&1 &
PID=$!

# Ready when both servers' titles were captured: every titled tool reads title_pending.
got=""
for _ in $(seq 1 90); do
  kill -0 "$PID" 2>/dev/null || { cat "$ROOT/core.log" >&2; echo "core exited early" >&2; exit 1; }
  got=""
  for server in trusted fresh; do
    got+=$(curl -s --max-time 5 -H "X-API-Key: $key" "http://127.0.0.1:$PORT/api/v1/servers/$server/review" 2>/dev/null |
      "$NODE_BIN" -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{try{console.log(JSON.parse(s).data.tools.filter(t=>t.title_pending).length)}catch{console.log("-")}})') || true
  done
  [[ "$got" == "22" ]] && break
  sleep 1
done
[[ "$got" == "22" ]] || { cat "$ROOT/core.log" >&2; echo "core not ready: waiting titles '$got' (want 2 on each server)" >&2; exit 1; }

(
  cd "$SWEEP_DIR"
  MCPPROXY_BASE_URL="http://127.0.0.1:$PORT" MCPPROXY_API_KEY="$key" LISTING_SWEEP=1 \
    "$PLAYWRIGHT_BIN" test tool-listing-fields.spec.ts
)
echo "tool listing sweep passed"
