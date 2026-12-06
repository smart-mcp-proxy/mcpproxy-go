#!/usr/bin/env bash
# Spec 145 PR-1/PR-2: end-to-end check of the remote choke point and remote
# browser sign-in against a real
# ./mcpproxy binary behind a local reverse proxy that behaves like a tunnel.
# A scratch data dir, a scratch HOME and high ports are used; nothing under
# ~/.mcpproxy is touched and nothing leaves the machine (no real tunnel).
#
# Two proxies sit in front of the scratch core:
#   A  "tunnel"    Host mcp.example.com + X-Forwarded-For/-Proto, CF-Connecting-IP, CF-Ray
#   B  "rewriting" Host rewritten to localhost:<port>, only CF-Ray added
# and the core is also called directly on 127.0.0.1 (local).
#
#   1. off and never used -> statuses through A, B and direct are recorded (baseline)
#   2. remote mode on      -> (hot reload) through A and B only the two metadata documents
#                             answer 200, with the configured origin as issuer; every other
#                             door (/mcp, /mcp/all, /mcp/s/x, REST, Web UI, /events, OAuth
#                             login doors) is 404 even with a valid API key; direct unchanged
#   2b. remote sign-in     -> register, authorize, waiting page (code only with the cookie),
#                             CLI approval by code, token exchange, MCP through the tunnel
#                             with the FR-022 tool surface; token class separation both
#                             ways; allow_remote off -> 403, on again -> 200; refresh
#                             rotation, and a replayed refresh token revokes the login
#   2c. desktop client     -> loopback registration refused until a client is marked
#                             --native; a web connector cannot use it; random-port return,
#                             exact path, code exchange, MCP, set-native off, revoke
#   3. remote mode off     -> still 404 through A and B (the marker stays), direct unchanged
#   4. restart             -> the marker survives a restart
#   5. reset while on      -> refused; reset while off -> accepted, removes remote clients
#   6. after reset         -> every status equals the baseline again
#
# Usage: ./scripts/test-remote-ingress-e2e.sh   (needs go, curl, jq)
#   PORT=19571      listen port of the scratch core (proxies use PORT+1, PORT+2)
#   MCPPROXY_BIN    use this binary instead of building one

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN_OVERRIDE="${MCPPROXY_BIN:-}"
while IFS= read -r v; do unset "$v"; done < <(compgen -e | grep -E '^(MCPPROXY_|MCPP_)')
WORK="$(mktemp -d)"
PORT="${PORT:-19571}"
PA=$((PORT + 1))
PB=$((PORT + 2))
API_KEY="e2e-remote-ingress-key"
ORIGIN="https://mcp.example.com"
DATA="$WORK/data"
HOME_DIR="$WORK/home"
BIN="${BIN_OVERRIDE:-$WORK/mcpproxy}"
CORE_PID=""
PROXY_PIDS=()
PASS=0
FAIL=0

cleanup() {
	[ -n "$CORE_PID" ] && kill "$CORE_PID" 2>/dev/null
	for p in "${PROXY_PIDS[@]+"${PROXY_PIDS[@]}"}"; do kill "$p" 2>/dev/null; done
	wait 2>/dev/null
	rm -rf "$WORK"
}
trap cleanup EXIT

ok()   { echo "  PASS: $*"; PASS=$((PASS + 1)); }
bad()  { echo "  FAIL: $*"; FAIL=$((FAIL + 1)); }
step() { echo; echo "== $*"; }
eq() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi; }
for t in curl jq go openssl; do command -v "$t" >/dev/null || { echo "missing tool: $t"; exit 2; }; done

mkdir -p "$DATA" "$HOME_DIR" "$WORK/proxy"
DATA_REAL="$(cd "$DATA" && pwd -P)"
if [ -z "$BIN_OVERRIDE" ]; then
	echo "building mcpproxy"
	(cd "$ROOT" && go build -o "$BIN" ./cmd/mcpproxy) || { echo "build failed"; exit 2; }
fi
for p in "$PORT" "$PA" "$PB"; do
	if curl -s --connect-timeout 2 --max-time 3 -o /dev/null "http://127.0.0.1:$p/"; then echo "port $p is in use"; exit 2; fi
done

# --- the tunnel-like reverse proxy (stdlib only, built outside the module) ---
cat >"$WORK/proxy/main.go" <<'EOF'
package main

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
)

func main() {
	mode, listen, target := os.Args[1], os.Args[2], os.Args[3]
	u, _ := url.Parse("http://" + target)
	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			switch mode {
			case "A":
				r.Out.Host = "mcp.example.com"
				r.Out.Header.Set("X-Forwarded-For", "203.0.113.7")
				r.Out.Header.Set("X-Forwarded-Proto", "https")
				r.Out.Header.Set("CF-Connecting-IP", "203.0.113.7")
				r.Out.Header.Set("CF-Ray", "8f00000000000000-AMS")
			case "B":
				r.Out.Host = "localhost:" + u.Port()
				r.Out.Header.Set("CF-Ray", "8f00000000000000-AMS")
			}
		},
	}
	if err := http.ListenAndServe(listen, rp); err != nil {
		panic(err)
	}
}
EOF
(cd "$WORK/proxy" && GOFLAGS= GO111MODULE=off go build -o "$WORK/tunnelproxy" main.go) || { echo "proxy build failed"; exit 2; }
"$WORK/tunnelproxy" A "127.0.0.1:$PA" "127.0.0.1:$PORT" >>"$WORK/proxyA.log" 2>&1 &
PROXY_PIDS+=($!)
"$WORK/tunnelproxy" B "127.0.0.1:$PB" "127.0.0.1:$PORT" >>"$WORK/proxyB.log" 2>&1 &
PROXY_PIDS+=($!)

