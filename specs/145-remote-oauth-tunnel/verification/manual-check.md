# Spec 145 FR-041: manual check through a real tunnel

This check needs a Cloudflare account, a ChatGPT plan with custom MCP connectors (Business,
Enterprise or Edu), and a claude.ai account. It was **not** run by the agent that built the
feature: an agent must not use the maintainer's Cloudflare account or real `~/.mcpproxy`.
Run it yourself and fill in the record at the end.

Use a scratch data directory so your everyday MCPProxy is untouched.

## 0. Build and start a scratch core

```bash
cd ~/repos/mcpproxy-go && git switch main && git pull
go build -o /tmp/mcpproxy-remote ./cmd/mcpproxy
mkdir -p /tmp/mcpproxy-remote-data
cat > /tmp/mcpproxy-remote-data/mcp_config.json <<'JSON'
{
  "listen": "127.0.0.1:18080",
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
/tmp/mcpproxy-remote serve -c /tmp/mcpproxy-remote-data/mcp_config.json -d /tmp/mcpproxy-remote-data
```

In a second terminal set `CLI="/tmp/mcpproxy-remote -c /tmp/mcpproxy-remote-data/mcp_config.json -d /tmp/mcpproxy-remote-data"`
(the CLI reaches the scratch core through the socket in its data directory)
for the commands below. Approve the `everything` server in the scratch Web UI
(`http://127.0.0.1:18080/ui/`) so it has tools.

## 1. Profile and clients

```bash
$CLI profile create remote-ro --servers everything --max-tier read   # or with the Web UI
$CLI profile update remote-ro --allow-remote on
$CLI oauth remote clients add chatgpt --profile remote-ro --name ChatGPT
$CLI oauth remote clients add claude  --profile remote-ro --name Claude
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

## 3. Setup check (FR-036) — from outside the tunnel (phone hotspot is fine)

```bash
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/api/v1/status   # expect 404
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/mcp             # expect 404
curl -s -o /dev/null -w '%{http_code}\n' https://<your-hostname>/ui/             # expect 404
curl -s https://<your-hostname>/.well-known/oauth-authorization-server          # issuer = https://<your-hostname>
curl -s https://<your-hostname>/.well-known/oauth-protected-resource/mcp/oauth/chatgpt
```

Then `$CLI doctor`: the **Remote Sign-in** section must count the requests above as remote.
Record which signal classified them (`classified_last_24h` in `$CLI doctor -o json`).

## 4. ChatGPT (web)

1. Developer mode on; create a connector with URL `https://<your-hostname>/mcp/oauth/chatgpt`,
   OAuth authentication.
2. A window opens on your hostname showing **Waiting for approval** and a code.
3. Approve once from the **Web UI** (Clients → Remote → type the code → Approve). For a second
   run, approve from the **CLI** (`$CLI oauth requests approve --code <code>`), and once
   **Deny** to see ChatGPT's error.
4. On macOS: the tray shows "Remote sign-in request for ChatGPT — code shown in the requesting
   browser" (only if the scratch core is the one the tray manages; otherwise skip).
5. ChatGPT lists the tools of `remote-ro`. Call a read-only tool (`everything` `echo`).
6. Wait for the access token to expire (or revoke and sign in again) to see refresh work.
7. Try a wrong code three times: nothing is approved; the Web UI shows the error.
8. Try the connector from the ChatGPT iOS or Android app; record what happens (OpenAI says
   web only).
9. Record whether "Dots" can use the connector.

## 5. claude.ai

Same as 4 with `https://<your-hostname>/mcp/oauth/claude`. Record the exact redirect URI
claude.ai used (the scratch core log shows a refused registration if it is not on the
allow-list — `https://claude.com/api/mcp/auth_callback` is not in the default list yet).

## 6. Revoke, off, reset

```bash
$CLI oauth remote clients revoke chatgpt        # ChatGPT's next call fails
$CLI profile update remote-ro --allow-remote off  # Claude's next call fails
```

Set `remote_oauth.enabled` to `false` (edit the scratch config). Repeat the setup check: every
path, including `/.well-known/...`, must now be 404. `$CLI doctor` warns that tunnel traffic
is refused until reset. Then `$CLI oauth remote reset`, and stop `cloudflared`.

## 7. Clean up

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
| Header names that arrived (from `$CLI doctor -o json` / debug log) | |
| Classifying signal | |
| ChatGPT web: sign-in, approve (Web UI), approve (CLI), deny, tool call, refresh | |
| ChatGPT mobile | |
| Dots | |
| claude.ai: redirect URI used, sign-in, tool call | |
| Revoke / allow_remote off / off-after-use 404 / reset | |
| macOS tray notification | |
