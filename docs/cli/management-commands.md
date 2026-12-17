---
id: management-commands
title: Management Commands
sidebar_label: Management Commands
sidebar_position: 2
description: CLI commands for managing upstream servers and monitoring health
keywords: [cli, management, upstream, logs, restart, doctor]
---

# Management Commands

MCPProxy provides CLI commands for managing upstream servers and monitoring system health.

## Quick Diagnostics

Run this first when debugging any issue:

```bash
mcpproxy doctor
```

The first section is the same needs-attention list `mcpproxy attention` prints (see [Attention Command](/cli/attention-command)); the diagnostics follow under `Diagnostics: N findings`.

It checks for:
- Upstream server connection errors
- OAuth authentication requirements
- Missing secrets
- Runtime warnings
- Docker isolation status

## Common Workflow

```bash
mcpproxy doctor                     # Check overall health
mcpproxy upstream list              # Identify issues
mcpproxy upstream logs failing-srv  # View logs
mcpproxy upstream restart failing-srv
```

## Upstream Commands

### List Servers

```bash
mcpproxy upstream list
```

Output shows unified health status:
- Server name and protocol type
- Tool count
- **STATUS**: the status label, the same word the Web UI card, the macOS row and the tray show (`Online`, `Connecting`, `Sign-in required`, `Needs review`, `Secret required`, `Needs configuration`, `Error`, `Disabled`). A server that is not usable never reads Online, healthy or connected
- **ACTION**: the CLI command for the server's first suggested action, or `-`

Example output:
```
NAME                      PROTOCOL   TOOLS      STATUS                         ACTION
━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
✅    github-server           http       15         Online                         -
❌    oauth-server            http       0          Sign-in required               auth login --server=oauth-server
```

`-o json` is unchanged and carries `health.status`, `health.usable` and `health.actions` beside every older field.

Filter by status with `--status`. The flag is repeatable, and a comma-separated value is the same as repeating it (union semantics):

```bash
mcpproxy upstream list --status needs_review,sign_in_required
mcpproxy upstream list --status error --status connecting
```

The values are `ready`, `connecting`, `sign_in_required`, `needs_review`, `needs_secret`, `needs_config`, `error` and `disabled`.

### Add a Server

```bash
mcpproxy upstream add notion https://mcp.notion.com/sse
mcpproxy upstream add fs -- npx -y @modelcontextprotocol/server-filesystem /tmp
mcpproxy secrets set github-token
mcpproxy upstream add github https://api.githubcopilot.com/mcp/ --header 'Authorization: Bearer ${keyring:github-token}'

mcpproxy secrets set weather-api-key
mcpproxy upstream add weather --env 'WEATHER_API_KEY=${keyring:weather-api-key}' -- npx -y weather-mcp
```

For manual setup, `mcpproxy secrets set <name>` prompts without echoing typed characters and stores the value in the OS keyring. Reference it with `${keyring:<name>}` in `--header` or `--env`; quote the reference so the shell passes it literally. Use `--from-stdin` with a trusted secret source for non-interactive input. The `--secret-env KEY=VALUE` and `--secret-header "Name: value"` flags (both repeatable) also store values in the keyring, but the supplied value is still a command-line argument and may be recorded in shell history or exposed in process listings. New servers are quarantined. To pick a server from a catalog instead of typing its command, see [Catalog Commands](/cli/catalog-commands).

A successful add prints the next commands, so you can review and admit the server without leaving the terminal:

```text
✅ Added server 'fs'
   ⚠️  'fs' is quarantined: its tools stay hidden and uncallable until you approve it.
      A clean scan does not release it.
   Next steps:
     mcpproxy review fetch fs           # capture its tool definitions (if none yet)
     mcpproxy review show fs            # inspect the tools and scan verdicts
     mcpproxy security scan fs          # scan it (approval needs a scan result)
     mcpproxy security report fs        # read the scan report
     mcpproxy review approve fs --yes   # admit it (alias: mcpproxy security approve fs)
   Or review it in the Web UI / macOS app.
```

