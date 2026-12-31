---
id: config-import
title: Configuration Import
sidebar_label: Config Import
sidebar_position: 8
description: Import MCP server configurations from Claude Desktop, Claude Code, Cursor IDE, Codex CLI, and Gemini CLI
keywords: [import, configuration, migration, claude desktop, claude code, cursor, codex, gemini]
---

# Configuration Import

MCPProxy can import MCP server configurations from popular AI tools, making it easy to migrate your existing setups or consolidate servers from multiple sources.

## Supported Formats

| Source | Format | File Location |
|--------|--------|---------------|
| Claude Desktop | JSON | macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`<br/>Windows: `%APPDATA%\Claude\claude_desktop_config.json`<br/>Linux: `~/.config/Claude/claude_desktop_config.json` |
| Claude Code | JSON | `~/.claude.json` (all platforms) |
| Cursor IDE | JSON | `~/.cursor/mcp.json` (all platforms) |
| Codex CLI | TOML | `~/.codex/config.toml` (all platforms) |
| Gemini CLI | JSON | `~/.gemini/settings.json` (all platforms) |
| MCPProxy | JSON | Any file whose `mcpServers` map uses the `upstream add-json` server shape (e.g. a shared server pack) |

## Web UI Import

### Quick Import Panel

The Web UI provides a **Quick Import** panel that automatically detects installed AI tools on your system:

1. Open MCPProxy Web UI
2. Click **Add Server** → **Import** tab
3. The **Quick Import - Found Configs** panel shows detected configurations
4. Click **Import** next to any found config to preview servers
5. Select which servers to import and click **Import N Servers**

The panel shows:
- **Found** (green badge): Config file exists, click Import to load
- **Not found** (gray): Config file not present on this system

### Manual File Upload

You can also upload configuration files manually:

1. Click **Add Server** → **Import** → **Upload File**
2. Click **Choose File** and select your config file
3. Format is auto-detected, or select manually from dropdown
4. Preview shows detected servers with details
5. Select servers and click **Import**

### Paste Content

For quick imports without file access:

1. Click **Add Server** → **Import** → **Paste Content**
2. Paste JSON or TOML configuration content
3. Content is validated with line numbers shown for errors
4. Preview and import selected servers

**Add Server → Paste** also takes a URL or a command line. `NAME=value` words in front of a command become the server's environment variables. For `docker run`, MCPProxy also passes those variables into the container, while a shell gives them only to the `docker` command. The preview warns about each such variable that the line does not already pass with `-e` or `--env`.

## CLI Import

### Import from File Path

```bash
# Import from Claude Desktop config
mcpproxy upstream import ~/Library/Application\ Support/Claude/claude_desktop_config.json

# Import from Claude Code config
mcpproxy upstream import ~/.claude.json

# Import with format hint (if auto-detect fails)
mcpproxy upstream import --format claude-desktop config.json

# Preview without importing
mcpproxy upstream import --dry-run config.json

# Import without quarantine (trusted configs)
mcpproxy upstream import --no-quarantine ~/Library/Application\ Support/Claude/claude_desktop_config.json
```

### Import Specific Servers

```bash
# Import only a specific server by name
mcpproxy upstream import --server github-server config.json
```

## REST API

### Get Canonical Config Paths

Returns well-known configuration paths for the current OS with existence status:

```bash
curl -H "X-API-Key: your-key" \
  http://127.0.0.1:8080/api/v1/servers/import/paths
```

Response:
```json
{
  "success": true,
  "data": {
    "os": "darwin",
    "paths": [
      {
        "name": "Claude Desktop",
        "format": "claude-desktop",
        "path": "/Users/user/Library/Application Support/Claude/claude_desktop_config.json",
        "exists": true,
        "description": "Claude Desktop app configuration"
      },
      {
        "name": "Claude Code (User)",
        "format": "claude-code",
        "path": "/Users/user/.claude.json",
        "exists": true,
        "description": "Claude Code user-level MCP servers"
      }
    ]
  }
}
```

### Import from Path

Import servers by reading a file from the server's filesystem:

```bash
# Preview import
curl -X POST -H "X-API-Key: your-key" \
  -H "Content-Type: application/json" \
  -d '{"path": "/Users/user/.claude.json", "format": "claude-code"}' \
  "http://127.0.0.1:8080/api/v1/servers/import/path?preview=true"

