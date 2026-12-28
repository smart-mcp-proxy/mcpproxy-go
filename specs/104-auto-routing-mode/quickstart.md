# Quickstart: preview `auto` (slice 1)

```bash
export HOME=$(mktemp -d)
mkdir -p "$HOME/.mcpproxy"
echo '{"listen":"127.0.0.1:18104","api_key":"dev","routing_mode":"auto","mcpServers":[]}' > "$HOME/.mcpproxy/mcp_config.json"
./mcpproxy serve
```

Connect any MCP client to `http://127.0.0.1:18104/mcp`, then read the verdict:

```bash
curl -s -H 'X-API-Key: dev' http://127.0.0.1:18104/api/v1/routing | jq .data.auto_routing
```

Lower `context_budget_tokens` in the file, reconnect, and the next verdict uses it.
