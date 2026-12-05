# Quickstart: `mcpproxy stdio`

## Claude Desktop (core running from the tray)

```json
{
  "mcpServers": {
    "mcpproxy": {
      "command": "/Applications/MCPProxy.app/Contents/Resources/bin/mcpproxy",
      "args": ["stdio"]
    }
  }
}
```

Over the socket no key is needed; the session is the administrator. To limit what the client sees:

```bash
mcpproxy token create --name claude-desktop --profile work   # prints mcp_agt_…; save it to the file below
```

```json
"args": ["stdio", "--key-file", "~/.mcpproxy/claude-desktop.key"]
```

## Manual check

```bash
printf '%s\n' \
 '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"qs","version":"1"}}}' \
 '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
 '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | mcpproxy stdio | jq -c '.id, (.result.tools // [] | length)'
```

Then `mcpproxy activity list --limit 5` shows the session attributed to client `qs`.
