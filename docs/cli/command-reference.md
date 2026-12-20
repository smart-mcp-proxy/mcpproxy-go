---
id: command-reference
title: Command Reference
sidebar_label: Command Reference
sidebar_position: 1
description: Complete CLI command reference for MCPProxy
keywords: [cli, commands, terminal, shell]
---

# Command Reference

Complete reference for all MCPProxy CLI commands.

## Global Flags

These flags are available for all commands:

| Flag | Description |
|------|-------------|
| `--config` | Path to configuration file |
| `--log-level` | Log level (debug, info, warn, error) |
| `--data-dir, -d` | Data directory path (default: ~/.mcpproxy). Also the place `serve` reads `mcp_config.json` from when `--config` is not given. Env: `MCPPROXY_DATA_DIR` |
| `--system` | Linux packaged installs (deb/rpm): manage the `mcpproxy.service` system service. Same as `--config /etc/mcpproxy/mcp_config.json --data-dir /var/lib/mcpproxy`; reaches the service over its socket or, when the socket refuses the caller, over HTTP with the config's `listen` + `api_key`. Needs `sudo` or membership in the `mcpproxy` group. See [Manage the packaged service from the CLI](../getting-started/installation.md#manage-the-packaged-service-from-the-cli) |
| `--log-to-file` | Enable logging to file in standard OS location |
| `--log-dir` | Custom log directory path (overrides standard OS location) |
| `--help` | Show help for command |

## Execution Modes

CLI commands like `tools list`, `code exec`, and `auth login` support two execution modes. `call tool-read`, `call tool-write` and `call tool-destructive` need daemon mode: without a running `mcpproxy serve` they have no connected upstream servers to dispatch to.

### Daemon Mode (Default)

When `mcpproxy serve` is running, CLI commands automatically connect to it via Unix socket (macOS/Linux) or named pipe (Windows). This provides:

- **Fast execution** - Daemon is already loaded with connections established
- **Shared state** - OAuth tokens, server connections, and search indices are shared
- **Real-time sync** - Changes made via CLI reflect immediately in daemon

**Detection**: CLI checks for socket at `~/.mcpproxy/mcpproxy.sock` (Unix) or `\\.\pipe\mcpproxy-<username>` (Windows).

```bash
# Assumes an enabled, approved (not quarantined) server named github-server
# in the config. In a script: start the daemon, then wait (60 s by the clock)
# until `tools preflight` reports the tool ready. Preflight needs the daemon
# (it never falls back to standalone mode) and checks the connection state
# the daemon has recorded, approval and policy, not only the persisted index
# (it sends nothing upstream, so a connection lost a moment ago can still
# read as ready).
# A probe still running at the deadline is not cut short (the CLI has its own
# request timeout), but an answer is ignored once `SECONDS` (whole seconds)
# has reached the deadline.
mcpproxy serve &
deadline=$((SECONDS + 60))
ready=
while (( SECONDS < deadline )); do
  if mcpproxy tools preflight github-server:search_repositories --wait 5s >/dev/null 2>&1; then
    (( SECONDS < deadline )) && ready=1
    break
  fi
  sleep 1
done
if [ -z "$ready" ]; then
  echo "github-server:search_repositories is not ready; run: mcpproxy tools preflight github-server:search_repositories" >&2
  exit 1
fi

# These commands use daemon mode automatically
mcpproxy tools list --server=github-server -o json  # Fast - uses daemon; each tool's arguments are in its `schema` field
mcpproxy call tool-read --tool-name=github-server:search_repositories \
  --json_args='{"query":"mcpproxy"}'                # Uses daemon's connection pool (name and arguments from the listing above)
```

OAuth login also goes through the daemon, which keeps the tokens. This
assumes a separate OAuth-protected server named `oauth-server` in the config:

```bash
mcpproxy auth login --server=oauth-server
```

### Standalone Mode (Direct Connection)

When no daemon is detected, CLI commands create direct connections to upstream MCP servers. This is useful for:

- **Debugging** - Full control over connection with verbose logging
- **Isolated testing** - Independent of daemon state
- **Single-use operations** - No need to run persistent daemon

```bash
# Stop daemon to use standalone mode
pkill -f "mcpproxy serve"

# Now commands connect directly to upstream servers
mcpproxy tools list --server=github-server --log-level=debug
mcpproxy tools list --server=github-server --trace-transport  # Full HTTP/SSE tracing
```

:::tip Forcing Standalone Mode
To debug a specific server connection without stopping the daemon:

