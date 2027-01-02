---
id: rest-api
title: REST API
sidebar_label: REST API
sidebar_position: 1
description: MCPProxy REST API reference
keywords: [api, rest, http, endpoints]
---

# REST API

MCPProxy provides a REST API for server management and monitoring.

:::tip OpenAPI Specification
Interactive API documentation is available at [http://127.0.0.1:8080/swagger/](http://127.0.0.1:8080/swagger/) when MCPProxy is running. The OpenAPI spec file is also available at [`oas/swagger.yaml`](https://raw.githubusercontent.com/smart-mcp-proxy/mcpproxy-go/refs/heads/main/oas/swagger.yaml).
:::

## Authentication

All `/api/v1/*` endpoints require authentication via API key:

```bash
# Using X-API-Key header (recommended)
curl -H "X-API-Key: your-api-key" http://127.0.0.1:8080/api/v1/servers

# Using query parameter
curl "http://127.0.0.1:8080/api/v1/servers?apikey=your-api-key"
```

**Note:** Unix socket connections bypass API key authentication (OS-level auth).

### Admin key vs. agent tokens

Two kinds of credential authenticate against the REST API:

- **Admin API key** — full access to every endpoint.
- **Agent tokens** (`mcp_agt_` prefix, see [Agent Tokens](../features/agent-tokens.md)) — scoped, read-oriented access. They may **read** (`GET /api/v1/servers`, diagnostics, registry browsing, read-only `POST /api/v1/config/validate`, and `GET /api/v1/index/search`). The full configuration document (`GET /api/v1/config`) is admin-only. They may **not** perform mutating operations that touch server/security/config state. These return **`403 Forbidden`** with `operation requires admin access` for an agent token, mirroring the MCP `upstream_servers`/`quarantine_security` denylist so the two surfaces cannot drift. Socket (tray) connections authenticate as admin and are unaffected. Gated routes:
  - **Servers** — add, remove, patch, enable, disable, restart, reconnect, quarantine, unquarantine, login, logout, config-to-secret, discover-tools, refresh, tool approve/block, the bulk `enable_all`/`disable_all`/`restart_all`, and the security scanner (`scan`, `scan/cancel`, `security/approve`, `security/reject`).
  - **Config** — `POST /config/apply`, `PATCH /config`, `PATCH /config/docker-isolation` (config can add/remove/enable/disable servers). `POST /config/validate` is read-only and stays open.
  - **Registries** — `POST/PUT/DELETE /registries[/{id}]` (source management) and `POST /registries/{id}/servers/{serverId}/add`. Registry browsing (`GET`) stays open.

## Base URL

```
http://127.0.0.1:8080/api/v1
```

## Request ID Tracking

All API responses include an `X-Request-Id` header for request tracing and log correlation. This is useful for debugging issues and correlating errors with server logs.

### Request Header

You can optionally provide your own request ID:

```bash
curl -H "X-API-Key: your-api-key" \
     -H "X-Request-Id: my-custom-id-123" \
     http://127.0.0.1:8080/api/v1/servers
```

**Validation rules:**
- Pattern: `^[a-zA-Z0-9_-]{1,256}$`
- Max length: 256 characters
- If missing or invalid, MCPProxy generates a UUID v4
- If it contains, anywhere, a credential the same request presents (for example `trace-<key>` sent with that key: any non-empty `Authorization` token, `X-API-Key` or `?apikey=` value, with no minimum length, or a cookie value of 16 bytes or more, whatever the cookie's name, such as a Server Edition session id; a request presenting more than 32 such values, or whose raw query string plus every `Authorization`, `X-API-Key` and `Cookie` header field (each field counted at its raw length plus 64 bytes, and every `;` in a `Cookie` field at another 62, so HTTP/2's `; `-joined `Cookie` field costs exactly what separate fields do) exceed 16 KiB, always gets a fresh id), contains the admin API key on a socket connection (which needs no key; TCP has no separate admin-key check, so an admin key is caught there as a presented credential and the check cannot be used to test key guesses), or looks like a credential the audit log masks (for example `mcp_agt_…`, `ghp_…`, `sk-…`), MCPProxy ignores it and generates a UUID v4, so no id taken from the header carries the rejected value: the `X-Request-Id` response header, the `request_id` field of the request-scoped logger (handler log lines for that request; the HTTP access log records no id, and activity debug lines carry the attempt id in their own `request_id`) and activity rows' `transport_request_id` hold the fresh UUID (other request data that repeats it is recorded as usual: a `User-Agent` in the HTTP log, and a tool or server name in a tool call's `request_id`, the attempt id the core builds from the time, the target names and a counter)

### Response Header

Every response includes the request ID:

```
X-Request-Id: my-custom-id-123
```

### Error Responses

Error responses include the `request_id` in the JSON body for easy correlation:

```json
{
  "success": false,
  "error": "server 'nonexistent' not found",
  "request_id": "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
}
```

### Log Correlation

Use the request ID to find the activity a request wrote. The filter matches a row whose own `request_id` (for a tool call, the attempt id) or whose `transport_request_id` (the `X-Request-Id` of the REST request that wrote it) equals the given id, so the `X-Request-Id` of a REST tool call finds its rows that stored it and the caller may see (rows written before `transport_request_id` existed are not backfilled, and some request-caused rows such as `tool_quarantine_change` store no id); the filter never widens what a caller can list. A request that wrote no activity (a plain read such as `GET /api/v1/status`) contributes no rows; the filter compares stored values, so a caller that reuses an `X-Request-Id` across requests can match rows from the other requests. A non-administrator caller matches `transport_request_id` only on rows its own token wrote, and sees it blanked on other rows. A REST `call_tool_*` call may also store an `internal_tool_call` wrapper row with the same transport id. Wrapper and `policy_decision` rows are written from activity events on a best-effort basis (an event dropped under load leaves no row, which `include_call_tool=true` cannot recover), and whether a wrapper is emitted at all depends on the outcome: a successful call stores one, and so can a call rejected by a rate limit, which never reached the upstream; a call refused by a policy check before dispatch (such as one to a quarantined server) stores only a `policy_decision`, and one refused by the review or connection-generation re-check after its slot wait stores a `tool_call` and a `policy_decision`; neither stores a wrapper. The list hides wrappers by default for every caller; `include_call_tool=true` includes the ones that were stored:

```bash
# Via CLI (default lookup: wrappers hidden)
mcpproxy activity list --request-id a1b2c3d4-e5f6-7890-abcd-ef1234567890

# Via API (default lookup: wrappers hidden)
curl -H "X-API-Key: $KEY" "http://127.0.0.1:8080/api/v1/activity?request_id=a1b2c3d4-e5f6-7890-abcd-ef1234567890"

# Via API, with the stored call_tool_* wrapper rows
curl -H "X-API-Key: $KEY" "http://127.0.0.1:8080/api/v1/activity?request_id=a1b2c3d4-e5f6-7890-abcd-ef1234567890&include_call_tool=true"
```

## Endpoints

### Status

#### GET /api/v1/status

Get server status and statistics. The `data` object carries `running`, `edition`, `listen_addr`, `routing_mode`, `upstream_stats`, `started_at`, `timestamp` and the blocks below. (An earlier version of this page showed a different shape; it was stale.)

**Response (abridged):**
```json
{
  "success": true,
  "data": {
    "running": true,
    "edition": "personal",
    "listen_addr": "127.0.0.1:8080",
    "routing_mode": "retrieve_tools",
    "upstream_stats": { "total_servers": 5, "connected_servers": 4, "quarantined_servers": 1, "total_tools": 42 },
    "telemetry": { "enabled": false, "source": "env", "disabled_by": "MCPPROXY_TELEMETRY=false" }
  }
}
```

**`telemetry`** is the effective telemetry state of the running core, so a UI can say whether telemetry is on and why. It is withheld from scoped callers (agent tokens), like `activation`.

| Field | Description |
|-------|-------------|
| `enabled` | Whether the core sends telemetry. Always equal to the resolved state: an environment opt-out wins over the config file. |
| `source` | `env` (an environment variable disabled it), `config` (`telemetry.enabled` is set in the config file, true or false) or `default` (unset, which means on). |
| `disabled_by` | Present only when `source` is `env`: `DO_NOT_TRACK`, `CI` or `MCPPROXY_TELEMETRY=false`. |

`GET /api/v1/config` keeps returning the stored `telemetry.enabled`, which can differ from `enabled` here when an environment variable overrides it. A dev (non-release) build never transmits whatever `enabled` says.

**`auto_routing`** is present only while `routing_mode` is `auto`: `{state, rung, reason}` of the latest decision, `historical` when it expired, and the whole `decision` when only scoped sessions connected. An agent token gets its own scope only. See `GET /api/v1/routing`.

While an environment variable forces telemetry off, `POST /api/v1/config/apply` and `PATCH /api/v1/config` answer `422` and write nothing if the document would change `telemetry.enabled` (the value is judged after decoding, so a miscased key is caught too). A document that leaves `telemetry.enabled` as stored is accepted.

### Servers

#### GET /api/v1/servers

List all upstream servers with unified health status.

**Query Parameters:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `profile` | string | Restrict to the named profile's effective servers (intersected with the servers the caller may see). Each row's `tool_count` becomes the number of that server's tools **visible** under the profile, and `stats` are recomputed over the returned rows. An unknown or unreachable profile returns `404 profile not found`. `-` returns `400`. `client` and `token` are not server filters and return `400 unsupported_scope_filter` |

##### Header redaction and the mask format

By default, sensitive header values (`Authorization`, `X-API-Key`, `Cookie`,
`Set-Cookie`, etc.) are replaced with a length-preserving mask of the form
`••••<last2> (<N> chars)` before serialization. This applies to:

- `GET /api/v1/servers` and its single-server children
- The `/events` SSE `servers.changed` payloads
- The `upstream_servers list` MCP tool

The mask preserves enough information to identify which token is in use
(the last two characters + total length) while keeping the secret out of
the response. Values that are already secret references — `${keyring:NAME}`
or `${env:VAR}` — pass through unchanged because they're labels, not
secrets.

