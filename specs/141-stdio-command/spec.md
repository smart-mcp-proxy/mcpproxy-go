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
- **Two protocol eras.** The pinned mcp-go (`v1.6.0`) speaks both the session-based protocol (`initialize` handshake, `Mcp-Session-Id`) and the stateless 2026-07-28 core (SEP-2575: no `initialize`, protocol version, client info and capabilities in every request's `_meta`, optional `server/discover`; on Streamable HTTP the `Mcp-Method`/`Mcp-Name` headers of SEP-2243 and no session header — `mcp-go/client/protocol.go:94-180`, `client/transport/streamable_http.go:966-974`). The mcpproxy core's client-facing endpoints are pinned to the session-based versions (`internal/server/server.go:3496-3549`, Spec 058 FR-028) because session-keyed behaviour (profile selection) needs a session; a modern client's `server/discover` probe is answered with `-32601` so it falls back to `initialize` (`internal/server/era_discover_guard.go:21-33`). The probe carries the modern `MCP-Protocol-Version` header, which only exists on HTTP, so the bridge has to add it.
- **Session state.** The core keeps per-session state that a new session does not have: the profile chosen with the `set_profile` tool (`internal/server/profile_resolver_v3.go:129`, `session_store.go:880-892`), the log level and resource subscriptions.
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
6. **Given** a credential that is neither `mcp_agt_…` / `mcp_cli_…` nor this instance's API key (a typo), **When** the bridge starts against the local core, **Then** it refuses with exit 4 instead of connecting — the core would otherwise treat it as the administrator (FR-005a).

---

### User Story 3 - Pick an endpoint: one server, a profile, a routing mode, or a URL (Priority: P2)

A developer wants a client connected to one upstream only, to a profile, or to a routing mode, or to a core on another address (a remote core, the server edition in Docker).

**Why this priority**: Every HTTP endpoint the core offers should be reachable through the bridge, otherwise users fall back to `mcp-remote` for these cases.

**Independent Test**: Run the bridge with each selector and confirm the core sees requests on the expected path.

**Acceptance Scenarios**:

1. **Given** `--server github`, **Then** the bridge talks to `/mcp/s/github` (name path-escaped).
2. **Given** `--profile work`, **Then** it talks to `/mcp/p/work`.
3. **Given** `--routing all|code|call`, **Then** it talks to `/mcp/all`, `/mcp/code` or `/mcp/call`.
4. **Given** `--url https://host:8443/mcp`, **Then** it talks to that URL over TCP, never the socket, uses the system trust store for TLS, follows no redirect, and sends only a credential given to the bridge (never the local API key).
5. **Given** two selectors among `--server`, `--profile`, `--routing`, or `--url` combined with any of them, **Then** the bridge exits with code 4 before connecting. (`--url` already names the path.)
6. **Given** an endpoint the core answers with 404 (unknown server or profile), **When** the client sends `initialize`, **Then** the client gets a JSON-RPC error with the core's text and the bridge exits 1.

---

### User Story 4 - The client starts before the core (Priority: P2)

Claude Desktop is set to start at login; so is the tray. Claude Desktop often wins the race.

**Why this priority**: Without waiting, the first launch after login fails every time and the user has to restart the client.

**Independent Test**: Start the bridge with no core; start the core 3 s later; the client's `initialize` succeeds.

**Acceptance Scenarios**:

1. **Given** no reachable core, **When** the bridge starts, **Then** it keeps reading stdin and retries the connection until a core is ready (FR-007) or `--wait` (default 15 s) runs out.
2. **Given** the wait runs out, **Then** any pending request receives a JSON-RPC error saying MCPProxy is not running and how to start it (open the MCPProxy app or run `mcpproxy serve`), stderr carries the same one line, and the bridge exits 1.
3. **Given** `--wait 0`, **Then** the bridge makes exactly one attempt (bounded at 2 s): a running core is used, an absent one fails at once.
4. **Given** no core, **Then** the bridge never starts a core itself and never opens `config.db`.

---

### User Story 5 - The core restarts while the client is open (Priority: P2)

The core restarts (update, tray "Restart", crash). The client keeps its stdio session.

**Why this priority**: MCPProxy updates restart the core. Without recovery every update breaks every open client until the user restarts it.

**Independent Test**: Initialise, call a tool, restart the core, call again: the second call succeeds without the client re-initialising.

**Acceptance Scenarios**:

1. **Given** an initialised bridge whose core goes away, **When** a message cannot be delivered (connection refused, or a local core answers 404 before dispatching it), **Then** the bridge waits (same `--wait` budget) for a core, opens a new session by replaying the client's original `initialize` and `notifications/initialized` and the session state the client set (FR-009b), and only then sends the held message.
2. **Given** a request whose delivery is uncertain (the connection broke after the request was written, or the response stream ended before its response), **Then** the bridge does **not** resend it; the client gets a JSON-RPC error saying the connection was lost and the request may have been processed.
3. **Given** a successful re-handshake whose server advertised tool list changes, **Then** the bridge sends `notifications/tools/list_changed` to the client so it re-lists.
4. **Given** the new core negotiates a different protocol version or advertises different capabilities than the first session, refuses the replayed `initialize` or a replayed session-state request, **Then** held requests get an error, stderr carries one line, and the bridge exits 1 (the client must restart).
5. **Given** the endpoint itself went away (the core answers the replayed `initialize` with 404 — the server or profile no longer exists or is out of the credential's reach), **Then** the held request gets the core's 404 text and the bridge exits 1; the request is never sent again.

---

### User Story 6 - Clean output and clean exit (Priority: P1)

**Why this priority**: A single stray byte on stdout breaks the client's JSON-RPC parser; a bridge that lingers after the client quits leaves orphan sessions.

**Acceptance Scenarios**:

1. **Given** any run (success, error, debug log level), **Then** every byte on stdout belongs to a JSON-RPC message, each newline-terminated except possibly the last of a forced shutdown (FR-012); logs, warnings, config diagnostics and errors go to stderr only.
2. **Given** stdin reaches EOF, **Then** the bridge lets in-flight requests finish for up to 2 s, ends the HTTP session (DELETE, best effort, ≤2 s), and exits 0 — within 5 s in total, also when the client has stopped reading stdout.
3. **Given** SIGINT or SIGTERM (Windows: Ctrl-C / Ctrl-Break), **Then** the same orderly shutdown runs; a second signal exits at once. Closing a Windows console window is best effort: the console host may end the process before the shutdown finishes.
4. **Given** a line that is not valid JSON, **Then** the client gets a JSON-RPC parse error (`-32700`, `id: null`) and the bridge continues. A JSON array (batch) gets `-32600` (MCP no longer supports batches).

### Edge Cases

- **Socket disabled or unbindable** (`enable_socket: false`, macOS path-length limit, packaged Linux service under another uid, stale socket file left by a crashed core): the socket candidate fails its readiness probe and the bridge tries the config's `listen` address (FR-003).
- **A mistyped credential**: never silently becomes administrator (FR-005a).
- **`--data-dir` / `--config` / `MCPPROXY_TRAY_ENDPOINT`**: select which core, as for every CLI command.
- **Windows**: named pipe via the same dialer; stdin may use `\r\n`, which is accepted; stdout uses `\n`.
- **Large messages**: a single stdin message up to 32 MiB is accepted; a longer line ends the bridge with a stderr line (its `id` cannot be read reliably).
- **Concurrent requests**: requests are forwarded concurrently; responses may reach stdout in any order; each message is written whole (never interleaved).
- **Cancellation**: `notifications/cancelled` is forwarded like any notification, except for a request the bridge still holds (discarded unsent) or one sent to an earlier session (dropped) — FR-009.
- **Ordering at start**: a request that follows `notifications/initialized` on stdin never reaches the core before it (FR-009a).
- **Reverse proxy 404**: from a `--url` target a 404 is never taken as "not delivered"; the request gets the uncertain error (FR-009).
- **An upstream tool named `set_profile`** on `/mcp/s/<server>`: called once, never replayed (FR-009b).
- **Key rotated while a bridge runs**: the next reconnect re-checks the credential and exits 4 on a mismatch (FR-005a).
- **A client response to a server request of an earlier session** (the core restarted in between): dropped with a debug log, never posted to the new session — the bridge-unique ids of FR-001 tell the two apart even when the new core reuses the id.
- **A modern-first client** (protocol 2026-07-28): its `server/discover` probe reaches the core, whose client-facing endpoints are pinned to the session-based versions (`internal/server/server.go:3496-3549`) and answer the probe with JSON-RPC `-32601` (`internal/server/era_discover_guard.go:21-33`); the client falls back to `initialize`, and the bridge relays both unchanged and sends the probe with the modern `MCP-Protocol-Version` header that makes the guard answer (FR-009a).
- **Self-import**: see FR-017.
- **Server edition**: the command exists in both editions; the server edition core runs in Docker without a host socket, so users pass `--url`.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `mcpproxy stdio` MUST bridge newline-delimited JSON-RPC on stdin/stdout to the core's Streamable HTTP MCP endpoint, in both directions, without changing message content (requests, responses, notifications, server→client requests and their responses). One exception to unchanged content: a server→client request is written to the client under a bridge-unique id (`mcpproxy-stdio-s<generation>-<n>`), and the client's response is posted back under the core's original id, only while that generation is current (else dropped, debug log). A replacement core that reuses an id therefore never receives a reply meant for the earlier session.
- **FR-002**: The bridge MUST NOT start a core, open `config.db`, or take any lock the core holds. It reads the config only to find the endpoint and the API key.
- **FR-003**: Discovery. With `--url`, that URL is the only candidate. Otherwise: an http(s) `MCPPROXY_TRAY_ENDPOINT` is the only candidate (as in `daemonEndpoint`); else the candidates, tried in this order on every connection attempt, are (a) the socket / named pipe of the data dir (`socket.DetectSocketPath`), used only if it answers the readiness probe (a stale socket file is skipped), then (b) the config's `listen` address, as `https://` when `tls.enabled` is set, else `http://`, with wildcard hosts mapped to loopback (`tcpFallbackEndpoint`). Unlike `daemonEndpoint`, (b) is tried also without an API key, because `/mcp` serves keyless clients when `require_mcp_auth` is off. TLS uses the system trust store; a local core with a self-signed certificate is reached over the socket, or after `mcpproxy trust-cert`. A *local target* is the socket / named pipe, or a TCP candidate whose host is loopback (`localhost`, `127.0.0.0/8`, `::1`); every other target — `--url`, or an `MCPPROXY_TRAY_ENDPOINT` / `listen` address with another host — is *non-local* and is treated like `--url`: no implicit key, no FR-005a check, no 404 resend (FR-009), no session-state replay of `set_profile` (FR-009b). The transport rule of FR-005b applies to every TCP candidate: a plain-`http` non-local candidate with a credential is refused — exit 4 when it is the only candidate, otherwise skipped with a stderr warning.
- **FR-004**: Credential sources: `--key <value>`, `--key-file <path>` (surrounding whitespace trimmed, `~` expanded), env `MCPPROXY_STDIO_KEY`. Flags win over the env; `--key` with `--key-file` is an error (exit 4). An empty `--key-file` is an error (exit 4); an empty `--key` or env value means "no credential". Without a credential, the bridge sends none over the socket, and on local TCP targets (FR-003) sends the API key other CLI commands use (`resolveAPIKey`), re-read on every connection attempt so a rotated key is picked up. An implicit key is never sent to a non-local target.
- **FR-005**: The credential MUST be sent only as the `X-API-Key` header, never in the URL. A `mcp_oat_` value MUST be refused at startup (exit 4). Output MUST never contain the credential, and redaction takes precedence over relaying unchanged (FR-001, FR-013): any occurrence of it in what the bridge writes from a core answer — refusal text, a relayed JSON-RPC error (every string in its decoded `error`), stderr logs — is replaced with `<redacted>`.
- **FR-005a** (fail closed): The core rejects an invalid `mcp_agt_` / `mcp_cli_` credential (401), but treats an unrecognised value as the socket administrator, or on TCP with `require_mcp_auth` off as the anonymous administrator (`internal/server/server.go:720-800`). So a credential without one of those prefixes MUST equal this instance's API key (from the loaded config / `resolveAPIKey`) when the target is local, else the bridge refuses to start (exit 4, "not an agent token, client credential or this MCPProxy's API key"). The check is repeated against the config re-read before every connection attempt, so a long-lived bridge whose key was rotated away exits 4 instead of reconnecting as the socket administrator. For a non-local target the bridge cannot know the API key; an unprefixed credential is sent as given, and the docs state that a remote core fails closed on a wrong API key only with `require_mcp_auth` on.
- **FR-005b** (URL hygiene): `--url` and an `MCPPROXY_TRAY_ENDPOINT` MUST be `http` or `https` with a host; userinfo or an `apikey` query parameter is refused (exit 4). A credential — explicit or implicit — is sent over plain `http` only to a loopback host (FR-003 for discovered candidates). Redirects are never followed: a 3xx answer is a refusal (FR-013).
- **FR-006**: Endpoint selectors `--server <name>` → `/mcp/s/<escaped name>`, `--profile <slug>` → `/mcp/p/<escaped slug>`, `--routing all|code|call` → `/mcp/<mode>`, default `/mcp`. At most one selector; `--url` excludes all of them (exit 4).
- **FR-007**: Before the first forwarded message, and after a lost connection, the bridge MUST wait for a core for at most `--wait` (default 15 s, `0` = one attempt), retrying with capped backoff (≤1 s between attempts). Each attempt has its own 2 s timeout, also at `--wait 0` (exactly one attempt); the budget only decides whether another attempt starts. A local target is ready when `GET /ready` answers 200 (the core answers 503 while starting; any other answer is not ready). A non-local target has no readiness probe — a reverse proxy may publish only the MCP path — so it is ready once a connection is accepted. The wait budget covers finding a ready target only. The handshake that follows — the client's first `initialize` and every replay step (FR-009b) — is bounded by a 10 s handshake timeout per exchange; on timeout the client's `initialize` gets the FR-009 *uncertain* error and the bridge exits 1, and a replay timeout exits 1. Ordinary requests and streams have no bridge timeout (a tool call may run for minutes). A timeout after a request was written never makes it eligible for resending. Stdin is read meanwhile; messages are held, in order, not dropped.
- **FR-008**: When the wait runs out, every held request MUST get a JSON-RPC error whose message says MCPProxy is not running and names how to start it; the bridge stops reading stdin, writes the same single line to stderr and exits 1.
- **FR-009**: Delivery. A message is *undelivered* when the connection could not be established, or when a local target answered 404: every 404 the core's MCP path answers is a refusal before dispatch (unknown or ended session, unknown or out-of-reach server, unknown profile). A 404 from a non-local target proves nothing — a reverse proxy may answer 404 after the backend ran the request — so it makes the request *uncertain*, and the bridge drops that session so the next message re-opens one. An undelivered message on a session MUST trigger one re-open of the session (FR-009b) and is then sent once more; if the re-opened session is refused, the message gets the core's error and the bridge exits 1 (Story 5.5). Every other failure after the request was written — including a response stream that ends before the matching response — makes a request *uncertain*: it MUST get `-32603` "Connection to MCPProxy lost; the request may have been processed." and MUST NOT be sent again. A request is complete only when its matching response arrived. A `notifications/cancelled` for a request the bridge still holds is applied by the bridge — the request is discarded unsent, the notification is not forwarded; one for a request sent on an earlier generation is dropped.
- **FR-009a**: Protocol eras. Session-based (what the mcpproxy core serves today): the bridge keeps the session id the core returns to `initialize`, sends it and the negotiated `MCP-Protocol-Version` on every later request, and releases the client's other messages, and opens the standalone server-to-client stream, only after the core accepted `notifications/initialized` (messages arriving earlier are held in order). When that stream drops while the session is valid, it is reopened with `Last-Event-ID` set to the last event id received on it, if any, so a target with resumable streams replays what was missed; without event ids, server messages sent while the stream was down may be lost (documented). A POST response stream that ends early is not resumed: its request is uncertain (FR-009). Stateless (2026-07-28 and later, recognised by the protocol version in a request's `_meta`), for a target that serves it and for the `server/discover` probe of a modern-first client: no session id, `MCP-Protocol-Version` from that request's `_meta`, the `Mcp-Method`/`Mcp-Name` headers, and `x-mcp-header` parameters mirrored into `Mcp-Param-*` from tool definitions seen in `tools/list` results. There is no session to re-open in the stateless era; FR-009's rule for uncertain requests still applies.
- **FR-009b**: Re-opening a session replays, in order: the client's `initialize` (its response consumed by the bridge, never written to stdout; protocol version and `capabilities` MUST equal the first session's, ignoring `serverInfo`), `notifications/initialized`, then the session state the client established and the core keeps per session: the last successful `logging/setLevel`, every `resources/subscribe` not later unsubscribed, and the last successful `tools/call` of `set_profile` (mcpproxy's session profile selection) — recorded only on a local target's `/mcp`, `/mcp/p/<slug>`, `/mcp/code` and `/mcp/call`, where the core registers that tool itself; never on `/mcp/s/<server>` or `/mcp/all`, which publish upstream tool names, and never on a non-local target. Any replay that is refused or answered with an error ends the bridge (Story 5.4). Held messages are released only after the replay finished.
- **FR-010**: After a successful re-open, if the server's `initialize` result advertised `tools.listChanged`, the bridge MUST send `notifications/tools/list_changed` to the client.
- **FR-011**: The client's `initialize` `clientInfo` MUST reach the core unchanged. The bridge identifies itself in `User-Agent` (`mcpproxy-stdio/<version>`) for logs; it MUST NOT set `X-MCPProxy-Client`, so the core attributes the session to the client, not to the CLI.
- **FR-012**: stdout MUST carry only JSON-RPC messages, one per line, never interleaved. Every message the bridge finishes writing ends with `\n`; the one exception is the last message of a forced shutdown (FR-015) or a broken stdout, which may be cut off when the client stopped reading part-way through it. All logging goes to stderr; default level `warn`; `--log-level` changes it. No banner, prompt or diagnostic goes to stdout.
- **FR-013**: A non-2xx answer whose body is a JSON-RPC response to the message is relayed unchanged except for redaction (FR-005). Any other non-2xx answer (or a 3xx) to a request becomes a JSON-RPC error `-32603` "MCPProxy refused the request (HTTP <status>): <core text>" (text trimmed to 1 KiB, credential redacted). On `initialize` this is followed by exit 1; on a later request only that request fails (except FR-009's 404 rules: from a local target a 404 is undelivered and re-opens the session; if the re-opened session is refused the bridge exits 1). A refused notification or response is logged.
- **FR-014**: Invalid JSON input → `-32700` with `id: null`; a batch array → `-32600`; a message over 32 MiB → stderr line and exit 1.
- **FR-015**: Shutdown on stdin EOF, SIGINT or SIGTERM: stop reading, allow in-flight requests up to 2 s, end the session (DELETE, ≤2 s), exit 0. The whole shutdown, including writing pending output to a client that no longer reads, is bounded to 5 s; output that cannot be written by then is dropped, and a message the client stopped reading part-way through stays truncated (FR-012). A second signal exits immediately (130 after SIGINT, 143 after SIGTERM).
- **FR-016**: The command MUST build and work on macOS, Linux and Windows (named pipe), in the personal and server editions. Windows console close is best effort (Story 6.3).
- **FR-017**: `configimport`'s self-reference matcher MUST skip a stdio entry whose command is this executable or has file name `mcpproxy` / `mcpproxy.exe` (any case, either path separator) and whose first argument is `stdio`: without `--url` it is skipped (it reaches the local core); with `--url <u>` or `--url=<u>` it is skipped only if `<u>` matches this instance, like any other URL. The matcher's existing rule holds: with no listen address known it matches nothing.
- **FR-018**: Docs: a page under `docs/` (CLI reference + Claude Desktop setup) explaining the command, flags, discovery, auth on socket vs TCP, fail-closed credentials and the `--url` caveat (FR-005a), waiting and restarts, exit codes, the difference from `serve --listen ""`, and the security note that over the socket any process of the same OS user that can run the bridge gets administrator access unless a scoped credential is given. `docs/setup.md`'s Claude Desktop section MUST show `mcpproxy stdio` as the first option, keeping `mcp-remote` as an alternative.
- **FR-019**: `--help` and `--help-json` MUST describe every flag; exit codes: 0 normal end, 1 core unreachable / refused / lost beyond recovery, 4 invalid flags or credential, 130/143 second signal.

### Key Entities

- **Bridge session**: the protocol era, the client's cached `initialize` + `initialized`, the replayable session state (FR-009b), the negotiated protocol version and capabilities, the current HTTP session id and its generation, the endpoint and credential, and the in-flight client requests with their delivery state (`held`, `sent`, `complete`).
- **Endpoint**: transport (socket/pipe or TCP URL), MCP path, optional credential, whether it is local (readiness probe, implicit key) or a `--url` target.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Claude Desktop (or a scripted MCP client) connected through `mcpproxy stdio` lists and calls tools with results identical to the same calls over HTTP `/mcp`, with no Node.js installed.
- **SC-002**: With the client started up to 10 s before the core, the client's first `initialize` succeeds in 100% of runs under the default wait.
- **SC-003**: After a core restart that keeps the same protocol version and capabilities, the next request that was not delivered to the old core succeeds without the client re-initialising, with the same session profile, in 100% of runs where the core is back within the wait.
- **SC-004**: In every tested run (success, auth failure, no core, debug logging), 100% of stdout lines parse as JSON-RPC messages.
- **SC-005**: Closing stdin ends the process within 5 s in 100% of runs, also when stdout is no longer read.
- **SC-006**: A scoped credential given to the bridge yields exactly the tool set the same credential yields over HTTP; a mistyped credential never yields administrator access.

## Assumptions

1. The bridge speaks Streamable HTTP only (the core's `/mcp` transport); the legacy SSE transport is not needed.
2. Every 404 the core returns on an MCP path is produced before the message is dispatched (session guard, single-server and profile admission, mcp-go's session check), so resending after a 404 never runs a request twice (FR-009).
3. The default wait of 15 s is long enough for a tray-launched core to come up at login and for a restart, and short enough to fail within a client's own startup timeout.
4. Changing the core's rule that an unrecognised token on the socket is the administrator is out of scope; FR-005a makes the bridge fail closed on its own side.
5. `MCPPROXY_STDIO_KEY` is a new environment variable read only by this command.