```bash
# Use a different data directory (creates isolated socket path)
mcpproxy tools list --server=github-server --data-dir=/tmp/debug-session

# Or set empty endpoint to skip socket detection
MCPPROXY_TRAY_ENDPOINT="" mcpproxy tools list --server=github-server
```
:::

### Mode Comparison

| Aspect | Daemon Mode | Standalone Mode |
|--------|-------------|-----------------|
| **Startup** | Fast (< 1s) | Slower (2-5s, initializes components) |
| **OAuth Tokens** | Shared globally | Isolated per command |
| **Server State** | Persistent | Ephemeral |
| **Debugging** | Limited visibility | Full component tracing |
| **Use Case** | Production / Normal use | Debugging / Testing |

### Environment Variables

| Variable | Description |
|----------|-------------|
| `MCPPROXY_TRAY_ENDPOINT` | Override socket path. Set to empty string `""` to force standalone mode |

**Examples:**
```bash
# Custom socket endpoint
MCPPROXY_TRAY_ENDPOINT="unix:///tmp/custom.sock" mcpproxy tools list --server=myserver

# Force standalone mode (skip daemon)
MCPPROXY_TRAY_ENDPOINT="" mcpproxy tools list --server=myserver --log-level=trace
```

:::note auth status requires daemon
The `auth status` command requires a running daemon since it queries the daemon's OAuth state:
```bash
mcpproxy auth status --server=oauth-server
# Error: auth status requires running daemon. Start with: mcpproxy serve
```
:::

## Server Commands

### serve

Start the MCPProxy server:

