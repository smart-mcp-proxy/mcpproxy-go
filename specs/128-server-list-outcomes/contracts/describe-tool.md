# Contract: `describe_tool`

Default surface, and `/mcp/s/<server>` where the built-in is registered. Entry in `errors` for an id whose
server is in reach and unavailable, and whose tool the profile does not exclude:

```json
{"id": "jira:create_issue", "error": "server_unavailable", "status": "error",
 "remediation": "This server is not working. Ask the user to check it in MCPProxy."}
```

| Case | Answer |
|---|---|
| server out of reach, or not configured | as today (`not_found`), never `server_unavailable` |
| tool excluded by the profile | as today (`not_found`), with or without an index document |
| server unavailable; tool indexed, held, quarantined or unknown | the entry above, equal except for `id` |
| server ready | as today |
| direct surface, `check: true` | as today |
| upstream tool named `describe_tool` on a single-server surface | the upstream's own answer |
| either switch off | as today |
