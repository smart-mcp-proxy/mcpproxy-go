#!/usr/bin/env bash
#
# Spec 145 PR-3 remote sign-in sweep: runs e2e/web-ui-sweep/remote-signin.spec.ts
# against a scratch core with mcp_oauth_enabled and remote mode on, a public
# origin that points nowhere (https://tunnel.example.org: nothing is ever sent
# there), and two profiles: `shared` (allow_remote on) and `private` (off).
# The core starts with `env -i`, a scratch HOME and a scratch data dir, never
# ~/.mcpproxy or the real HOME. Creating a real remote sign-in request needs a
# tunnel, so the spec mocks the pending-request routes in the browser; every
# other call goes to the real core. See docs/development/web-ui-verification.md.
#
#   MCPPROXY_BINARY_PATH      mcpproxy binary (default: ./mcpproxy)
#   REMOTE_SWEEP_PORT         listen port (default 18397)
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
BINARY_PATH="${MCPPROXY_BINARY_PATH:-$REPO_ROOT/mcpproxy}"
SWEEP_DIR="$REPO_ROOT/e2e/web-ui-sweep"
PORT="${REMOTE_SWEEP_PORT:-18397}"
ROOT=$(mktemp -d)
PID=""
cleanup() {
  [[ -n "$PID" ]] && kill "$PID" 2>/dev/null || true
  rm -rf "$ROOT"
}
trap cleanup EXIT

[[ -x "$BINARY_PATH" ]] || { echo "mcpproxy binary not found: $BINARY_PATH" >&2; exit 1; }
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
 "mcp_oauth_enabled":true,
 "remote_oauth":{"enabled":true,"public_origin":"https://tunnel.example.org"},
 "profiles":[
  {"name":"shared","title":"Shared","servers":[],"allow_remote":true},
  {"name":"private","title":"Private","servers":[]}
 ],
 "mcpServers":[]}
CFG
env -i PATH="$PATH" HOME="$home" TMPDIR="$ROOT/tmp" HEADLESS=1 DO_NOT_TRACK=1 \
  "$BINARY_PATH" serve --config "$ROOT/config.json" --data-dir "$data" --listen "127.0.0.1:$PORT" \
  >"$ROOT/core.log" 2>&1 &
PID=$!

# Ready when the remote status route answers with remote mode on.
ok=""
for _ in $(seq 1 60); do
  kill -0 "$PID" 2>/dev/null || { cat "$ROOT/core.log" >&2; echo "core exited early" >&2; exit 1; }
  if curl -s --max-time 5 -H "X-API-Key: $key" "http://127.0.0.1:$PORT/api/v1/oauth/remote/status" 2>/dev/null | grep -q '"enabled":true'; then ok=1; break; fi
  sleep 1
done
[[ -n "$ok" ]] || { cat "$ROOT/core.log" >&2; echo "core not ready: remote mode is not on" >&2; exit 1; }

(
  cd "$SWEEP_DIR"
  MCPPROXY_BASE_URL="http://127.0.0.1:$PORT" MCPPROXY_API_KEY="$key" \
  REMOTE_SWEEP_PROFILE_ON=shared REMOTE_SWEEP_PROFILE_OFF=private \
    "$PLAYWRIGHT_BIN" test remote-signin.spec.ts
)
echo "remote sign-in sweep passed"