Setting `reveal_secret_headers: true` in
[`mcp_config.json`](../configuration/config-file.md) disables redaction on
all three channels **for an authenticated admin only** (issue #1167). An
agent token, a server-edition non-admin user and an unauthenticated caller
keep getting masked values no matter how the flag is set. The flag has no
effect at all on the `/events` SSE stream or on the `upstream_stats` block of
`GET /api/v1/status`: those payloads are produced once for a mixed-privilege
audience with no caller to check, so they are always masked. An admin
subscribed to `/events` with the flag on receives the notify-only form of
`servers.changed` and re-fetches the raw values through `GET /api/v1/servers`. This is **not normally needed**: the Web UI / macOS
tray / CLI can edit, delete, and convert-to-secret without ever seeing
the plaintext, because the PATCH endpoint deep-merges (omitted keys are
preserved) and the [`config-to-secret`](#post-apiv1serversnameconfig-to-secret)
endpoint reads the real value server-side. Flip the flag only if you
need to inspect a raw value through the API for debugging.

On the MCP channel the flag also requires an **authenticated** caller
(issue #1148): an unauthenticated `/mcp` client is admin only for backward
compatibility, and gets the masked values regardless of the flag. The REST
API always requires an API key, so it is unaffected.

Redaction is not limited to headers. The same responses — and the `/events`
SSE `servers.changed` payloads, which go through the identical redactor — also
mask env values, URL query credentials, `oauth.extra_params`, `oauth.scopes`
and credential-shaped **argv tokens** (`--api-key sk-…`, `--endpoint=ghp_…`),
using one shared rule set so the REST, SSE and MCP doors cannot drift.

Two rules decide, in that order, and **both** run on every field:

1. The **field name** — `Authorization`, `GITHUB_TOKEN`, `?access_token=`,
   `--api-key`. This is what keeps a payload readable: it says *which*
   credential is configured without revealing it.
2. The **value's own shape** — an AWS key, a GitHub token, a PEM block, a
   high-entropy blob — wherever it sits. A credential under a benign name
   (`env: {BUILD_ID: ghp_…}`, `?opaque=ghp_…`, a custom header) is invisible to
   rule 1 and obvious to rule 2, so rule 2 runs over everything rule 1 left
   alone. In a URL it runs per component, so the readable
   `scheme://user:••••(N chars)@host/db` rendering survives while a second
   credential elsewhere in the same URL is still masked.

Three consequences for clients:

- A masked value **echoed back on a write** is reverted only when it can be
  bound to a key it cannot be moved away from — a map key for `env` / `headers`
  / `oauth.extra_params`, a query-parameter name plus the stored scheme and
  `host:port` for `url`, a field name for `oauth.client_secret` /
  `client_id` / `redirect_uri`. So a read-modify-write that edits one field
  never persists another field's mask over the real secret.
- Everything else is **refused** with `400`, never reverted: `args`,
  `oauth.scopes`, `isolation.extra_args`, a mask moved to a different key or
  host, and any field added to the server config later. An argv slot (like a
  scope) has no key to bind a stored secret to — only its index and its
  neighbours, all of them caller-supplied in the same request — so an echoed
  mask is refused rather than reverted. Resend the real value, or omit the
  field to leave the stored one unchanged. `POST /api/v1/servers` refuses
  *every* echoed mask, since on create there is no stored value to bind one to.
  See [Upstream servers](../configuration/upstream-servers.md#how-you-edit-them).
- `GET /api/v1/servers/{id}/logs` scrubs credentials out of the returned log
  lines (mcpproxy logs the upstream URL with its query string, and a child MCP
  server may print its own API key), matching the MCP `tail_log` operation.

The MCP `upstream_servers` tool was the original motivator for redaction
(see [PR #425](https://github.com/smart-mcp-proxy/mcpproxy-go/pull/425)) —
a prompt-injected agent could otherwise read another upstream's PAT via
`upstream_servers list`.

**Response:**
```json
{
  "success": true,
  "data": {
    "servers": [
      {
        "name": "github-server",
        "protocol": "http",
        "enabled": true,
        "connected": true,
        "quarantined": false,
        "tool_count": 15,
        "generation": 42,
        "incarnation": 17,
        "health": {
          "level": "healthy",
          "admin_state": "enabled",
          "summary": "Connected (15 tools)",
          "status": "ready",
          "usable": true,
          "actions": []
        }
      },
      {
        "name": "oauth-server",
        "protocol": "http",
        "enabled": true,
        "connected": false,
        "quarantined": false,
        "tool_count": 0,
        "health": {
          "level": "unhealthy",
          "admin_state": "enabled",
          "summary": "Token expired",
          "action": "login",
          "status": "sign_in_required",
          "usable": false,
          "actions": ["login"]
        }
      }
    ]
  }
}
```

**Health Object Fields:**

| Field | Type | Description |
|-------|------|-------------|
| `level` | string | Severity signal for badge/tray coloring only: `healthy`, `degraded`, or `unhealthy`. **No surface may render this as text** (Spec 109 FR-011) — render `status` through the one label table instead |
| `admin_state` | string | Admin state: `enabled`, `disabled`, or `quarantined` |
| `summary` | string | Human-readable status message |
| `detail` | string | Optional additional context about the status |
| `action` | string | Suggested remediation, always equal to `actions[0]` (or empty when `actions` is empty): `login`, `restart`, `enable`, `approve`, `view_logs`, `set_secret`, `configure`, `edit_url`, or empty |
| `status` | string | (Spec 109 FR-010) The one status vocabulary every surface renders as text: `ready`, `connecting`, `sign_in_required`, `needs_review`, `needs_secret`, `needs_config`, `error`, `disabled` |
| `usable` | boolean | (Spec 109 FR-010) True only when `status == "ready"` — whether the server can currently serve tool calls |
| `actions` | string[] | (Spec 109 FR-012) Every applicable next step, in priority order: `login` > `set_secret` > `configure` > `edit_url` > `approve` > `restart` > `view_logs` > `enable` |

#### PATCH /api/v1/servers/{name}

Partial update of an existing upstream server. All request fields are optional;
omitted fields are preserved as-is.

The map-typed fields `headers` and `env` follow **JSON Merge Patch
([RFC 7396](https://www.rfc-editor.org/rfc/rfc7396))** semantics:

| Value in patch body | Effect on stored map |
|---|---|
| key present with a non-null string value | upsert (add or replace that key) |
| key present with JSON `null` | delete that key |
| key absent from the patch body | preserve as-is |

This is the same convention the MCP `upstream_servers patch` tool uses. It
lets the Web UI / macOS tray / CLI send a minimal diff — keys that match
the server's current masked view (`••••<last2> (<N> chars)` — see
[Header redaction](#header-redaction-and-the-mask-format) below) simply stay
out of the patch body, so the real stored value is never overwritten by the
mask string.

**Request body** ([`AddServerRequest`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/internal/httpapi/server.go) — all fields optional):

```json
{
  "url": "https://api.example.com/mcp",
  "command": "uvx",
  "args": ["mcp-server-foo"],
  "env": {"API_KEY": "new-value", "OLD_VAR": null},
  "headers": {"X-Trace": "on", "X-Stale": null},
  "working_dir": "/path/to/dir",
  "protocol": "http",
  "enabled": true,
  "quarantined": false,
  "auto_approve_tool_changes": true,
  "isolation": {"enabled_override": true, "image": "node:20"},
  "oauth": {"client_id": "my-client", "scopes": ["read"]}
}
```

**Examples:**

```bash
# Rotate a Bearer token without touching anything else on the server
curl -X PATCH -H "X-API-Key: $KEY" -H "Content-Type: application/json" \
  -d '{"headers":{"Authorization":"Bearer new-token"}}' \
  http://127.0.0.1:8080/api/v1/servers/my-server

# Remove a stale header (the JSON null is the delete signal)
curl -X PATCH -H "X-API-Key: $KEY" -H "Content-Type: application/json" \
  -d '{"headers":{"X-Stale":null}}' \
  http://127.0.0.1:8080/api/v1/servers/my-server

# Upsert one env var and delete another in a single round-trip
curl -X PATCH -H "X-API-Key: $KEY" -H "Content-Type: application/json" \
  -d '{"env":{"LOG_LEVEL":"debug","OBSOLETE":null}}' \
  http://127.0.0.1:8080/api/v1/servers/obsidian-pilot
```

**Notes:**

- Empty string `""` is **set-to-empty**, NOT delete. JSON Merge Patch is
  explicit about this — only the JSON `null` token deletes.
- Boolean fields (`enabled`, `quarantined`, `reconnect_on_use`,
  `auto_approve_tool_changes`) use pointer-style semantics: absent = preserve,
  present = explicit value. `auto_approve_tool_changes` is tri-state — it is
  omitted entirely from `GET /api/v1/servers` responses when never set, so a
  client can distinguish "unset" from an explicit `false`.
- `oauth` is **not** merged: a present object **replaces** the stored block,
  so a field it leaves out is cleared (send `""` or omit `client_secret` to
  remove the secret). Read the block from `GET /api/v1/servers` first and send
  it back whole. `GET` returns `client_secret` masked (`••••<last2> (<N>
  chars)`, or the `${keyring:…}` reference as written); sending that mask back
  unchanged keeps the stored secret, and any other mask is refused with `400`.
  The mask is also refused when an endpoint override (`authorization_endpoint`,
  `token_endpoint`, `registration_endpoint`, `auth_server_metadata_url`) moves
  to another origin or is added or removed: the stored secret is never sent to
  a new host, so type it again. An unknown key in the block is refused with
  `400` naming the key; the read-only fields `GET` adds (`discovery`,
  `registered_client_id`, `registered_redirect_uri`, `has_refresh_token`,
  `token_expires_at`, `token_valid`, `redirect_port`) are accepted and
  ignored, and a block with `"autodiscovery": true` is refused.
  The block is validated as on create. `"oauth": null` deletes the block; an
  empty object `{}` is kept, and any `oauth` block, even an empty one, makes
  the server use OAuth. Omitting `oauth` leaves the block unchanged. Changing a
  credential field (`client_id`, `client_secret`, `scopes`, `redirect_uri`,
  `extra_params`, `callback_base_url`, `pkce_enabled` or an endpoint override),
  or deleting a block that holds one, clears the server's stored tokens and
  dynamic client registration in the same commit, so it has to sign in again;
  `refresh_replay_enabled` and `skip_issuer_validation` are request policy and
  keep the login, also when a block holding only them is deleted. On `GET`,
  an `oauth` object with `"autodiscovery": true` means the server has no block
  configured and OAuth was found at runtime. With `reveal_secret_headers: true`
  an authenticated admin gets `client_secret` from `GET` in clear, like
  headers. `GET` also reports read-only runtime state, which a write ignores:
  `discovery` (`metadata_url`, `issuer`, `authorization_endpoint`,
  `token_endpoint`, `registration_endpoint`: what the last connection or
  sign-in of this process discovered, absent until one ran),
  `registered_client_id` and `registered_redirect_uri` (the client a dynamic
  registration stored, never its secret), `has_refresh_token`,
  `token_expires_at` and `token_valid`. No token is ever returned. The request
  body is limited to 1 MiB (`413` above it).

  ```bash
  curl -X PATCH -H "X-API-Key: $KEY" -H "Content-Type: application/json" \
    -d '{"oauth":{"client_id":"my-client","client_secret":"••••ef (19 chars)","scopes":["read","write"]}}' \
    http://127.0.0.1:8080/api/v1/servers/my-server

  # Remove the oauth block
  curl -X PATCH -H "X-API-Key: $KEY" -H "Content-Type: application/json" \
    -d '{"oauth":null}' \
    http://127.0.0.1:8080/api/v1/servers/my-server
  ```

#### POST /api/v1/servers/{name}/config-to-secret

Atomically move a header or env value, or the OAuth client secret, out of
`mcp_config.json` and into the OS keyring. The backend reads the real value from the loaded config, stores
it in the keyring under `secret_name`, and rewrites the config field with
`${keyring:<secret_name>}`. The client never needs to possess the plaintext
— useful when the API redacts sensitive header values on the read path.

**Request body:**

```json
{
  "scope": "header",
  "key": "Authorization",
  "secret_name": "my-server-auth"
}
```

| Field | Type | Description |
|---|---|---|
| `scope` | string | `header`, `env` or `oauth` |
| `key` | string | The key on the server's headers / env map; `client_secret` for `oauth` |
| `secret_name` | string | Name to store the value under in the OS keyring |

**Response (200 OK):**

```json
{
  "success": true,
  "data": {
    "message": "header \"Authorization\" on \"my-server\" now references keyring secret \"my-server-auth\"",
    "reference": "${keyring:my-server-auth}"
  }
}
```

**Failure cases:**

| Status | Cause |
|---|---|
| 400 | Missing `scope` / `key` / `secret_name`, invalid scope, a `key` other than `client_secret` for `oauth`, value is already a `${keyring:…}` or `${env:…}` reference, or value is empty |
| 404 | Server or key not found (for `oauth`: the server has no `oauth` block) |
| 409 | `oauth` only: the client secret changed between the read and the save; the config is unchanged and the stored keyring entry is not referenced |
| 500 | Secret resolver unavailable, keyring store failed, or config update failed |

This endpoint is what the Web UI and macOS tray "Convert to secret" button
calls. It works even for headers the API redacts (the backend has the real
value on disk). Moving `oauth.client_secret` keeps the server signed in: the
reference resolves to the same secret, so its stored tokens and client
registration are kept.

#### POST /api/v1/servers/{name}/enable

Enable a server.

#### POST /api/v1/servers/{name}/disable

Disable a server.

#### POST /api/v1/servers/{name}/quarantine

Place a server in quarantine to prevent tool execution. No request body required.

#### POST /api/v1/servers/{name}/unquarantine

Remove a server from quarantine to allow tool execution. No request body
required; an optional `{"expected_incarnation": 17}` binds the call to the
server you reviewed (see [Removal and incarnation](#removal-and-incarnation)).

#### POST /api/v1/servers/{name}/restart

Restart a server.

#### POST /api/v1/servers/{name}/login

Initiate OAuth authentication flow for a server.

A server can also ask for a sign-in of its own (an MCP URL elicitation, see
[Servers that ask you to sign in themselves](../features/oauth-authentication.md#servers-that-ask-you-to-sign-in-themselves-stdio)).
Its health then carries `sign_in_url`, the page the login opens. Show that URL
to the user in full, then send it back:

```json
{"sign_in_url": "https://example.com/connect"}
```

A request without it, or with a URL that is no longer the pending one, opens
nothing and answers `409 Conflict`; the error names the pending URL. With it,
the response is the one below, with that page as `auth_url`. Agent tokens never
see `sign_in_url` (on `GET /api/v1/servers`, `GET /api/v1/servers/{id}/diagnostics`
or the SSE `servers.changed` payload), and for such a server they get the generic
sign-in text as `health.detail` instead of the server's own message.

**Response (200 OK):**
```json
{
  "success": true,
  "data": {
    "success": true,
    "server_name": "github-server",
    "correlation_id": "a1b2c3d4e5f6789012345678",
    "browser_opened": true,
    "message": "OAuth authentication started for server 'github-server'. Please complete authentication in browser."
  }
}
```

**OAuthStartResponse Fields:**

| Field | Type | Description |
|-------|------|-------------|
| `success` | boolean | Always `true` for successful initiation |
| `server_name` | string | Name of the server being authenticated |
| `correlation_id` | string | Unique ID for tracking this OAuth flow |
| `auth_url` | string | Authorization URL (for manual browser opening) |
| `browser_opened` | boolean | Whether browser was automatically opened |
| `browser_error` | string | Error message if browser opening failed |
| `message` | string | Human-readable status message |

**Error Response (400 Bad Request):**

OAuth errors return structured error responses for better debugging:

```json
{
  "success": false,
  "error_type": "dcr_failed",
  "server_name": "github-server",
  "message": "Dynamic Client Registration failed: 403 Forbidden",
  "suggestion": "Check if the OAuth server requires pre-registered clients",
  "correlation_id": "a1b2c3d4e5f6789012345678",
  "request_id": "req-xyz-123",
  "details": {
    "metadata": {
      "protected_resource_url": "https://api.example.com/.well-known/oauth-protected-resource",
      "authorization_server_url": "https://auth.example.com/.well-known/oauth-authorization-server",
      "status": "ok"
    },
    "dcr": {
      "attempted": true,
      "status": "failed",
      "error": "403 Forbidden"
    }
  },
  "debug_hint": "For logs: mcpproxy upstream logs github-server"
}
```

**OAuthFlowError Fields:**

| Field | Type | Description |
|-------|------|-------------|
| `error_type` | string | Error category: `client_id_required`, `dcr_failed`, `metadata_discovery_failed`, `code_flow_failed` |
| `server_name` | string | Name of the server |
| `message` | string | Human-readable error description |
| `suggestion` | string | Actionable remediation hint |
| `correlation_id` | string | Flow tracking ID |
| `request_id` | string | HTTP request ID for log correlation |
| `details` | object | Diagnostic details (metadata status, DCR status) |
| `debug_hint` | string | CLI command for debugging |

#### POST /api/v1/servers/{name}/logout

Clear OAuth tokens and disconnect a server. This deletes the server's whole
stored OAuth record, including a dynamically registered client, so the next
sign-in registers a new client. It works without a completed sign-in too, which
clears a registration left over from a sign-in that never finished.

After the local logout the deleted token is revoked at the upstream's
authorization server when its metadata lists a `revocation_endpoint` (RFC 7009,
best effort, at most 8 seconds). The response's additive `revocation` field
reports the outcome; a failed revocation never fails the logout:

```json
{"success": true, "data": {"server": "github", "action": "logout", "success": true,
  "revocation": {"status": "revoked", "endpoint": "auth.example.com"}}}
```

`revocation.status` is `revoked`, `failed`, `unsupported` or `skipped`;
`detail` is a short reason code and `endpoint` the revocation endpoint's host.
See [Logging out](../features/oauth-authentication.md#logging-out).

#### POST /api/v1/servers/{name}/rename

Rename a server, keeping its approvals, quarantine state and OAuth login. Body:
`{"new_name": "github"}`. One config commit renames the entry and rewrites every
reference (profile server lists, allow/deny/classify rules, server-edition access
grants, the `allowed_servers` of ownerless agent tokens); in the same storage
transaction the server's approvals, tool hashes, baseline marker, skill reviews,
OAuth tokens and DCR client (re-sealed when encrypted), integrity baseline and scan
evidence move to the new name. Tool-call history is purged with the old name.

```json
{"success": true, "data": {"from": "gh", "to": "github",
  "moved": {"tool_approvals": 2, "oauth_tokens": 1, "agent_token_scopes": 1},
  "purged": {"server_identities": 1, "upstreams": 1}, "profiles": ["work"]}}
```

`404` unknown server; `400` missing or invalid `new_name`; `409` when the new name
is taken or already referenced, or a wildcard rule matches the two names
differently; `403` for agent tokens. See [Renaming a server](../features/server-rename.md).

#### Removal and incarnation

Removing a server (`DELETE /api/v1/servers/{id}`, MCP `upstream_servers remove`,
the Web UI delete, or a config edit that drops it) is one config commit: the server
leaves the live config, the file and storage together, and **everything stored
under its name is deleted in the same storage transaction** — tool and prompt
approvals, OAuth tokens and DCR client registration (exact key match, so
removing `foo` never touches `foo_bar`), scan reports and jobs, the integrity
baseline, tool-call history and identities, and tool hashes — together with its
search-index entries, refresh schedule and cached scan verdict. A server added
again under the same name inherits none of those records: no approval, no
stored OAuth token, no scan result. Admission policy still applies to it as to
any new server. Under the default manual trust it starts quarantined with
nothing approved; with `trust_mode: "auto"` or an explicit
`"quarantined": false` it is admitted per that setting, and its tool discovery
can record a fresh approved baseline. Only the inherited records are purged. Activity log removal records carry the per-bucket counts in
`metadata.purged`.

OAuth credential writes are bound to the server's incarnation and OAuth
configuration (Spec 116 PR2b): a token save, login completion or DCR
registration that the removed server's connection had already started is
discarded when it lands, so a same-name server added right after it starts
signed out.

Every server payload (`GET /api/v1/servers`, the single-server routes and the
review payload) carries two committed identifiers:

- `generation` (int64) changes whenever the server's configuration changes.
- `incarnation` (int64) changes only when the name is removed and created
  again; ordinary edits keep it.

A server row also carries `listing_revision` (int64). It changes when the
server's served tool listing changes, including a title approval that changes no
count or state. Compare it only for equality, to decide whether to reload the
tools; its value is not kept across a restart.

The displayed configuration and these identifiers always come from the same
committed state, so a payload never shows one server's command or URL with
another server's `incarnation`. The tool listings carry the identity of the
server their rows were read for: `GET /api/v1/servers/{id}/tools` and
`GET /api/v1/servers/{id}/tools/export` add `incarnation` at the top level,
and the tool rows of `GET /api/v1/servers/{id}/tools` and `GET /api/v1/tools`
add `server_incarnation` (export rows carry none: they all belong to the one
exported server). Echo the value of the rows you acted on as
`expected_incarnation`. A server that was removed and not yet re-added is not
listed: `GET /api/v1/servers` and `GET /api/v1/tools` omit it and its
`/tools` answers 404. If the server is removed or replaced while a listing
reads its rows, the listing reads them again; if it keeps changing,
`/tools` and `/tools/export` answer `409 server_replaced` and
`GET /api/v1/tools` lists it under `failed_servers`.

The approval writes — `tools/approve`, `tools/block`, `tools/{tool}/enabled`,
`tools/enable_all`, `tools/disable_all`, `unquarantine` and
`security/approve` — accept an optional `"expected_incarnation"`: the
`incarnation` of the server the decision was made on. If the server was
removed (and possibly re-added) since, nothing is written and the call answers:

```http
HTTP/1.1 409 Conflict

{"success": false, "error": "server_replaced: server 'github' was removed or replaced since it was reviewed"}
```

Without the field the call is bound to the incarnation current when it
arrives, so a removal that lands while the call is in flight still refuses it.
A call for a server that is not configured answers `404`. An unrelated edit of
the server (for example `disabled_tools`) never refuses an approval. A security
scan (`POST /api/v1/servers/{id}/scan`) of a server that is not configured
answers `404` as well, so a scan started while a name is being removed and
re-added never leaves evidence for the next server of that name.

### Tool Quarantine

#### POST /api/v1/servers/{name}/tools/approve

Approve pending or changed tools for a server. See [Tool Quarantine](../features/tool-quarantine.md) for details.

**Request Body:**
```json
{
  "tools": ["create_issue", "delete_repo"]
}
```

Or approve all pending/changed tools:
```json
{
  "approve_all": true
}
```

Either form may carry `expected_hashes` to bind the approval to the review the
client showed (see [Review-bound approvals](#review-bound-approvals)):
```json
{
  "tools": ["create_issue"],
  "expected_hashes": {"create_issue": "rv2-3f1c..."},
  "expected_incarnation": 17
}
```
With `tools`, every requested tool that has a record must still match its
fingerprint; with `approve_all`, every pending and changed tool must. A
mismatch answers `409 review_out_of_date` and approves nothing.

A bound request may also carry `approve_titles`, the tools whose pending titles
the client showed in this confirmation ([Tool titles are
reviewed](../features/security-quarantine.md#tool-titles)):
```json
{
  "tools": ["create_issue"],
  "expected_hashes": {"create_issue": "rv3-3f1c..."},
  "approve_titles": ["create_issue"]
}
```
With `tools`, each named title must also be in `tools`; with `approve_all`, an
approved tool whose only review item is its title is added to the candidates
when it is named. Each named tool must have a pending valid title, a matching
fingerprint and no block, else the whole request is refused with
`409 review_out_of_date`. Its titles are approved in the same write as its
contract; an already approved tool gets its titles approved alone. Without
`approve_titles` no title is approved. `approve_titles` on an unbound request
is `400`.
Either form also takes an optional `"expected_incarnation"`
([Removal and incarnation](#removal-and-incarnation)). The two bindings are
independent and may be sent together: a server removed and re-added since the
review answers `409 server_replaced`, changed definitions answer
`409 review_out_of_date`, and neither writes anything.

**Response:**
```json
{
  "success": true,
  "data": {
    "approved": 2,
    "tools": ["create_issue", "delete_repo"],
    "message": "Approved 2 of 2 requested tools for server github-server",
    "approved_count": 40,
    "blocked_count": 3,
    "still_pending": 0,
    "still_changed": 0
  }
}
```

The response is read back from the stored approval records after the write, so
it reports what actually applied:

- `approved`: requested tools whose record now reads approved (with
  `approve_all`, the number of records approved). A requested name with no
  record, or one that stayed held, is listed in `not_approved`.
- `approved_count` / `blocked_count`: the server's approved tools that are
  enabled / disabled (blocked).
- `still_pending` / `still_changed`: tools on the server still held for review,
  named (sorted, at most 50) in `held_tools`. A tool that changed or appeared
  after the decision is held here by design.
- `outcome_unavailable: true` (no counts; `approved` is 0 for named tools and
  the write count for `approve_all`): the records could not be read back, so
  the remaining holds are unknown; check `GET /api/v1/servers/{id}/review`.

`POST /api/v1/servers/{id}/security/approve` returns the same four counts (and
`held_tools`) next to `status: "approved"` and `server_name`. `still_pending`
also counts tools filed after the approval: a server approval promotes only the
pending tools present when it commits, never one that appears afterwards. `status` keeps its
meaning — the server approval is done — so check `still_pending` and
`still_changed` to know whether every tool is usable. When the tool state
cannot be read back it returns `outcome_unavailable: true` instead of counts.

A bound server approval may also carry `approve_titles`, the tools whose
pending titles the client showed. In the review of a quarantined server those
tools have `title_approvable_with_server: true`. The titles are approved in the
same commit as the server and counted in `titles_approved`. A named tool that
is missing, changed, blocked, not listed now or without a pending title
refuses the whole approval with `409 review_out_of_date`; `approve_titles`
without `expected_hashes`, or naming a tool that `block` also names, is `400`.

#### POST /api/v1/servers/{name}/tools/block

Atomically **block** tools = approve **and** disable them in a single server-side
operation. Use this to acknowledge a pending/changed tool (clearing its
quarantine flag) while keeping it hidden from MCP clients. The approve and
disable land in one write per tool, so a tool is never left in the
approved+enabled state.

**Request Body:**
```json
{
  "tools": ["create_issue", "delete_repo"]
}
```

Or block all pending/changed tools:
```json
{
  "block_all": true
}
```

**Response:**
```json
{
  "success": true,
  "data": {
    "blocked": 2,
    "tools": ["create_issue", "delete_repo"],
    "message": "Blocked 2 tools for server github-server"
  }
}
```

Returns `400` if neither `tools` nor `block_all` is provided.

#### GET /api/v1/servers/{name}/tools/{tool}/diff

Get the description/schema diff for a changed tool. The response exposes every
field that participates in the approval hash — description, input schema, and
output schema — so an operator can see exactly what changed. A change may affect
only one of these (for example, an upstream adding a new enum value to the output
schema leaves the description byte-identical).

**Response:**
```json
{
  "success": true,
  "data": {
    "server_name": "github-server",
    "tool_name": "delete_repo",
    "status": "changed",
    "approved_hash": "abc123...",
    "current_hash": "def456...",
    "previous_description": "Delete a repository",
    "current_description": "Delete a repository (modified description)",
    "previous_schema": "...",
    "current_schema": "...",
    "previous_output_schema": "...",
    "current_output_schema": "..."
  }
}
```

#### GET /api/v1/servers/{name}/tools/export

Export all tool descriptions and schemas for a server. Useful for audit and compliance.

**Query Parameters:**
- `format` - Export format: `json` (default) or `text`

### Routing

#### GET /api/v1/routing

Get the current routing mode and available MCP endpoints.

**Response:**
```json
{
  "success": true,
  "data": {
    "routing_mode": "retrieve_tools",
    "description": "BM25 search via retrieve_tools + call_tool variants (default)",
    "endpoints": {
      "default": "/mcp",
      "direct": "/mcp/all",
      "code_execution": "/mcp/code",
      "retrieve_tools": "/mcp/call"
    },
    "available_modes": ["retrieve_tools", "direct", "code_execution", "auto"],
    "tool_response_mode": "full",
    "direct_tool_response_mode": "full",
    "pending_routing_mode": "",
    "restart_required": false
  }
}
```

| Field | Meaning |
|-------|---------|
| `routing_mode` | The mode `/mcp` is **actually serving** — recorded when the server bound it at startup, not read back from the config. A config change (API or hand-edited file) cannot rebind `/mcp`. |
| `pending_routing_mode` | The mode the next start will adopt, when it differs from the served one. Empty when nothing is pending. |
| `restart_required` | True exactly when `pending_routing_mode` is set. |
| `tool_response_mode` | Spec 085 serialization of `retrieve_tools` results, resolved (`full` when unset). Hot-reloadable. |
| `direct_tool_response_mode` | Spec 102 serialization of direct-surface listings, resolved (`full` when unset). Hot-reloadable. |
| `auto_routing` | Only while `routing_mode` is `auto`: `{applied, budget_tokens, state, decision}`, for administrators also `latest[]`, `recent[]`, `other_scopes` and `overridden_by_environment`. An agent token gets the decision for its own current authorization, or the state `no_current_authorized_verdict`. `state` is `decided`, `no_session_evaluated`, `no_unscoped_verdict` (`decision` is the latest scoped one), `no_retained_verdict` (`decision` expired and has `historical: true`), or the reason of a fallback. See [Auto routing records](#auto-routing-records). |

A restart-gated change is persisted immediately and reported as pending; later
changes to other settings apply hot and leave it pending. Re-applying the mode
that is already being served clears it.

See [Routing Modes](../features/routing-modes.md) for details on each mode.

##### Auto routing records

`auto_routing` for an administrator, with 45 tools and one session so far:

```json
{
  "applied": true,
  "budget_tokens": 12000,
  "state": "decided",
  "decision": {
    "rung": "direct_full",
    "reason": "fitted",
    "held": false,
    "candidates": [
      {"rung": "direct_full", "tokens": 7457, "eligible": true, "listed_tools": 45, "listed_servers": 7, "discoverable_tools": 45, "discoverable_servers": 7},
      {"rung": "direct_deferred", "tokens": 5642, "eligible": true, "listed_tools": 45, "listed_servers": 7, "discoverable_tools": 45, "discoverable_servers": 7},
      {"rung": "retrieve_compact", "tokens": 6403, "eligible": true, "listed_tools": 0, "listed_servers": 0, "discoverable_tools": 45, "discoverable_servers": 7}
    ],
    "budget_tokens": 12000,
    "hysteresis_percent": 10,
    "encoding": "cl100k_base",
    "scope": {"category": "unscoped"},
    "revision": "12000-aa0e9576…",
    "decided_at": "2026-12-23T12:00:00Z",
    "prior_eligibility": null
  },
  "other_scopes": 0,
  "latest": ["…the same record…"],
  "recent": ["…the same record…"]
}
```

| Field of a record | Meaning |
|-------------------|---------|
| `rung`, `reason` | The surface served and [why](../features/routing-modes.md#reading-the-decision) |
| `held` | The 10% band kept the previous surface |
| `candidates[].tokens` | Size of that surface's `tools/list`; `null` with an `unavailable_reason` when it was not measured. The counts are `null` then too |
| `candidates[].eligible` | It fitted, with the [band](../features/routing-modes.md#when-the-choice-changes) applied |
| `candidates[].listed_tools`, `listed_servers` | Upstream tools in the list, and the servers they come from. MCPProxy's own tools are not counted |
| `candidates[].discoverable_tools`, `discoverable_servers` | Upstream tools a session can find on that surface: those listed, or for `retrieve_compact` those a search can return. That includes tools of a server that is offline and tools the token may not call |
| `budget_tokens`, `hysteresis_percent`, `encoding` | The budget, the band and the tokenizer encoding used |
| `scope` | `category` is `unscoped`, `token_scoped` or `profile`; `profile` has the name |
| `revision` | Changes when one of the three lists, the budget, the encoding or the scope changes. The `discoverable_*` counts can change without it. Absent, like `encoding`, when nothing was measured |
| `decided_at` | When the decision was made. Sessions that reuse it do not change it |
| `previous_rung`, `prior_eligibility` | The surface of the scope's previous decision, and which surfaces fitted then. Without one, `previous_rung` is absent and `prior_eligibility` is `null` |
| `historical` | `true` when the decision expired and is only shown |

#### MCP tool surface: compact responses and describe_tool (Spec 085)

The MCP endpoints (not REST) additionally expose progressive-disclosure discovery in the `retrieve_tools` routing mode:

- **`tool_response_mode`** config (`full` default | `compact`, hot-reloadable via `POST /api/v1/config/apply`) controls `retrieve_tools` serialization only. In `compact` mode each entry is `{id, score, sig, desc, lossy, call_with}` — a one-line parameter signature (`*` = required, `~` = lossy), a first-sentence description, and the same dispatch route as full mode — instead of full `inputSchema`, and the response carries one top-level `hint` line. If upstream tier annotations are unavailable, `call_with` preserves the existing read fallback. Ranking is identical between modes.
- **`detail`** — optional per-call `retrieve_tools` parameter (`compact` | `full`) overriding the configured mode for that call.
- **`describe_tool`** — built-in second-stage tool (retrieve_tools mode only): accepts 1–5 `server:tool` ids and returns full definitions (`name`, `description`, `inputSchema`, `server`, `annotations`, `call_with`) with per-id errors for ids that do not resolve. It applies the same visibility pipeline as search (profile scope, agent-token scope, quarantine, tool approval, disabled) and never returns a definition `retrieve_tools` could not. Per-id error codes: `not_found`, `quarantined`, `pending_approval`, `changed`, `disabled` (Spec 099 retired `invisible`: an out-of-scope id now reports `not_found`, indistinguishable from an id that does not exist — see the [breaking-change note](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/CHANGELOG.md)).
- **`describe_tool` check mode (Spec 099)** — the same built-in with `check: true` answers availability instead of definitions: up to 50 ids, an optional `filters` object (`read_only_only`, `exclude_destructive`, `exclude_open_world` — the REST body of `POST /api/v1/preflight` calls the same object `policy`), and a response of `{verdict, checked_at, request_id, results[]}` carrying the same reason codes this endpoint returns. It is the in-band twin of `POST /api/v1/preflight`, evaluated by the same evaluator, and differs deliberately: always the agent-token disclosure tier (never a hash, never `server_not_in_scope`), the session's own scope with no `profile` parameter, no hash pins (`expect_hashes` is a reserved field name and is rejected), and no wait budget. See [Required-Tools Preflight](../features/tools-preflight.md#in-band-describe_tool-check-mode).

### Tools

#### GET /api/v1/tools

Global tools overview (spec 050, issue #437): every tool from **every** configured
server — including disabled servers and individually disabled / config-denied tools —
enriched with approval state and 30-day usage. Read-only; consumers apply their own
search/filter/sort over the full set. For relevance-ranked discovery use
`GET /api/v1/index/search` instead.

> **Quarantine visibility:** `GET /api/v1/index/search` withholds the tools of
> **quarantined** servers — their descriptions/schemas are the Tool Poisoning
> Attack payload quarantine exists to contain, so the REST search path applies
> the same server-level visibility gate as MCP `retrieve_tools`. It also
> withholds a tool whose approval is **pending** or **changed** (tool-level
> quarantine) while that tool's entry is still in the search index, for a
> matching word and for its `server:tool` id alike. This follows the same
> switches as the call path: it does not apply when `quarantine_enabled` is
> `false` or the server's trust mode is `auto`. Such a hit is dropped after
> ranking, so a page can hold fewer than `limit` results. Response shape
> is unchanged (bare tool `name` + separate `server_name`); only which tools
> appear is filtered. `GET /api/v1/tools` (above) is the unfiltered operator
> overview and still lists quarantined servers' tools with their state.

**Query Parameters (view-as):**

| Parameter | Type | Description |
|-----------|------|-------------|
| `client` | string | Administrator only. Show what this client would see and be able to call. The client's credential, binding and current state are resolved exactly as its connection resolves them. A caller that is not an administrator gets `403 operation requires admin access`; an unknown client gets `404 client not found` |
| `profile` | string | Show what this profile would expose. An unknown profile, or one a non-administrator cannot reach, returns the same `404 profile not found` |

`client` and `profile` are mutually exclusive (`400 use either client or profile, not both`), `-` is not valid here (`400`), and `token` is not a tools filter (`400 unsupported_scope_filter`).

With either parameter every row gains `profile_tier` (the tool's tier under the subject's profile; `tier` stays the tool's intrinsic tier) and `access {visible, callable, reason}`. `visible` means the subject's discovery would list the tool; `callable` means a real call would succeed, and it equals the outcome of one for every row. `reason` is empty when callable, otherwise it names the first failing step of the access chain (`credential`, `profile`, `server_in_scope`, `tool_rule`, `tier_cap`, `token_permission`, `global_gate`, `server_state`, `tool_approval`), where the profile decision reports its own reasons: `server_not_in_profile`, `denied_by_rule`, `unannotated_hidden`, `above_tier_cap`. `read_only_mode` gates management operations only, never an upstream tool, so it is never a `reason` for an upstream row. Rows of a quarantined server are not listed, with or without view-as.

An administrator gets every row. A non-administrator (`profile=` only) gets just the rows that are visible under the profile, without a `reason`, plus `counts {visible, hidden}` for the rest; excluded rows, their tiers and their reasons are administrator-only. `stats` are recomputed over the returned rows. Without `client` or `profile` the response is unchanged.

**Response:**
```json
{
  "success": true,
  "data": {
    "tools": [
      {
        "name": "create_issue",
        "server_name": "github",
        "description": "Create a new GitHub issue",
        "approval_status": "approved",
        "disabled": false,
        "config_denied": false,
        "usage": 42,
        "last_used": "2026-05-18T09:30:51Z"
      }
    ],
    "stats": { "total": 478, "enabled": 450, "disabled": 28, "pending_approval": 0 },
    "partial": false,
    "failed_servers": []
  }
}
```

`enabled` is derived by the consumer as `!disabled && !config_denied`. When a
server cannot be read the endpoint still returns every tool it could gather and
sets `partial: true` with `failed_servers` (it does not fail the whole request).

Operator-tier callers (admin API key, Unix socket, named pipe) additionally
receive each approved tool's current schema-hash pin in `hash`
(`sha256/v{N}:{hex}`) — the authoring surface for `POST /api/v1/preflight`
pins. Agent tokens never receive hashes.

**Tool listing fields.** Newer MCP servers list tools
with fields beyond `annotations`: a top-level `title`, `icons`, `_meta`,
`defer_loading` and `execution.taskSupport`. mcpproxy captures them at
discovery, validates and caps them, and returns them on both tool listings.
Every caller gets `title`, `icons`, `defer_loading`, `task_support` and the
`title_pending` flag; `title` and `annotations.title` are the approved values.
The other fields in the table are for administrators only. Each field is
omitted when the upstream does not set it. The rows of a server that is not
connected can come from the search index, which does not hold these fields yet.

| Field | Meaning |
|-------|---------|
| `icons` | Up to 8 validated icons (`src`, `mime_type`, `sizes`, `theme`). A `src` is an `https` URL (at most 2048 bytes, no user info, the host an ASCII name (an IDN in punycode) or a bracketed IPv6 address, only URI characters, so non-ASCII must be percent-encoded) or an image `data:` URI (`png`, `jpeg`, `gif`, `webp`, `svg+xml`, at most 32 KiB, valid base64). mcpproxy never fetches an icon. |
| `icons_dropped` | `{count, items[{index, reason}]}` for icons that failed a check, with at most 8 items. The reason is `scheme`, `too_long`, `bad_data_uri`, `mime`, `mime_mismatch`, `sizes`, `theme`, `count`, `tool_budget` (more than 64 KiB of icons on one tool) or `server_budget`. A dropped `src` is never stored. |
| `meta` | The upstream `_meta` object without `progressToken`. |
| `meta_dropped` | `too_large` (over 16 KiB) or `server_budget`. One server's icons and `_meta` together are capped at 2 MiB per discovery. The first tool over the cap, and every tool after it, loses both. |
| `defer_loading` | The upstream's `defer_loading` hint. |
| `task_support` | `forbidden`, `optional`, `required`, or `unknown` for any other value. mcpproxy does not support tasks yet, so it never forwards the value. |
| `title` | The approved top-level title. |
| `title_pending` | `true` when a title waits for review. The text itself is not returned to agent tokens. |
| `approved_title`, `approved_annotations_title` | The last approved values. |
| `pending_title`, `pending_annotations_title` | Valid captured titles that no review has approved yet. Upstream text. |
| `title_invalid`, `annotations_title_invalid` | `{reason, preview}` for a title that failed validation. The reason is `too_long` (over 256 characters), `control_char` or `bidi_control`. The preview has at most 64 characters, with control characters written as `\u{XXXX}`. The raw value is not kept. |

A title is trimmed of leading and trailing spaces. A title that is empty, or
equal to the tool's name, counts as absent. The same rule now applies to
`annotations.title`: an invalid one (too long, or containing a control, line
break or bidirectional character) is no longer passed on anywhere, and is shown
to administrators only as `annotations_title_invalid`. None of these fields
changes a tool's approval hash, so upgrading holds no tool for review.

#### GET /api/v1/servers/{name}/tools

List tools for a specific server. Carries the same operator-tier `hash` pin
field and the same tool listing fields as the global listing.

#### POST /api/v1/preflight

Required-tools preflight (Spec 098): a deterministic, side-effect-free
availability check for a caller-supplied list of tool IDs. It performs **zero
upstream calls** and mutates no runtime state — verdicts are computed from
local state only (tool index, approval records, connection-state snapshot,
config policy). The HTTP status reports whether the **check executed**, never
what it found: a fully blocked set is still a `200` carrying
`verdict: "blocked"` in the body. See
[Required-Tools Preflight](../features/tools-preflight.md) for the feature
guide and `mcpproxy tools preflight` for the CLI wrapper.

**Request Body:**
```json
{
  "tools": [
    { "id": "gh-ops:sync_issues" },
    { "id": "ctl:echo", "pin_hash": "sha256/v1:9f86d081884c7d65..." }
  ],
  "profile": "work",
  "policy": { "read_only_only": true },
  "wait_ms": 5000
}
```

| Field | Type | Description |
|-------|------|-------------|
| `tools` | array | Required, 1–100 entries — the limit applies to the **raw** array, before dedup. Each entry carries `id` (`<server>:<tool>`) and optional `pin_hash`. Duplicate IDs are deduplicated (one result per unique ID); duplicates carrying **different** `pin_hash` values are a `400`. |
| `profile` | string | Optional. Evaluate under this profile's server scope so verdicts match a profile-pinned session's view. Unknown profile: `400`. Omitted: unscoped operator view. |
| `policy` | object | Optional annotation filters, Spec 094 semantics: `read_only_only`, `exclude_destructive`, `exclude_open_world` (evaluated in that fixed order; the first excluding filter owns the verdict). |
| `wait_ms` | integer | Optional, 0–10000. Poll local state while every failure is retryable-class (see below). Values over the cap are a `400`, not a silent clamp. |

**Response** (standard `APIResponse{data}` envelope):
```json
{
  "success": true,
  "data": {
    "verdict": "blocked",
    "checked_at": "2026-08-15T06:00:00Z",
    "waited_ms": 0,
    "tools": [
      {
        "id": "gh-ops:sync_issues",
        "status": "ready",
        "hash": "sha256/v1:9f86d081884c7d65..."
      },
      {
        "id": "slack:post_message",
        "status": "unavailable",
        "reason": "server_disabled",
        "retryable": false,
        "action": "enable",
        "detail": "Server \"slack\" is disabled.",
        "remediation": "Enable the server (mcpproxy upstream enable <server>)."
      }
    ]
  }
}
```

Results are ordered by first occurrence of each unique ID in the request. A
`ready` result omits all failure fields — `ready` is a status, not a reason. An
`action` with no value is **omitted**, not `"none"` (matching the health-action
vocabulary). A malformed ID (missing the `:` separator) gets a **per-ID**
`not_found` with a format hint in `detail`, never a request-level error — one
bad entry cannot mask verdicts for the rest. `not_found` results may carry
`did_you_mean` (up to 3 nearest caller-visible IDs). `waited_ms` is present
whenever `wait_ms` was requested, including as `0` (see wait semantics).

**Failure reasons** (closed enum, Spec 098 FR-003). Evolution is additive-only;
treat unknown codes as non-retryable. `server_saturated` is reserved and never
emitted. When multiple states co-occur for one ID, exactly one reason is
reported per the fixed precedence order (server-level states before tool-level;
see the feature page).

| `reason` | `retryable` | Default `action` | Set verdict | CLI exit |
|---|---|---|---|---|
| `server_initializing` | true | — (omitted) | `degraded_retryable` | 10 |
| `server_unhealthy` | true | best-effort from diagnostics (`restart`/`login`/`view_logs`; default `view_logs`) | `degraded_retryable` | 10 |
| `server_disabled` | false | `enable` | `blocked` | 11 |
| `server_quarantined` | false | `approve` | `blocked` | 11 |
| `tool_pending_approval` | false | `approve` | `blocked` | 11 |
| `tool_changed` | false | `approve` | `blocked` | 11 |
| `tool_blocked_by_user` | false | `enable` | `blocked` | 11 |
| `oauth_required` | false | `login` | `blocked` | 11 |
| `hash_mismatch` | false | `configure` | `blocked` | 11 |
| `server_not_in_scope` (operator tier only) | false | `configure` | `blocked` | 11 |
| `tool_denied_by_config` | false | `configure` | `blocked` | 11 |
| `missing_annotation` | false | `configure` | `blocked` | 11 |
| `policy_filtered` | false | — (omitted) | `blocked` | 11 |
| `not_found` | false | `configure` | `unknown_ids` | 12 |
| `server_not_configured` | false | `configure` | `unknown_ids` | 12 |
| `tool_blocked_by_profile` (operator tier only) | false | `configure` | `blocked` | 11 |
| `token_permission_denied` (agent-token callers only) | false | `configure` | `blocked` | 11 |

`tool_blocked_by_profile` (added for issue #1548) means the effective profile
tool policy — the token's pin or client binding, plus any `profile` in the
body, all of which must admit the tool — excludes an existing tool (tier cap,
deny rule, unannotated handling). `detail` is the exact `blocked by profile: ...`
text `call_tool_*` would return. A caller at the agent-token tier receives the
scope-silent `not_found` instead, matching discovery, which hides the tool.

`token_permission_denied` (issue #1548 follow-up) means the calling agent
token's permissions (`read`, `write`, `destructive`) do not include the tier
of an existing tool, derived from its effective annotations exactly as
`call_tool_*` derives it. `detail` is the exact `Permission denied: token does
not have '<tier>' permission required for tool '<server:tool>'` text dispatch
returns. It composes with the profile policy (both must admit the tool) and
is reported to the token itself, since discovery lists the tool. An operator
API key holds no token permissions and never receives it.

A `tool_pending_approval` occurrence for a tool the server's discovery
snapshot contains but that has **no stored approval record yet** carries
`action: "restart"` instead of `approve`, with a detail/remediation that
points at re-discovering the server (`upstream_servers operation="refresh"`
or `mcpproxy upstream restart <server>`): nothing is listed to approve until
the server's next discovery pass files the record. The reason code, exit code
and telemetry counter are unchanged.

The set-level `verdict` is the worst class present:
`unknown_ids` > `blocked` > `degraded_retryable` > `ready`.

**Status codes:**

- `200` — the check executed; the availability verdict is data in the body.
- `400` — validation error: invalid JSON, empty or oversized (>100 raw entries)
  `tools`, a duplicate ID with conflicting `pin_hash` values, `wait_ms` out of
  range, or an unknown `profile`. The body is read strictly — at most 1 MiB,
  exactly one JSON object, and no unknown fields — so a mistyped key (`wait`
  for `wait_ms`, `pin` for `pin_hash`) fails loudly instead of silently
  weakening the check a pipeline then trusts.
- `401` — missing or invalid credentials.
- `503` — the check could not run honestly: the runtime is unavailable, an
  index/storage/snapshot read failed (reduced-fidelity verdicts are never
  emitted), or the activity record could not be persisted.

A request rejected with `400`/`503` executed no preflight and writes **no**
activity record.

**`wait_ms` semantics:** polling happens only while **every** current failure
is retryable-class (`server_initializing` / `server_unhealthy`). The endpoint
re-evaluates local state on a floor interval of ≥250 ms until every tool is
ready, a non-retryable failure appears (waiting cannot help, so it resolves
immediately), or the deadline passes; it always resolves with current reasons —
never hangs. Waiting capacity is a small fixed semaphore (4 slots) dedicated to
preflight; when it is exhausted the request degrades gracefully — it resolves
immediately with current verdicts and `waited_ms: 0` instead of queuing or
failing.

**Disclosure tiers:**

- **Operator tier** (admin API key, Unix socket, Windows named pipe — plus the
  server edition's OAuth **admin**): full results — `hash` pins on ready
  results, `did_you_mean` suggestions, and the `server_not_in_scope` diagnosis
  when a supplied `profile` excludes an existing server (with a `detail` noting
  that a session under that profile sees `not_found`).
- **Agent-token tier** (agent tokens, the server edition's ordinary OAuth users,
  and the whole in-band `describe_tool` check surface): scope-silence — an
  out-of-scope ID's entire result is
  byte-indistinguishable from an ordinary `not_found` (same wording; no hashes;
  no `did_you_mean` crossing the scope boundary). `did_you_mean` is computed
  over the caller-visible index only and never suggests a quarantined server's
  tools.

**Activity-record guarantee:** every request answered `200` writes an activity
record **synchronously, before the response is returned** — request ID,
requested-ID count (unique IDs, after dedup), set verdict, and per-tool reason
codes (tool IDs and enum
codes only; no descriptions, no arguments, no hashes; local-only, never
telemetry). Correlate via the `X-Request-Id` response header and
`mcpproxy activity list --request-id <id>`.

**Hash pins** (`pin_hash`): format `sha256/v{N}:{hex}`. The hash schema version
is embedded so a proxy-side hash-algorithm bump is distinguishable from genuine
upstream drift (both report `hash_mismatch`, with different `detail`). Current
pins are discoverable on ready preflight results and on the operator-tier tool
listings above.

### Attention

#### GET /api/v1/attention

The one needs-attention list every surface renders (the Web UI Home page, header pill and sidebar badge, the macOS tray and Home section, `mcpproxy attention`, the first line of `mcpproxy status` and the first section of `mcpproxy doctor`). Both editions. See [Needs Attention](../features/needs-attention.md) for the kinds, ranks and fixes.

Administrators see every item. A scoped caller (an agent token, or a non-admin user session) sees only the items whose server it may enumerate, never a client or setting item and never a `skill_review` item (held skills, Spec 125), with `count` recomputed from the narrowed list.

```json
{
  "success": true,
  "data": {
    "count": 2,
    "generated_at": "2026-09-25T06:12:03Z",
    "items": [
      {
        "id": "sign_in_required:server:github",
        "kind": "sign_in_required",
        "rank": 10,
        "subject": {"type": "server", "id": "github", "name": "github"},
        "summary": "github: sign in required",
        "detail": "OAuth · api.githubcopilot.com",
        "fix": {"verb": "login", "label": "Sign in", "target": "/servers/github"},
        "since": "2026-09-25T06:02:11Z"
      },
      {
        "id": "server_review:server:github",
        "kind": "server_review",
        "rank": 50,
        "subject": {"type": "server", "id": "github", "name": "github"},
        "summary": "github: waiting for review",
        "fix": {"verb": "review", "label": "Review", "target": "/review/github"},
        "since": "2026-09-25T06:01:40Z"
      }
    ]
  }
}
```

Items are sorted by `rank` ascending, then by `subject.name`; `id` (`kind:type:subject[:state]`) is stable, so a client can diff successive lists. `fix.target` is a Web UI route, and a fix never approves anything by itself. The SSE event `attention.changed` (`{count, ids}`) sends the current visible ids at connection time and when that set changes. Administrators also receive an update when item details change with the same ids, for example when a held-skill count decreases; see [Real-time Updates](#real-time-updates).

### Review

#### GET /api/v1/review

The review queue: one row per server awaiting review, either a quarantined server (`kind: server_review`), a trusted server with new or changed tools (`kind: tool_review`, with `pending` and `changed` counts), or, with [Skills over MCP](../features/skills.md#held-skills-in-review) on, a server whose only owed review is held skills (`kind: skill_review`). Any row except a quarantined server's may carry `skills_pending` and `skills_changed` (omitted when zero). `count` is the number of rows, the number the Review queue badge shows. For a scoped caller (an agent token or a non-admin user session) the queue lists only the servers that caller may see, and held skills are administrator-only: the skill counts are removed, `skill_review` rows are dropped and `count` excludes them.

```json
{
  "success": true,
  "data": {
    "count": 2,
    "servers": [
      {"server": "filesystem", "kind": "server_review", "quarantined": true, "tools_captured": 14,
       "tier_counts": {"read": 9, "write": 3, "destructive": 2, "unannotated": 0, "unknown": 0},
       "scan": {"verdict": "clean", "risk_score": 0}, "since": "2026-09-25T06:01:40Z"},
      {"server": "github", "kind": "tool_review", "quarantined": false, "pending": 0, "changed": 1,
       "since": "2026-09-25T06:10:00Z"},
      {"server": "hf", "kind": "skill_review", "quarantined": false, "skills_pending": 3, "skills_changed": 1,
       "since": "2026-11-16T19:20:00Z"}
    ]
  }
}
```

#### GET /api/v1/servers/{id}/review

The review payload of one server: a summary of the server (secrets in the URL, headers, environment and command line are always redacted) and every tool with its captured definition. A server the caller cannot see answers the same `404` as a missing one.

```json
{
  "success": true,
  "data": {
    "server": {"name": "filesystem", "transport": "stdio", "quarantined": true, "trust_mode": "manual",
               "generation": 42, "incarnation": 17,
               "scan": {"verdict": "clean", "risk_score": 0, "coverage": "current", "tools_scanned": 2},
               "definitions_captured": true},
    "tools": [
      {"name": "edit_file", "description": "Make line-based edits to a text file", "input_schema": {"type": "object"},
       "annotations": {"destructiveHint": true}, "tier": "destructive", "approval_status": "pending",
       "disabled": false, "scan_verdict": "clean"},
      {"name": "search_code", "description": "Search the code", "annotations": null, "tier": "unknown",
       "approval_status": "changed", "scan_verdict": "warnings",
       "previous": {"description": "Search files", "input_schema": {}, "annotations": null},
       "diff": {"description": "@@ -1 +1 @@\n-Search files\n+Search the code", "input_schema": "", "annotations": ""}}
    ]
  }
}
```

- `tier` is `read`, `write`, `destructive`, `unannotated` (annotations captured, no hints) or `unknown` (nothing captured, a record from before the review screen). It comes from one function, so the Web UI, macOS, `mcpproxy tools list --tier` and the MCP `quarantine_security` inspect operations show the same value.
- `approval_status` is `approved`, `pending` (shown as "New, needs review") or `changed` ("Changed, needs review").
- `scan.coverage` says whether the scan verdict describes the definitions in the payload: `current` (the latest completed scan analysed every captured definition as it is now), `stale` (some definitions were added or changed after that scan; `scan.unscanned_tools` lists them), `not_captured` (no definitions captured), `tools_not_scanned` (the scan completed but exported no tool definitions), `scanning` (a scan is running) or `none` (no completed scan). Show `risk_score` only for `current`. `scan.tools_scanned` is the number of definitions that scan exported.
- `default_allowed` (always present) is the review screens' fail-closed default selection: `true` for an approved tool, or for a pending or changed `read` tool with `scan_verdict` `clean` that is not held; `false` for everything else (write, destructive, unannotated, unknown, not scanned, warnings, dangerous, held, or already disabled). A client that finds no such field (an older core) treats it as `false`.
- `scan_verdict` is `dangerous`, `warnings`, `clean` or `not_scanned`. `clean` means the latest scan covered this tool's current definition and found nothing; a tool whose definition changed after the scan is `not_scanned` (or carries its held verdict).
- `definitions_captured: false` returns `tools: []`; `POST /api/v1/servers/{id}/discover-tools` captures the definitions without indexing them. After a baseline scan has listed a still-quarantined server's tools, MCPProxy runs the same capture itself.
- `current_hash` is the tool's **review fingerprint** (`rv2-` + 64 hex): an opaque value over the server, the tool, its definition (description, input and output schema) and its four safety hints (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`). Send it back in `expected_hashes` to bind an approval to what you showed. It is not the storage hash: the `current_hash` of `GET /api/v1/servers/{id}/tools/{tool}/diff` is a different value. Compare it only with a later review.
- Descriptions are returned verbatim and must be rendered as inert text.
- `generation` and `incarnation` identify the reviewed server; send `incarnation` back as `expected_incarnation` with the decision ([Removal and incarnation](#removal-and-incarnation)).

The review decisions use these routes (all existing):

| Decision | Route |
|---|---|
| Approve server | `POST /api/v1/servers/{id}/security/approve` with an optional `{"force": true, "block": ["tool", ...], "expected_hashes": {...}, "expected_incarnation": 17}`; the `block` tools are blocked in the same locked step that records the integrity baseline, promotes the reviewed pending tools and clears the quarantine. A remove and re-add since the review answers `409 server_replaced` (the replacement stays quarantined); changed definitions answer `409 review_out_of_date` |
| Reject server | `POST /api/v1/servers/{id}/security/reject` |
| Approve tools | `POST /api/v1/servers/{id}/tools/approve` |
| Reject (block) tools | `POST /api/v1/servers/{id}/tools/block` |

`POST /api/v1/servers/{id}/unquarantine` is kept for API compatibility only; no first-party surface calls it. See [Review Commands](../cli/review-commands.md).

#### Review-bound approvals {#review-bound-approvals}

An approval can be bound to the review the operator saw, so a tool definition
that changes between `GET /review` and the approval is never approved unseen
(issue #1566). Both `POST .../security/approve` and `POST .../tools/approve`
accept `expected_hashes`, an object mapping tool name to the `current_hash` of
the review:

| `expected_hashes` | Meaning |
|---|---|
| absent or `null` | **Unbound** (legacy): today's behaviour. A server approval still promotes only the pending tools present when it commits |
| `{}` | Bound to the empty snapshot: any tool the approval would make callable fails it (use it for an empty or not-captured review) |
| `{"name": "rv2-...", ...}` | Bound: every tool the approval makes callable must be listed with an equal fingerprint. Extra names are ignored |

For a server approval the checked set is every pending tool and every enabled
approved tool, minus `block`; a `block` target that no longer exists is out of
date too. The check, the integrity baseline, the blocks, the promotion of the
pending tools and the storage quarantine flip run as one step under the
server's tool-approval lock. On a mismatch nothing is written: no integrity
baseline, no record, no baseline marker, no event, and the server stays
quarantined.

```json
HTTP/1.1 409 Conflict
{
  "success": false,
  "error": "tool review for server 'notes2' is out of date (definition changed since review: read_note; not in the review: drop_db); nothing was approved — fetch the review again",
  "error_code": "review_out_of_date",
  "stale_tools": {"changed": ["read_note"], "unreviewed": ["drop_db"], "missing_blocks": []},
  "request_id": "..."
}
```

The message always contains "out of date" and never "dangerous". Clients
reload the review and show the message; they do not offer a force approval.
The dangerous-scan gate answers first, with its own 409 ("dangerous"); a force
retry re-sends the original binding. An unbound request with a missing `block`
target keeps the `400` it had.

Client rules (Web UI, CLI, macOS tray): bind every reviewed tool that carries
`current_hash` (blocked ones included), send `{}` for an empty or not-captured
review, and send an unbound request only when no tool in the review carries a
fingerprint (an older core). The Tools page bulk approve, `mcpproxy security
approve` and the MCP `quarantine_security` approval operations stay unbound.

| Client \ Core | Core without `current_hash` | This core |
|---|---|---|
| Older tray, scripts (unbound) | unchanged | accepted; tools filed after the approval stay pending |
| macOS tray with #1572, Web UI, CLI | unbound (no fingerprints in the review) | bound and validated |

### Catalog

#### Services

Administrator-only routes for [services](../features/services.md), the helper processes servers wait for. Agent tokens get `403`.

| Method and path | Does |
|---|---|
| `GET /api/v1/services` | `{ "services": [ServiceView] }`: each service's config (with `depends_on`) plus `enabled`, `status` (`state` = `disabled`, `idle`, `starting`, `running` or `restarting`, `pid`, `started_at`, `ready_at`, `restarts`, `last_error`, `next_start_at`, and `waiting_for`: the service it waits for before it starts), `used_by` (the servers whose `depends_on` names it) and `needed_by` (the services whose `depends_on` names it); both read-only. |
| `POST /api/v1/services` | Add a service (body: the service config). `201`; `400` when invalid; `409` when the name is taken. |
| `GET /api/v1/services/{name}` | One `ServiceView`; `404` when unknown. |
| `PUT /api/v1/services/{name}` | Replace a service. A change to `command`, `args`, `env`, `working_dir` or `ready_url` restarts it. A service cannot be renamed (`400`). |
| `DELETE /api/v1/services/{name}` | Stop and remove the service; `409` while another service's `depends_on` names it. |
| `POST /api/v1/services/{name}/restart` | Restart now; `409` while it is not started (disabled, no server needs it, or it waits for another service). |
| `GET /api/v1/services/{name}/logs?tail=200` | `{ "lines": [...] }`, the last lines of output, oldest first (at most 500 kept, credentials masked). |
| `POST /api/v1/services/inspect-image` | Body `{ "image": "…" }`. `{ "ports": ["6333/tcp"], "health_check": "…", "health_check_known": true }`: what the image declares, read from the local image or else its registry without pulling it (the registry doesn't tell the health check, so `health_check_known` is `false`). `400` for something that isn't an image reference, `422` when Docker can't read it. |

A server waiting for a service reports it in its `health`: `summary` "Waiting for service &lt;name&gt;", level `healthy` while the service starts and `degraded` when it is disabled or restarting after a failure. A scoped caller (an agent token) gets no service name: its `summary` reads "Waiting for a service", `detail` is empty, and the server object carries no `depends_on`. State changes are published on `/events` as `services.changed` (dropped for scoped callers).

#### GET /api/v1/catalog/search

Search every enabled catalog source (registry) at once. Both editions; open to any authenticated caller, with `added` the only field that depends on the caller's scope.

| Parameter | Description |
|---|---|
| `q` | Free-text query. Empty returns `results: []` and fills `sections` (`official` and `popular`, up to 12 each) |
| `source` | Narrow to one catalog source id, applied before ranking and the limit |
| `limit` | Maximum results (default 20, maximum 50) |
| `tag` | Not supported: catalog entries carry no tags, so a non-empty value returns `400` |

```json
{
  "success": true,
  "data": {
    "query": "github",
    "results": [
      {"source": "official", "id": "io.github.github/github-mcp-server", "title": "GitHub",
       "publisher": "github", "verified": true, "official": true, "popularity": {"stars": 21000},
       "description": "GitHub's official MCP server", "transport": "http",
       "install": {"url": "https://api.githubcopilot.com/mcp/"},
       "required_inputs": [{"name": "GITHUB_TOKEN", "secret_like": true}], "added": false}
    ],
    "sections": null,
    "unavailable": [{"source": "community", "reason": "timeout after 5s"}]
  }
}
```

Results are ranked by how well the name matches the query first (the publisher equals the query, then an exact name, a name prefix, a name word, a substring or description, and last a match through the namespace alone, which is how `io.github.*` entries match), then official source, verified publisher, popularity (a missing value counts as zero), title and id. `verified` means the publisher owns the source repository (or the entry comes from a trusted Docker or reference source), `official` means the entry comes from a built-in source, and `title` is the server's own title when it has one. The order is identical on the Web UI, macOS, the CLI (`mcpproxy catalog search`) and the MCP `search_servers` tool. A source that fails or times out is listed in `unavailable` and the other sources' results are still returned. When the daemon has a recent listing of that source (at most 24 hours old, kept in memory and filled by every successful fetch), the matches come from it instead: those results carry `from_cache: true` and the `unavailable` entry gains `fallback: "cached_listing"` and `cached_at`, so the source still reads as unavailable. An empty `q` lists `popular` before `official` in every surface, and `official` starts with the curated reference servers. `added` is true when a configured server visible to the caller has the same source and install target, and then `added_server_name` names it. `services` lists the services a built-in recipe adds and starts along with the server (absent for every other entry); adding the entry fails with `409` and `code: "service_conflict"` when a different service already has one of those names. Adding an entry stays `POST /api/v1/registries/{id}/servers/{serverId}/add`, which always quarantines the new server; see [Registry Add](../features/registry-add.md).

### Registries

Discover MCP servers in known registries and add them as quarantined upstreams.
The daemon re-derives the runnable config server-side — the client never sends a
config blob. See [Adding servers from registries](../features/registry-add.md)
for the full feature guide (CLI, REST, MCP).

#### GET /api/v1/registries

List configured registries.

#### POST /api/v1/registries

Add a user-supplied custom registry source. JSON body:
`{ "url": "https://…", "protocol": "…", "id": "…", "name": "…" }` (only `url`
required). The source is always tagged `custom`. Errors share a stable
code: `invalid_registry_url` (400), `registries_locked` (403),
`registry_shadows_builtin` / `duplicate_registry` (409).

#### PUT /api/v1/registries/{id}

Edit a user-added custom registry source. JSON body:
`{ "name": "…", "url": "https://…", "servers_url": "https://…" }` (all optional;
an omitted/empty field is left unchanged). Returns `data.registry` echoing the
updated entry. Built-in registries are refused with `registry_shadows_builtin`
(409); an unknown id returns `registry_not_found` (404); a non-https url returns
`invalid_registry_url` (400); a `registries_locked` policy returns 403.

#### DELETE /api/v1/registries/{id}

Remove a user-added custom registry source. Returns `data.registry` echoing the
removed entry. Built-in registries are refused with `registry_shadows_builtin`
(409); an unknown id returns `registry_not_found` (404); a `registries_locked`
policy returns 403.

#### GET /api/v1/registries/{id}/servers

Search a registry's servers (`?search=`, `?tag=`, `?limit=`).

#### POST /api/v1/registries/{id}/servers/{serverId}/add

Add a server from a registry as an upstream (quarantined per the global default).
Optional JSON body carries only overrides (never a config blob):

```json
{ "name": "github-mcp", "env": { "GITHUB_TOKEN": "…" }, "enabled": true }
```

Success returns `data.server` (`name`, `protocol`, `command`, `args`, `url`,
`enabled`, `quarantined`). A missing required input returns
`{"success": false, "code": "missing_required_input", "missing_inputs": [...]}`
— the same cross-surface code emitted by the CLI and MCP surfaces.

#### POST /api/v1/registries/{id}/refresh

Drop a registry's cached server lists. Returns
`{ "registry_id": "...", "cleared": <n> }`.

### Connect (client wizard)

#### GET /api/v1/connect

Lists the connection status of every known MCP client (Claude Desktop, Cursor,
VS Code, GitHub Copilot, Codex, Gemini, OpenCode, ZCode, …).

As of Spec 075, the overall listing determines each client's installed state
using **file-existence metadata only** (`os.Stat`) and performs **zero config
content reads** — so simply viewing status never triggers the macOS
"wants to access data from other apps" privacy prompt. Each per-client object is
additive-compatible and gains two fields:

| Field | Type | Meaning |
|-------|------|---------|
| `exists` | bool | Config file present (metadata only). |
| `connected` | bool | mcpproxy registered in the config. Authoritative **only** when `access_state == "accessible"`; `false`/unresolved in the overall listing. |
| `access_state` | string | `"unknown"` in the overall listing for an installed client (not content-checked); a stat that fails for any reason other than not-exist is classified there too (`"denied"` for a permission error, `"malformed"` for anything else), still without a content read. An on-demand single-client read resolves it to `"accessible"`, `"absent"`, `"malformed"`, or `"denied"`. |
| `remediation` | string | Per-client status includes this text when checking file metadata or reading the file results in `access_state: "denied"`. The stat-only listing omits it. On macOS it describes the App Data toggle and `tccutil reset` command. On other platforms it explains how to check file permissions and file locks. |
| `proxy_url` | string | **This** instance's MCP endpoint. Config-derived (no file read), so it is present on the overall listing too. |
| `registered_url` | string | The endpoint the client's existing entry actually points at, projected through the same sanitizer as a connect preview's `existing_entry_summary.endpoint`: **scheme, host and path only** — query (the `?apikey=` carrier), userinfo and fragment are dropped, and a value that is not an absolute URL is not echoed at all. Resolved only by an on-demand read. |
| `endpoint_match` | string | How `registered_url` relates to `proxy_url`: `"this"` (the entry addresses this instance), `"other"` (it addresses a different one), `"unknown"` (the entry has no comparable endpoint, e.g. a stdio command). Empty when `connected` is false or nothing was read. |

A client that is installed but not yet content-checked reads as
`exists=true, connected=false, access_state="unknown"`. Resolving `connected`
requires an explicit per-client read (the per-client status route below,
connect/disconnect, or the CLI `mcpproxy connect` command), which is where a
privacy prompt may legitimately appear.

**`connected` alone is not "connected to this instance."** It means an
mcpproxy-shaped entry is present in that client's config — and an entry merely
*named* `mcpproxy` counts, even when its URL addresses another instance on
another port. Consumers that need the stronger claim must check
`endpoint_match == "this"`; a UI showing a bare "Connected" on
`endpoint_match == "other"` is reporting someone else's link as its own.

The name `localhost` is treated as the loopback address for this comparison: an entry written as `http://localhost:8080/mcp` is `"this"` on an instance listening on `127.0.0.1:8080` (or `[::1]:8080`). Scheme, port and path must still be equal. Two different loopback addresses (`127.0.0.1` and `127.0.0.2`, or `127.0.0.1` and `[::1]`) are not the same endpoint. An entry that matches exactly always wins over one that matches through the alias, wherever it stands in the file. The alias decides which entry MCPProxy treats as its own when none matches exactly: this status and the `server_name` it returns (which the Web UI passes to Disconnect), and the entry whose credential is read when client credentials are reconciled. Disconnect itself removes by name, and Connect writes the requested name, adopting a differently named entry only on an exact address match.

#### GET /api/v1/connect/{client}

On-demand single-client status. Reads the one client's config **at request
time** and returns a full `ClientStatus` with `access_state` resolved to
`accessible | absent | malformed | denied` and `connected` set accordingly.
This — like the other per-client routes below (preview, connect/disconnect,
undo) — opens the client's config file at request time, so on macOS an App-Data
privacy prompt may legitimately appear here (scoped to this user action), never
from the overall listing. Unknown client → `404`. A denial is reported **in-band**
(`200` with `access_state="denied"` + `remediation`), not as an HTTP error.

```bash
curl "http://127.0.0.1:8080/api/v1/connect/claude-desktop?apikey=your-api-key"
```

#### POST/DELETE /api/v1/connect/{client}

`DELETE` removes the entry **and revokes the client's credential** (the
`client-<id>` token stops authenticating at once, a `forget` change record with
`disconnected: true` is written). The result names it in `credential_revoked`;
a client with no credential leaves the field empty. If the entry was removed but
the revoke failed, the response is still `200`: `credential_revoke_error` carries
the reason and `DELETE /api/v1/clients/{client}` retries the revoke. Undoing a
disconnect (below) restores the file only: the credential stays revoked and a
later connect mints a new one. Apart from that, connect/disconnect are unchanged
except that a permission-denied config access
now returns **`403 Forbidden`** whose error body carries the remediation text
(distinct from a generic `400` or a `404` not-found).

Every connect/disconnect that modifies an **existing** config file first writes
a timestamped backup next to it (`<config>.bak.<YYYYMMDD-HHMMSS>`, same
directory and file mode) and returns its path as `backup_path` in the result.
When two operations land in the same second, a numeric suffix keeps every
backup distinct (`<config>.bak.<YYYYMMDD-HHMMSS>-1`, `-2`, …) — a backup is
never overwritten. Backups accumulate one per operation and are **never
deleted automatically**; there is no retention bound, so an undo (below) can
always find its backup.

`POST` optionally accepts `precondition_token` (Spec 091) — the opaque token
from the preview this write was confirmed against:

```json
{ "server_name": "mcpproxy", "force": true, "precondition_token": "…" }
```

When supplied, the core recomputes the token at write time and, if it no longer
matches, responds **`409 Conflict`** having written **nothing** (the check runs
before any backup or write). `force=true` does not override a stale token. When
omitted, behavior is exactly as before.

The `409` body carries a top-level `action` discriminating the two conflict
kinds:

| `action` | Meaning | Caller should |
|----------|---------|---------------|
| `precondition_failed` | The preview is stale — the config file, the existing entry, or the entry mcpproxy would now write has changed. | Re-fetch the preview; do not blindly retry. |
| `already_exists` | Pre-existing semantics: an entry with that name is present and `force` was not set. | Confirm with the user, then retry with `force=true` (and a fresh token). |

See [Connect Clients](../features/connect-clients.md) for the token's contents
and threat model.

**Client credential (Spec 108).** The body also accepts `profile` (a profile
name; `""` is All servers; omitted means All servers for a fresh credential and
the existing binding on a reconnect, including over an expired or revoked
credential: a revoked record keeps its prior pin and mode, so a profile-locked
client is never silently widened to All servers), `mode` (`locked` or `switchable`) and
`keyless`. The write embeds a per-client `mcp_cli_` credential, never the admin
API key, and the result carries `credential` (masked), `token_name`, `profile`,
`mode`, `keyless` and, for a reconnect over an active credential, `rotation`
(`finalized`). Refusals write nothing: `400 {error, field}` for an unknown
profile, an invalid mode, or `keyless` with `require_mcp_auth` on or with a
profile; `409 binding_bypassable_without_auth` (`bindings`, `fixes`) when the
binding would be bypassable while `require_mcp_auth` is off; `409` with
`conflicting_token` when `client-<id>` is held by a regular agent token.

**Browser login (Spec 132).** The body also accepts `auth`: `"key"` (default) or
`"oauth"`. `"oauth"` writes only the client's sign-in address
(`http://127.0.0.1:8080/mcp/oauth/<client>`), no header and no credential, and never calls the
credential store; the result carries `auth: "oauth"` and an `auth_note` saying the client's
existing API key is not revoked. Refused with `400` and nothing written while `mcp_oauth_enabled`
is off, for a client without `supports_browser_login`, in the server edition, with an unknown
value, and together with `keyless`, `profile` or `mode`. See
[Browser Login for MCP Clients](../features/client-oauth-login.md#connecting-a-client-to-browser-login).

#### PUT /api/v1/clients/{client}/binding

Reassigns a client's profile and/or mode (personal edition, administrator
only). Body `{"profile": "<name or empty for All servers>", "mode": "locked|switchable"}`
(`profile` required; `mode` optional — omitted keeps the current mode, except
that an empty profile means switchable). Applies only to a client that holds an
active client credential; otherwise `409 {code: "no_client_credential"}` and
nothing is minted. Updates the credential in the token store, clears the stored
`set_profile` selection of every live session of that credential, sends
`notifications/tools/list_changed` to each and writes one `profile_change`
activity record; the client's config file is never touched. A reassignment that
would leave the binding bypassable is refused with `409
binding_bypassable_without_auth`. `PATCH /api/v1/config`, `POST
/api/v1/config/apply` and `PATCH /api/v1/config/docker-isolation` answer the
same `409` when the write would create that condition. The response is
`{client, warnings}`: the full client row (see `GET /api/v1/clients`) and the
warnings about it.

#### GET /api/v1/connect/{client}/preview

Returns the exact change a subsequent connect would make — target config path,
format (`json`/`toml`), server key, entry name, and the exact entry contents —
**without** modifying the file or creating a backup (Spec 078 US1). An embedded
client credential is masked in the payload (`credential`, always
`mcp_cli_••••`; `contains_api_key` is always `false` since connect never
writes the admin API key); `profile`, `mode` and `keyless` echo the requested
intent (`?profile=&mode=&keyless=`); `entry_exists` distinguishes a create from
an overwrite of a same-named entry. Reads the config on demand to classify create-vs-overwrite,
so on macOS this may raise an App-Data prompt; a denial returns `403` +
remediation. Optional `?server_name=` mirrors the name a subsequent connect
would use.

`?auth=oauth` previews the browser-login entry (Spec 132): `auth: "oauth"`, no `credential`,
`auth_note`, and `browser_login_available`; the same refusals as the write answer `400`. The
`precondition_token` binds the choice. `GET /api/v1/connect` and `GET /api/v1/connect/{client}`
carry `supports_browser_login` and `browser_login_available` (the client passed a real-client
check and the feature is available: on, personal edition, loopback or wildcard listener); the per-client read adds
`auth: "oauth"` when the entry holds the sign-in address. All three are omitted when false.

Spec 091 adds three response fields:

| Field | Type | Meaning |
|-------|------|---------|
| `existing_entry_summary` | object, present only when `entry_exists=true` | Sanitized description of the entry that would be **replaced**: `entry_name` (the key it actually lives under, which may differ from `server_name` when the write adopts an endpoint-equivalent entry), `type`, `endpoint` (query string, `user:pass@` userinfo and fragment stripped), `command`, `header_names` and `env_names` — **names only, never values**. Built by whitelist projection, so no other config content can reach the response. |
| `precondition_token` | string, always present | Opaque keyed HMAC binding this preview to the exact pre-write state. Pass it to `POST` (above) to make a stale preview unwritable. Per-core-instance key, never persisted. |
| `connect_refusal` | string, optional | The verbatim reason a subsequent connect would refuse regardless of user intent (today: a non-create-capable client such as **OpenCode** with no config present). Treat as "Connect unavailable". |

The preview evaluates the refusal with the write's own guard, so the two cannot
drift. Full semantics: [Connect Clients](../features/connect-clients.md).

#### POST /api/v1/connect/{client}/undo

One-click undo of the immediately-preceding connect (Spec 078 US3). Body:

```json
{ "server_name": "mcpproxy", "backup_name": "<basename of backup_path from the connect result>" }
```

`backup_name` is the **bare filename** of the backup the connect returned in
`backup_path` — a name, never a path. The server resolves the full path itself
inside that client's own config directory (derived from the client registry, not
the request), so a caller-supplied value can never contribute a directory
component and cannot escape the config dir (defense against path injection).

- **`backup_name` set** — restores the config **byte-for-byte** from that
  backup. This is the only revert that can bring back a pre-existing
  same-named entry that a `force=true` connect overwrote (surgical
  `DELETE /connect/{client}` cannot).
- **`backup_name` empty** — the connect created the file (its result carried no
  `backup_path`); undo deletes the created file, restoring the "no file" state.

Safety semantics:

- Undo **refuses with `409 Conflict`** when the config changed since the
  connect (a browser-login connect records the SHA-256 of the file it wrote in a
  small sidecar `<config>.undo.<timestamp>`, or `<config>.undo.new.<random>` when
  it created the file, beside the backup. Two browser-login connects that race
  to create the same file each keep their own record and the file is untouched
  if it matches either, never otherwise: connect takes no lock across read,
  backup and write, so a racing pair is resolved fail-closed, not serialised; the file counts as untouched only if its
  digest still equals it, and the sidecar is removed when the undo succeeds or
  the entry is disconnected) — it never clobbers later edits. A record that is
  malformed, unreadable or bound to another client, entry or backup is also a
  conflict. A browser-login connect stages its record, marks the config's undo state
  pending, writes the config, then commits a new generation, publishes the record
  and retires the older records of that entry. The state lives in
  `<config>.undo.state` (`current` generation id, `pending` flag); a created-file
  record authorises an Undo only while the state is readable, not pending and
  names the generation the record carries (and is strictly well formed), so a
  record that outlives its retirement, or a crash mid-write, can never authorise
  a replaced file (Undo answers conflict). Every writer of one config (connect,
  disconnect and undo; each OpenCode candidate file under its own lock) holds a
  process-wide mutex keyed by the symlink-resolved path and, on Unix, an
  exclusive advisory lock on the config's directory (no file is created; a
  writer waits at most about 10 seconds and then fails with nothing written), so
  no two writers interleave their state steps. On Windows only the in-process
  mutex applies. A pending state carries its writer's owner token as defence in
  depth: a commit or rollback that finds another owner changes nothing (a writer
  that already wrote the config then leaves the state pending), and a pending
  state found at the start of a write is a crashed writer's and is taken over.
  The state is parsed strictly (exact fields and types, a single JSON value). The
  state and record files are fsynced before their rename and the directory after
  it. A failure before the write restores the previous state
  exactly. An API-key connect, a disconnect or an undo moves the state along only
  if the file already exists; an install that never used browser login gets no
  new file. A problem after a successful write is reported as `cleanup_error`; a
  post-write verification error names the backup and the record note. A connect that cannot list the config's directory (a browser-login connect refuses before writing
  anything; an API-key connect proceeds as before) or an Undo that cannot (it answers conflict)
  fails closed; a disconnect reports `cleanup_error` and still succeeds. A backup name that
  already has another entry's or client's record is skipped, like a name that exists.
  An API-key connect writes no sidecar and, like a backup that has
  none, is checked by replaying the key-path write, exactly as before. Fall back to
  `DELETE /connect/{client}` for a surgical entry removal.
- A vanished backup returns `404`; a `backup_name` that is a path (contains a
  directory separator) or does not match `<config>.bak.*` for that client
  returns `400`.
- Undo takes its **own safety backup** of the current file before restoring or
  deleting, returned as `backup_path` in the result
  (`action` = `restored` or `deleted`).
- A permission denial (on macOS, typically App Data) returns `403` +
  remediation, like the other per-client routes.

##### macOS App Data privacy & Connect

On macOS, client configs (Claude Desktop, Cursor, VS Code, …) live under another
app's container, gated by the **Privacy & Security ▸ App Data** TCC permission.
If mcpproxy is denied, an on-demand read returns `access_state="denied"` with
remediation. Fix it by enabling mcpproxy under **System Settings ▸ Privacy &
Security ▸ App Data**, or reset the decision and retry:

```bash
tccutil reset SystemPolicyAppData com.smartmcpproxy.mcpproxy
# dev builds: com.smartmcpproxy.mcpproxy.dev
```

The overall `GET /api/v1/connect` listing never triggers this prompt (it is
content-read-free); only the per-client routes above (status, preview,
connect/disconnect, undo) can.

On other platforms a permission denial is reported the same way (`denied`,
`403`), with a generic remediation: make sure the account running mcpproxy can
read and write the file and that no other program holds it open or locked.

### Clients (personal edition)

Client routes live under `/api/v1/clients` and are administrator-only. They do
not exist in the server edition, which has no per-client credentials.

#### GET /api/v1/clients

Every client row (`kind` is `supported`, `other` or `custom`) and response-level
`warnings[]`. The Spec 109 presence fields (`id`, `display_name`, `kind`, `icon`,
`state`, `installed`, `connected`, `config_path`, `display_path`, `last_seen`,
`active_sessions`, `calls_24h`, `reload_hint`) are unchanged; Profiles v3 adds:

| Field | Meaning |
|-------|---------|
| `credential_state` | `client`, `admin_key`, `none`, `revoked`, `expired` or `unknown` |
| `credential_checked_at` | When the classification was last read from the client's config (present when it came from an observation) |
| `token_name`, `profile`, `profile_title`, `profile_mode`, `profile_source` | The binding. `profile_source` is `pin` (locked) or `binding` (switchable) and is empty unless `credential_state` is `client` |
| `profile_missing` | The bound profile no longer exists: the client is denied everything |
| `expires_at`, `rotation_pending`, `blocked_24h` | Credential expiry, an unfinished rotation, blocked calls in the last 24 hours |

| `from` | Where the client last connected from: `{kind, address?, header?}`. Absent when nothing was recorded |

`from.kind`:

| `kind` | Meaning |
|--------|---------|
| `local` | A program on this computer (loopback, Unix socket or named pipe) |
| `network` | A direct connection from another machine; `address` is its TCP peer address |
| `forwarded` | Came through a [tunnel](../features/remote-oauth.md) or a proxy in `trusted_proxies`. `address` is what `header` reported (for example `CF-Connecting-IP`); it is absent when no usable address was reported |
| `proxy` | A local connection with forwarding headers from a peer that is not in `trusted_proxies`. The headers can be forged by any local program, so their value is neither stored nor returned |

A `forwarded` address is the proxy's report, not a verified fact; MCPProxy uses it for
display only. Hosted apps (ChatGPT, claude.ai) connect from their provider's servers, so the
address is the provider's. Addresses stay in the local database, are left out of the MCP
`profiles` tool and of telemetry, and are dropped after `activity_retention_days`.

The list never reads a client config (macOS shows no App-Data prompt for it).
`credential_state` comes from the token store, else from the last on-demand
classification (`GET /clients/{client}`, `GET /connect/{client}`, the admin-key
upgrade preview), else it is `unknown`. A `custom` row is a credential added
with `POST /clients`; a revoked custom row is omitted here and still served by
the detail route.

`warnings[]` items are `{code, severity, client_id?, message, action?, bindings?, fixes?}`.
Codes: `anonymous_denied_by_binding_guard`, `client_holds_admin_key` (action
`upgrade_admin_key_holders`), `client_credential_expiring`,
`client_rotation_pending` (severity `info`), `profile_missing` and
`client_token_name_conflict`.

| Query | Meaning |
|-------|---------|
| `profile` | Rows whose active credential is bound to this profile (a dangling pin included); `-` = bound to All servers. A row with no active credential matches no profile |
| `client` | Exact client id (also `other:<id>` and custom ids) |

The filters apply after `warnings` are computed over the full set. An unknown
value is not an error. `token` is not a clients filter (`400 unsupported_scope_filter`).

#### GET /api/v1/clients/{client}

The row plus `sessions[]` (the latest 20, each with its `profile`,
`profile_source` and `from`). This is the one read that may open the client's config: it
runs the full rotation reconciler first, classifies the credential the config
holds and records the observation. No scope filter is honoured here.

#### POST /api/v1/clients

Adds a custom client (one not in the connect registry). Body `{id,
display_name?, profile?, mode?, expires_in?, purpose?}`; `expires_in` defaults to and is
capped at 365 days; `purpose` is an unenforced note of at most 500 characters.
`201 {client, credential, snippet}`: `credential` is the
`mcp_cli_` secret, shown once; `snippet.generic_http` is a paste-ready JSON
config that carries it in the `X-API-Key` header. Refusals: `400 {error, field}`
(the id rule, a supported client's id, profile, mode, `expires_in`,
`display_name`, `purpose`), `409 binding_bypassable_without_auth`, `409` with
`conflicting_token`. Every value is screened first: a credential, the API key or
a detected secret answers `400 {code: "secret_in_argument", field}` and nothing is
created. A malformed body answers `400` with a sanitized text that never quotes a
caller key or value (`invalid request body: unrecognised field (its name is not
echoed)`, `... field "<known field>" has the wrong type`, `... malformed JSON at
byte <n>`). The add writes one `profile_change` record with `change: issue`
(Spec 115; it used to be `assign`) and publishes `credentials.changed`.

Client rows (list and detail) add the credential's `revoked_at`, `issuer
{actor_kind, actor_name?, surface}`, `purpose`, `lease` (lifetime at issue of at
most 24 h) and `profile_state` (`ok`, `dangling`, `none`). An exact
`?client=<id>` filter also returns that client's revoked custom row.

#### POST /api/v1/clients/{client}/rotate

Replaces the secret without invalidating the old one mid-flight. For a
supported client it rewrites the entry through connect (staged rotation, the
binding is kept, finalized when the write succeeds, rolled back when it
fails); body `{precondition_token?}` binds it to a connect preview, and a
mismatch is the connect `409` with `action: "precondition_failed"`. Response
`{client, connect, rotation: {state: "finalized"}}`. For a custom client the
response is `{client, credential, snippet, rotation: {state: "pending"}}`; both
secrets authenticate until `POST /clients/{client}/rotate/finalize` or 24 hours.
A client with no active credential is `409 no_client_credential`.

#### POST /api/v1/clients/{client}/rotate/finalize

Promotes the pending secret; the old one stops authenticating. Idempotent.
`{client, rotation: {state: "finalized"}}`.

#### DELETE /api/v1/clients/{client}

Revokes the client's credential. With `disconnect=true` a supported client's
config entry is removed first, but the credential is revoked either way:
revocation never waits for a file write. Response `{revoked, disconnected,
disconnect_error?}`. No credential record: `409 no_client_credential`.
Browser sign-ins of the client that are not completed yet are cancelled in every
case, also when the answer is 409; the answer does not say whether there was one.

#### POST /api/v1/clients/bulk-assign

Body `{from_profile, to_profile, mode?}` (both required; `""` = All servers).
Moves every client bound to `from_profile`. The FR-008a guard and the
credential precondition apply per client: `{moved: [ids], skipped: [{client_id,
code, error}]}`. Each moved client writes an `assign` record and emits
`client.binding_changed`.

#### POST /api/v1/clients/upgrade-admin-key-holders

Moves every supported client whose config still holds the admin API key onto a
per-client credential. Body `{profile?, mode?, apply?, precondition_token?}`.
Without `apply` it returns `{preview: [{client_id, display_name, display_path,
diff, credential: "mcp_cli_••••", profile, mode, precondition_token}],
precondition_token, guard?, next_step?}`; nothing is written or minted, `guard`
reports the refusal an apply would get, and `next_step` is
`rotate_admin_api_key` when nothing holds the key. With `apply: true` a sent
`precondition_token` that no longer matches is `409` with `code:
"precondition_failed"`; a named profile that would make the bindings
bypassable is `409 binding_bypassable_without_auth` (nothing minted, no file
written); otherwise `{upgraded, failed: [{client_id, error}], next_step?}`. The
guard applies only when a named profile is given.

### Profiles

Profile routes exist in both editions. Every mutating route is administrator
only and writes one `profile_change` record; none is gated by `read_only_mode`.
A write that would let a bound client escape its profile by omitting its
credential while `require_mcp_auth` is off is refused `409
binding_bypassable_without_auth` (personal edition) and writes nothing.

#### GET /api/v1/profiles

`{profiles: ProfileView[], anonymous_profile?}`. A `ProfileView` has the config
fields as stored (`name`, `title`, `description`, `servers`, `max_tier`,
`unannotated`, `tools {allow, deny, classify}`, `code_execution`,
`management_tools`, `switchable_to`, `tool_response_limit`), the derived `effective_servers`,
`effective_unannotated`, `effective_code_execution`, `is_legacy`,
`tool_counts {read, write, destructive, unannotated_hidden}` (visible tools by
the tier the profile gives them), the deprecated v2 `tool_count`, `calls_24h`,
`blocked_24h`, and `used_by {clients, tokens, anonymous_profile}`.

A caller that is not an administrator sees only profiles its entitlement
reaches (an unreachable one is omitted, never shown empty), with `servers`,
rule entries and `switchable_to` narrowed to what it may see. `used_by` and
`anonymous_profile` are administrator-only and omitted, not emptied, otherwise.

#### GET /api/v1/profiles/{name}

One `ProfileView`. A non-administrator gets the same `404 profile not found`
for an unreachable profile as for an unknown one.

#### POST /api/v1/profiles, PUT /api/v1/profiles/{name}

Body is a `ProfileConfig`. `POST` answers `201 {profile, warnings}`; `PUT`
answers `200` with the same shape and requires the body's name, when it is sent,
to equal the path (`409 name_mismatch`). A `PUT` body whose `name` is omitted or
an empty string takes the path's name (accepted by the spec as a convenience for
the Web UI and CLI); a different non-empty name is always refused. `409 profile_exists`; `400 {error, field}` names the
offending field with the unchanged validator text. `active` and `try` are
reserved by the REST API. A `PUT` whose only change is `tools.classify` is
recorded as `classify`.

#### POST /api/v1/profiles/{name}/rename

Body `{new_name}`. Moves token pins, client bindings, other profiles'
`switchable_to` and the `anonymous_profile` in one write; tokens move first, so
a failure never widens a scope. `{profile, moved: {clients, tokens}}`.

#### DELETE /api/v1/profiles/{name}

Query `reassign_to` and `force`. `409 profile_in_use` (with `used_by`) while
clients or tokens point at it, unless `reassign_to` names another existing
profile (every pin moves there) or `force` leaves them dangling (deny-all).
`409 profile_is_anonymous_profile` whenever it is the `anonymous_profile` and
`reassign_to` is absent, even with `force`. Both paths remove the name from every
`switchable_to`. `{deleted, moved, anonymous_profile_moved_to?}`.

#### GET /api/v1/profiles/{name}/effective-tools

Query `client`, `server`, `reason`. One row per catalog tool: `server`, `tool`,
`intrinsic_tier`, `profile_tier`, `access {visible, callable, reason}`,
`classification_stale`. With `client=` the client's credential is evaluated under
this profile. An administrator also gets `counts.callable`, `counts.by_reason`
and `stale_classifications`; every other caller gets only visible rows and
`counts {visible, hidden}`, and `client=` / `reason=` are `403`.

#### POST /api/v1/profiles/try

Body `{profile, query, limit?}` (default 10, maximum 50). Evaluates a draft
profile as `retrieve_tools` would, with policy applied before the limit, and
returns the hits, `hidden_by_profile` and up to 100 `hidden {server, tool,
reason}`. Nothing is persisted, no record is written, the guard does not run.

#### GET /api/v1/profiles/active, PUT /api/v1/profiles/active

Deprecated. Both send `Deprecation: true` and a `Link` header whose
`successor-version` is `/api/v1/profiles`. Behaviour and `active_profile.changed`
are unchanged.

### Access explain

#### GET /api/v1/access/explain

Query `tool` (an upstream `server:tool`) and exactly one of `client`, `token`,
`profile` or `anonymous=true`. Administrator only. Returns the ordered chain of
gates a real call would meet (`credential`, `profile`, `server_in_scope`,
`tool_rule`, `tier_cap`, `token_permission`, `global_gate`, `server_state`,
`tool_approval`), each `pass`, `fail` or `skip`; the `verdict` (`allowed` =
callable, `hidden` = not visible, `blocked` = visible but not callable); the
`first_failure`; and `fixes[]` for it in preference order, each `{step, action,
target, label}`. The chain is the one every discovery and dispatch path walks, so
`allowed` equals what a real call does. Errors: `400 exactly one of client, token,
profile, anonymous is required`, `400 use client=<id> for a client credential`
(a `client-` token name), `400 access/explain covers upstream tools (server:tool)
only`, `404` for an unknown client, token or profile.

### Browser login for MCP clients (personal edition, opt-in)

Off by default (`mcp_oauth_enabled`). With it off and never used none of this
exists and every payload is unchanged. All routes are administrator-only (an
agent token or a client credential gets `403`); with the feature off the
sign-in request routes answer `404` with `code: feature_disabled`. Full
reference: the Spec 132 contracts.

- `GET /api/v1/oauth/authorizations`, `GET /api/v1/oauth/authorizations/{id}`:
  pending sign-in requests and the data the consent view needs. One uniform `404`
  for an unknown, expired, decided or cancelled id. On the generic address the view
  may carry `suggested_client` (`{id, matched}`, `matched` is `id`, `display_name` or
  `known_name`): present only when the sanitised reported name (trimmed, any case; a
  trailing parenthesised suffix is also tried without it) equals exactly one existing
  client's id, display name or known client name, absent otherwise and never on a
  per-client address. It is advice for the page, computed on read and never stored: preview
  without a `client` answers `200 {"complete": false}` (no `access`, no `guard`) and
  approve without one answers `422 client_required`. `previous_login` is
  `{grant_id, client_id, approved_at}`: `client_id` is the client that owns that
  login (the newest live login of this registration overall). `previous_logins` lists
  the newest live login of this registration under each client, so the page can offer
  replacement for whichever client is selected on the generic address. Names a client
  reports are stripped of Unicode format characters (bidi controls, zero-width
  characters) at registration and in a new client's display name. Preview and approve refuse (`422`, field `replace_grant`) a `replace_grant`
  that is a live login of this registration owned by another client than the one
  chosen; the page offers replacement only for the owning client.
- `POST /api/v1/oauth/authorizations/{id}/preview`: read-only verdict for a
  proposed client, profile and mode. `POST .../approve` and `POST .../deny` answer
  `{redirect_url}`; approve refuses with `409 already_decided`, `409 binding_changed`,
  `409 binding_bypassable_without_auth`, `422 client_required`, `profile_required`, `client_fixed`,
  `identity_exists`, `reserved_identity` and `404 profile_not_found`.
- `GET /api/v1/clients` and `GET /api/v1/clients/{client}` gain `credentials[]`
  (the API key and each browser login: `kind`, `prefix`, `grant_id`, `state`,
  times, `reported_name`, `redirect_host`, `observed_name`, `name_mismatch`) and
  `browser_login_disabled` once browser login was used. Both reads are
  administrator-only (an agent token or client credential gets `403`), so the
  reported names and redirect hosts never reach a scoped caller. The strings a
  client reported are untrusted text: render them as text.
- `DELETE /api/v1/clients/{client}/logins/{grant_id}` revokes one login (also
  while the feature is off after use); `DELETE /api/v1/clients/{client}/api-key`
  revokes the API key alone.

The public OAuth endpoints (`/oauth/register`, `/oauth/authorize`,
`/oauth/token`, `/.well-known/oauth-*`, `/mcp/oauth[/<client>]`) are loopback-only
and are not part of the `/api/v1` API.

### Tokens

`GET /api/v1/tokens` rows add `kind` (`agent` or `client`), `client_id`,
`profile_mode` and `legacy_scope` (true when `allowed_servers` is not `["*"]` or
the permissions are not all three). `?profile=<name>` matches the **current**
`profile_pin` of either kind (`-` = unpinned) and `?token=<name>` is an exact
name; an unknown value returns no rows. `POST /api/v1/tokens` accepts `profile`
(the Profiles v3 spelling of `profile_pin`; with it, omitted `allowed_servers`
and `permissions` default to `["*"]` and all three). A name starting with
`client-` is `400 {error, field: "name"}`.

Spec 115: token rows add `revoked_at`, `issuer`, `purpose`, `lease` and
`profile_state`. `POST /api/v1/tokens` accepts `purpose`, screens every value
(including each `allowed_servers` and `permissions` element and the raw
`expires_in`) for secrets first (`400 {code: "secret_in_argument", field}`, nothing
created), answers malformed bodies with a sanitized text, writes a
`profile_change` record with `change: issue` and publishes `credentials.changed`.
`DELETE /api/v1/tokens/{name}` stamps `revoked_at`, writes `change: revoke` (only
when the token was not already revoked) and publishes `credentials.changed`.
`DELETE /api/v1/tokens/{name}/permanent` writes `change: credential_delete`.
Neither route enforces the binding guard; the MCP `credentials` tool does (see
[Credential lifecycle over MCP](../features/mcp-credential-lifecycle.md)).

### Skills

Spec 125. The two read endpoints (`GET /servers/{id}/skills` and `.../skills/content`) answer a scoped agent token whose reach includes the server, with the approved copy of the skills that are available to agents and nothing about any other skill: no counts, no scan result, no current hash, no refresh or error detail, and one `404` for every skill or file that is unknown or held. For such a caller `copy` is always `approved`. A server outside the token's reach is `404`, as for the server itself. Refresh, approve, block and unblock are administrator-only (the API key, the socket or an administrator session): a scoped agent token gets `403` and nothing is read. See [Skills over MCP](../features/skills.md).

#### GET /api/v1/servers/{id}/skills

Every skill record of one server. With `enable_skills` off the answer is `200` with `{"enabled": false, "skills": []}` and no upstream is contacted. An unknown server is `404`.

```json
{
  "success": true,
  "data": {
    "enabled": true,
    "incarnation": 3,
    "server": "hf",
    "supported": true,
    "expose_skills": null,
    "last_refresh": "2026-11-16T19:20:00Z",
    "error": "",
    "truncated": false,
    "skills": [
      {
        "id": "hf:hf-cli",
        "uri": "skill://hf-cli/SKILL.md",
        "path": "hf-cli",
        "name": "hf-cli",
        "description": "Hugging Face CLI",
        "status": "pending",
        "blocked": false,
        "listed": true,
        "available": false,
        "unusable_reason": "",
        "current_hash": "sk1-...",
        "approved_hash": "",
        "approved_by": "",
        "files": [{"path": "SKILL.md", "size": 34197, "digest": "sha256:...", "text": true}],
        "total_size": 34197,
        "scan": {"verdict": "", "complete": false, "incomplete": "", "findings_truncated": false, "findings": []}
      }
    ]
  }
}
```

`available` is true only for an approved, unblocked, listed skill on an enabled server.

Fields added with the approval gate:

- `incarnation` (top level) identifies the server this listing was read from. Send it back as `expected_incarnation` on approve, block and unblock.
- `approved_at` (omitted for a skill that was never approved) and `approved_by`; `approved_files` (omitted without an approved copy) is the file list of the approved copy, in the shape of `files`.
- `scan` describes the scan of the skill's **current** content only. It is reported when the scan was made of exactly `current_hash`; a scan of older content is not shown (`verdict` empty, no `scanned_at`). `incomplete` says why `complete` is false: `size_cap`, `time_limit`, `coverage` or `interrupted`. `scanned_at` is omitted when there is no scan of the current content. `findings_truncated` is true when more findings existed than `findings` lists. Each finding has `file`, `offset` (byte position), `rule`, `severity` and `evidence`.

#### GET /api/v1/servers/{id}/skills/content

Query: `skill` (required, the skill path), `file` (default `SKILL.md`), `copy` (`current`, the default, or `approved`), `offset` (byte position, default 0) and `limit` (default and maximum 65536 bytes).

```json
{"success": true, "data": {"text": "# hf-cli\n...", "offset": 0, "next_offset": 65536, "size": 82000, "digest": "sha256:..."}}
```

`next_offset` is absent at the end of the file. A chunk never splits a UTF-8 character, so it can be a few bytes shorter than `limit`; an `offset` inside a character is `400`. Errors: `400` for a bad parameter, `404` for an unknown skill or file (or with `enable_skills` off), `415` for a binary file, `409` with `error_code` `stored_copy_damaged` when the stored bytes no longer match their digest.

#### POST /api/v1/servers/{id}/skills/refresh

Reads the server's skills again, verifies every file and returns the same payload as the list endpoint. A refresh already running for the server is joined. `409` with `error_code` `skills_disabled` when `enable_skills` is off (or is turned off while the refresh runs), `409` `skills_not_supported` when the server does not announce the skills extension, and `409` `refresh_superseded` when the server reconnected during the refresh, in which case its skills are read again after the reconnect.

#### POST /api/v1/servers/{id}/skills/approve

Administrator only. Approves skills for exactly the content that was reviewed. Body:

```json
{"skills": ["hf-cli"], "expected_hashes": {"hf-cli": "sk1-..."}, "expected_incarnation": 3}
```

`skills` holds 1 to 200 skill paths (the part of the id after `<server>:`). `expected_hashes` maps each path to the `current_hash` the reviewer saw; a skill without an entry is refused as unreviewed. `expected_incarnation` is the listing's `incarnation`; `0` or absent binds to the server as it is when the request starts. A skill that is already approved for its current content is left as it is and not counted. The blocked mark is never touched. The approver is recorded as `api`, as for tool approvals.

```json
{"success": true, "data": {"approved": 1}}
```

Errors (nothing is written for any of them):

| Status | `error_code` | Meaning |
|--------|--------------|---------|
| `400` | | Body is not JSON, has unknown fields or trailing data, is over 1 MiB, `skills` is empty, has an empty name or more than 200 names, or `expected_incarnation` is negative |
| `403` | | A scoped agent token |
| `404` | | Unknown server, or a named skill has no record |
| `409` | `skills_disabled` | `enable_skills` is off |
| `409` | `review_out_of_date` | A current hash differs from the expected one, or a skill has no expected hash. The body carries `changed` and `unreviewed` (both always present, `[]` when empty) |
| `409` | | `server_replaced: ...` when the server was removed or replaced since the review (same body as the tool approval endpoint) |
| `422` | `skill_unusable` | A named skill cannot be approved (a failed check, or a dynamic file list). The body carries `skills` |

#### POST /api/v1/servers/{id}/skills/block and /unblock

Administrator only. Set or clear the blocked mark. A blocked skill is never offered to an agent, and no refresh, content change or automatic approval clears the mark. Unblocking does not approve: a skill that is not approved stays unavailable. Body: `{"skills": ["hf-cli"], "expected_incarnation": 3}`; `expected_incarnation` is optional. Answer: `{"success": true, "data": {"changed": 1}}` with the number of skills whose mark changed. The same `400`, `403`, `404`, `409 skills_disabled` and `409 server_replaced` answers as approve apply.

### Upstream instructions

Spec 146. Administrator only: a scoped agent token gets `403` on every route and nothing is read. For a server outside the token's reach the answer is the same `404` as for a server that does not exist. See [Server instructions are reviewed](../features/security-quarantine.md#server-instructions).

#### GET /api/v1/servers/{id}/instructions

```json
{
  "success": true,
  "data": {
    "server": "weather",
    "incarnation": 7,
    "status": "changed",
    "record_status": "changed",
    "blocked": false,
    "approved": { "text": "…", "hash": "in1-…", "approved_at": "…", "approved_by": "baseline" },
    "previous_approved": null,
    "approved_history": [ { "text": "…", "hash": "in1-…", "approved_at": "…", "approved_by": "baseline" } ],
    "current": { "text": "…", "hash": "in1-…", "bytes": 412 },
    "unusable_reason": null,
    "operator_review_required": false,
    "scan": { "hash": "in1-…", "bundle_digest": "…", "verdict": "clean", "complete": true, "signals": [], "findings": [] },
    "served_check": null,
    "served": true
  }
}
```

`status` is `none|checking|pending|approved|changed|unusable|absent|blocked|off`; `served` says whether agents receive the approved copy now. `404` for an unknown server.

#### POST /api/v1/servers/{id}/instructions/approve

Body `{"expected_hash": "in1-…", "expected_incarnation": 7}` (`expected_hash` required). Checked in order: `409 server_replaced`; `422 instructions_unusable` (unusable, absent, none or off); `409 review_out_of_date` with `"stale": {"instructions": "changed"}` and `current_hash`. `200 {"status": "approved", "changed": true}`.

#### POST /api/v1/servers/{id}/instructions/block · /unblock

Optional body `{"expected_incarnation": 7}`. `200 {"status": "blocked"|"unblocked", "changed": bool}`, `409 server_replaced`.

`POST /api/v1/servers/{id}/security/approve` accepts `expected_instructions_hash` (approved in the same commit, or the approval is refused whole with `409 review_out_of_date`, `stale.instructions: "changed"`; ignored while `upstream_instructions` is `off`) and answers `instructions_pending` and `instructions_off`. `GET /api/v1/servers` adds `instructions_status` for administrators. SSE `instructions.changed` (`{"server", "status"}`) and the `instructions_review` attention kind are administrator-only.

### Real-time Updates

#### GET /events

Server-Sent Events (SSE) stream for live updates.

```bash
curl "http://127.0.0.1:8080/events?apikey=your-api-key"
```

Events include:
- `servers.changed` - Server status changed
- `config.reloaded` - Configuration reloaded
- `tools.indexed` - Tool index updated
- `activity.tool_call.started` - Tool call initiated
- `activity.tool_call.completed` - Tool call finished
- `activity.policy_decision` - Tool call blocked by policy
- `profiles.changed` - A profile was created, updated, renamed, deleted or the `anonymous_profile` changed (an invalidation: refetch `GET /api/v1/profiles`)
- `client.binding_changed` - A client's profile or mode was reassigned (an invalidation: refetch `GET /api/v1/clients`)
- `credentials.changed` - A client credential or agent token was issued or revoked, or a client was forgotten, on any surface (`{kind, id, token_name, change, profile}`, an invalidation with no secret: refetch `GET /api/v1/clients` and `GET /api/v1/tokens`)
- `attention.changed` - The [Needs attention](../features/needs-attention.md) list changed (`{count, ids}`, narrowed per subscriber; refetch `GET /api/v1/attention`).

The stream is rendered **per connection**. An admin subscriber (API key, Web UI,
tray over the unix socket) receives every event exactly as the event bus
published it. For an agent token limited by `allowed_servers` (issue #1166) —
and, for a token minted with `--profile`, by `allowed_servers` intersected with
the pinned profile's servers (Spec 118, issue #1686; the same set every REST
read door uses):

| Event | Delivered to a scoped subscriber |
|-------|----------------------------------|
| Names a server outside the scope, through `server_name`, `server`, `target_server` or `affected_entity` — every `activity.*`, `oauth.*` and `security.*` event | **No.** The whole frame is dropped: blanking the name still discloses the mutation, its timing, and how many servers are hidden. |
| `servers.changed` | **Yes** — it is coalesced last-write-wins and carries renderable state. The embedded server list is narrowed, `stats` recomputed, and a coalescer extra naming an out-of-scope server is removed together with the extras that describe that server's change (`added`, `modified`, `removed`, `approved_count`, `changed`, `blocked_count`, …), leaving `servers`, `stats` and `reason`. For a **profile-pinned** token a frame whose narrowed list is empty (or absent) and whose every identity extra names a hidden server is dropped. |
| `active_profile.changed` | **Yes**, but the slug is rendered per subscriber exactly as `GET /api/v1/profiles/active` answers it: `""` unless the profile is one the caller may select (a pinned token: its own pin; an unpinned scoped token: a profile its `allowed_servers` reaches). |
| `config.reloaded`, `config.saved`, `secrets.changed` | **No.** They announce mutations of the admin config document, which `GET /api/v1/config` already answers `403` for this caller. |
| `profiles.changed`, `client.binding_changed`, `credentials.changed` | **No.** They name profiles, clients and bindings a scoped caller may not reach. `profiles.changed {name, change: create|update|delete|anonymous, previous_name?}` is an invalidation, not a log: refetch `GET /api/v1/profiles`. One event per changed profile, published after the new configuration is live, for service writes and hand edits alike. |
| `sensitive_data.detected` (`{server_name, activity_id, activity_type, detection_count, max_severity, detection_types}`) | **Only** when the server is in scope **and** the scanned row is one the caller may read. A detection on an administrator-only row (`skill_access`, `client_request`, `skill_quarantine_change`) or one whose `activity_type` is missing is dropped, so the event never names a row the activity endpoints hide. |
| Everything else (`activity.system.*`, `security.scanner_changed`, …) | **Yes**, unchanged: no server identity to scope. |

## Error Responses

```json
{
  "error": "error message",
  "code": "ERROR_CODE"
}
```

| Code | Description |
|------|-------------|
| 401 | Unauthorized - Invalid or missing API key |
| 404 | Not Found - Server or resource not found |
| 500 | Internal Server Error |

### Configuration

#### GET /api/v1/config

Get current configuration.

#### POST /api/v1/config/apply

Apply configuration changes. When `MCPPROXY_CONTEXT_BUDGET_TOKENS` overrides a changed
`context_budget_tokens`, the change is saved and `overridden_by_environment`
holds the value that stays in effect: `{"context_budget_tokens": 20000}`. `PATCH /api/v1/config`
answers the same way.

#### POST /api/v1/config/validate

Validate configuration without applying.

### Diagnostics

#### GET /api/v1/diagnostics

Get system diagnostics.

When an OAuth token encryption key is configured, or any stored OAuth row is encrypted, the
response's `data` object carries an `oauth_token_storage` object (Spec 123). The
example shows that part of `data` only:

```json
{
  "oauth_token_storage": {
    "encryption_enabled": true,
    "key_id": "0329a64b3f620111",
    "key_source_kind": "ref_file",
    "plaintext": 0,
    "sealed": 2,
    "undecryptable": 1,
    "undecryptable_by_reason": {
      "no_key": 0, "key_mismatch": 1, "auth_failed": 0, "unsupported_version": 0, "malformed": 0
    },
    "servers": [
      { "bucket_key": "notion_0123456789abcdef", "server": "notion",
        "reason": "key_mismatch", "row_key_id": "132087b39d6d2462" }
    ],
    "compaction_advised": true,
    "warnings": ["compaction_advised"]
  }
}
```

| Field | Description |
|-------|-------------|
| `encryption_enabled` | A key is configured |
| `key_id` | Public fingerprint of the configured key (administrators only) |
| `key_source_kind` | `literal`, `env`, `env_file`, `ref_file`, `ref_env` or `ref_keyring`; `key_source_in_data_dir` is true when the key file lies inside the data directory (administrators only) |
| `plaintext`, `sealed`, `undecryptable` | A partition of the stored rows: they sum to the row total, and a `key_mismatch` row is counted once, under `undecryptable` |
| `undecryptable_by_reason` | The `undecryptable` count by reason |
| `servers` | One entry per undecryptable row (`row_key_id` for administrators only) |
| `compaction_advised` | A plaintext row was replaced by an encrypted one and freed pages may still hold the old plaintext; cleared by `mcpproxy db compact --keep-backup=false` |
| `warnings` | `literal_key`, `key_file_in_data_dir`, `plaintext_rows_with_key`, `compaction_advised`, `backup_file_present` (administrators only) |

The object never carries the key, key bytes, key source contents or the key reference. A caller
scoped to some servers sees counts and entries for those servers only, and no key id or warnings.
Each undecryptable server also adds one entry to `runtime_warnings`.

#### GET /api/v1/doctor

Run health checks (same as `mcpproxy doctor` CLI).

#### GET /api/v1/info

Get application info, version, and update availability.

**Response:**
```json
{
  "success": true,
  "data": {
    "version": "v1.2.3",
    "web_ui_url": "http://127.0.0.1:8080/?apikey=xxx",
    "listen_addr": "127.0.0.1:8080",
    "endpoints": {
      "http": "127.0.0.1:8080",
      "socket": "/Users/user/.mcpproxy/mcpproxy.sock"
    },
    "launched_by": "tray",
    "pid": 4711,
    "update_policy": {
      "enabled": true,
      "channel": "stable",
      "nudges_suppressed": false
    },
    "update": {
      "available": true,
      "latest_version": "v1.3.0",
      "release_url": "https://github.com/smart-mcp-proxy/mcpproxy-go/releases/tag/v1.3.0",
      "checked_at": "2025-01-15T10:30:00Z",
      "is_prerelease": false,
      "install_channel": "homebrew",
      "update_command": "brew upgrade mcpproxy",
      "behind_summary": "8 releases / ~14 weeks behind",
      "releases_behind": 8,
      "weeks_behind": 14
    }
  }
}
```

**Response Fields:**

| Field | Type | Description |
|-------|------|-------------|
| `version` | string | Current MCPProxy version |
| `web_ui_url` | string | URL to access the web control panel |
| `listen_addr` | string | Server listen address |
| `endpoints.http` | string | HTTP API endpoint address |
| `endpoints.socket` | string | Unix socket path (empty if disabled) |
| `launched_by` | string | Durable launch provenance of the running core (Spec 092 FR-001a): `tray` when a tray spawned it, `installer` when the macOS PKG postinstall did, `""` when user-launched or unknown. Always present. A tray uses this to decide whether it may stop and respawn a stale core it did not itself start — an empty value means consent is required. |
| `pid` | integer | OS process id of the running core (Spec 092 FR-002). A tray that only *attached* to a core holds no process handle for it and the core exposes no shutdown endpoint, so this is the mechanism behind the consent-gated "restart the stale core" action. |
| `update_policy` | object | Effective, hot-reloadable update policy (Spec 092 FR-015). **Always present**, including every field, because the `update` object below is absent both when checking is disabled *and* when no check has produced a result yet — its absence cannot tell a client whether it is allowed to check. |
| `update_policy.enabled` | boolean | Whether **automatic** update checks are allowed: `update_check.enabled`, with `MCPPROXY_DISABLE_AUTO_UPDATE=true` winning over it. A *user-initiated* "Check for Updates" stays available even when this is `false`. The macOS tray gates its Sparkle feed checks on this field. |
| `update_policy.channel` | string | Tracked release channel: `stable` or `rc`. **Derived from the running build's own version** — a released stable build always reports `stable` (never RC) and a released RC build always reports `rc`, regardless of `update_check.channel` / `MCPPROXY_ALLOW_PRERELEASE_UPDATES` (those only affect dev/unstamped builds). The tray maps `rc` onto the Sparkle `beta` feed channel, and additionally clamps to `stable` when its own app bundle is a stable release. |
| `update_policy.nudges_suppressed` | boolean | The core runs in a CI / non-interactive context: UI surfaces must stay quiet while machine-readable fields keep reporting the facts. |
| `update` | object | Update information (may be null if not checked yet; omitted entirely when update checking is disabled via `update_check.enabled: false` or `MCPPROXY_DISABLE_AUTO_UPDATE=true`) |
| `update.available` | boolean | Whether a newer version is available |
| `update.latest_version` | string | Latest version available on GitHub |
| `update.release_url` | string | URL to the GitHub release page |
| `update.checked_at` | string | ISO 8601 timestamp of last update check |
| `update.is_prerelease` | boolean | Whether the latest version is a prerelease |
| `update.check_error` | string | Error message if update check failed |
| `update.install_channel` | string | Detected install channel: `homebrew`, `dmg`, `deb`, `rpm`, `docker`, `go-install`, `windows-installer`, `tarball`, or `unknown`. Always present once detected, even when no update is available. See [Version Updates](/features/version-updates) for how detection works. |
| `update.update_command` | string | Exact one-line update command for the detected channel. Only present when an update is available **and** the channel has a safe command (`homebrew`, `deb`, `rpm`, `go-install`); omitted for `dmg`/`windows-installer`/`tarball`/`docker`/`unknown` so a possibly-wrong command is never suggested. |
| `update.behind_summary` | string | Human-readable delta clause, e.g. `8 releases / ~14 weeks behind` (Spec 079 FR-002). **Render this verbatim** rather than rebuilding it from the numbers below — it is authored once in the core so the CLI, Web UI banner and both trays cannot word it differently. Only present when an update is available and the delta could be resolved. |
| `update.releases_behind` | integer | Releases on the offered channel between the running version and the offered one. Absent when unknown. |
| `update.releases_behind_saturated` | boolean | `releases_behind` is a **lower bound**: the running build predates the scanned release window, so older releases were never counted. Clients render `N+`. Omitted when false. |
| `update.weeks_behind` | integer | Whole weeks between the two releases' publish dates. `0` is a real value (a same-week release); *absent* means unknown, so do not conflate them. |

:::note Delta fields degrade silently
The four `behind_*` / `*_behind` fields are best-effort enrichment: resolving them needs the release list and publish dates, which is a second GitHub request. When that request fails, is rate-limited, or the running build has no release record, the fields are simply **absent** and every surface renders exactly the message it rendered before the delta existed. A missing delta never sets `check_error` and never suppresses the nudge.
:::

:::tip Update Checking
MCPProxy automatically checks for updates every 4 hours. The update information is exposed via this endpoint and used by the tray application and web UI to show update notifications. Use `?refresh=true` to force an immediate re-check. Checking is controlled by the `update_check` config block (`enabled`, `channel`) — see [Version Updates](/features/version-updates); when disabled, `?refresh=true` performs no check and the `update` object is omitted.
:::

### Docker

#### GET /api/v1/docker/status

Get Docker isolation status.

**Response fields:**

| Field | Type | Description |
|-------|------|-------------|
| `docker_available` | bool | Genuine Docker daemon reachability (result of a real `docker info` probe). |
| `isolation_enabled` | bool | Whether `docker_isolation.enabled` is set in config. The UI treats isolation as "active" only when both this and `docker_available` are true. |
| `recovery_mode` | bool | Whether the Docker recovery monitor is actively retrying. |
| `failure_count` | int | Consecutive recovery failures. |
| `attempts_since_up` | int | Recovery attempts since the daemon was last seen available. |
| `last_attempt` | string | Timestamp of the last recovery attempt. |
| `last_error` | string | Last recovery error message, if any. |
| `last_successful_at` | string | Timestamp of the last successful daemon contact. |

### Secrets

#### GET /api/v1/secrets

List stored secrets.

#### GET /api/v1/secrets/{name}

Get secret metadata (not the value).

### Sessions

#### GET /api/v1/sessions

List recent MCP sessions.

**Query Parameters:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `limit` | integer | Max sessions (1-100, default: 10) |
| `offset` | integer | Pagination offset (default: 0) |
| `parent_id` | string | Return only the sub-calls of one `code_execution` (value = the parent record's `request_id`) |
| `status` | string | Filter by session status: `active`, `closed`. Any other value returns `400`. |
| `profile` | string | Sessions whose **latest effective** profile is this name; `-` selects sessions with none |
| `client` | string | Sessions whose credential is bound to this client id; `-` selects sessions with none |
| `token` | string | Sessions that initialized with this token name; `-` selects sessions with none. `agent` is an alias of `token`; naming two different tokens returns `400` |

Each row carries `client_id`, `token_name`, `profile` and `profile_source` (`pin`, `binding`, `url`, `session`, `anonymous` or `none`); they are empty on sessions recorded before Profiles v3. `from` is where the connection came from, as on [`GET /api/v1/clients`](#get-apiv1clients). A live session on `/mcp` under `routing_mode: "auto"` has `auto_routing` with its `rung`, `reason` and `revision` (no `revision` when nothing was measured, as in `catalog_pending`). `client_name` is not a sessions filter and returns `400` (`client_name is not supported on this endpoint; filter by client`). The scope filters are applied before the `limit` truncation, so `total` is the filtered count.

The `status` filter is applied during the storage walk, **before** the `limit`
truncation, so a long-running session that is still active is returned even when
newer sessions would otherwise fill the page. When `status` is set, `total`
counts the matching sessions rather than every stored session.

Caveat (spec 082): handshake-only sessions are not persisted, so a connected but
idle client does not appear until its first tool call.

#### GET /api/v1/sessions/{id}

Get session details.

### Policy

The [policy document](../features/policy.md) and its revisions, proposals and per-rule operations. Writes carry the base revision in `If-Match` (`"12"`, `W/"12"` or `12`): none is `428 precondition_required`, a moved head is `409 revision_conflict` with `current_revision`. An invalid document is `422 policy_invalid` with `errors` and `warnings`. Under `read_only_mode` or `disable_management` writes are `403`. Every write attempt, including one refused before it reached the policy (no `If-Match`, a closed gate, an unreadable body) and one that changes nothing, writes one `policy_change` activity row (administrators only). A scoped caller's answers carry the revision's id and label but never the document, and only issues about its own operations and profile; its effective view and rule reads leave out rules about servers it cannot see, and its explain evaluates its own credential, answering `404` for a tool it cannot see.

| Method | Path | Who | What |
|--------|------|-----|------|
| GET | `/api/v1/policy` | admin; scoped: own profile | `{revision, hash, document, yaml, health}`; `?view=effective` (default for a scoped caller) is `{revision, profile, rules}`; `?revision=N` a kept revision |
| PUT | `/api/v1/policy` | admin | Replace the document (`application/yaml` body, or JSON `{document, reason}`) |
| GET | `/api/v1/policy/schema` | any | The JSON Schema |
| POST | `/api/v1/policy/validate` | admin; scoped: `ops` only | `{valid, errors, warnings, hash}` |
| POST | `/api/v1/policy/diff` | admin; scoped: `ops` only | `{base_revision, valid, label, guard_changed, changes}` |
| PATCH | `/api/v1/policy/rules` | admin; proposer | `{ops: [{op: add|replace|remove, profile, id, rule}], reason}` |
| GET | `/api/v1/policy/rules/{profile}/{id}` | admin; scoped: own profile | The rule, its YAML and line range |
| POST | `/api/v1/policy/explain` | admin; scoped: own profile | `{subject, tool, document?}` → the decision trace; `document` (admin only) explains against a candidate, writing nothing |
| GET | `/api/v1/policy/revisions` | admin | `{revisions}` newest first (`?limit=`) |
| GET | `/api/v1/policy/revisions/{id}` · `/{id}/diff` | admin | A kept revision; its diff to its base |
| POST | `/api/v1/policy/rollback` | admin | `{to}`: a new revision with a kept revision's document |
| GET | `/api/v1/policy/proposals` · `/{id}` | admin: all; proposer: its own | `?state=pending|stale|approved|rejected` |
| POST | `/api/v1/policy/proposals/{id}/approve` · `/reject` · `/rebase` | admin | Approve applies on the proposal's base (`If-Match` must equal it) |
| POST | `/api/v1/policy/notices/{id}/dismiss` | admin | Dismiss a one-time notice (`policy_migration`). Idempotent; `404` for an id that was never recorded. Open notices are listed in `GET /api/v1/policy` under `health.notices` (`[{id, revision, backup, at}]`), for administrators only |
| POST | `/api/v1/policy/migrate` | admin | Run the first-start migration when it has not run (`409 already_migrated` otherwise) |

A write answers `200 {label, warnings, revision}` (`no_change: true` when the document is unchanged). A widening change from a profile with `capabilities.policy: propose` (or any widening change through the MCP `policy` tool) answers `202 {proposal}` and changes nothing. A proposer may send only `ops` on its own effective profile, and sees only the effect of its own operations.

The Spec 108 profile and binding doors (`POST/PUT/DELETE /profiles…`, `PUT /clients/{client}/binding`, `POST /clients/bulk-assign`, `POST /tokens`, `POST /connect/{client}`, `PATCH /config`) keep their shapes; while a policy is in force they accept an optional `If-Match` and their JSON answers carry `policy_revision`.

### Work sessions

A work session is one agent's run of work (see [Activity log](../features/activity-log.md#work-sessions-and-the-failure-timeline)). These doors are separate from `/api/v1/sessions`, which lists MCP connections and is admin-only.

**Authorization.** An administrator sees every session. An agent token sees only its own sessions, and of each only the part that touched servers in its reach: start, end, status, counts and failure facts are recomputed from that part, and `profile`, `connection_count` and `truncated_start_at` are omitted. A session that belongs to another credential, one with nothing in the caller's reach and an unknown id all return the same `404`.

#### GET /api/v1/work-sessions

| Parameter | Type | Description |
|-----------|------|-------------|
| `failed` | boolean | Only sessions with at least one failure |
| `include_blocked` | boolean | With `failed`: count policy blocks as failures (default `true`) |
| `token` | string | Filter by agent token name |
| `client` | string | Filter by client id |
| `profile` | string | Filter by profile (administrators only; matches nothing for a scoped caller) |
| `run` | string | Filter by run name (`X-MCPProxy-Run`) |
| `error_class` | string | Filter by the error class of the last failure |
| `since`, `until` | RFC3339 | Sessions active in the time range |
| `sort` | string | `last_activity` (default) or `last_failure` |
| `limit` | integer | 1-100, default 25 |
| `offset` | integer | Pagination offset |

Each session carries `id`, `token_name`, `client_id`, `client_name`, `surface`, `run_name`, `status` (`active` or `ended`), `started_at`, `last_activity_at`, `ended_at`, `duration_ms`, `attempts`, `failures`, `policy_blocks` (included in `failures`), `stored_failures`, `first_failure_at` and `last_failure` (`at`, `error_class`, `error_code`, `server`, `tool`, `reason`, `policy_block`). `reason` is fixed wording for the error class, never the row's own error text, which can echo request data; the full message is on the row in the timeline. `attempts`, `failures` and `policy_blocks` are lifetime counts; `stored_failures` counts the failures whose rows are still in the log.

#### GET /api/v1/work-sessions/{id}

One session, in the same shape.

#### GET /api/v1/work-sessions/{id}/timeline

The session's activity rows and the upstream events of the servers it called, in time order.

| Parameter | Type | Description |
|-----------|------|-------------|
| `at` | string | Where to position the page: `first_failure` (default), `failure:<n>` (1-based), `row:<activity id>` or `end` |
| `before`, `after` | integer | Rows before and after the position, 0-250, default 20 |
| `include_bodies` | boolean | Include argument and response bodies (omitted by default) |

The response has `session`, `rows`, `position` and `total_rows`, `failure_index` and `failure_total` (the stored failures the caller can navigate), `lifetime_failures`, `earlier_failures_not_stored`, `has_before` and `has_after`. Each row has `index`, `kind` (`call`, `internal_call`, `policy_decision`, `prompt`, `upstream_event`, `session_start`, `session_end`), `at`, `failed`, `policy_block`, `bodies_removed`, `precedes_session`, the `activity` record and, on a call made through `call_tool_read` / `_write` / `_destructive`, `call_tool`: the row stored for that built-in call, folded into the call's row (its `tool_name` is the variant, its duration the time the whole call took; with `include_bodies` its response is what the variant recorded, or a `[withheld: …]` note when the masker finds sensitive data in it; `call_tool_bodies_removed` says retention removed its bodies). A `call_tool_*` row is not a row of its own while its `tool_call` row is stored (`at=row:<its id>` opens at that row); one whose `tool_call` row is gone stays a row. `session_start` and `session_end` are synthetic rows derived from the session; they carry `at` and no `activity`. A row with `precedes_session: true` comes before `session_start`: one per server on which a call in the session failed `network`: the server's latest `connection_lost` or `process_exited` event recorded before the session (and since MCPProxy started), with no `connection_restored` after it before the session started. A page holds at most 500 rows, the positioned row included.

When retention has removed some of a session's failures, positions count only the failures still stored, and `earlier_failures_not_stored` is `true` with the lifetime count in `lifetime_failures`. With no stored failure the default position is the earliest stored row.

### Activity

Track and audit AI agent tool calls. See [Activity Log](../features/activity-log.md) for detailed documentation.

#### GET /api/v1/activity

List activity records with filtering and pagination.

**Query Parameters:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `type` | string | Filter by type: `tool_call`, `policy_decision`, `quarantine_change`, `server_change`, `preflight` |
| `server` | string | Filter by server name |
| `tool` | string | Filter by tool name |
| `session_id` | string | Filter by MCP session ID |
| `request_id` | string | Filter by request ID: matches a row's `request_id` (for a `call_tool_*` dispatch, the attempt id) or its `transport_request_id` (the REST `X-Request-Id`). A non-administrator caller matches `transport_request_id` only on rows its own token wrote; the filter never widens the rows a caller may see |
| `status` | string | Filter by status: `success`, `error`, `blocked` |
| `profile` | string | Filter by the profile in effect when the call ran (also matches the legacy `metadata.profile`); `-` selects records with none |
| `client` | string | Filter by client id (the client's binding); `-` selects records with none |
| `token` | string | Filter by the token name in effect (also matches records written before Profiles v3 through their stored agent name); `-` selects records with none. `agent` is an alias of `token`; naming two different tokens returns `400` |
| `client_name` | string | Filter by the client's self-reported `clientInfo.name`. Advisory, never authoritative: a client can claim any name. Accepted by `GET /activity` and `GET /activity/export` only |
| `start_time` | string | Filter after this time (RFC3339). A value that is not RFC3339 returns `400` |
| `end_time` | string | Filter before this time (RFC3339). A value that is not RFC3339 returns `400` |
| `limit` | integer | Max records (1-100, default: 50) |
| `offset` | integer | Pagination offset (default: 0) |

**Scope attribution (Profiles v3).** Every record written for an MCP or REST request carries the values in effect when the call ran: `profile`, `profile_source`, `client_id`, `client_name`, `token_name`, and `block_reason` for a blocked call. They are never rewritten, so reassigning a client later does not change history. Records with no request context (system events, configuration changes, concurrency-limiter rejections) are unattributed, and a `profile_change` record carries the new profile, the client id and the token name.

A non-administrator caller sees another token's `profile`, `profile_source`, `client_id` and `token_name` blanked, and its own `profile`, `client` and `token` filters evaluate that same view, so a filter cannot be used to learn what another token did.

The same `profile`, `client` and `token` filters (and the `agent` alias) apply to `GET /api/v1/activity/summary`, `GET /api/v1/activity/usage` and `GET /api/v1/activity/export`; `client_name` is rejected on `/activity/summary` and `/activity/usage` with `400`. Under a scope filter `/activity/usage` is computed from the matching records of the requested window (per-tool figures are window-bounded rather than lifetime, and the global tokens-saved headline is omitted). Export CSV appends `profile,profile_source,client_id,client_name,token_name,block_reason` after `parent_id`, then `duration_us`, then `transport_request_id` (blanked, like the identity columns, on another token's rows for a non-administrator).

**Duration.** `duration_ms` is the run time in whole milliseconds and is left out when it is 0. `duration_us` is the run time in microseconds. It is present only when the call was measured, and it can be 0. So a call that took under a millisecond has `duration_us` and no `duration_ms`. A row with neither was not measured: a call refused before it was sent (a blocking `policy_decision`, an `invalid_params` refusal, a sandbox sub-call the policy gate blocked), a call that failed before any request reached the upstream (cancelled while queued, server disconnected), a row that is not a call, or a fast call stored before `duration_us` existed. `tool_call`, `internal_tool_call`, `prompt_get`, `resource_read` and `skill_access` rows carry it; the same keys are on the SSE `activity.*` events, the work-session timeline rows and the export (an empty CSV cell means not measured).

**Response:**
```json
{
  "success": true,
  "data": {
    "activities": [
      {
        "id": "01JFXYZ123ABC",
        "type": "tool_call",
        "server_name": "github-server",
        "tool_name": "create_issue",
        "status": "success",
        "duration_ms": 245,
        "timestamp": "2025-01-15T10:30:00Z"
      }
    ],
    "total": 150,
    "limit": 50,
    "offset": 0
  }
}
```

#### GET /api/v1/activity/{id}

Get full activity record details including request arguments and response data.

#### GET /api/v1/activity/usage

Calls, errors, response sizes and latency per tool, with a timeline.

| Parameter | Type | Description |
|-----------|------|-------------|
| `window` | string | `24h` (default), `7d` or `all` |
| `basis` | string | What the per-tool figures count: `lifetime` (default) or `window` |
| `server`, `tool` | string | One server or one tool |
| `status` | string | Keep only tools that have a call with this status: `success`, `error`, `blocked`, `rejected`. The figures of a kept tool still cover all its calls |
| `top` | integer | Number of tools to list (default: 20). The rest are added up in `other` |
| `sort` | string | `resp_bytes` (default), `calls`, `error_rate` or `p95` |
| `profile`, `client`, `token` | string | Same as on the list endpoint |

**Lifetime or window.** By default `window` selects which tools are listed: those used within it. The figures of each tool cover its whole recorded history. With `basis=window` every figure covers only the calls made within the window, so a tool with 10 calls last week and 3 today shows 3 for `window=24h`. `server` and `tool` then also apply to the timeline and to `total_calls`. The tokens-saved figures are 0, because they cannot be worked out for a window.

`basis=window` adds these fields:

| Field | Description |
|-------|-------------|
| `basis` | `window` |
| `tools[].outcomes` | The tool's call attempts by how they ended: `success`, `upstream_error`, `proxy_error`, `client_error` (such as invalid arguments), `cancelled`, `unclassified` (failed, recorded without a cause), `blocked` (refused by a policy), `rejected` (over a concurrency limit). Each attempt is counted once. The fields add up to `calls` + `blocked` + `rejected` of the row |
| `tools[].latency_samples` | Calls with a measured run time. `p50_ms` and `p95_ms` use only these; with 0 samples they mean "not measured" |
| `window_stats.window_start`, `window_end` | The time covered. `window_start` is left out for `window=all` |
| `window_stats.coverage` | `complete`, `partial`, or `unknown` when it is not known what retention removed. A scoped token never gets `complete`, because what retention removed covers activity it may not see |
| `window_stats.coverage_reasons` | Why the figures are partial: `scan_limit` (more than 200,000 matching records), `time_limit` (the read took over 10 seconds), `retention` (old records of the window may have been removed) |
| `window_stats.covered_from` | With `scan_limit` or `time_limit`: the oldest record counted. The figures cover the time from here to `window_end` |
| `window_stats.records_matched` | Call records read: `tool_call`, `internal_tool_call` and `policy_decision` rows |
| `window_stats.tool_calls`, `latency_samples`, `outcomes` | Totals over all tools, the ones in `other` included |

`total_calls` also counts MCPProxy's own tools and refused attempts, so for an administrator it can be higher than `window_stats.tool_calls`. In a partial response the counts and sums are a lower bound: a missing call does not mean there was none. Rates, averages and percentiles describe only the calls that were read. After an upgrade from a version without `basis=window`, a window that starts before the upgrade is `partial`, because earlier removals were not tracked.

An agent token gets figures for the servers it can reach only, and no timeline.

#### GET /api/v1/activity/export

Export activity records for compliance and auditing.

**Query Parameters:**

| Parameter | Type | Description |
|-----------|------|-------------|
| `format` | string | Export format: `json` (JSON Lines) or `csv` |
| *(filters)* | | Same filters as list endpoint |

**Example:**
```bash
# Export as JSON Lines
curl -H "X-API-Key: $KEY" "http://127.0.0.1:8080/api/v1/activity/export?format=json"

# Export as CSV
curl -H "X-API-Key: $KEY" "http://127.0.0.1:8080/api/v1/activity/export?format=csv"
```

### Bulk Operations

#### POST /api/v1/servers/enable_all

Enable all servers.

#### POST /api/v1/servers/disable_all

Disable all servers.

#### POST /api/v1/servers/restart_all

Restart all servers.

#### POST /api/v1/servers/reconnect

Reconnect all servers.

## OpenAPI Specification

The complete OpenAPI 3.1 specification is available at:
- `/swagger/` - Interactive Swagger UI
- `/swagger/swagger.yaml` - Raw specification

See `oas/swagger.yaml` in the repository for the complete API reference.