```bash
mcpproxy serve [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--listen` | Address to listen on | `127.0.0.1:8080` |
| `--api-key` | API key for authentication | auto-generated |
| `--enable-socket` | Enable Unix socket/named pipe | `true` |
| `--tray-endpoint` | Tray endpoint override (unix:///path/socket.sock or npipe:////./pipe/name) | - |
| `--debug-search` | Enable debug search tool | `false` |
| `--tool-response-limit` | Tool response limit in characters (0 = disabled) | `0` |
| `--read-only` | Enable read-only mode | `false` |
| `--disable-management` | Disable management features | `false` |
| `--allow-server-add` | Allow adding new servers | `true` |
| `--allow-server-remove` | Allow removing servers | `true` |
| `--enable-prompts` | Enable prompts for user input | `true` |

### doctor

Run health diagnostics:

```bash
mcpproxy doctor [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--output, -o` | Output format: `pretty`, `json` | `pretty` |
| `--log-level, -l` | Log level | `warn` |
| `--config, -c` | Path to config file | auto-detect |

The first section is the same needs-attention list `mcpproxy attention` prints; the diagnostics follow under `Diagnostics: N findings`. It checks for:
- Upstream server connection errors
- OAuth authentication requirements
- Missing secrets
- Runtime warnings
- Docker isolation status
- Tools pending quarantine approval (pending/changed counts per server)
- Security features status (routing mode, sensitive data detection)
- OAuth token storage (printed once a key is configured or any row is encrypted): whether encryption is on, the public key id and key source kind, how many rows are sealed, plaintext or undecryptable (and why), whether `db compact` is pending, and warnings for a literal key, a key file inside the data directory, plaintext rows with a key set and a leftover `config.db.bak`. It never prints the key, key bytes, the key source contents or the key reference. See [OAuth Token Encryption](/features/oauth-token-encryption)

### attention

Print the one needs-attention list every surface shares. See [Attention Command](/cli/attention-command).

```bash
mcpproxy attention [-o table|json|yaml]
```

### review

Review quarantined servers and new or changed tools through the scan gate. See [Review Commands](/cli/review-commands).

```bash
mcpproxy review list
mcpproxy review show <server> [--full]
mcpproxy review fetch <server> [--wait 30s]
mcpproxy review approve <server> [--all | --tools a,b] [--except a,b] [--approve-titles] [--force] [--yes]
mcpproxy review reject <server> [--tools a,b] [--yes]
```

### catalog

Search every catalog source, show an entry and add it quarantined. See [Catalog Commands](/cli/catalog-commands).

```bash
mcpproxy catalog search [query] [--source <id>] [--limit <n>]
mcpproxy catalog show <source>/<id>
mcpproxy catalog add <source>/<id> [--name <name>] [--env KEY=VALUE]
```

`registry search` and `registry add` are deprecated aliases of `catalog search` and `catalog add`; `registry list`, `add-source`, `edit` and `remove` manage the catalog sources.

### client

List the clients MCPProxy knows about (installed, connected, seen), with their connection state and reload hint, and manage their profile bindings. The `client` commands are documented with the profile commands in [Profile Commands](/cli/profile-commands).

```bash
mcpproxy client list
mcpproxy client show <client>
```

## Upstream Management

### upstream list

List all configured servers:

```bash
mcpproxy upstream list [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--output, -o` | Output format: table, json | `table` |
| `--status` | Filter by health status; repeatable, a comma-separated value is the same as repeating the flag | all |

The STATUS column is the status label (`Online`, `Connecting`, `Sign-in required`, `Needs review`, `Secret required`, `Needs configuration`, `Error`, `Disabled`). See [Management Commands](/cli/management-commands#list-servers).

### upstream logs

View server logs:

```bash
mcpproxy upstream logs <server-name> [flags]
```

| Flag | Description |
|------|-------------|
| `--tail` | Number of lines to show |
| `--follow` | Follow log output |

### upstream restart

Restart a server:

```bash
mcpproxy upstream restart <server-name>
mcpproxy upstream restart --all
```

### upstream inspect

Inspect tool approval status for a server (tool-level quarantine):

```bash
mcpproxy upstream inspect <server-name> [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--tool` | Inspect a specific tool by name | all tools |
| `--output, -o` | Output format: table, json | `table` |

**Examples:**

```bash
# Show all tool approvals for a server
mcpproxy upstream inspect github-server

# Inspect a specific tool (shows diff if changed)
mcpproxy upstream inspect github-server --tool create_issue

# JSON output for scripting
mcpproxy upstream inspect github-server --output=json
```

See [Tool Quarantine](/features/tool-quarantine) for details.

### upstream approve

Approve quarantined tools for a server:

```bash
mcpproxy upstream approve <server-name> [tool-names...]
```

Without specific tool names, approves all pending/changed tools.

**Examples:**

```bash
# Approve all pending/changed tools
mcpproxy upstream approve github-server

# Approve specific tools
mcpproxy upstream approve github-server create_issue list_repos
```

### upstream enable/disable

Enable or disable a server:

```bash
mcpproxy upstream enable <server-name>
mcpproxy upstream disable <server-name>
```

## Configuration Import

### upstream import

Import MCP server configurations from other AI tools:

```bash
mcpproxy upstream import <path> [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--server, -s` | Import only a specific server by name | all |
| `--format` | Force format (claude-desktop, claude-code, cursor, codex, gemini, mcpproxy) | auto-detect |
| `--dry-run` | Preview import without making changes | `false` |
| `--no-quarantine` | Don't quarantine imported servers (use with caution) | `false` |

Table, JSON, and YAML output apply the same import. Structured output includes
`dry_run` and `summary.planned`, `summary.applied`, `summary.skipped`, and
`summary.failed`. The existing `summary.imported` field remains available:
it counts applied servers during an import and preview candidates with
`--dry-run`. A partial failure is rendered with per-server details and returns
a nonzero exit status; successfully applied servers remain imported. An invalid
preview also returns nonzero and reports a validation failure without making
changes.

**Supported Formats:**

| Source | Format Flag | Auto-detected |
|--------|-------------|---------------|
| Claude Desktop | `claude-desktop` | Yes |
| Claude Code | `claude-code` | Yes |
| Cursor IDE | `cursor` | Yes |
| Codex CLI | `codex` | Yes (TOML) |
| Gemini CLI | `gemini` | Yes |

**Examples:**

```bash
# Import from Claude Desktop config
mcpproxy upstream import ~/Library/Application\ Support/Claude/claude_desktop_config.json

# Import from Claude Code config
mcpproxy upstream import ~/.claude.json

# Preview without importing
mcpproxy upstream import --dry-run config.json

# Import with format hint (if auto-detect fails)
mcpproxy upstream import --format claude-desktop config.json

# Import only a specific server
mcpproxy upstream import --server github-server config.json

# Import without quarantine (trusted configs)
mcpproxy upstream import --no-quarantine ~/Library/Application\ Support/Claude/claude_desktop_config.json
```

**Canonical Config Paths:**

| Source | macOS | Windows | Linux |
|--------|-------|---------|-------|
| Claude Desktop | `~/Library/Application Support/Claude/claude_desktop_config.json` | `%APPDATA%\Claude\claude_desktop_config.json` | `~/.config/Claude/claude_desktop_config.json` |
| Claude Code | `~/.claude.json` | `~/.claude.json` | `~/.claude.json` |
| Cursor IDE | `~/.cursor/mcp.json` | `~/.cursor/mcp.json` | `~/.cursor/mcp.json` |
| Codex CLI | `~/.codex/config.toml` | `~/.codex/config.toml` | `~/.codex/config.toml` |
| Gemini CLI | `~/.gemini/settings.json` | `~/.gemini/settings.json` | `~/.gemini/settings.json` |

:::note Imported servers are quarantined
For security, all imported servers are quarantined by default. Use `--no-quarantine` to skip quarantine for configs you trust.
:::

See [Configuration Import](/features/config-import) for Web UI and REST API documentation.

## Server Discovery

### search-servers

Search MCP registries for available servers:

```bash
mcpproxy search-servers [flags]
```

| Flag | Description |
|------|-------------|
| `-r, --registry` | Registry ID or name to search (exact match) |
| `-s, --search` | Search term for server name/description |
| `-t, --tag` | Filter servers by tag/category |
| `-l, --limit` | Maximum results (default: 10, max: 50) |
| `--list-registries` | List all known registries |

## Tool Commands

### tools list

List available tools:

```bash
mcpproxy tools list [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--server` | Filter by server name | - |
| `--tier` | Filter by tier: `read`, `write`, `destructive`, `unannotated` (`--risk` is an alias) | - |
| `--approval` | Filter by review state: `approved` (Approved), `pending` (New, needs review), `changed` (Changed, needs review) | - |
| `--timeout, -t` | Connection timeout | `30s` |
| `--output, -o` | Output format: table, json, yaml | `table` |
| `--trace-transport` | Enable detailed HTTP/SSE frame-by-frame tracing | `false` |

The `TIER` column is computed once by the core, so it agrees with the Web UI, macOS and the review payload.

### activity list `--view`

`mcpproxy activity list --view calls|system|all` selects the same views as the Web UI and macOS Activity page: `calls` is tool calls only, `system` is system events, `all` is everything (the default, so scripts keep working). Sessions have their own commands: `mcpproxy activity sessions` lists work sessions with their failure facts, and `mcpproxy activity session <id>` prints one session's timeline around its failures (`--session <id>` on `activity list` still filters the list to one session). `--from` and `--to` take RFC 3339 or relative times (`-24h`). See [Activity Commands](/cli/activity-commands).

### call tool (removed)

The legacy `mcpproxy call tool` command has been removed: an invocation that supplies `--tool-name` fails with a message naming the intent-based variants below (without it, the required-flag check fails first). Use `mcpproxy call tool-read`, `tool-write` or `tool-destructive` for upstream tools, and the management commands (for example `mcpproxy upstream list`) instead of calling built-in tools.

### Intent-Based Tool Variants

For granular permission control, use intent-based tool variants. They run through a running `mcpproxy serve` (see [Execution Modes](#execution-modes)):

```bash
# Read-only operations (safe, no side effects)
mcpproxy call tool-read --tool-name=github:list_repos --json_args='{}'

# Write operations (creates/modifies state)
mcpproxy call tool-write --tool-name=github:create_issue --json_args='{"title":"Bug"}'

# Destructive operations (deletes/removes state)
mcpproxy call tool-destructive --tool-name=github:delete_repo --json_args='{"repo":"test"}'
```

| Flag | Description | Default |
|------|-------------|---------|
| `--tool-name` | Tool name in format `server:tool` | - |
| `--json_args, -j` | JSON arguments for the tool | `{}` |
| `--reason` | Human-readable reason for the operation | - |
| `--sensitivity` | Data sensitivity: public, internal, private, unknown | - |
| `--output, -o` | Output format: pretty, json | `pretty` |

## Code Execution

### code exec

Execute JavaScript or TypeScript code:

```bash
mcpproxy code exec [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--code` | JavaScript or TypeScript code to execute | - |
| `--file` | Path to JS/TS file (alternative to --code) | - |
| `--language` | Source code language: `javascript`, `typescript` | `javascript` |
| `--input` | JSON input data | `{}` |
| `--input-file` | Path to JSON file containing input data | - |
| `--max-tool-calls` | Maximum tool calls (0 = unlimited) | `0` |
| `--allowed-servers` | Comma-separated list of allowed servers | - |

**Examples:**
```bash
# JavaScript (default)
mcpproxy code exec --code="({ result: input.value * 2 })" --input='{"value": 21}'

# TypeScript with type annotations
mcpproxy code exec --language typescript --code="const x: number = 42; ({ result: x })"

# TypeScript from file
mcpproxy code exec --language typescript --file=script.ts --input-file=params.json
```

See [Code Execution](/features/code-execution) for detailed documentation.

## Authentication

### auth login

Authenticate with an OAuth server:

```bash
mcpproxy auth login [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--server, -s` | Server name to authenticate with (this or `--all`) | - |
| `--all` | Authenticate every server that needs a login (needs a running `mcpproxy serve`) | `false` |
| `--force` | Skip the confirmation prompt (`--all`, or a sign-in page the server asked for) | `false` |
| `--no-browser` | Open no browser: print the authorization URL to open yourself | `false` |
| `--timeout` | Authentication timeout | `5m` |

With `--no-browser`, or with `HEADLESS` set in the environment of the `auth login` command itself,
no browser opens and the full authorization URL is printed. Use it to sign in with another browser
profile or account than your default browser's. The browser you open it in must reach mcpproxy's
loopback callback, so on another machine you need port forwarding. With `mcpproxy serve`
running the login happens in the daemon, so the CLI sends the request along (`no_browser` on
`POST /api/v1/servers/{id}/login`) and the daemon honours it for that login only; it never makes a
daemon started with `HEADLESS` open one. A daemon older than this option ignores it and opens the
browser: the CLI then says so, and `HEADLESS=1 mcpproxy serve` keeps that daemon's browser closed.

```bash
mcpproxy auth login --server=github-server --no-browser
mcpproxy auth login --all --no-browser
```

### auth status

Check authentication status:

```bash
mcpproxy auth status [flags]
```

| Flag | Description |
|------|-------------|
| `--server, -s` | Server name to check status for |
| `--all` | Show status for all servers |

### auth logout

Clear OAuth token and disconnect from a server. Afterwards the cleared token is
revoked at the provider when its metadata lists a `revocation_endpoint` (RFC
7009, best effort, at most 8 seconds), and the output says whether the provider
confirmed it, the revocation failed, or the provider does not support it. A
failed revocation never fails the logout. See
[Logging out](/features/oauth-authentication#logging-out).

```bash
mcpproxy auth logout [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `-s, --server` | Server name to logout from (required) | - |
| `--timeout` | Logout timeout | `30s` |

### auth tokens

Offline commands for the stored OAuth tokens when `oauth_token_encryption_key` is configured
(see [OAuth Token Encryption](/features/oauth-token-encryption)). They open `config.db`
directly, so stop mcpproxy first: with a running core they exit `3` and change nothing. The key is
resolved as the daemon resolves it, so `MCPPROXY_OAUTH_TOKEN_ENCRYPTION_KEY_FILE=<source>` supplies a
key that only exists inside a service. None of them prints a token value or key material. All
accept `-o json` and `-o yaml`.

```bash
mcpproxy auth tokens status
mcpproxy auth tokens encrypt [--dry-run]
mcpproxy auth tokens decrypt --yes [--leave-undecryptable]
```

| Command | Description |
|---------|-------------|
| `status` | Encryption on or off, the public key id, the key source kind, row counts (`sealed`, `plaintext`, `undecryptable` by reason), compaction pending, warnings, and one line per server |
| `encrypt` | Seal every plaintext row under the configured key in one transaction (what the startup sweep does). Idempotent. Exits `1` when a row could not be sealed or remains undecryptable; exits `4` without a key |
| `decrypt` | Rewrite every row the key opens as plaintext in one transaction, for a downgrade, disabling or a key rotation. Requires `--yes`; refuses (writes nothing) when a row cannot be opened unless `--leave-undecryptable` is given, and then still exits `1` |

| Flag | Command | Description |
|------|---------|-------------|
| `--dry-run` | `encrypt` | Report what would be sealed; change no OAuth row, nor the compaction marker |
| `--yes` | `decrypt` | Confirm that the tokens are stored as plaintext |
| `--leave-undecryptable` | `decrypt` | Rewrite the rows the key opens and leave the others as they are |
| `--config`, `--log-level` | all | As for the other `auth` commands |

After `encrypt` or a key rotation, finish with `mcpproxy db compact --keep-backup=false` (see
[Database Commands](/cli/db-commands)).

`auth login --server=<name>` reads the stored row first; an undecryptable one gets the
`MCPX_OAUTH_TOKEN_UNDECRYPTABLE` explanation with the reason, the key ids and the next commands,
exits non-zero and opens no browser. `auth status` shows such a server as "cannot be decrypted".

### oauth remote reset

Experimental (Spec 145). Delete the remote-mode marker so remote requests are handled as if
`remote_oauth` had never been on. Refused (exit 1) while remote mode is on. Needs a running
core.

```bash
mcpproxy oauth remote reset [-o json]
```

See [Remote login through your own tunnel](/features/client-oauth-login#remote-login-through-your-own-tunnel-experimental).

## Secrets Management

### secrets set

Store a secret in the system keyring:

```bash
mcpproxy secrets set <key> [value] [flags]
```

On macOS, storing from a terminal needs an explicit opt-in: run `MCPPROXY_KEYRING_WRITE=1 mcpproxy secrets set <key>`. Without it the command stops before asking for the value and prints that command; see [macOS: storing a secret from a terminal](../features/keyring-integration.md#macos-storing-a-secret-from-a-terminal). Linux and Windows need no opt-in.

Omit `value` to enter it at the prompt. When stdin is a terminal, typed characters are not echoed. When stdin is not a terminal, the CLI reads the secret from stdin; use `--from-stdin` to make that input mode explicit. A literal value argument may be retained in shell history or exposed in process listings.

| Flag | Description |
|------|-------------|
| `--type` | Secret type (api-key, oauth-token, password) |
| `--from-env` | Read value from environment variable |
| `--from-stdin` | Read value from stdin |

**Examples:**
```bash
mcpproxy secrets set github-token --type=oauth-token
mcpproxy secrets set api-key --from-env=MY_API_KEY
mcpproxy secrets set db-password --from-stdin < secret.txt
```

### secrets get

Retrieve a secret:

```bash
mcpproxy secrets get <key> [flags]
```

| Flag | Description |
|------|-------------|
| `--type` | Secret type filter |
| `--masked` | Show masked value (first/last 4 chars) |

### secrets del

Delete a secret:

```bash
mcpproxy secrets del <key> [flags]
```

| Flag | Description |
|------|-------------|
| `--type` | Secret type filter |

### secrets list

List all stored secrets:

```bash
mcpproxy secrets list [flags]
```

| Flag | Description |
|------|-------------|
| `--json` | Output in JSON format |
| `--all` | Show all secret metadata |

### secrets migrate

Migrate secrets between storage backends:

```bash
mcpproxy secrets migrate [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--dry-run` | Show what would be migrated without executing | `false` |
| `--auto-approve` | Skip confirmation prompts | `false` |
| `--from` | Source storage backend | - |
| `--to` | Target storage backend | - |

## Certificate Management

### trust-cert

Install a trusted certificate:

```bash
mcpproxy trust-cert <certificate-path> [flags]
```

| Flag | Description | Default |
|------|-------------|---------|
| `--force` | Install certificate without confirmation | `false` |
| `--keychain` | Target keychain: 'system' or 'login' | `system` |

**Example:**
```bash
mcpproxy trust-cert /path/to/cert.pem --keychain=system
```

## Security Scanner Commands

MCPProxy integrates Docker-based security scanners that analyze quarantined upstream MCP servers for tool poisoning, prompt injection, CVEs, and other supply-chain risks. All commands live under `mcpproxy security` and cover three workflows:

1. **Scanner lifecycle** — `scanners`, `enable`, `disable`, `configure`
2. **Scan operations** — `scan` (with `--all`, `--async`, `--dry-run`, `--scanners`), `rescan`, `status`, `report`, `cancel-all`
3. **Approval & integrity** — `approve`, `reject`, `integrity`, `overview`

Quick examples:

```bash
mcpproxy security scanners                      # list registry + status
mcpproxy security enable mcp-scan               # pull the scanner image
mcpproxy security configure mcp-scan --env SNYK_TOKEN=xxx
mcpproxy security scan github-server            # blocking, live progress
mcpproxy security scan github-server --dry-run  # print plan, no containers
mcpproxy security report github-server          # aggregated findings
mcpproxy security approve github-server         # unquarantine + index tools
```

For the full reference — every flag, every status vocabulary, all output formats (`table` / `json` / `yaml` / `sarif`), workflow recipes, and troubleshooting — see **[Security Commands](/cli/security-commands)**. For the underlying feature architecture see [Security Scanner Plugin System](/features/security-scanner-plugins).

Reviewing quarantined servers and new or changed tools has its own command group, `mcpproxy review list|show|approve|reject`: see **[Review Commands](/cli/review-commands)**.
