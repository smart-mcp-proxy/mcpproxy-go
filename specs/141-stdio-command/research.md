# Research: `mcpproxy stdio`

## R1 — Relay on raw HTTP, not the mcp-go client transport

**Decision**: Implement a small Streamable HTTP relay in `internal/stdiobridge` using `net/http`, session-based era only (the mcpproxy core serves no other to clients).

**Rationale** (checked in `mcp-go@v1.6.0/client/transport/streamable_http.go`):
- `SendRequest` turns a 404 on `initialize` into `ErrLegacySSEServer` (`:787-791`) and `sendHTTP` closes the 404 body (`:1027-1034`). FR-013 needs the core's text (e.g. unknown server on `/mcp/s/<name>`) in the client's error.
- Server→client requests reach a synchronous `RequestHandler` (`interface.go:39`) that returns a `*JSONRPCResponse`; a relay would need to forward the request to stdout and block on a matching client response — a second id-matching layer for no gain. A raw relay forwards server requests under a bridge id (and progress tokens under bridge tokens, FR-001) and POSTs the client's response with the core's original id.
- A failed `SendRequest` is a wrapped error; it does not say whether the body reached the server. FR-009's no-duplicate rule needs that.
- The relay must pass through methods the bridge does not know (skills, future methods) without typed decoding.

**Alternatives**: mcp-go `client.Client` (re-implements the session, would rewrite `clientInfo` — violates FR-011); spawning `mcp-remote` (the dependency the issue removes).

## R2 — What "delivered" means

**Decision**: Undelivered = the connection could not be established, the exchange's possibly-written marker was never set (no byte handed to the OS, e.g. fenced at cutover), or HTTP 404 on an established session from a *trusted core*: an IPC peer of the bridge's own OS user whose answer to the session's `initialize` carried the core's instance header (the `/ready` header only pre-selects the candidate; a listener replaced in between by an older core gives an untrusted session). Everything else after the request was written — any status-only 3xx/4xx over TCP (loopback included), 408, 5xx, broken or empty answers — = uncertain; other 4xx and 3xx from a trusted core are refusals before dispatch.

**Rationale**: A dial error means no connection existed. Every 404 the core returns on an MCP path is produced before dispatch: the FR-009c instance guard, the single-server endpoint's admission and id check (`internal/server/server.go:6050-6103`, `mcp_single_server.go:530-545`) and profile admission (`server.go:3194-3266`). A 404 therefore cannot run a request twice — when the answering program is the core. The socket dialers do not authenticate the server (`internal/socket/dialer_unix.go:12-28`, `dialer_windows.go:15-30`), so the bridge checks the peer's OS user itself and requires the core's instance header; a process of the same OS user is inside the trust boundary already (it can read the API key, the data dir and `config.db`), so that is as far as the check needs to go. A 404 does not say *why* — a restarted core and a vanished server look the same — so the bridge re-opens the session once: if the core accepts the replayed `initialize`, the message is sent on the new session; if it refuses (404 again), the endpoint is gone and the bridge reports it and exits. Before a session exists there is nothing to re-open, so a first `initialize` answered 404 is a plain refusal. A reset after the body was written, an empty or non-matching 2xx, a 5xx from a gateway, or a response stream that ends before the matching response cannot be told apart from a crash mid-call; resending a `tools/call` could repeat a write, so those get `-32603` "may have been processed". The core's authentication, admission and validation 4xx answers come before dispatch, so from a trusted core they are refusals. Over TCP the bridge cannot know which program answered — `--url`, but also a loopback port another program or a local reverse proxy holds — and a gateway may replace a backend's answer with any status after the backend ran the call, so every status-only answer there is uncertain; after a 404 the session is still ended so the next message re-opens one. The peer is checked on every physical IPC connection, not once at readiness, because the HTTP client opens connections on demand and the listener can change in between.

## R2a — Session state on re-open, and detecting a restart