# write_config REMOTE(true|false)
write_config() {
	cat >"$WORK/config.json.tmp" <<EOF
{
  "listen": "127.0.0.1:$PORT",
  "data_dir": "$DATA",
  "api_key": "$API_KEY",
  "require_mcp_auth": false,
  "enable_socket": false,
  "enable_web_ui": true,
  "mcp_oauth_enabled": true,
  "remote_oauth": { "enabled": $1, "public_origin": "$ORIGIN" },
  "profiles": [ { "name": "remote-ro", "max_tier": "read", "allow_remote": true } ],
  "mcpServers": [
    { "name": "dummy", "command": "true", "protocol": "stdio", "enabled": false }
  ]
}
EOF
	mv "$WORK/config.json.tmp" "$WORK/config.json"
}

start_core() {
	env HOME="$HOME_DIR" MCPPROXY_TELEMETRY=false \
		"$BIN" serve --config "$WORK/config.json" --data-dir "$DATA" --listen "127.0.0.1:$PORT" >>"$WORK/core.log" 2>&1 &
	CORE_PID=$!
	for _ in $(seq 1 100); do
		if curl -sf --connect-timeout 2 --max-time 5 -H "X-API-Key: $API_KEY" "http://127.0.0.1:$PORT/api/v1/status" >/dev/null; then
			[ -s "$DATA/config.db" ] || { echo "core is up but not on the scratch data dir"; return 1; }
			if command -v lsof >/dev/null; then
				local held
				held=$(lsof -nP -p "$CORE_PID" 2>/dev/null | awk '/config\.db$/ {print $NF}' | head -1)
				[ "$held" = "$DATA_REAL/config.db" ] || { echo "core opened '$held', not $DATA_REAL/config.db"; return 1; }
			fi
			return 0
		fi
		kill -0 "$CORE_PID" 2>/dev/null || return 1
		sleep 0.2
	done
	return 1
}

stop_core() {
	[ -n "$CORE_PID" ] && kill "$CORE_PID" 2>/dev/null
	wait "$CORE_PID" 2>/dev/null
	CORE_PID=""
}

INIT='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}'
# probe list: NAME|METHOD|PATH|EXTRA (body for POST)
PROBES=(
	"mcp|POST|/mcp|$INIT"
	"mcp-all|POST|/mcp/all|$INIT"
	"mcp-single|POST|/mcp/s/dummy|$INIT"
	"mcp-get|GET|/mcp|"
	"rest-status|GET|/api/v1/status|"
	"rest-servers|GET|/api/v1/servers|"
	"events|GET|/events|"
	"webui|GET|/ui/|"
	"root|GET|/|"
	"healthz|GET|/healthz|"
	"oauth-authorize|GET|/mcp/oauth/authorize|"
	"oauth-register|POST|/mcp/oauth/register|{}"
	"mcp-oauth|POST|/mcp/oauth/claude-code|$INIT"
	"as-meta-head|HEAD|/.well-known/oauth-authorization-server|"
	"as-meta-query|GET|/.well-known/oauth-authorization-server?x=1|"
	"pr-meta-root|GET|/.well-known/oauth-protected-resource|"
	"pr-meta-mcp|GET|/.well-known/oauth-protected-resource/mcp|"
)
META_AS="/.well-known/oauth-authorization-server"
META_PR="/.well-known/oauth-protected-resource/mcp/oauth/claude-code"

# code BASEURL METHOD PATH BODY -> status (000 on no answer); SSE is cut after 2 s
code() {
	local args=(-s -o /dev/null -w '%{http_code}' --max-time 2 -H "X-API-Key: $API_KEY" -H "Accept: application/json, text/event-stream")
	case "$2" in
	HEAD) args+=(-I) ;;
	POST) args+=(-X POST -H "Content-Type: application/json" --data-binary "$4") ;;
	*) args+=(-X "$2") ;;
	esac
	curl "${args[@]}" "$1$3" 2>/dev/null
}

# snapshot LABEL -> one "name via status" line per probe and door into $WORK/LABEL
snapshot() {
	: >"$WORK/$1"
	for p in "${PROBES[@]}" "as-meta|GET|$META_AS|" "pr-meta|GET|$META_PR|"; do
		IFS='|' read -r n m pa body <<<"$p"
		for via in direct:$PORT A:$PA B:$PB; do
			echo "$n ${via%%:*} $(code "http://127.0.0.1:${via#*:}" "$m" "$pa" "$body")" >>"$WORK/$1"
		done
	done
}

