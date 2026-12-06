# Spec 145 FR-041: manual check through a real tunnel

This check needs a Cloudflare account, a ChatGPT plan with custom MCP connectors (Business,
Enterprise or Edu), and a claude.ai account. It was **not** run by the agent that built the
feature: an agent must not use the maintainer's Cloudflare account or real `~/.mcpproxy`.
Run it yourself and fill in the record at the end.

Use a scratch data directory so your everyday MCPProxy is untouched.

## 0. Build and start a scratch core

```bash
cd ~/repos/mcpproxy-go && git switch main && git pull
make build                      # frontend + backend: a bare `go build` has no Web UI
cp mcpproxy /tmp/mcpproxy-remote
mkdir -p /tmp/mcpproxy-remote-data
KEY=$(openssl rand -hex 16); echo "scratch API key: $KEY"
cat > /tmp/mcpproxy-remote-data/mcp_config.json <<JSON
{
  "listen": "127.0.0.1:18080",
  "api_key": "$KEY",
  "require_mcp_auth": true,
  "mcp_oauth_enabled": true,
  "remote_oauth": {
    "enabled": true,
    "public_origin": "https://<your-hostname>",
    "client_ip_header": "CF-Connecting-IP"
  },
  "mcpServers": [
    { "name": "everything", "command": "npx", "args": ["-y", "@modelcontextprotocol/server-everything"], "protocol": "stdio", "enabled": true }
  ]
}
JSON
env -u MCPPROXY_TRAY_ENDPOINT -u MCPPROXY_API_KEY -u MCPPROXY_LISTEN \
  /tmp/mcpproxy-remote serve -c /tmp/mcpproxy-remote-data/mcp_config.json -d /tmp/mcpproxy-remote-data
```

Remote mode is on from the first start, before any tunnel exists (start the tunnel only after
this, step 2).

In a second terminal define a function for the commands below. It clears the variables that
could point the CLI at your everyday core; the CLI then reaches the scratch core through the
socket in the scratch data directory:

```bash
mcpx() { env -u MCPPROXY_TRAY_ENDPOINT -u MCPPROXY_API_KEY -u MCPPROXY_LISTEN \
  /tmp/mcpproxy-remote -c /tmp/mcpproxy-remote-data/mcp_config.json -d /tmp/mcpproxy-remote-data "$@"; }
mcpx doctor          # must show "Remote mode: on, public address https://<your-hostname>"
```

Open the scratch Web UI at `http://127.0.0.1:18080/ui/?apikey=<scratch API key>` and approve the
`everything` server so it has tools.

## 1. Profile and clients

```bash
mcpx profile create remote-ro --servers everything --max-tier read   # or with the Web UI
mcpx profile update remote-ro --allow-remote on
mcpx oauth remote clients add chatgpt --profile remote-ro --name ChatGPT
mcpx oauth remote clients add claude  --profile remote-ro --name Claude
```

Check in the Web UI: **Profiles → remote-ro** shows "Allow remote connection through the
tunnel" ticked; **Clients → Remote** lists both clients as able to sign in.

## 2. Tunnel

```bash
cloudflared tunnel login
cloudflared tunnel create mcpproxy-check
cloudflared tunnel route dns mcpproxy-check <your-hostname>
cat > /tmp/cloudflared-check.yml <<'YAML'
tunnel: mcpproxy-check
credentials-file: /Users/<you>/.cloudflared/<tunnel-id>.json
ingress:
  - hostname: <your-hostname>
    service: http://localhost:18080
  - service: http_status:404
YAML
cloudflared tunnel --config /tmp/cloudflared-check.yml run
```

## 2a. Header inventory (FR-041 asks for the header names)

MCPProxy does not log request headers. To record them, point the tunnel at a throwaway
header-printing server for one request, then back:

```bash
python3 -c 'import http.server as h
class H(h.BaseHTTPRequestHandler):
    def do_GET(self):
        print(sorted(self.headers.keys()), "Host:", self.headers.get("Host")); self.send_response(404); self.end_headers()
h.HTTPServer(("127.0.0.1", 18081), H).serve_forever()'
```

Stop `cloudflared`, change `service: http://localhost:18080` to `http://localhost:18081` in
`/tmp/cloudflared-check.yml`, start it, run `curl -s https://<your-hostname>/x` from outside,
record the printed names and `Host`, then stop the printer, change the service back to
`18080` and restart `cloudflared`.

## 3. Setup check (FR-036) — from outside the tunnel (phone hotspot is fine)

```bash
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/api/v1/status   # expect 404
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/mcp             # expect 404
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/ui/             # expect 404
curl -s https://<your-hostname>/.well-known/oauth-authorization-server | grep -o '"issuer":"[^"]*"'   # must print https://<your-hostname>
curl -s https://<your-hostname>/.well-known/oauth-protected-resource/mcp/oauth/chatgpt
```

Then `mcpx doctor`: the **Remote Sign-in** section must count the requests above as remote.
Record which signal classified them (`classified_last_24h` in `mcpx doctor -o json`).

## 4. ChatGPT (web)