# Actual import
curl -X POST -H "X-API-Key: your-key" \
  -H "Content-Type: application/json" \
  -d '{"path": "/Users/user/.claude.json"}' \
  http://127.0.0.1:8080/api/v1/servers/import/path
```

### Import from Content

Import by posting configuration content directly:

```bash
curl -X POST -H "X-API-Key: your-key" \
  -H "Content-Type: application/json" \
  -d '{
    "content": "{\"mcpServers\": {\"my-server\": {\"command\": \"npx\", \"args\": [\"-y\", \"@modelcontextprotocol/server-filesystem\"]}}}",
    "format": "claude-desktop"
  }' \
  http://127.0.0.1:8080/api/v1/servers/import/json
```

### Upload File

Import by uploading a multipart form file:

```bash
curl -X POST -H "X-API-Key: your-key" \
  -F "file=@/path/to/config.json" \
  "http://127.0.0.1:8080/api/v1/servers/import?preview=true"
```

## Import Response

All import endpoints return a consistent response format:

```json
{
  "success": true,
  "data": {
    "format": "claude-desktop",
    "format_name": "Claude Desktop",
    "summary": {
      "total": 5,
      "imported": 3,
      "skipped": 1,
      "failed": 1
    },
    "imported": [
      {
        "name": "filesystem",
        "protocol": "stdio",
        "command": "npx",
        "args": ["-y", "@modelcontextprotocol/server-filesystem"],
        "source_format": "claude-desktop",
        "original_name": "filesystem"
      }
    ],
    "skipped": [
      {
        "name": "existing-server",
        "reason": "already_exists"
      }
    ],
    "failed": [
      {
        "name": "invalid-server",
        "error": "invalid_server",
        "details": "command is required for stdio protocol"
      }
    ],
    "warnings": ["Server 'github' has no tools configured"]
  }
}
```

## Format Detection

MCPProxy auto-detects the configuration format by analyzing:

1. **File extension**: `.toml` → Codex CLI format
2. **JSON structure**:
   - `mcpServers` object → Claude Desktop
   - Top-level `mcpServers` with `env` at server level → Claude Code
   - Root-level server definitions → Cursor IDE
   - `mcpServers` in `tools` section → Gemini CLI
   - A server with `protocol`, `working_dir`, `isolation`, or a snake_case `oauth` key (`client_id`, `client_secret`, `redirect_uri`, ...) → MCPProxy

An MCPProxy file is read with the same rules as `upstream add-json`: the same server keys, the same validation, and an unknown key inside `oauth` is refused. One invalid server fails the whole file. The `oauth` block is stored as written; other unsupported keys are reported as skipped. `trust_mode` is never imported: imported servers start quarantined at the default review tier.

Detection only fires on keys no other client uses, and a top-level `globalShortcut` still selects Claude Desktop first. A file in mcpproxy's shape whose servers carry none of those keys (for example an `oauth` block with only a `scopes` array), or that also has `globalShortcut`, is read by another client's parser and may lose its `oauth` block; pass `--format mcpproxy` for such a file.

You can override auto-detection with the `format` parameter:
- `claude-desktop`
- `claude-code`
- `cursor`
- `codex`
- `gemini`
- `mcpproxy`

## Handling Duplicates

When importing, MCPProxy checks for existing servers by name:

- **Existing servers are skipped** by default
- Skipped servers appear in the `skipped` array with reason
- Use the preview mode to see what will be imported before committing
- Previewing a client config that holds no MCP servers (an empty file, `{}`, or an empty server list) answers with "no servers" (an empty `imported` list) instead of an error; importing it still reports that no servers were found

## Security Considerations

- Imported servers are **quarantined by default** for security review
- Review imported server configurations before enabling them
- A server that is off in the source file (`"disabled": true` or `"enabled": false`) is imported as disabled
- Environment variables and secrets are imported as-is; consider using secret references
- File paths are validated to prevent directory traversal attacks