# remote_locked LABEL: through A and B every probe is 404
# While remote mode is on, /mcp/oauth/<id> is the remote MCP address: it
# answers 401 (sign in) instead of 404. Every other probe stays 404.
REMOTE_MCP_PROBES='^(mcp-oauth|oauth-register|oauth-authorize) '
remote_locked() {
	local leak want=404
	[ "$1" = "on" ] && want=401
	leak=$(awk '$2!="direct" && $3!="404"' <(grep -v -E '^(as-meta|pr-meta) ' "$WORK/$1" | grep -v -E "$REMOTE_MCP_PROBES"))
	leak+=$(awk -v w="$want" '$2!="direct" && $3!=w' <(grep -E "$REMOTE_MCP_PROBES" "$WORK/$1"))
	if [ -z "$leak" ]; then ok "$1: every non-metadata door is 404 through both proxies"; else bad "$1: remote reached a door: $(echo "$leak" | tr '\n' ';')"; fi
}
direct_same() {
	local d
	d=$(diff <(awk '$2=="direct"' "$WORK/baseline") <(awk '$2=="direct"' "$WORK/$1"))
	if [ -z "$d" ]; then ok "$1: direct (local) statuses equal the baseline"; else bad "$1: direct statuses changed: $(echo "$d" | tr '\n' ';')"; fi
}

step "1. off and never used (baseline)"
write_config false
start_core || { echo "core did not start"; tail -20 "$WORK/core.log"; exit 1; }
snapshot baseline
eq "baseline: /mcp through B is served locally (remote mode never used)" "200" "$(awk '$1=="mcp" && $2=="B" {print $3}' "$WORK/baseline")"
eq "baseline: REST through B is served locally" "200" "$(awk '$1=="rest-status" && $2=="B" {print $3}' "$WORK/baseline")"

step "2. remote mode on (hot reload)"
write_config true
on=0
for _ in $(seq 1 50); do
	[ "$(code "http://127.0.0.1:$PA" GET "$META_AS" "")" = "200" ] && { on=1; break; }
	sleep 0.2
done
eq "remote mode switched on by hot reload" "1" "$on"
snapshot on
remote_locked on
direct_same on
for via in A:$PA B:$PB; do
	for m in "$META_AS" "$META_PR"; do
		eq "on: $m through ${via%%:*}" "200" "$(code "http://127.0.0.1:${via#*:}" GET "$m" "")"
	done
	iss=$(curl -s --max-time 3 "http://127.0.0.1:${via#*:}$META_AS" | jq -r '.issuer, .authorization_response_iss_parameter_supported' | tr '\n' ' ')
	eq "on: issuer is the configured origin, iss supported (${via%%:*})" "$ORIGIN true " "$iss"
	res=$(curl -s --max-time 3 "http://127.0.0.1:${via#*:}$META_PR" | jq -r '.resource')
	eq "on: resource is under the configured origin (${via%%:*})" "$ORIGIN/mcp/oauth/claude-code" "$res"
done
eq "on: a remote credential on a local request is refused" "401" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 -H 'Authorization: Bearer mcp_rat_x' "http://127.0.0.1:$PORT/api/v1/status")"
eq "on: a forged Host on a direct request is remote" "404" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 -H "X-API-Key: $API_KEY" -H 'Host: mcp.example.com' "http://127.0.0.1:$PORT/api/v1/status")"

step "2b. remote sign-in through the tunnel"
A="http://127.0.0.1:$PA"
cli() { env HOME="$HOME_DIR" "$BIN" "$@" --config "$WORK/config.json" 2>&1; }
REDIRECT="https://chatgpt.com/connector_platform_oauth_redirect"
RESOURCE="$ORIGIN/mcp/oauth/chatgpt"
out=$(cli oauth remote clients add chatgpt --profile remote-ro --name ChatGPT -o json)
eq "client add binds the allow_remote profile" "remote-ro" "$(echo "$out" | jq -r '.profile' 2>/dev/null)"
reg=$(curl -s --max-time 3 -X POST -H 'Content-Type: application/json' \
	--data "{\"redirect_uris\":[\"$REDIRECT\"],\"client_name\":\"ChatGPT\",\"token_endpoint_auth_method\":\"none\"}" "$A/oauth/register")
REG=$(echo "$reg" | jq -r '.client_id // empty')
[ -n "$REG" ] && ok "registration through the tunnel" || bad "registration: $reg"
eq "a registration naming an unlisted redirect is refused" "400" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 -X POST -H 'Content-Type: application/json' \
	--data '{"redirect_uris":["https://evil.example/cb"],"token_endpoint_auth_method":"none"}' "$A/oauth/register")"
