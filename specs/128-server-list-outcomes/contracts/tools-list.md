# Contract: `tools/list`

Direct surface (`/mcp/all`, `routing_mode: direct`, the `auto` rungs that list upstream tools, profile URLs
served by them) and `/mcp/s/<server>`, first page only:

```json
{
  "tools": [],
  "_meta": {
    "app.mcpproxy/unavailable_servers": [
      {"server": "jira", "status": "connecting", "message": "This server is still connecting. Try again in a few seconds."}
    ],
    "app.mcpproxy/unavailable_servers_more": 3
  }
}
```

- `tools` is byte-identical to the listing without the feature.
- Both keys are absent when nothing is unavailable, on later pages, and with either switch off.
- The default, call-tool and code-execution surfaces never carry them.
- Reach is resolved as that listing resolves it: a session `set_profile` does not change it.
