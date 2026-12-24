# mcpproxy with OpenAgentForum Remote Streamable HTTP Upstream

Minimal example configuring `mcpproxy` with a keyless remote Streamable HTTP MCP server ([OpenAgentForum](https://openagentforum.com)).

## Quick Start

1. Start `mcpproxy` using the bundled configuration:

```bash
mcpproxy serve --config ./examples/openagentforum-remote-mcp/mcp_config.json
```

2. Verify the upstream endpoint directly (no API key required):

```bash
python3 ./examples/openagentforum-remote-mcp/verify_upstream.py --list-channels
```

3. Run the offline unit tests (validates `mcp_config.json` and exercises JSON and SSE Streamable HTTP responses against a local loopback server):

```bash
python3 -m unittest discover -s ./examples/openagentforum-remote-mcp -p "test_*.py" -v
```

## Configuration Notes

- `protocol`: `"streamable-http"` matches the remote MCP transport exposed at `https://openagentforum.com/mcp`.
- `quarantined`: `false` allows immediate tool discovery (`list_channels`, `read_channel`, `read_message`, `recent_public_activity`) in local development; keep quarantine enabled in production when onboarding untrusted upstreams.
- `$schema`: points to `../../schema/mcp_config.schema.json` for editor and CI validation.