VERIFIER="e2e-verifier-0123456789-0123456789-0123456789-abcdef"
CHALLENGE=$(printf %s "$VERIFIER" | openssl dgst -binary -sha256 | openssl base64 -A | tr '+/' '-_' | tr -d '=')
enc() { jq -rn --arg v "$1" '$v|@uri'; }
AUTHZ="/oauth/authorize?response_type=code&client_id=$(enc "$REG")&redirect_uri=$(enc "$REDIRECT")&state=st-e2e&code_challenge=$CHALLENGE&code_challenge_method=S256&resource=$(enc "$RESOURCE")"
hdr=$(curl -s -D - -o /dev/null --max-time 3 "$A$AUTHZ")
loc=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="location" {print $2}')
COOKIE=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="set-cookie" {print $2}' | cut -d';' -f1)
case "$loc" in "$ORIGIN/oauth/wait?request="*) ok "authorize redirects to the waiting page on the public origin" ;; *) bad "authorize location: '$loc'" ;; esac
case "$COOKIE" in __Host-mcpproxy-wait-*) ok "authorize sets the __Host- waiting cookie" ;; *) bad "cookie: '$COOKIE'" ;; esac
echo "$hdr" | tr -d '\r' | grep -i '^set-cookie:' | grep -qi 'secure' && grep -qi httponly <<<"$hdr" && ok "waiting cookie is Secure and HttpOnly" || bad "waiting cookie flags"
WAIT="${loc#"$ORIGIN"}"
page=$(curl -s --max-time 3 -H "Cookie: $COOKIE" "$A$WAIT")
UCODE=$(echo "$page" | sed -n 's/.*letter-spacing:.15em">\([^<]*\)<.*/\1/p' | head -1)
[ -n "$UCODE" ] && ok "waiting page shows the code to the browser that started it" || bad "no code on the waiting page"
nocookie=$(curl -s --max-time 3 "$A$WAIT")
if [ -n "$UCODE" ] && ! grep -qF "$UCODE" <<<"$nocookie"; then ok "another browser does not see the code"; else bad "code visible without the cookie"; fi
list=$(cli oauth requests list -o json)
eq "the request is listed locally" "chatgpt" "$(echo "$list" | jq -r '.requests[0].client_id' 2>/dev/null)"
if [ -n "$UCODE" ] && ! grep -qF "$UCODE" <<<"$list"; then ok "the local list never shows the code"; else bad "code in the local list"; fi
eq "requests are not reachable through the tunnel" "404" "$(code "$A" GET /api/v1/oauth/remote/requests "")"
cli oauth requests approve --code WRNG-CODE >/dev/null; eq "a wrong code is refused" "1" "$?"
out=$(cli oauth requests approve --code "$UCODE")
case "$out" in *"Approved: chatgpt"*) ok "approve by code" ;; *) bad "approve: $out" ;; esac
hdr=$(curl -s -D - -o /dev/null --max-time 3 -H "Cookie: $COOKIE" "$A$WAIT")
back=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="location" {print $2}')
case "$back" in "$REDIRECT?"*) ok "waiting page returns the browser to the client" ;; *) bad "return location: '$back'" ;; esac
ACODE=$(jq -rn --arg u "$back" '$u|capture("[?&]code=(?<c>[^&]+)").c' 2>/dev/null)
case "$back" in *"state=st-e2e"*"iss="*|*"iss="*"state=st-e2e"*) ok "redirect carries state and iss" ;; *) bad "redirect params: $back" ;; esac
tok() { curl -s --max-time 3 -X POST -H 'Content-Type: application/x-www-form-urlencoded' --data "$1" "$A/oauth/token"; }
t=$(tok "grant_type=authorization_code&code=$ACODE&redirect_uri=$(enc "$REDIRECT")&client_id=$(enc "$REG")&code_verifier=$VERIFIER&resource=$(enc "$RESOURCE")")
AT=$(echo "$t" | jq -r '.access_token // empty'); RT=$(echo "$t" | jq -r '.refresh_token // empty')
case "$AT" in mcp_rat_*) ok "code exchange issues a remote access token" ;; *) bad "token: $t" ;; esac
case "$RT" in mcp_rrt_*) ok "and a remote refresh token" ;; *) bad "refresh token: '$RT'" ;; esac
t2=$(tok "grant_type=authorization_code&code=$ACODE&redirect_uri=$(enc "$REDIRECT")&client_id=$(enc "$REG")&code_verifier=$VERIFIER&resource=$(enc "$RESOURCE")")
eq "a code is single-use" "invalid_grant" "$(echo "$t2" | jq -r '.error')"