When the daemon is not running (the server was written to the config file only), the output starts with `mcpproxy serve`, because the review commands talk to the daemon. The same list is in `mcpproxy upstream add --help`.

With `--trust-mode scan` you do not have to approve the server yourself: the daemon scans it by itself, as soon as it runs, and releases it when the offline baseline scan is clean. Otherwise the server stays quarantined until you approve it or a later scan is clean. Findings of optional deep scanners do not stop this release; use `--trust-mode manual` if you want to read them first. Without `--trust-mode`, a clean scan does not release a quarantined server.

### Review and Approve

New servers and new or changed tools wait for review. `mcpproxy review` is the one entry point (see [Review Commands](/cli/review-commands)); the older verbs stay as documented aliases:

| Older command | Use instead |
|---|---|
| `mcpproxy upstream approve <server> [tools...]` | `mcpproxy review approve <server> --tools ...` |
| `mcpproxy security approve <server>` / `security reject` | `mcpproxy review approve <server>` / `mcpproxy review reject <server>` |
| `mcpproxy tools approve <server>:<tool>` / `tools reject <server>:<tool>` | `mcpproxy review approve <server> --tools ...` / `mcpproxy review reject <server> --tools ...` |

`mcpproxy tools list --risk` is an alias of `--tier`.

### View Logs

```bash
# View last 100 lines
mcpproxy upstream logs github-server --tail=100

# Follow logs in real-time (requires daemon)
mcpproxy upstream logs github-server --follow
```

### Restart Server

```bash
# Restart single server
mcpproxy upstream restart github-server

# Restart all servers
mcpproxy upstream restart --all
```

### Enable/Disable

```bash
mcpproxy upstream enable server-name
mcpproxy upstream disable server-name
```

### Change Command / Args

`mcpproxy upstream patch` also changes the program and the arguments of a
stdio server, so you do not have to remove and re-add it.

```bash
# Replace the whole command line: everything after -- is the new command
mcpproxy upstream patch sqlite -- uvx mcp-server-sqlite --db-path /data/new.db

# Change only the program; the stored arguments are kept
mcpproxy upstream patch sqlite --command /usr/local/bin/uvx

# Replace only the arguments (repeat --arg, in order)
mcpproxy upstream patch sqlite --arg mcp-server-sqlite --arg=--db-path --arg /data/new.db

# Remove all arguments
mcpproxy upstream patch sqlite --clear-args
```

| Flag | Semantics |
|---|---|
| `-- command [args...]` | Replace the command and all arguments. A bare command removes the stored arguments |
| `--command PROGRAM` | Replace the program only |
| `--arg VALUE` | One argument (repeatable, in order). Replaces **all** stored arguments; write `--arg=--flag` when the value starts with a dash |
| `--clear-args` | Remove all arguments |

**Notes:**

- Arguments are replaced as a whole list, never merged: give every
  argument you want to keep.
- The `--` form cannot be combined with `--command`, `--arg` or
  `--clear-args`. It can be combined with `--env` and `--header` flags,
  which must come before the `--`.
- The server restarts with the new command line.
- `mcpproxy upstream list -o json` and the Web UI show the current
  command line with credential-shaped arguments masked. A masked value
  is refused on write: type the real value.
- A server whose name starts with a dash is named behind `--`
  (`mcpproxy upstream patch --env A=b -- -name`); to change its command
  use `--command` / `--arg`.
- The same change is available in the Web UI: **Servers → (server) →
  Configuration → Process → Edit**.

### Change OAuth Settings

`--oauth-json` replaces a server's `oauth` block. Fields the block leaves out
are cleared, so send all of it: read it with `mcpproxy upstream list -o json`,
where `client_secret` is masked, and send that mask back unchanged to keep
the stored secret.

```bash
mcpproxy upstream patch ha --oauth-json '{"client_id":"my-client","client_secret":"••••ef (19 chars)","scopes":["read","write"]}'

# Remove the block (an empty one, '{}', still makes the server use OAuth)
mcpproxy upstream patch ha --oauth-json null
```