**Decision**: Replay the last successful `logging/setLevel`, live `resources/subscribe`s and (with a trusted core) the successful `set_profile` calls the replay log needs (the last one, plus earlier ones a later subscription depends on, in order); require equal protocol version and `capabilities`; add a core instance guard so a restart is always seen before the next request runs.

**Rationale**: The core keys the session profile to the MCP session (`SessionStore.SetActiveProfile` / `GetActiveProfile`, `internal/server/session_store.go:741-752`, `963-969`); a new session starts on the default profile, so a held `tools/call` could run with a different tool set. These three are the per-session state a client sets through MCP; replaying them restores what the client chose. `set_profile` is core-owned wherever it is exposed — `/mcp` in its retrieve-tools and code routing modes, `/mcp/code`, `/mcp/call` and `/mcp/p/<slug>` (served by the call-tool server instance, `internal/server/mcp_routing.go:1126-1128`); `/mcp/all` (direct mode) does not expose it, and `/mcp/s/<server>` may publish an upstream's own tool of that name (`internal/server/mcp.go:1715`, `mcp_routing.go:1052,1128`; `/mcp/s/<server>` publishes the upstream's own names, `server.go:3662-3666`, while every other surface — including direct mode's `/mcp` and `/mcp/all` — names upstream tools `server__tool` or reaches them through `call_tool_*` / `code_execution`). Over TCP the bridge cannot know that the answering program is the core, so replaying a `set_profile` there could repeat an unknown side effect; instead the session becomes non-recoverable and the client restarts. Detecting the restart is the harder half: `/mcp` uses mcp-go's default session-id manager, which validates only the id's shape (`mcp_single_server.go:503-512`), so a replacement core that is already listening accepts the old id and would run the next call without `initialize` and on the default profile — no dial error, no 404. An instance id per HTTP serving run, echoed by the bridge, lets the core refuse such a request with a pre-dispatch 404, which the bridge already treats as undelivered. Older cores lack the guard; there the bridge relies on a failed connection or a status-only 404, and the docs state the limit. A core with different capabilities (after an update) cannot be made equivalent by the bridge, so the client must restart.

## R2b — Fail closed on credentials

**Decision**: With discovery, accept only `mcp_agt_` / `mcp_cli_` credentials; refuse any other value at startup.

**Rationale**: The core validates `mcp_agt_` / `mcp_cli_` credentials and refuses invalid ones, but a value it does not recognise is the socket administrator and on TCP with `require_mcp_auth` off the anonymous administrator (`internal/server/server.go:720-800`, issue #1148 back-compat). Comparing against the API key on the bridge's side is not reliable: `resolveAPIKey` prefers the bridge process's environment (`cmd/mcpproxy/daemon_client.go:33-53`), which may differ from the core's, and the bridge would only ever see a snapshot of it, while the core checks a rotated key on every request; the bridge therefore never compares credentials with the API key at all — it pins the credential it was given and leaves validation to the core. The API key is also never needed locally: the socket grants administrator access without one, and discovered TCP never carries a credential (a loopback port does not prove which user's program holds it, so sending the API key there could hand it to another user's listener). Refusing unprefixed values therefore loses nothing and turns a typo into an error instead of administrator access. Changing the core rule would break existing clients and is out of scope.

## R3 — Readiness probe

**Decision**: IPC and discovered TCP candidates: `GET /ready`, no credential, ready only on 200. Explicit targets (`--url`, http(s) tray endpoint): no probe; the first `initialize` POST, through the same transport and proxy decision as all requests, is one exchange with two deadlines: the attempt deadline — the smaller of 2 s and the remaining `--wait` budget (`--wait 0`: one 2 s attempt per candidate) — covers the dial and the complete request write, and the attempt is retried only while nothing was written (a timeout after the first byte, e.g. a stalled upload, is uncertain and never retried, by the first-byte marker) (a direct TCP dial would miss a core reachable only through an HTTPS proxy); once written, its answer has the 10 s handshake deadline, as do `notifications/initialized` and each replay step; ordinary requests have none. The config file is read once at startup (≤1 MiB, else exit 4), not per attempt, so the wait budget measures only finding a target.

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