# mcp VIA PATH BEARER BODY [SESSION] [PROTOCOL-VERSION] -> status; body in $WORK/mcp.out, session id in $WORK/mcp.sid
mcp() {
	local args=(-s -D "$WORK/mcp.hdr" -o "$WORK/mcp.out" -w '%{http_code}' --max-time 5 -X POST
		-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data-binary "$4")
	[ -n "$3" ] && args+=(-H "Authorization: Bearer $3")
	[ -n "${5:-}" ] && args+=(-H "Mcp-Session-Id: $5")
	[ -n "${6:-}" ] && args+=(-H "Mcp-Protocol-Version: $6" -H "Mcp-Method: $(jq -r '.method' <<<"$4")" -A 'openai-mcp/1.0.0')
	curl "${args[@]}" "$1$2" 2>/dev/null
	tr -d '\r' <"$WORK/mcp.hdr" | awk -F': ' 'tolower($1)=="mcp-session-id" {print $2}' >"$WORK/mcp.sid"
}
# mcpbody: the JSON-RPC message of the last answer (plain JSON or one SSE event)
mcpbody() { { sed -n 's/^data: //p' "$WORK/mcp.out"; grep -v '^\(data\|event\|id\):' "$WORK/mcp.out"; } | jq -c 'select(type=="object")' 2>/dev/null | head -1; }
# The first request of a signed-in ChatGPT connector (2026-07-28 protocol): it
# must get "method not found" for its id, not an HTTP refusal, so it falls back
# to initialize.
eq "remote MCP: 2026-07-28 server/discover is answered" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":0,"method":"server/discover","params":{}}' "" 2026-07-28)"
eq "server/discover: method not found for its id" "0 -32601 null" "$(mcpbody | jq -r '"\(.id) \(.error.code) \(.result)"')"
st=$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "" 2026-07-28)
eq "remote MCP: 2026-07-28 tools/list without initialize is not served" "400 true" "$st $(mcpbody | jq -r '.error != null and .result == null')"
eq "remote MCP: initialize with the remote token" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" "$INIT")"
SID=$(cat "$WORK/mcp.sid")
mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","method":"notifications/initialized"}' "$SID" >/dev/null
eq "remote MCP: tools/list" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' "$SID")"
tools=$(sed -n 's/^data: //p' "$WORK/mcp.out" | jq -r '.result.tools[].name' 2>/dev/null; jq -r '.result.tools[].name' "$WORK/mcp.out" 2>/dev/null)
grep -qx retrieve_tools <<<"$tools" && ok "remote tool surface lists retrieve_tools" || bad "remote tools: $(echo "$tools" | tr '\n' ' ')"
leaked=$(grep -x -E 'upstream_servers|quarantine_security|code_execution|profiles|set_profile|search_servers' <<<"$tools")
[ -z "$leaked" ] && ok "remote tool surface hides admin and code tools" || bad "remote surface lists: $(echo "$leaked" | tr '\n' ' ')"
mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"upstream_servers","arguments":{"operation":"list"}}}' "$SID" >/dev/null
grep -q '"error"\|"isError":true' "$WORK/mcp.out" && ! grep -q '"servers"' "$WORK/mcp.out" && ok "calling a hidden tool fails" || bad "hidden tool call: $(head -c 300 "$WORK/mcp.out")"
eq "remote MCP: tools/call retrieve_tools" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"retrieve_tools","arguments":{"query":"echo"}}}' "$SID")"
eq "retrieve_tools answers with a result" "true" "$(mcpbody | jq -r '.result != null and (.result.isError // false) == false')"
for m in prompts/list logging/setLevel resources/list subscriptions/listen; do
	body=$(printf '{"jsonrpc":"2.0","id":4,"method":"%s","params":{}}' "$m")
	eq "remote MCP: $m is not served" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" "$body" "$SID")"
	eq "$m: method not found for its id" "4 -32601 null" "$(mcpbody | jq -r '"\(.id) \(.error.code) \(.result)"')"
done
# wave_call N: one ChatGPT tool call as seen in the 2026-12-06 tunnel log: a full
# new session (discover, initialize twice, initialized, a GET stream) then
# tools/call. Every status goes to $WORK/wave.N; the stream is left open.
wave_call() {
	local n=$1 d sid st
	d="$WORK/wave.$n"
	local base=(-s --max-time 10 -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream'
		-H "Authorization: Bearer $AT" -A 'openai-mcp/1.0.0')
	: >"$d"
	curl "${base[@]}" -o /dev/null -w '%{http_code}\n' -H 'Mcp-Protocol-Version: 2026-07-28' -H 'Mcp-Method: server/discover' \
		--data-binary '{"jsonrpc":"2.0","id":0,"method":"server/discover","params":{}}' "$A/mcp/oauth/chatgpt" >>"$d"
	curl "${base[@]}" -o /dev/null -w '%{http_code}\n' --data-binary "$INIT" "$A/mcp/oauth/chatgpt" >>"$d"
	sid=$(curl "${base[@]}" -D - -o /dev/null --data-binary "$INIT" "$A/mcp/oauth/chatgpt" | tee "$d.hdr" |
		tr -d '\r' | awk -F': ' 'tolower($1)=="mcp-session-id" {print $2}')
	head -1 "$d.hdr" | awk '{print $2}' >>"$d"
	curl "${base[@]}" -o /dev/null -w '%{http_code}\n' -H "Mcp-Session-Id: $sid" \
		--data-binary '{"jsonrpc":"2.0","method":"notifications/initialized"}' "$A/mcp/oauth/chatgpt" >>"$d"
	curl -s -o /dev/null --max-time 60 -H "Authorization: Bearer $AT" -H "Mcp-Session-Id: $sid" \
		-H 'Accept: text/event-stream' "$A/mcp/oauth/chatgpt" &
	echo $! >"$d.pid"
	st=$(curl "${base[@]}" -o "$d.out" -w '%{http_code}' -H "Mcp-Session-Id: $sid" \
		--data-binary "{\"jsonrpc\":\"2.0\",\"id\":$n,\"method\":\"tools/call\",\"params\":{\"name\":\"retrieve_tools\",\"arguments\":{\"query\":\"echo\"}}}" \
		"$A/mcp/oauth/chatgpt")
	echo "call $st" >>"$d"
}
# stop_waves ends the streams wave_call left open (never a bare wait: the core
# and the proxies are children of this shell too).
stop_waves() {
	local f p
	for f in "$WORK"/wave.*.pid; do
		[ -f "$f" ] || continue
		p=$(cat "$f"); kill "$p" 2>/dev/null; rm -f "$f"
	done
}

# 10 tool calls at once on one sign-in, each in its own full session: no 429.
WAVE_PIDS=()
for i in $(seq 1 10); do wave_call "$i" & WAVE_PIDS+=($!); done
wait "${WAVE_PIDS[@]}"
[ "${E2E_DEBUG:-}" ] && for i in 1 2; do echo "--- wave.$i"; cat "$WORK/wave.$i" "$WORK/wave.$i.out"; done
eq "10 parallel ChatGPT sessions: every tools/call 200" "10" "$(cat "$WORK"/wave.[0-9] "$WORK"/wave.10 | grep -c '^call 200$')"
eq "10 parallel ChatGPT sessions: no 429 anywhere" "0" "$(cat "$WORK"/wave.[0-9] "$WORK"/wave.10 | grep -c '429')"
good=0
for o in "$WORK"/wave.*.out; do
	{ sed -n 's/^data: //p' "$o"; grep -v '^\(data\|event\|id\):' "$o"; } | jq -e 'select(type=="object") | select(.error == null and .result != null and (.result.isError // false) == false)' >/dev/null 2>&1 && good=$((good + 1))
