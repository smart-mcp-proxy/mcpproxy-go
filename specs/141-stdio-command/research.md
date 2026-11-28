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

**Decision**: Undelivered = dial error, or 404 to a request carrying a session id. Everything else = uncertain.

**Rationale**: A dial error means no connection existed. The core's MCP handler answers an unknown `Mcp-Session-Id` with 404 before dispatching (mcp-go server streamable handler), so the request did not run. A reset after the body was written cannot be told apart from a crash mid-call; resending a `tools/call` could repeat a write. Uncertain requests get `-32603` with a "may have been processed" message so the client (or its user) decides.

## R3 — Readiness probe

**Decision**: `GET /ready` on the candidate endpoint, no credential.

**Rationale**: Root health endpoints are served on the shared mux on both listeners and need no key (`internal/server/server.go:3341`, `:4046`). `/ready` answers only once the core can serve MCP, so `initialize` does not race startup.

## R4 — Credential header

**Decision**: `X-API-Key: <value>` for every kind (API key, `mcp_agt_`, `mcp_cli_`).

**Rationale**: `httpapi.ExtractToken` accepts it for all kinds; the project prefers the header over `?apikey=` (and `mcp_reject_query_apikey` refuses the query form). `mcp_oat_` is audience-bound to `/mcp/oauth` (`server.go:705-712`) and has a refresh lifecycle the bridge does not implement → refused (out of scope).

## R5 — Waiting default

**Decision**: 15 s, capped backoff 100 ms → 1 s.

**Rationale**: A tray-started core at login is typically ready in a few seconds; MCP clients wait considerably longer than 15 s for `initialize`, so the bridge's error reaches the client UI instead of a client-side timeout.

## R6 — Existing `serve --listen ""`

**Decision**: Leave it; document the difference.

**Rationale**: It is a complete core over stdio for setups without a desktop core (containers, CI). It takes the DB lock (exit 3 next to a running core). `mcpproxy stdio` is the bridge to an already running core.