Changing a credential field (anything but `refresh_replay_enabled` and
`skip_issuer_validation`) clears the server's stored tokens and dynamic client
registration, so sign in again with `mcpproxy auth login --server=ha`. The
same change is available in the Web UI: **Servers → (server) → Configuration →
OAuth → Edit**. See [OAuth Authentication](../features/oauth-authentication.md#viewing-and-editing-a-servers-oauth-settings).

### Patch Headers / Env

`mcpproxy upstream patch` updates HTTP `headers` and stdio `env` on an
existing server using JSON Merge Patch semantics — keys you specify are
upserted, keys named in `--header-remove` / `--env-remove` are deleted,
and every other key on the stored config is preserved.

This means you can rotate a single Bearer token without seeing or
touching any other header. The same applies to env vars on stdio servers.

`--init-timeout` sets the deadline for the upstream's MCP `initialize`
handshake, for a server that needs longer to start answering; it accepts a
duration such as `120s` or `3m` and can be combined with the header and env
flags below.

```bash
# Rotate the Authorization header on a connected server
mcpproxy upstream patch my-server --header "Authorization: Bearer new-token"

# Add a custom header without disturbing existing ones
mcpproxy upstream patch my-server --header "X-Trace: on"

# Remove a stale header
mcpproxy upstream patch my-server --header-remove "X-Old"

# Set + remove in one round-trip
mcpproxy upstream patch my-server --header "X-New: v" --header-remove "X-Old"

# Update env vars on a stdio server
mcpproxy upstream patch obsidian-pilot \
  --env "LOG_LEVEL=debug" --env-remove "OBSOLETE_VAR"

# Give a slow-starting server three minutes to answer initialize
mcpproxy upstream patch slow-start --init-timeout 3m
```

**Flags** (the header and env flags are repeatable):

| Flag | Semantics |
|---|---|
| `--header NAME: value` | Upsert one header (single colon delimits name and value) |
| `--header-remove NAME` | Delete a header by name |
| `--env KEY=value` | Upsert one env var |
| `--env-remove KEY` | Delete an env var by name |
| `--init-timeout DURATION` | Set the MCP `initialize` handshake deadline (e.g. `120s`, `3m`); given once (a repeat replaces the earlier value); stored as the server's `init_timeout` field (`1s`–`30m`; unset, the server inherits the global value, 30s by default) |

**Notes:**

- Requires the daemon to be running (`mcpproxy serve`). The subcommand
  applies changes through the live REST endpoint so connection state
  and OAuth tokens stay coordinated; editing `mcp_config.json` by hand
  is only safe while the daemon is offline.
- Specifying the same key in both `--header` and `--header-remove` is a
  conflict and errors out with a useful message.
- For new servers, use `upstream add` (HTTP/stdio) or
  `upstream add-json` (full JSON shape) instead.

## Socket Communication

CLI commands automatically detect and use Unix socket/named pipe communication when the daemon is running.

**Benefits of socket mode:**
- Reuses daemon's existing server connections (faster)
- Shows real daemon state (not config file state)
- Coordinates OAuth tokens with running daemon
- No redundant server connection overhead

**Commands with socket support:**
- `upstream list/logs/enable/disable/restart/patch`
- `doctor` (requires daemon)
- `call tool-read` / `tool-write` / `tool-destructive`
- `code exec`
- `tools list`
- `auth login/status`

**Standalone commands** (no socket needed):
- `secrets` - Direct OS keyring operations
- `trust-cert` - File system operations
- `search-servers` - Registry API operations

## Log Locations

| Platform | Location |
|----------|----------|
| macOS | `~/Library/Logs/mcpproxy/` |
| Linux | `~/.mcpproxy/logs/` |
| Windows | `%LOCALAPPDATA%\mcpproxy\logs\` |

Files:
- `main.log` - Main application log
- `server-{name}.log` - Per-server logs (reserved characters in `{name}`, e.g. the `/` in registry names, are sanitized to `_`)