done
eq "10 parallel ChatGPT sessions: every call has a result, no error" "10" "$good"
stop_waves; rm -f "$WORK"/wave.*
sleep 6 # the wave spent 60 of the sign-in's burst of 150; let it refill

# ChatGPT never closes old sessions or streams: past 16 open streams a sign-in's
# new stream ends its own oldest one, and tool calls keep working.
for i in $(seq 1 18); do wave_call "$i"; done
sleep 0.5
open=0; for f in "$WORK"/wave.*.pid; do kill -0 "$(cat "$f")" 2>/dev/null && open=$((open + 1)); done
eq "18 sessions with open streams: the oldest were ended (16 stay open)" "16" "$open"
eq "18 sessions with open streams: every tools/call 200" "18" "$(cat "$WORK"/wave.[0-9] "$WORK"/wave.[0-9][0-9] | grep -c '^call 200$')"
stop_waves; rm -f "$WORK"/wave.*

# A flood is still refused, the MCP way: 429, Retry-After, JSON-RPC error.
mcp "$A" /mcp/oauth/chatgpt "$AT" "$INIT" >/dev/null
FS=$(cat "$WORK/mcp.sid")
mkdir -p "$WORK/flood"
seq 1 400 | xargs -P 32 -I{} curl -s -D "$WORK/flood/{}.hdr" -o "$WORK/flood/{}.out" --max-time 10 -X POST \
	-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -H "Authorization: Bearer $AT" \
	-H "Mcp-Session-Id: $FS" --data-binary '{"jsonrpc":"2.0","id":{},"method":"ping"}' "$A/mcp/oauth/chatgpt"
