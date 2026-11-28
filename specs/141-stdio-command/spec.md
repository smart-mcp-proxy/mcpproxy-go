# Feature Specification: `mcpproxy stdio` — a stdio bridge to the running core

**Feature Branch**: `141-stdio-command`
**Created**: 2026-11-28
**Status**: Draft
**Input**: GitHub issue [#1958](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/1958) (felipecrs). MCPProxy relies on `mcp-remote` (Node.js, `npx -y mcp-remote <url>`) to connect stdio-only clients such as Claude Desktop. The issue asks for the MCPProxy CLI to do this itself, with a client entry like `{"command": "mcpproxy", "args": ["stdio", "--key", "mcp_cli_…"]}`.

**Related**: Spec 024/107 (credential kinds, `CredentialKindSocket`), Spec 031 (routing endpoints `/mcp/all|code|call`), Spec 042 (CLI client headers), Spec 108 (profiles `/mcp/p/<slug>`, client credentials `mcp_cli_`), Spec 125 PR-5 (single-server endpoint `/mcp/s/<server>`), Spec 132 (browser-login tokens `mcp_oat_`, audience-bound to `/mcp/oauth`), issue #1148 (stdio/socket identity).

Code references are to `origin/main` at `fc5f77dbd`.

## Context: what exists today, checked against `main`

- **There is already a stdio mode, but it is a second core.** `mcpproxy serve --listen ""` (or `:0`) runs the whole core with the native stdio MCP transport (`cmd/mcpproxy/main.go:153`, `:609-614`, `:879-887`; `internal/server/server.go:1506-1541`, `ServeStdio` with `stdioAuthContext`). It opens `config.db`, which the core locks, so it cannot run next to the tray-managed core (exit code 3, DB locked). It is meant for running mcpproxy *instead of* a desktop core, not for connecting a client *to* one. It stays as it is.
- **The Unix socket / named pipe serves the same mux as TCP.** The tray listener and the TCP listener are multiplexed into one `http.Server` (`internal/server/server.go:4113`, `:4135`), so `/mcp`, `/mcp/s/<server>`, `/mcp/p/<slug>`, `/mcp/all|code|call` and `/ready` all answer on `~/.mcpproxy/mcpproxy.sock` (Windows: `npipe:////./pipe/mcpproxy-<user>[-<hash>]`, `internal/socket/detect.go:14-63`). The socket stays plain HTTP when `tls.enabled` is on (`server.go:4095-4099`).
- **MCP authentication on the socket** (`internal/server/server.go:659-800`): with no token, a socket connection is the administrator with `CredentialKindSocket`, also under `require_mcp_auth`. A presented token is evaluated *first*: an agent token (`mcp_agt_`) or client credential (`mcp_cli_`) yields its own scoped context; the API key yields the administrator (`CredentialKindAPIKey`); an unrecognised token on the socket still falls back to the socket administrator. A `mcp_oat_` browser-login token is refused on every address other than `/mcp/oauth…` while that feature is live.
- **Daemon discovery for CLI commands** is `daemonEndpoint` (`cmd/mcpproxy/daemon_client.go:94-125`): explicit `MCPPROXY_TRAY_ENDPOINT` http(s) URL, then the socket (stat; probed under `--system`), then the config's `listen` address with the API key from `resolveAPIKey` (env `MCPPROXY_API_KEY[_FILE]` or the config). `socket.CreateDialer` (`internal/socket/dialer_unix.go`, `dialer_windows.go`) turns the endpoint into an HTTP dialer.
- **Client identity in activity rows** comes from the MCP `initialize` `clientInfo` (`internal/server/worksession_resolve.go:144`, `requestClientInfo`). `mcp-remote` rewrites it to `"<name> (via mcp-remote <version>)"`, which `internal/clientidentity/client_identity.go:131-138` strips back.
- **Connect wizard** writes the `npx -y mcp-remote <base>/mcp --header X-API-Key:<key>` bridge for Claude Desktop (`internal/connect/clients.go:89-95`, `:634-660`), and recognises such entries (`connect.go:1883-1898`).
- **Two protocol eras.** The pinned mcp-go (`v1.6.0`) speaks both the session-based protocol (`initialize` handshake, `Mcp-Session-Id`) and the stateless 2026-07-28 core (SEP-2575: no `initialize`, protocol version, client info and capabilities in every request's `_meta`, optional `server/discover`; on Streamable HTTP the `Mcp-Method`/`Mcp-Name` headers of SEP-2243 and no session header — `mcp-go/client/protocol.go:94-180`, `client/transport/streamable_http.go:966-974`). A stdio client may speak either; the bridge has to add the HTTP-only headers itself because they do not exist on stdio.
- **Config import self-reference** (`internal/configimport/self_reference.go:149-167`) skips client entries that point back at this instance by URL, including through `mcp-remote` args. An entry `mcpproxy stdio` carries no URL, so today it would be imported as a stdio upstream that bridges into the importing core itself.

## Scope

In scope: the `mcpproxy stdio` command (both editions), its connection, credential and endpoint selection, waiting and reconnection, stdout hygiene, shutdown, Windows, its docs, and the import self-reference guard for the new entry shape.

Out of scope (follow-up issues, filed when the implementation PR opens): the Connect wizard writing `mcpproxy stdio` for Claude Desktop instead of `mcp-remote` (and recognising such entries in status/disconnect/undo); a runtime loop guard when an operator adds `mcpproxy stdio` as an upstream of the same core by hand; browser-login (`mcp_oat_`) support in the bridge.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Connect Claude Desktop without Node.js (Priority: P1)

A developer runs the MCPProxy tray (which runs the core). They add `{"command": "/path/to/mcpproxy", "args": ["stdio"]}` to Claude Desktop's config. Claude Desktop starts the command, speaks MCP over stdin/stdout, and sees MCPProxy's tools exactly as an HTTP client of `/mcp` would. No Node.js, no API key in the client config.

**Why this priority**: This is the whole issue. It removes the Node.js dependency and the key from the client config for the most common setup.

**Independent Test**: Start a core, run `mcpproxy stdio` with a scripted MCP client on its stdin/stdout, perform `initialize`, `tools/list` and a `tools/call`; compare against the same calls made over HTTP to `/mcp`.

**Acceptance Scenarios**:

1. **Given** a running core with its socket enabled, **When** a client starts `mcpproxy stdio` and sends `initialize`, **Then** the bridge forwards it to `/mcp` over the socket and writes the core's response to stdout unchanged.
2. **Given** an initialised bridge, **When** the client sends `tools/list`, `tools/call`, `resources/*`, `prompts/*`, `ping` or any other request, **Then** each is forwarded and each response is written back with the client's original `id`.
3. **Given** the bridge connected over the socket with no key, **When** the core records the session, **Then** it is the administrator with credential kind `socket`, and the activity row names the client from its own `clientInfo` (e.g. `claude-ai`), not the bridge.
4. **Given** the core sends a notification (e.g. `notifications/tools/list_changed`) or a server→client request (sampling, elicitation, roots), **When** it arrives, **Then** the bridge writes it to stdout, and the client's response to a server request is returned to the core.

---

### User Story 2 - Scoped access with an agent token or client credential (Priority: P1)

A developer wants Claude Desktop to see only some servers. They mint an agent token or client credential and give it to the bridge: `"args": ["stdio", "--key-file", "~/.mcpproxy/claude.key"]` (or `--key`, or env `MCPPROXY_STDIO_KEY`). The core applies that credential's scope even though the connection comes in over the socket.

**Why this priority**: The issue's own example passes `--key mcp_cli_…`. Without it the socket would grant administrator access to every client that can start a process.

**Independent Test**: Mint a token limited to server A; bridge with it; `tools/list` and `retrieve_tools` show only A's tools; a call to B's tool is refused as it is over HTTP.

**Acceptance Scenarios**:

1. **Given** `--key mcp_agt_…` (or `mcp_cli_…`), **When** the bridge forwards requests over the socket, **Then** every request carries the credential and the core answers with that token's scope.
2. **Given** `--key` with the API key, **When** requests are forwarded, **Then** the core records credential kind `api_key`.
3. **Given** a revoked or expired agent token, **When** the client sends `initialize`, **Then** the client receives a JSON-RPC error carrying the core's refusal text, stderr carries one line naming the cause, and the bridge exits with code 1.
4. **Given** a key that starts with `mcp_oat_`, **When** the bridge starts, **Then** it refuses before connecting (browser-login tokens only work on `/mcp/oauth`), exit code 4.
5. **Given** both `--key` and `--key-file`, or a `--key-file` that cannot be read or is empty, **When** the bridge starts, **Then** it exits with code 4 and a stderr line that never contains the key.

---

### User Story 3 - Pick an endpoint: one server, a profile, a routing mode, or a URL (Priority: P2)

A developer wants a client connected to one upstream only, to a profile, or to a routing mode, or to a core on another address (a remote core, the server edition in Docker).

**Why this priority**: Every HTTP endpoint the core offers should be reachable through the bridge, otherwise users fall back to `mcp-remote` for these cases.

**Independent Test**: Run the bridge with each selector and confirm the core sees requests on the expected path.

**Acceptance Scenarios**:

1. **Given** `--server github`, **Then** the bridge talks to `/mcp/s/github` (name path-escaped).
2. **Given** `--profile work`, **Then** it talks to `/mcp/p/work`.
3. **Given** `--routing all|code|call`, **Then** it talks to `/mcp/all`, `/mcp/code` or `/mcp/call`.
4. **Given** `--url https://host:8443/mcp`, **Then** it talks to that URL over TCP, never the socket, and uses the system trust store for TLS.
5. **Given** two selectors among `--server`, `--profile`, `--routing`, or `--url` combined with any of them, **Then** the bridge exits with code 4 before connecting. (`--url` already names the path.)
6. **Given** an endpoint the core answers with 404 (unknown server or profile), **When** the client sends `initialize`, **Then** the client gets a JSON-RPC error with the core's text and the bridge exits 1.

---

### User Story 4 - The client starts before the core (Priority: P2)

Claude Desktop is set to start at login; so is the tray. Claude Desktop often wins the race.

**Why this priority**: Without waiting, the first launch after login fails every time and the user has to restart the client.

**Independent Test**: Start the bridge with no core; start the core 3 s later; the client's `initialize` succeeds.

**Acceptance Scenarios**:

1. **Given** no reachable core, **When** the bridge starts, **Then** it keeps reading stdin and retries the connection until a core answers its readiness check or `--wait` (default 15 s) runs out.
2. **Given** the wait runs out, **Then** any pending request receives a JSON-RPC error saying MCPProxy is not running and how to start it (open the MCPProxy app or run `mcpproxy serve`), stderr carries the same one line, and the bridge exits 1.
3. **Given** `--wait 0`, **Then** the bridge fails on the first unsuccessful attempt.
4. **Given** no core, **Then** the bridge never starts a core itself and never opens `config.db`.

---

### User Story 5 - The core restarts while the client is open (Priority: P2)

The core restarts (update, tray "Restart", crash). The client keeps its stdio session.

**Why this priority**: MCPProxy updates restart the core. Without recovery every update breaks every open client until the user restarts it.

**Independent Test**: Initialise, call a tool, restart the core, call again: the second call succeeds without the client re-initialising.

**Acceptance Scenarios**:

1. **Given** an initialised bridge on the session-based protocol whose core goes away, **When** the next request fails because the core is unreachable or does not know the session, **Then** the bridge waits (same `--wait` budget) for a core, opens a new session by replaying the client's original `initialize` and `notifications/initialized`, and sends the request again.
2. **Given** the request was already delivered when the connection broke (a response was lost mid-flight), **Then** the bridge does **not** resend it; the client gets a JSON-RPC error saying the connection was lost and the call may have run. Only requests the core provably did not receive are resent.
3. **Given** a successful re-handshake whose server advertised tool list changes, **Then** the bridge sends `notifications/tools/list_changed` to the client so it re-lists.
4. **Given** the new core negotiates a different protocol version than the first session, or refuses the replayed `initialize`, **Then** the bridge answers pending requests with an error, writes one stderr line, and exits 1 (the client must restart).

---

### User Story 6 - Clean output and clean exit (Priority: P1)

**Why this priority**: A single stray byte on stdout breaks the client's JSON-RPC parser; a bridge that lingers after the client quits leaves orphan sessions.

**Acceptance Scenarios**:

1. **Given** any run (success, error, debug log level), **Then** every byte on stdout belongs to a newline-terminated JSON-RPC message; logs, warnings, config diagnostics and errors go to stderr only.
2. **Given** stdin reaches EOF, **Then** the bridge lets in-flight requests finish for up to 2 s, ends the HTTP session (DELETE, best effort, ≤2 s), and exits 0.
3. **Given** SIGINT or SIGTERM (Windows: console close / Ctrl-C), **Then** the same orderly shutdown runs; a second signal exits at once.
4. **Given** a line that is not valid JSON, **Then** the client gets a JSON-RPC parse error (`-32700`, `id: null`) and the bridge continues. A JSON array (batch) gets `-32600` (MCP no longer supports batches).

### Edge Cases

- **Socket disabled or unbindable** (`enable_socket: false`, macOS path-length limit, packaged Linux service under another uid): the bridge falls back to the config's `listen` address with the API key, exactly as other CLI commands do; with no key available and `require_mcp_auth` off it connects anonymously (the core treats that as the anonymous administrator, as for any keyless HTTP client); with `require_mcp_auth` on the core's 401 is reported as in Story 2.3.
- **`--key` over the socket that the core does not recognise**: the core falls back to socket trust (administrator). The bridge cannot tell and does not try; documented.
- **`--data-dir` / `--config` / `MCPPROXY_TRAY_ENDPOINT`**: select which core, as for every CLI command.
- **Windows**: named pipe via the same dialer; stdin may use `\r\n`, which is accepted; stdout uses `\n`.
- **Large messages**: a single stdin message up to 32 MiB is accepted; a longer line ends the bridge with a stderr line (its `id` cannot be read reliably).
- **Concurrent requests**: requests are forwarded concurrently; responses may reach stdout in any order; each message is written whole (never interleaved).
- **Cancellation**: `notifications/cancelled` is forwarded like any notification.
- **The client sends a response to a server request after that request timed out**: dropped with a debug log.
- **Self-import**: `mcpproxy upstream import` of a client config containing `mcpproxy stdio` (any path whose basename is `mcpproxy`/`mcpproxy.exe`, or this executable, with first argument `stdio`) treats it as a self-reference and skips it, as it does `mcp-remote` entries pointing here.
- **Server edition**: the command exists in both editions; the server edition core runs in Docker without a host socket, so users pass `--url`.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `mcpproxy stdio` MUST bridge newline-delimited JSON-RPC on stdin/stdout to the core's Streamable HTTP MCP endpoint, in both directions, without changing message content (requests, responses, notifications, server→client requests and their responses).
- **FR-002**: The bridge MUST NOT start a core, open `config.db`, or take any lock the core holds. It reads the config only to find the endpoint and key.
- **FR-003**: Connection order MUST be: `--url` if given; else an http(s) `MCPPROXY_TRAY_ENDPOINT`; else the socket/named pipe from the data dir (`socket.DetectSocketPath`); else the config's `listen` address. This is the CLI's existing `daemonEndpoint` order.
- **FR-004**: Credential sources: `--key <value>`, `--key-file <path>` (trailing whitespace trimmed, `~` expanded), env `MCPPROXY_STDIO_KEY`. Flags win over the env; `--key` with `--key-file` is an error (exit 4). When none is given and the bridge uses TCP, it uses the API key resolved as other CLI commands do (`resolveAPIKey`); over the socket it sends no key.
- **FR-005**: The credential MUST be sent as the `X-API-Key` header on every request, never in the URL. A `mcp_oat_` value MUST be refused at startup (exit 4). Error output MUST never contain the credential.
- **FR-006**: Endpoint selectors `--server <name>` → `/mcp/s/<escaped name>`, `--profile <slug>` → `/mcp/p/<escaped slug>`, `--routing all|code|call` → `/mcp/<mode>`, default `/mcp`. At most one selector; `--url` excludes all of them (exit 4).
- **FR-007**: Before the first forwarded request, and after a lost connection, the bridge MUST wait for a core answering its readiness endpoint for at most `--wait` (default 15 s, `0` = no wait), retrying with capped backoff (≤1 s between attempts). Stdin is read meanwhile; requests are held, not dropped.
- **FR-008**: When the wait runs out, every held or new request MUST get a JSON-RPC error whose message says MCPProxy is not running and names how to start it; stderr MUST carry the same single line; exit code 1.
- **FR-009**: The bridge MUST keep the client's `initialize` request and `notifications/initialized`. When the core reports the session unknown or the connection is refused before a request is delivered, it MUST open a new session by replaying them, discard the replayed `initialize` response (after checking its protocol version equals the first one), and resend only requests not yet delivered. A request whose delivery is uncertain MUST get a JSON-RPC error (`-32603`, "connection to MCPProxy lost; the request may have been processed") and MUST NOT be resent.
- **FR-009a**: The bridge MUST support both protocol eras. Session-based: it keeps the session id the core returns to `initialize`, sends it and the negotiated `MCP-Protocol-Version` on every later request, and opens the standalone server-to-client stream after `notifications/initialized`. Stateless (2026-07-28 and later, recognised by the protocol version in a request's `_meta`): it sends no session id, sets `MCP-Protocol-Version` from that request's `_meta`, adds the `Mcp-Method`/`Mcp-Name` headers, and mirrors `x-mcp-header` tool parameters into `Mcp-Param-*` headers using tool definitions it saw in `tools/list` results. In the stateless era there is nothing to replay; FR-009's resend rule still applies.
- **FR-010**: After a successful re-handshake, if the server's `initialize` result advertised `tools.listChanged`, the bridge MUST send `notifications/tools/list_changed` to the client.
- **FR-011**: The client's `initialize` `clientInfo` MUST reach the core unchanged. The bridge MAY identify itself in `User-Agent` (`mcpproxy-stdio/<version>`) for logs; it MUST NOT set `X-MCPProxy-Client`, so the core attributes the session to the client, not to the CLI.
- **FR-012**: stdout MUST carry only JSON-RPC messages, one per line, each written atomically. All logging goes to stderr; default level `warn`; `--log-level` raises it. No banner, prompt or diagnostic goes to stdout.
- **FR-013**: An HTTP 401/403/404 on `initialize` MUST be returned to the client as a JSON-RPC error carrying the core's message, followed by exit 1. The same status on a later request is returned as an error for that request only.
- **FR-014**: Invalid JSON input → `-32700` with `id: null`; a batch array → `-32600`; a message over 32 MiB → stderr line and exit 1.
- **FR-015**: Shutdown on stdin EOF, SIGINT or SIGTERM: stop reading, allow in-flight requests up to 2 s, end the session (DELETE, ≤2 s), exit 0. A second signal exits immediately (code 130 for SIGINT, 143 for SIGTERM).
- **FR-016**: The command MUST build and work on macOS, Linux and Windows (named pipe), in the personal and server editions.
- **FR-017**: `configimport`'s self-reference matcher MUST recognise a stdio entry whose command is this executable or has basename `mcpproxy`/`mcpproxy.exe` and whose first argument is `stdio`, and skip it like any other self-reference.
- **FR-018**: Docs: a page under `docs/` (CLI reference + Claude Desktop setup) explaining the command, flags, auth on socket vs TCP, the difference from `serve --listen ""`, and the security note that over the socket any local process of the same user that can run the bridge gets administrator access unless a scoped key is given. `docs/setup.md`'s Claude Desktop section MUST show `mcpproxy stdio` as the first option, keeping `mcp-remote` as an alternative.
- **FR-019**: `--help` and `--help-json` MUST describe every flag; exit codes: 0 normal end, 1 core unreachable / refused / lost beyond recovery, 4 invalid flags or credential source.

### Key Entities

- **Bridge session**: the protocol era, the client's cached `initialize` + `initialized`, the negotiated protocol version, the current HTTP session id, the endpoint and credential, and the set of in-flight client requests with their delivery state (`held`, `sending`, `delivered`).
- **Endpoint**: transport (socket/pipe or TCP URL), MCP path, optional credential.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Claude Desktop (or a scripted MCP client) connected through `mcpproxy stdio` lists and calls tools with results identical to the same calls over HTTP `/mcp`, with no Node.js installed.
- **SC-002**: With the client started up to 10 s before the core, the client's first `initialize` succeeds in 100% of runs under the default wait.
- **SC-003**: After a core restart, the next tool call succeeds without the client re-initialising in 100% of runs where the core is back within the wait.
- **SC-004**: In every tested run (success, auth failure, no core, debug logging), 100% of stdout lines parse as JSON-RPC messages.
- **SC-005**: Closing stdin ends the process within 5 s in 100% of runs.
- **SC-006**: A scoped credential given to the bridge yields exactly the tool set the same credential yields over HTTP.

## Assumptions

1. The bridge speaks Streamable HTTP only (the core's `/mcp` transport); the legacy SSE transport is not needed.
2. "Delivered" means the request body was fully written and the core began a response, or the transport cannot rule out that it was received. Connection-refused and "unknown session" (404 for a session id) are the two cases proven undelivered; everything else is uncertain (FR-009). This never replays a `tools/call` that may have run.
3. The default wait of 15 s is long enough for a tray-launched core to come up at login and short enough to fail within a client's own startup timeout (Claude Desktop waits longer than that for `initialize`).
4. An unrecognised `--key` over the socket is administrator by the core's existing rule (`server.go:784-789`); changing that rule is out of scope.
5. `MCPPROXY_STDIO_KEY` is a new environment variable read only by this command.
