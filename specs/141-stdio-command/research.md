# Research: `mcpproxy stdio`

## R1 — Relay on raw HTTP, not the mcp-go client transport

**Decision**: Implement a small Streamable HTTP relay in `internal/stdiobridge` using `net/http`, reusing only mcp-go's `mcp` helpers for protocol-era detection and SEP-2243 headers.

**Rationale** (checked in `mcp-go@v1.6.0/client/transport/streamable_http.go`):
- `SendRequest` turns a 404 on `initialize` into `ErrLegacySSEServer` (`:787-791`) and `sendHTTP` closes the 404 body (`:1027-1034`). FR-013 needs the core's text (e.g. unknown server on `/mcp/s/<name>`) in the client's error.
- Server→client requests reach a synchronous `RequestHandler` (`interface.go:39`) that returns a `*JSONRPCResponse`; a relay would need to forward the request to stdout and block on a matching client response — a second id-matching layer for no gain. A raw relay forwards server requests verbatim and POSTs the client's response like any other message.
- A failed `SendRequest` is a wrapped error; it does not say whether the body reached the server. FR-009's no-duplicate rule needs that.
- The relay must pass through methods the bridge does not know (skills, future methods) without typed decoding.

**Alternatives**: mcp-go `client.Client` (re-implements the session, would rewrite `clientInfo` — violates FR-011); spawning `mcp-remote` (the dependency the issue removes).

## R2 — What "delivered" means

**Decision**: Undelivered = the connection could not be established, or HTTP 404 from a local target (the socket or a loopback `listen`, where the answering handler is the core's own). Everything else after the request was written — including any 404 from a `--url` or other non-local target — = uncertain.

**Rationale**: A dial error means no connection existed. Every 404 the core returns on an MCP path is produced before dispatch: mcp-go's session check ("Invalid session ID" / "Session terminated"), the single-server endpoint's admission (`internal/server/server.go:6050-6103`) and profile admission (`server.go:3194-3266`). A 404 therefore cannot run a request twice, but it does not say *why* — an expired session and a vanished server look the same — so the bridge re-opens the session once: if the core accepts the replayed `initialize`, the message is sent on the new session; if it refuses (404 again), the endpoint is gone and the bridge reports it and exits. A reset after the body was written, or a response stream that ends before the matching response, cannot be told apart from a crash mid-call; resending a `tools/call` could repeat a write, so those get `-32603` "may have been processed". Behind `--url` the bridge cannot know which program answered: a reverse proxy or gateway may answer 404 after its backend executed the request, so a non-local 404 is treated as uncertain; the session is still dropped so the next message re-opens one (re-opening replays only `initialize`, `notifications/initialized`, `logging/setLevel` and subscriptions there, never `set_profile`).

## R2a — Session state on re-open

**Decision**: Replay the last successful `logging/setLevel`, live `resources/subscribe`s and the last successful `set_profile` call; require equal protocol version and `capabilities`.

**Rationale**: The core keys the session profile to the MCP session (`internal/server/profile_resolver_v3.go:129`, `session_store.go:880-892`); a new session starts on the default profile, so a held `tools/call` could run with a different tool set. These three are the per-session state a client sets through MCP; replaying them restores what the client chose. `set_profile` is recorded only where the core registers it itself (a local target's `/mcp`, `/mcp/p/<slug>`, `/mcp/code`, `/mcp/call` — `internal/server/mcp.go:1715`, `mcp_routing.go:1052,1128`): `/mcp/s/<server>` publishes the upstream's own tool names (`server.go:3662-3666`), and behind `--url` the bridge cannot know what a tool of that name does, so replaying it there could repeat an upstream side effect. A core with different capabilities (after an update) cannot be made equivalent by the bridge, so the client must restart.

## R2b — Fail closed on credentials

**Decision**: Refuse an unprefixed credential that is not this instance's API key (local targets).

**Rationale**: The core validates `mcp_agt_` / `mcp_cli_` credentials and refuses invalid ones, but an unrecognised value on the socket is the socket administrator and on TCP with `require_mcp_auth` off the anonymous administrator (`internal/server/server.go:720-800`, issue #1148 back-compat). REST over the socket ignores keys entirely (`internal/httpapi/server.go:596-610`), so the bridge cannot ask the core to validate. Locally it knows the API key, so it can check; a typo therefore fails instead of silently granting administrator access. The check is repeated against the config re-read before every reconnect: a key rotated while the bridge runs would otherwise turn the bridge's old key into an unrecognised value — administrator again. A rotation between that read and the core's reload is a window of one reconnect, accepted. Changing the core rule would break existing clients and is out of scope.

## R3 — Readiness probe

**Decision**: Local candidates: `GET /ready`, no credential, ready only on 200. Non-local: no probe, ready once a TCP connection is accepted. Every probe / connect has its own 2 s timeout (so `--wait 0` still makes one real attempt); the handshake after it has a separate 10 s per-exchange timeout; ordinary requests none.

**Rationale**: Root health endpoints are served on the shared mux on both listeners and need no key (`internal/server/server.go:3341`, `:4046`; `internal/httpapi/server.go:1047-1097`); `/ready` answers 503 until the core can serve, so `initialize` does not race startup, and probing it also skips a stale socket file. A `--url` target may be a reverse proxy that publishes only the MCP path, so there a connection is the readiness signal; a target that accepts and never answers is caught by the handshake timeout instead of hanging startup. Accepting only 200 (not "anything but 503") keeps a redirect or a foreign server's 404 from passing as a ready core. The wait budget bounds finding a target, not request lifetimes: a tool call may legitimately run for minutes, and a request timed out after it was written is uncertain, never resent.

## R4 — Credential header

**Decision**: `X-API-Key: <value>` for every kind (API key, `mcp_agt_`, `mcp_cli_`).

**Rationale**: `httpapi.ExtractToken` accepts it for all kinds; the project prefers the header over `?apikey=` (and `mcp_reject_query_apikey` refuses the query form). `mcp_oat_` is audience-bound to `/mcp/oauth` (`server.go:705-712`) and has a refresh lifecycle the bridge does not implement → refused (out of scope).

## R5 — Waiting default

**Decision**: 15 s, capped backoff 100 ms → 1 s.

**Rationale**: A tray-started core at login is typically ready in a few seconds; MCP clients wait considerably longer than 15 s for `initialize`, so the bridge's error reaches the client UI instead of a client-side timeout.

## R6 — Existing `serve --listen ""`

**Decision**: Leave it; document the difference.

**Rationale**: It is a complete core over stdio for setups without a desktop core (containers, CI). It takes the DB lock (exit 3 next to a running core). `mcpproxy stdio` is the bridge to an already running core.