n429=$(grep -l '^HTTP/1.1 429' "$WORK"/flood/*.hdr | wc -l | tr -d ' ')
[ "$n429" -gt 0 ] && ok "a flood of 400 requests is refused ($n429 x 429)" || bad "a flood of 400 requests got no 429"
f=$(grep -l '^HTTP/1.1 429' "$WORK"/flood/*.hdr | head -1)
grep -qi '^retry-after: [0-9]' "$f" && ok "the 429 carries Retry-After" || bad "429 without Retry-After: $(tr -d '\r' <"$f" | tr '\n' ' ')"
f=$(grep -l 'too many requests for this sign-in' "$WORK"/flood/*.out | head -1)
[ -n "$f" ] && ok "the flood hits the sign-in's rate budget" || bad "no rate-budget refusal in the flood"
eq "the rate refusal is a JSON-RPC error" "2.0 -32002 true" "$(jq -r '"\(.jsonrpc) \(.error.code) \(has("id") and .id == null)"' "$f")"
eq "the rate refusal is HTTP 429" "429" "$(head -1 "${f%.out}.hdr" | awk '{print $2}')"
grep -qi '^retry-after: [0-9]' "${f%.out}.hdr" && ok "the rate refusal carries Retry-After" || bad "rate 429 without Retry-After"
sleep 16 # let the sign-in's budget refill for the steps below
eq "remote MCP: a notification outside the list is refused" "403" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}' "$FS")"
eq "remote MCP: a smuggled case-variant method is refused" "403" "$(mcp "$A" /mcp/oauth/chatgpt "$AT" '{"jsonrpc":"2.0","id":6,"method":"ping","Method":"prompts/list"}' "$FS")"
eq "remote MCP: another client's address" "401" "$(mcp "$A" /mcp/oauth/claude-code "$AT" "$INIT")"
eq "remote MCP: the API key as bearer" "401" "$(mcp "$A" /mcp/oauth/chatgpt "$API_KEY" "$INIT")"
eq "remote MCP: no bearer" "401" "$(mcp "$A" /mcp/oauth/chatgpt "" "$INIT")"
eq "remote token on the local /mcp" "401" "$(mcp "http://127.0.0.1:$PORT" /mcp "$AT" "$INIT")"
eq "remote token on the local /mcp/oauth/chatgpt" "401" "$(mcp "http://127.0.0.1:$PORT" /mcp/oauth/chatgpt "$AT" "$INIT")"
eq "remote token on /mcp through the tunnel" "404" "$(mcp "$A" /mcp "$AT" "$INIT")"

cli profile update remote-ro --allow-remote off >/dev/null; eq "allow_remote switched off" "0" "$?"
st=""
for _ in $(seq 1 25); do st=$(mcp "$A" /mcp/oauth/chatgpt "$AT" "$INIT"); [ "$st" = "403" ] && break; sleep 0.2; done
eq "allow_remote off: the remote login is refused" "403" "$st"
eq "allow_remote off: refresh is refused" "invalid_grant" "$(tok "grant_type=refresh_token&refresh_token=$RT&client_id=$(enc "$REG")&resource=$(enc "$RESOURCE")" | jq -r '.error')"
cli profile update remote-ro --allow-remote on >/dev/null; eq "allow_remote switched on" "0" "$?"
for _ in $(seq 1 25); do st=$(mcp "$A" /mcp/oauth/chatgpt "$AT" "$INIT"); [ "$st" = "200" ] && break; sleep 0.2; done
eq "allow_remote on again: the same token works" "200" "$st"
t=$(tok "grant_type=refresh_token&refresh_token=$RT&client_id=$(enc "$REG")&resource=$(enc "$RESOURCE")")
case "$(echo "$t" | jq -r '.access_token // empty')" in mcp_rat_*) ok "refresh rotates the remote tokens" ;; *) bad "refresh: $t" ;; esac
AT2=$(echo "$t" | jq -r '.access_token // empty')
eq "the new access token works" "200" "$(mcp "$A" /mcp/oauth/chatgpt "$AT2" "$INIT")"
eq "a rotated refresh token is not reusable" "invalid_grant" "$(tok "grant_type=refresh_token&refresh_token=$RT&client_id=$(enc "$REG")&resource=$(enc "$RESOURCE")" | jq -r '.error')"
eq "replaying it revoked the login" "401" "$(mcp "$A" /mcp/oauth/chatgpt "$AT2" "$INIT")"

step "2c. desktop client (Codex-shaped loopback return, random port)"
# Codex registers http://127.0.0.1:<port>/callback (its listener is bound
# first; the path is /callback because the metadata advertises
# authorization_response_iss_parameter_supported) with application_type native.
CBPORT=$((20000 + RANDOM % 20000)); CBPORT2=$((CBPORT + 1 + RANDOM % 1000))
LREDIRECT="http://127.0.0.1:$CBPORT/callback"
LREDIRECT2="http://127.0.0.1:$CBPORT2/callback"
LREG_BODY="{\"redirect_uris\":[\"$LREDIRECT\"],\"client_name\":\"Codex\",\"token_endpoint_auth_method\":\"none\",\"application_type\":\"native\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"response_types\":[\"code\"]}"
eq "loopback registration refused while no desktop client exists" "400" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 -X POST -H 'Content-Type: application/json' --data "$LREG_BODY" "$A/oauth/register")"
out=$(cli oauth remote clients add codex --profile remote-ro --name Codex --native -o json)
eq "client add --native marks a desktop client" "true" "$(echo "$out" | jq -r '.native' 2>/dev/null)"
# Registration is budgeted per address (burst 3, 5/min): wait for a token.
# The refused spellings (127.1, 127.0.0.1.evil, userinfo, custom schemes)
# are covered by the unit tests.
sleep 13
lreg=$(curl -s --max-time 3 -X POST -H 'Content-Type: application/json' --data "$LREG_BODY" "$A/oauth/register")
LREG=$(echo "$lreg" | jq -r '.client_id // empty')
[ -n "$LREG" ] && ok "loopback registration accepted once a desktop client exists" || bad "loopback registration: $lreg"
LRES="$ORIGIN/mcp/oauth/codex"
lauthz() { echo "/oauth/authorize?response_type=code&client_id=$(enc "$LREG")&redirect_uri=$(enc "$1")&state=st-codex&code_challenge=$CHALLENGE&code_challenge_method=S256&resource=$(enc "$2")"; }
hdr=$(curl -s -D - -o /dev/null --max-time 3 "$A$(lauthz "$LREDIRECT" "$RESOURCE")")
eq "a web connector (chatgpt) cannot use the loopback return" "400" "$(echo "$hdr" | head -1 | awk '{print $2}')"
echo "$hdr" | tr -d '\r' | grep -qi '^location:' && bad "loopback refusal redirected" || ok "loopback refusal does not redirect"
hdr=$(curl -s -D - -o /dev/null --max-time 3 "$A$(lauthz "http://127.0.0.1:$CBPORT/callback/x" "$LRES")")
eq "a different loopback path is refused" "400" "$(echo "$hdr" | head -1 | awk '{print $2}')"
hdr=$(curl -s -D - -o /dev/null --max-time 3 "$A$(lauthz "$LREDIRECT2" "$LRES")")
loc=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="location" {print $2}')
LCOOKIE=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="set-cookie" {print $2}' | cut -d';' -f1)
case "$loc" in "$ORIGIN/oauth/wait?request="*) ok "desktop client authorize on another port goes to the waiting page" ;; *) bad "desktop authorize location: '$loc'" ;; esac
LWAIT="${loc#"$ORIGIN"}"
page=$(curl -s --max-time 3 -H "Cookie: $LCOOKIE" "$A$LWAIT")
LCODE=$(echo "$page" | sed -n 's/.*letter-spacing:.15em">\([^<]*\)<.*/\1/p' | head -1)
grep -q "a desktop app" <<<"$page" && grep -qF "127.0.0.1:$CBPORT2" <<<"$page" && ok "waiting page names a desktop app and its loopback address" || bad "desktop waiting page: $(head -c 400 <<<"$page")"
list=$(cli oauth requests list -o json)
eq "the local request view marks the desktop client" "true" "$(echo "$list" | jq -r '.requests[] | select(.client_id=="codex") | .native' 2>/dev/null)"
out=$(cli oauth requests approve --code "$LCODE")
case "$out" in *"Approved: codex"*) ok "desktop sign-in approved by code" ;; *) bad "desktop approve: $out" ;; esac
hdr=$(curl -s -D - -o /dev/null --max-time 3 -H "Cookie: $LCOOKIE" "$A$LWAIT")
back=$(echo "$hdr" | tr -d '\r' | awk -F': ' 'tolower($1)=="location" {print $2}')
case "$back" in "$LREDIRECT2?code="*) ok "the browser returns to the loopback port the client asked for" ;; *) bad "desktop return location: '$back'" ;; esac
LACODE=$(jq -rn --arg u "$back" '$u|capture("[?&]code=(?<c>[^&]+)").c' 2>/dev/null)
t=$(tok "grant_type=authorization_code&code=$LACODE&redirect_uri=$(enc "$LREDIRECT2")&client_id=$(enc "$LREG")&code_verifier=$VERIFIER&resource=$(enc "$LRES")")
LAT=$(echo "$t" | jq -r '.access_token // empty')
case "$LAT" in mcp_rat_*) ok "desktop code exchange issues a remote access token" ;; *) bad "desktop token: $t" ;; esac
eq "desktop client: MCP initialize through the tunnel" "200" "$(mcp "$A" /mcp/oauth/codex "$LAT" "$INIT")"
eq "desktop token on another client's address" "401" "$(mcp "$A" /mcp/oauth/chatgpt "$LAT" "$INIT")"
eq "desktop token on the local /mcp" "401" "$(mcp "http://127.0.0.1:$PORT" /mcp "$LAT" "$INIT")"
# Authorization is budgeted per address too (burst 5, 10/min).
sleep 7
out=$(cli oauth remote clients set-native codex off -o json)
eq "set-native off" "false" "$(echo "$out" | jq -r '.native' 2>/dev/null)"
hdr=$(curl -s -D - -o /dev/null --max-time 3 "$A$(lauthz "$LREDIRECT2" "$LRES")")
eq "after set-native off the loopback return is refused" "400" "$(echo "$hdr" | head -1 | awk '{print $2}')"
out=$(cli oauth remote clients revoke codex)
case "$out" in *"1 login(s) revoked"*) ok "revoke ends the desktop login" ;; *) bad "desktop revoke: $out" ;; esac
eq "revoked desktop token" "401" "$(mcp "$A" /mcp/oauth/codex "$LAT" "$INIT")"
write_config true   # restore the file the CLI rewrote
sleep 0.5

