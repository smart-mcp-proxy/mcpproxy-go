---
id: environment-variables
title: Environment Variables
sidebar_label: Environment Variables
sidebar_position: 3
description: Configure MCPProxy using environment variables
keywords: [environment, variables, env, configuration]
---

# Environment Variables

MCPProxy consists of two components that can be configured via environment variables:

- **mcpproxy** (core server) - The main proxy server that handles MCP connections
- **mcpproxy-tray** (tray application) - Optional GUI for user convenience

## Core Server (mcpproxy)

The core server is the main MCPProxy application. It handles all MCP proxy functionality, upstream server management, and API endpoints.

:::tip Recommended: Use Config File
For the core server, prefer configuring settings in `~/.mcpproxy/mcp_config.json`. See [Config File](./config-file.md) for details.

Environment variables are useful for CI/CD environments or temporary overrides during development.
:::

### Server Configuration

| Variable | Description | Example |
|----------|-------------|---------|
| `MCPPROXY_LISTEN` | Override listen address. `--listen` wins when both are set; an empty value leaves the config file's `listen`. The server Docker image sets it to `0.0.0.0:8080` | `127.0.0.1:8080` or `:8080` |
| `MCPPROXY_API_KEY` | Set API key for authentication | `my-secret-key` |
| `MCPPROXY_API_KEY_FILE` | Read the API key from a file (absolute path). Set it or `MCPPROXY_API_KEY`, not both; see [API key from a file](#api-key-from-a-file) | `/run/secrets/mcpproxy_api_key` |
| `MCPPROXY_OAUTH_TOKEN_ENCRYPTION_KEY` | Key that encrypts the upstream OAuth tokens in `config.db` (base64, 32 bytes). Overrides `oauth_token_encryption_key`. Set it or the `_FILE` form, not both. See [OAuth Token Encryption](../features/oauth-token-encryption.md) | `bXkta2V5...` |
| `MCPPROXY_OAUTH_TOKEN_ENCRYPTION_KEY_FILE` | Read that key from a file (absolute path; symlinks followed, as for `MCPPROXY_API_KEY_FILE`). A file that is named but missing, unreadable or empty stops startup with exit code 4; mcpproxy never falls back to storing tokens in the clear | `/run/secrets/oauth_key` |
| `MCPPROXY_DATA_DIR` | Override data directory. Like `--data-dir` (which wins when both are set), it also makes `serve` read `<data-dir>/mcp_config.json` | `/var/lib/mcpproxy` |
| `MCPPROXY_DATA` | Override data directory only (backward compatibility; `MCPPROXY_DATA_DIR` wins when both are set, and the config file is still looked up in the working directory and `~/.mcpproxy`) | `/var/lib/mcpproxy` |

### API key from a file

`MCPPROXY_API_KEY_FILE` is the `*_FILE` form used by Docker Compose and Swarm secrets
(`/run/secrets/<name>`), Kubernetes secret volumes and systemd `LoadCredential=`. The key is read
from the file at start, so it is not in the process environment (`docker inspect`,
`/proc/<pid>/environ`, crash dumps) and is never written to `mcp_config.json`.

- The path must be absolute. A symlink is followed (Kubernetes secret volumes are symlinks) but must
  point at a regular file. At most 64 KiB is read.
- One trailing newline (LF or CRLF) is removed. Everything else, including inner whitespace, is kept.
- An empty `MCPPROXY_API_KEY_FILE` is treated as unset.
- Set `MCPPROXY_API_KEY` or `MCPPROXY_API_KEY_FILE`, never both. If both are non-empty, mcpproxy
  refuses to start (and the CLI commands and the tray stop) with an error that names both
  variables: `MCPPROXY_API_KEY and MCPPROXY_API_KEY_FILE are both set; set only one of them`. The
  check does not open the file, and the error never contains a key or file contents. An empty
  variable counts as unset.
- The same file can instead be referenced from the config as `"api_key": "${file:/run/secrets/mcpproxy_api_key}"`
  (see [File references](../features/keyring-integration.md#file-references)).
- A file that is named but cannot be used (missing, unreadable, not absolute, too large, empty) stops
  startup with an error that names the variable and path. mcpproxy does **not** fall back to
  the config file or a generated key, so a typo in a secret path cannot start the
  proxy under a different credential.
- `mcpproxy status`, the other CLI commands and the tray read the same variable, so they find the key
  the daemon uses. A tray-launched core reads the file itself rather than receiving the key in its
  environment.

```yaml
# docker-compose.yml
services:
  mcpproxy:
    environment:
      MCPPROXY_API_KEY_FILE: /run/secrets/mcpproxy_api_key
    secrets: [mcpproxy_api_key]
secrets:
  mcpproxy_api_key:
    file: ./mcpproxy_api_key.txt
```

### Security Settings

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_TRUSTED_HOSTS` | Comma-separated `Host` header allowlist for loopback listeners behind a reverse proxy (see [Reverse Proxy Deployment](/operations/reverse-proxy)) | - |
| `MCPPROXY_TRUSTED_PROXIES` | Comma-separated CIDRs or IP addresses whose `X-Forwarded-For` / `X-Real-IP` / `X-Forwarded-Proto` / `X-Forwarded-Host` headers are honoured (overrides `trusted_proxies`). Any other peer's forwarded headers are ignored. An entry that is neither a CIDR nor an IP is refused at boot with `trusted_proxies[N] "value" is not a valid CIDR or IP address`, exactly like a file value. See [trusted_proxies](/operations/reverse-proxy#trusted_proxies-forwarded-headers) | - (trust nobody) |
| `MCPPROXY_TLS_ENABLED` | Enable TLS/HTTPS | `false` |
| `MCPPROXY_TLS_CERT_FILE` | Absolute path of a PEM server certificate to serve instead of the generated one (needs `MCPPROXY_TLS_KEY_FILE`) | - |
| `MCPPROXY_TLS_KEY_FILE` | Absolute path of the PEM private key for `MCPPROXY_TLS_CERT_FILE` | - |
| `MCPPROXY_TLS_EXTRA_SANS` | Comma-separated host names and IP addresses added to the generated certificate (not with `MCPPROXY_TLS_CERT_FILE`) | - |
| `MCPPROXY_TLS_REQUIRE_CLIENT_CERT` | Require client certificates for mTLS | `false` |
| `MCPPROXY_CERTS_DIR` | Custom directory for TLS certificates | - |

**Note:** TLS certificates are managed in `~/.mcpproxy/certs/` or via the `tls.certs_dir` config option. Use `mcpproxy trust-cert` to set up certificates. To serve a name other than `localhost`, see [Other host names](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/configuration.md#other-host-names-extra_sans-cert_file-key_file).

### Audit Log

See [Audit Log](/features/audit-log) and [`audit_log`](./config-file.md#audit_log-edition-neutral-jsonl-audit-record) for the full key set — only `enabled`, `path` and `stdout` have an env override; the rotation/`compress` keys are file-only.

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_AUDIT_LOG_ENABLED` | Override `audit_log.enabled` | see `audit_log` default |
| `MCPPROXY_AUDIT_LOG_PATH` | Override `audit_log.path` | `""` |
| `MCPPROXY_AUDIT_LOG_STDOUT` | Override `audit_log.stdout` | server: `true` when the block is absent |

### OAuth Settings

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_DISABLE_OAUTH` | Disable OAuth for testing | `false` |

### Server Edition (SSO)

These are read only by the Server edition binary (`mcpproxy-server`, the Docker
image); the Personal edition ignores them. Every other `server_edition.*` key is
file-only — reference secrets with `${env:NAME}` inside the config file instead
(see [Server Edition](./config-file.md#server-edition)).

| Variable | Config key | Description | Default |
|----------|------------|-------------|---------|
| `MCPPROXY_PUBLIC_URL` | `server_edition.public_url` | Absolute origin users reach the deployment at (`https://mcp.example.com`, no path). Sole source of the IdP `redirect_uri`, the connect-flow base URL and the `Secure` cookie decision when set. Overrides the file value; validated with the same message (`server_edition.public_url must be an absolute origin (scheme://host[:port]) with no path`) | - |
| `MCPPROXY_CRED_KEY` | `server_edition.credential_encryption_key` | Key for encrypting per-user upstream credentials at rest (the `oauth_connect` broker — see [Auth Broker](/features/auth-broker)). Used only when the config key is empty; an explicit config value wins | - |

### Keyring

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_KEYRING_WRITE` | macOS only: `1`, `true` or `yes` allows storing secrets in the Keychain (`mcpproxy secrets set`, the Web UI and REST secret endpoints). The tray app sets it for the core it launches; a terminal command or a hand-started `mcpproxy serve` must set it itself. Reading secrets never needs it, and Linux and Windows ignore it. See [macOS: storing a secret from a terminal](../features/keyring-integration.md#macos-storing-a-secret-from-a-terminal) | unset (writes refused) |

### Upstream Reconnection

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_NETWORK_RECOVERY` | `off`, `false`, `0` or `no` turns off the watcher that reconnects remote servers as soon as the network returns after an outage or sleep. Servers then wait for their normal backoff. See [Reconnecting after a failure](upstream-servers.md#reconnecting-after-a-failure) | on |

### Browser Detection

These variables control browser behavior for OAuth flows:

| Variable | Description | Default |
|----------|-------------|---------|
| `HEADLESS` | Disable browser launching in the process that has it set. On `mcpproxy serve` it applies to every login the daemon runs. On `mcpproxy auth login` it works like `--no-browser`: the CLI asks the daemon to open no browser for that login (or opens none itself without a daemon) and prints the authorization URL | `false` |
| `NO_BROWSER` | Only logged as a hint that a browser may not open; it does not stop one. Use `HEADLESS` or `auth login --no-browser` | `false` |
| `CI` | Only logged as a hint that a browser may not open; it does not stop one | - |
| `BROWSER` | Custom browser executable for OAuth | System default |

### Concurrency Limits

These override the **global aggregate** limiter only — the per-server default
set and per-server overrides are file/API-configured. See
[Concurrency Limits & Request Queueing](./config-file.md#concurrency-limits--request-queueing).

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_MAX_CONCURRENT_REQUESTS` | Proxy-wide cap on upstream tool calls running at once. `0` disables the global limiter | `0` (off) |
| `MCPPROXY_QUEUE_SIZE` | How many calls may wait for a global slot. `0` = shed immediately at the cap | `0` |
| `MCPPROXY_QUEUE_TIMEOUT` | How long a call may wait before being shed, e.g. `30s` | `30s` when the limiter is active |

### HTTP Server Timeouts

Deadlines on MCPProxy's own HTTP listener (REST API, `/mcp`, `/events`). Each
takes a duration string; **`0s` means "no timeout"** (unset means "use the
default"; for the idle timeout, `0s` falls back to the read timeout — see its
row). Valid range: `1s`–`24h`, or `0s`. Malformed values are ignored with a
warning on stderr. Changing any of these requires a restart. See
[HTTP Server Timeouts](./config-file.md#http-server-timeouts).

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_HTTP_READ_TIMEOUT` | Deadline for reading the whole request (headers + body) | `120s` |
| `MCPPROXY_HTTP_WRITE_TIMEOUT` | Wall-clock cap on writing the whole response for non-streaming endpoints (REST, Web UI, health). MCP endpoints and SSE `/events` are exempt by design, so slow tool calls and event streams are never truncated; `0s` disables it globally ([#965](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/965)) | `120s` |
| `MCPPROXY_HTTP_IDLE_TIMEOUT` | Keep-alive timeout for idle persistent connections (`0s` falls back to the read timeout; unbounded only if that is also `0s`) | `180s` |

The 60s request-header read deadline (slowloris protection) is hardcoded and not
configurable. `call_tool_timeout` (default `2m`) separately caps tool execution —
raise it too when you expect tool calls longer than two minutes.

### Core Server Examples

```bash
# Start with custom port
MCPPROXY_LISTEN=":9000" mcpproxy serve

# Enable debug logging
mcpproxy serve --log-level=debug

# Run in headless mode (no browser for OAuth)
HEADLESS=true mcpproxy serve

# One login without a browser, against a daemon that opens one otherwise
mcpproxy auth login --server=github-server --no-browser

# Custom API key
MCPPROXY_API_KEY="my-secure-key" mcpproxy serve
```

---

## Tray Application (mcpproxy-tray)

The tray application is an **optional** GUI component that provides user convenience features like system tray icon, menu access, and automatic core server management. The core server works independently without the tray.

**How tray connects to core:**
- **macOS/Linux**: Unix socket at `~/.mcpproxy/mcpproxy.sock`
- **Windows**: Named pipe at `\\.\pipe\mcpproxy-<username>`

Socket/pipe connections are trusted and don't require API key authentication.

:::note
The tray application doesn't read the config file directly. It launches the core server which reads `~/.mcpproxy/mcp_config.json`. Use tray environment variables only for tray-specific behavior.
:::

### Tray Configuration

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_TRAY_PORT` | Port for tray-launched core | `8080` |
| `MCPPROXY_TRAY_LISTEN` | Listen address for core (e.g., `127.0.0.1:8080`; a bare port binds loopback) | - |
| `MCPPROXY_CORE_URL` | Full URL override (e.g., `http://127.0.0.1:30080`) | - |
| `MCPPROXY_CORE_PATH` | Custom path to mcpproxy core binary | - |
| `MCPPROXY_TRAY_CONFIG_PATH` | Custom config file path for core | - |
| `MCPPROXY_TRAY_EXTRA_ARGS` | Extra CLI arguments for core | - |
| `MCPPROXY_TRAY_SKIP_CORE` | Skip core launch (for development) | `false` |
| `MCPPROXY_TRAY_CORE_TIMEOUT` | Core startup timeout in seconds | `30` |
| `MCPPROXY_TRAY_RETRY_DELAY` | Core connection retry delay (ms) | `1000` |
| `MCPPROXY_TRAY_STATE_DEBUG` | Enable state machine debug logging | `false` |
| `MCPPROXY_TRAY_ENDPOINT` | Override tray-core communication endpoint (unix:///path/socket.sock or npipe:////./pipe/name) | Auto-detect |
| `MCPPROXY_TRAY_INSPECT_ADDR` | Address for tray instrumentation/debug server | - |

### Auto-Update Settings

| Variable | Description | Default |
|----------|-------------|---------|
| `MCPPROXY_DISABLE_AUTO_UPDATE` | Disable automatic update checks (core + tray) | `false` |
| `MCPPROXY_UPDATE_NOTIFY_ONLY` | Only notify about updates, don't auto-install (tray) | `false` |
| `MCPPROXY_ALLOW_PRERELEASE_UPDATES` | Allow prerelease/beta version updates (core + tray) | `false` |
| `MCPPROXY_UPDATE_APP_BUNDLE` | Enable app bundle updates (macOS tray) | `false` |

`CI=true` (or `CI=1`) additionally suppresses every update nudge and the tray's
unattended checks — a non-interactive run has nobody to nudge. Machine-readable
fields keep reporting the facts, and a user-initiated "Check for Updates" still
runs.

Update checking can also be controlled from the config file via the
`update_check` block (`enabled`, `channel`) — see
[Version Updates](/features/version-updates). When both are set, the
environment variables **win** over the config keys. The resolved answer is
published to the macOS tray as `update_policy` in `GET /api/v1/info`; the
one-click updater, the per-channel behaviour matrix and the release
infrastructure are documented in [Auto-Update](/features/auto-update).

### Setting Tray Variables on macOS

When launching mcpproxy-tray from Launchpad or the Applications folder, environment variables must be set system-wide using `launchctl`:

```bash
# Set custom port for the core server
launchctl setenv MCPPROXY_TRAY_PORT 30080

# Or use a custom config file
launchctl setenv MCPPROXY_TRAY_CONFIG_PATH "/path/to/custom-config.json"

# Restart Dock for apps to pick up the new environment
killall Dock

# Now launch mcpproxy-tray from Launchpad or Applications folder
```

**To clear environment variables:**

```bash
launchctl unsetenv MCPPROXY_TRAY_PORT
killall Dock
```

---

## Priority Order

Configuration is applied in this order (later sources override earlier):

1. Default values
2. Configuration file (`~/.mcpproxy/mcp_config.json`)
3. Environment variables
4. Command-line flags