1. Following OpenAI's current help page for custom MCP connectors, create a connector with URL `https://<your-hostname>/mcp/oauth/chatgpt`,
   OAuth authentication.
2. A window opens on your hostname showing **Waiting for approval** and a code.
3. Approve once from the **Web UI** (Clients → Remote → type the code → Approve). For a second
   run, approve from the **CLI** (`mcpx oauth requests approve --code <code>`), and once
   **Deny** to see ChatGPT's error.
4. On macOS: the tray shows "Remote sign-in request for ChatGPT — code shown in the requesting
   browser" (only if the scratch core is the one the tray manages; otherwise skip).
5. ChatGPT lists the tools of `remote-ro`. Call a read-only tool (`everything` `echo`).
6. Refresh: access tokens last one hour. Leave the connector alone for more than an hour, then
   call a tool again without approving anything: it works only if the refresh worked.
   (Revoking and signing in again tests a new sign-in, not a refresh.)
7. On a new sign-in, type three **different** wrong codes (the same wrong code counts once):
   nothing is approved and the Web UI shows the error; then type the right one.
8. Try the connector from the ChatGPT iOS or Android app; record what happens (OpenAI says
   web only).
9. Record whether "Dots" can use the connector.

## 5. claude.ai

Same as 4 with `https://<your-hostname>/mcp/oauth/claude`. If claude.ai reports that
registration failed, its return address is not on the default allow-list (the core answers a
plain 400 and logs no address): add `"redirect_uris": ["https://claude.ai/api/mcp/auth_callback",
"https://claude.com/api/mcp/auth_callback", "https://chatgpt.com/connector_platform_oauth_redirect"]`
to `remote_oauth`, retry, then remove the entries one at a time to find which one claude.ai
uses, and record it.

## 5a. Codex (desktop client)

```bash
mcpx oauth remote clients add codex --profile remote-ro --name Codex --native
mcpx oauth remote clients list          # codex: KIND "desktop app (loopback return)"
```

1. In the Codex app add an MCP server: **Name** `mcpproxy`, **Type** Streamable HTTP, **URL**
   `https://<your-hostname>/mcp/oauth/codex`, nothing else. (CLI: `codex mcp add mcpproxy
   --url https://<your-hostname>/mcp/oauth/codex`, then `codex mcp login mcpproxy`.)
2. The browser opens **Waiting for approval** on your hostname; the page says "a desktop app"
   and names `127.0.0.1:<port>`. Record the port and the Codex version.
3. `mcpx oauth requests show <request-id>` (or `-o json`) shows Kind "desktop app"; approve with
   `mcpx oauth requests approve --code <code>`.
4. The browser returns to Codex ("authentication complete" or similar); Codex lists the tools
   of `remote-ro`. Call `everything` `echo`.
5. `mcpx oauth remote clients set-native codex off`, then start a new sign-in from Codex. With
   Codex as the only desktop client, Codex's fresh registration is refused
   (`invalid_redirect_uri` in Codex's error); no browser page opens. Switch it back on.
6. If registration fails while the flag is on, record the error Codex shows and the Codex
   version in the Record (the redirect it registers is `http://127.0.0.1:<port>/callback`).

## 6. Revoke, off, reset

```bash
mcpx oauth remote clients revoke chatgpt        # ChatGPT's next call fails
mcpx profile update remote-ro --allow-remote off  # Claude's next call fails
```

Set `remote_oauth.enabled` to `false` (edit the scratch config). Every path, including the
metadata, must now answer 404. The tunnel is unchanged since step 3, where the same hostname
returned the issuer, so these answers come from MCPProxy; a 502 means the tunnel lost the core:

```bash
for p in api/v1/status mcp ui/ .well-known/oauth-authorization-server \
         .well-known/oauth-protected-resource/mcp/oauth/chatgpt mcp/oauth/chatgpt; do
  curl -s -o /dev/null -w "$p %{http_code}\n" https://<your-hostname>/$p; done   # every line 404
```

`mcpx doctor` warns that tunnel traffic
is refused until reset. **Stop `cloudflared` first**, then run `mcpx oauth remote reset`
(after a reset the core no longer refuses tunnel traffic, so no tunnel may be running).

## 7. Clean up

Stop the scratch core (Ctrl-C in its terminal) and make sure `cloudflared` is stopped, then:

```bash
cloudflared tunnel delete mcpproxy-check
rm -rf /tmp/mcpproxy-remote-data /tmp/mcpproxy-remote /tmp/cloudflared-check.yml
```

## Record

| Item | Result |
|---|---|
| Date, MCPProxy commit | |
| ChatGPT plan | |
| Setup check: `/api/v1/status`, `/mcp`, `/ui/` codes | |
| Header names and `Host` that arrived (step 2a) | |
| Classifying signal | |
| ChatGPT web: sign-in, approve (Web UI), approve (CLI), deny, tool call, refresh | |
| ChatGPT mobile | |
| Dots | |
| claude.ai: redirect URI used, sign-in, tool call | |
| Codex (version): redirect URI and port, sign-in, tool call, set-native off refusal | |
| Revoke / allow_remote off / off-after-use 404 / reset | |
| macOS tray notification | |