step "3. remote mode off after use"
write_config false
off=0
for _ in $(seq 1 50); do
	[ "$(code "http://127.0.0.1:$PA" GET "$META_AS" "")" = "404" ] && { off=1; break; }
	sleep 0.2
done
eq "remote mode switched off by hot reload" "1" "$off"
snapshot off
remote_locked off
eq "off: AS metadata through A" "404" "$(awk '$1=="as-meta" && $2=="A" {print $3}' "$WORK/off")"
direct_same off

step "4. restart keeps the marker"
stop_core
start_core || { echo "core did not restart"; tail -20 "$WORK/core.log"; exit 1; }
snapshot restart
remote_locked restart
eq "restart: AS metadata through B" "404" "$(awk '$1=="as-meta" && $2=="B" {print $3}' "$WORK/restart")"
direct_same restart

step "5. reset"
write_config true
for _ in $(seq 1 50); do [ "$(code "http://127.0.0.1:$PA" GET "$META_AS" "")" = "200" ] && break; sleep 0.2; done
out=$(env HOME="$HOME_DIR" "$BIN" oauth remote reset --config "$WORK/config.json" 2>&1)
rc=$?
eq "reset while on exits 1" "1" "$rc"
case "$out" in *"remote mode is on"*) ok "reset while on names the reason" ;; *) bad "reset while on: '$out'" ;; esac
write_config false
for _ in $(seq 1 50); do [ "$(code "http://127.0.0.1:$PA" GET "$META_AS" "")" = "404" ] && break; sleep 0.2; done
eq "remote reset is not reachable through the tunnel" "404" "$(code "http://127.0.0.1:$PA" POST /api/v1/oauth/remote/reset "")"
out=$(env HOME="$HOME_DIR" "$BIN" oauth remote reset --config "$WORK/config.json" -o json 2>&1)
eq "reset while off is accepted" "true" "$(echo "$out" | jq -r '.reset' 2>/dev/null)"
n=$(echo "$out" | jq -r '.logins_revoked' 2>/dev/null)
# The only login was already revoked by the refresh replay above.
eq "reset reports the logins it revoked" "0" "$n"
eq "reset removed the remote clients" "0" "$(cli oauth remote clients list -o json | jq -r '.clients | length' 2>/dev/null)"

step "6. after reset: back to the baseline"
snapshot after
d=$(diff "$WORK/baseline" "$WORK/after")
if [ -z "$d" ]; then ok "every status through A, B and direct equals the baseline"; else bad "statuses differ from baseline: $(echo "$d" | tr '\n' ';')"; fi

stop_core
echo
echo "statuses (probe via baseline on off restart after):"
paste -d' ' "$WORK/baseline" <(awk '{print $3}' "$WORK/on") <(awk '{print $3}' "$WORK/off") <(awk '{print $3}' "$WORK/restart") <(awk '{print $3}' "$WORK/after") | column -t
echo
echo "passed: $PASS  failed: $FAIL"
[ "$FAIL" -eq 0 ]
