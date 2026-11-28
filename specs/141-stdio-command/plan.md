# Implementation Plan: `mcpproxy stdio`

**Branch**: `141-stdio-command` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/141-stdio-command/spec.md`

## Summary

Add a `mcpproxy stdio` subcommand that copies newline-delimited JSON-RPC between stdin/stdout and the running core's Streamable HTTP MCP endpoint, over the Unix socket / named pipe by default. The bridge is a byte-level relay with a small amount of protocol knowledge: it remembers the session-era handshake so it can replay it after a core restart, adds the HTTP-only headers each protocol era needs, and tells provably-undelivered requests (safe to resend) from uncertain ones (answered with an error). It never opens `config.db`. One implementation PR; docs and the import self-reference guard ship with it.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: standard library `net/http`; `internal/socket` (`DetectSocketPath`, `CreateDialer`); `cmd/mcpproxy` `daemonEndpoint` / `resolveAPIKey` / `loadCLIConfig`; mcp-go `mcp` package helpers only (`mcp.IsModernProtocol`, `mcp.StandardHeaders`, `mcp.GenerateParamHeaders`, metadata key constants). The mcp-go client transport is **not** used (see research R1). **No new dependencies.**
**Storage**: none (reads the config file; never `config.db`)
**Testing**: `go test -race ./internal/stdiobridge/... ./cmd/mcpproxy/... ./internal/configimport/...`; bridge tests run against an mcp-go `server.NewStreamableHTTPServer` (wrapped to reject session ids it did not issue, as a restarted core does) on a Unix socket and on TCP, plus fault-injecting `httptest` handlers; a manual check against a real core is recorded in the PR.
**Target Platform**: macOS, Linux, Windows (named pipe); personal and server editions
**Project Type**: single Go module (CLI command + internal package)
**Performance Goals**: relay overhead not noticeable next to an upstream tool call (one extra local hop; no buffering beyond one message)
**Constraints**: stdout carries only JSON-RPC; message cap 32 MiB; exit within 5 s of stdin EOF
**Scale/Scope**: one client per bridge process; many concurrent requests per client

## Constitution Check

| Principle | Status | Note |
|---|---|---|
| I. Performance at Scale | PASS | No core change. Bridge streams each message; no per-request state beyond an in-flight map. |
| II. Actor-Based Concurrency | PASS | One reader goroutine (stdin), one writer goroutine (stdout, owns the encoder), one goroutine per in-flight POST, one for the standalone GET stream; connection state behind one mutex-guarded `conn` struct with a generation counter. Context cancellation for shutdown. |
| III. Configuration-Driven | PASS | No new config field. One new env var (`MCPPROXY_STDIO_KEY`) read only by this command. |
| IV. Security by Default | PASS | Credential only in a header, never in the URL or logs; `mcp_oat_` refused; docs state the socket-admin consequence and recommend a scoped key for untrusted clients. Import treats the entry as a self-reference (no loop). |
| V. TDD | PASS | Every task below starts with a failing test. |
| VI. Documentation Hygiene | PASS | New `docs/cli/stdio-command.md`, `docs/setup.md` Claude Desktop section, `docs/cli-management-commands.md` index, CLAUDE.md "Recent Changes" at merge. |
| Core + Tray split | PASS | Core and tray untouched. |
| 3-layer upstream | N/A | Not an upstream client. |

## Design

### Package layout

```text
cmd/mcpproxy/
├── stdio_cmd.go            # cobra command, flags, credential + endpoint resolution, exit codes
└── stdio_cmd_test.go
internal/stdiobridge/
├── bridge.go               # Bridge: Run(ctx, stdin, stdout) — reader, writer, dispatch, shutdown
├── conn.go                 # HTTP side: POST/GET/DELETE, headers per era, session id, delivery classification
├── sse.go                  # minimal text/event-stream reader (data lines → one message)
├── handshake.go            # cached initialize/initialized, replay, protocol-version check
├── wait.go                 # readiness wait with capped backoff (GET /ready)
├── errors.go               # JSON-RPC error synthesis (-32700, -32600, -32603, not-running text)
└── *_test.go
internal/configimport/self_reference.go   # FR-017: recognise `mcpproxy stdio` entries
docs/cli/stdio-command.md                 # FR-018
```

### Endpoint and credential resolution (`stdio_cmd.go`)

1. Validate flags: at most one of `--server`/`--profile`/`--routing`; `--url` excludes them; `--key` excludes `--key-file`; `--routing` ∈ {all, code, call}; `--wait` ≥ 0. Violations → exit 4 (`ExitCodeConfigError`, `cmd/mcpproxy/exit_codes.go:26`; `classifyError` maps `*stdiobridge.ExitError` to its code).
2. Credential (FR-004/005): `--key` → `--key-file` (expand `~`, trim; empty file = exit 4) → `MCPPROXY_STDIO_KEY`. `mcp_oat_` → exit 4.
3. Path (FR-006): `/mcp`, `/mcp/s/` + `url.PathEscape(name)`, `/mcp/p/` + `url.PathEscape(slug)`, `/mcp/<mode>`.
4. Candidates (FR-003): `--url` → one endpoint, credential = flag credential only; userinfo / `apikey` query → exit 4. Otherwise `loadCLIConfig("")` (failure → warn, default data dir) and: http(s) `MCPPROXY_TRAY_ENDPOINT` → only candidate (same URL hygiene); else socket (`socket.DetectSocketPath` + `socket.CreateDialer`, no implicit key) then `cfg.Listen` via `tcpFallbackEndpoint`, `https` when `cfg.TLS.Enabled`. `Local=true` only for the socket and loopback-host TCP candidates; only those get the implicit key `resolveAPIKey(cfg)`. A plain-`http` non-local candidate with a credential → exit 4 when it is the only candidate, else skipped with a warning. Candidates are a function re-evaluated on every connection attempt: it re-reads the config (rotated key) and repeats step 5, returning an `ExitError{4}` that ends the bridge.
5. Fail closed (FR-005a): a credential without the `mcp_agt_` / `mcp_cli_` prefix and a local target must equal `resolveAPIKey(cfg)` (constant-time compare), else exit 4 — at startup and before every reconnect.
6. Logger: zap console encoder to stderr, `warn` default, `--log-level` honoured.
7. Signals: first SIGINT/SIGTERM cancels the bridge context; the second exits 130/143.

### Bridge core (`internal/stdiobridge`)

- **Reader**: `bufio.Reader`, per-line cap 32 MiB (`ReadSlice` loop), `\r\n` trimmed, blank lines skipped, shallow parse (`id`, `method`, `params` raw). Arrays → `-32600`; invalid JSON → `-32700 id:null`.
- **Writer**: one goroutine owns stdout; each message is compacted and written with `\n` in one `Write` (never interleaved; a pipe may still take it in parts). `emit` never blocks past the shutdown deadline (it selects on a stop channel); a write the client stopped reading part-way through is abandoned at the deadline and stays truncated (FR-012).
- **Dispatch**: every message runs in its own goroutine (tracked by a WaitGroup). `initialize` runs synchronously; `notifications/initialized` is posted synchronously after it; only when the core accepted it does the "init gate" open for everything else and the GET stream start (FR-009a). Messages that arrive meanwhile are held in arrival order. A `notifications/cancelled` whose `requestId` is still held removes that request (no response, nothing forwarded); one for a request sent on an older generation is dropped. `initialize` success records the raw request, protocol version, `capabilities` (raw JSON), `tools.listChanged` and `Mcp-Session-Id`.
- **POST answer handling**: `202/204` → nothing; `application/json` → one message; `text/event-stream` → every message event to stdout until the matching response (then the stream is closed); a stream that ends first → uncertain. Non-2xx: a body that is a JSON-RPC response to this id is relayed with every string in its `error` redacted; otherwise FR-013 text with the credential redacted. Redirects are disabled (`CheckRedirect` → `http.ErrUseLastResponse`), so a 3xx is a refusal.
- **Server→client requests** (FR-001): when a message from the core has `method` and `id`, the bridge rewrites its id to `"mcpproxy-stdio-s<gen>-<n>"` and records `{gen, original id}` under it (bounded table); a client response with such an id is posted with the original id only if `gen` is still current, else dropped. Any other client response id is dropped (debug log).
- **Standalone GET stream**: opened after `notifications/initialized` when a session id exists; `405` → none; a drop while the generation is current → retry after 200 ms with `Last-Event-ID` = the last SSE `id:` seen on that stream (if any); a dial failure or 404 → mark the generation broken and re-open in the background (so server notifications resume without waiting for the client).
- **Stateless era** (FR-009a): per request from `params._meta["io.modelcontextprotocol/protocolVersion"]` via `mcp.IsModernProtocol`; headers from `mcp.StandardHeaders`; `tools/call` adds `mcp.GenerateParamHeaders` from a cache filled from `tools/list` results before the response is written (so a call that follows immediately sees it).
- **Delivery** (FR-009): undelivered ⇔ the wrapped dialer failed (`dialError`), or HTTP 404 from a `Local` endpoint. Undelivered → mark broken, `connection()` re-opens, the message is sent once more (at most 3 attempts). A 404 from a non-local endpoint → uncertain, and the generation is marked broken so the next message re-opens. Anything else after the request was written → uncertain → `-32603`, never resent.
- **Connection** (`connection()`): single-flight; the first caller runs `connect(gen)`, others wait. `connect` loops over candidates until the deadline: local candidates must pass `GET /ready` (200; each probe its own 2 s timeout, also at `--wait 0`); a non-local candidate needs a TCP connect (2 s). The first `initialize` and each replay exchange carry a 10 s handshake timeout (context deadline on that request only); ordinary requests have none. With a cached handshake it then replays (FR-009b): `initialize` with id `"mcpproxy-stdio-replay-<n>"` (response consumed; protocol version and `capabilities` compared to the first), `notifications/initialized`, the last successful `logging/setLevel`, live `resources/subscribe`s, the last successful `set_profile` `tools/call`; a dial failure during replay keeps waiting, any refusal (incl. 404) is fatal. Then the GET stream restarts and `notifications/tools/list_changed` is emitted when advertised. Wait exhausted → fatal `ExitError{1, "MCPProxy is not running (waited …). Open the MCPProxy app or run 'mcpproxy serve'."}`.
- **Session-state tracking**: after a successful response, `logging/setLevel` (last wins), `resources/subscribe` / `unsubscribe` (set by uri) and `tools/call` with `params.name == "set_profile"` and no `isError` (last wins) are recorded as raw requests — `set_profile` only when the endpoint is `Local` and its path is `/mcp`, `/mcp/p/…`, `/mcp/code` or `/mcp/call` (`Endpoint.OwnsSetProfile`).
- **Shutdown** (FR-015): stdin EOF / ctx cancel / fatal → stop reading; wait ≤2 s for in-flight; DELETE (≤2 s) when a session exists; cancel all requests; wait ≤500 ms more; stop the writer (pending output dropped after a 500 ms drain). Total ≤5 s.

### Import self-reference (`internal/configimport/self_reference.go`)

`matchesParsed` gains a stdio branch (FR-017): the command's file name (split on `/` and `\\`, lower-cased) is `mcpproxy` or `mcpproxy.exe`, or `filepath.EvalSymlinks(command)` equals the running executable; `args[0] == "stdio"`; no `--url` → self; `--url <u>` / `--url=<u>` → the existing URL check decides. The inert rule (no listen address → nothing matches) is unchanged.

## Test plan (all `-race`)

| Test | Covers |
|---|---|
| `TestStdioPath`, `TestStdioCredential`, `TestExpandUserPath` (cmd) | FR-004/005/006: selectors, mutual exclusion, key sources, `mcp_oat_`, empty file, no credential in errors, exit 4 |
| `TestStdioCandidates` (cmd) | FR-003/004/005b: socket then TCP, https with `tls.enabled`, exclusive tray endpoint, `--url` only and never an implicit key, URL with userinfo/apikey refused, credential over http to a non-loopback host refused — for `--url`, a non-loopback http tray endpoint (no implicit key) and a non-loopback http `listen` (skipped) |
| `TestStdioFailClosed`, `TestStdioKeyRotated` (cmd) | FR-005a: unprefixed credential ≠ API key → exit 4; = API key → ok; prefixed → passed to the core; config key rotated before a reconnect → exit 4 |
| `TestBridge_RoundTrip_Socket` / `_TCP` | FR-001, Story 1 |
| `TestBridge_ClientInfoUnchanged` | FR-011 |
| `TestBridge_CredentialHeader` | FR-005: header on every POST/GET/DELETE, never in URL or logs |
| `TestBridge_ServerRequests`, `_GETStreamNotifications` | Story 1.4 |
| `TestBridge_StaleServerRequestResponseDropped`, `_ServerRequestIDReused` | FR-001: response to an old-generation server request not posted, also when the new core reuses the same id and the old reply arrives after the new request |
| `TestBridge_InitializedOrdering`, `_CancelHeldRequest` | FR-009a/009: a queued request never overtakes a delayed `notifications/initialized`; a cancelled held request is never sent |
| `TestBridge_GETStreamResume` | FR-009a: a dropped GET stream reopens with `Last-Event-ID` |
| `TestBridge_ModernFirstFallback` | FR-009a: `server/discover` with a modern `_meta` → the core's `-32601` (era-guard behaviour) relayed → legacy `initialize` and a session-bound call through the same bridge |
| `TestBridge_ParseErrors`, `_CRLFInput`, `_MessageTooLarge`, `_StdoutOnlyJSONRPC` | FR-012/014, SC-004 |
| `TestBridge_WaitForCore`, `_WaitExhausted`, `_WaitZero`, `_WaitZeroLiveCore`, `_ReadyHangsBounded`, `_HandshakeStalls`, `_ReplayStalls`, `_SlowCallNotCut` | FR-007/008, Story 4: one attempt at zero wait reaches a live core; a `--url` target that accepts and never answers `initialize` and a stalled replay are bounded; a slow call on an established session is not |
| `TestBridge_URLWithoutReady` | FR-007: `--url` target with no `/ready` route works |
| `TestBridge_HTTPErrorOnInitialize`, `_HTTPErrorOnLaterRequest`, `_JSONRPCErrorBodyRelayed`, `_RedirectNotFollowed`, `_CredentialRedacted`, `_JSONRPCErrorRedacted` | FR-013, FR-005, FR-005b (incl. a matching JSON-RPC error that echoes the key) |
| `TestBridge_ReplayAfterRestart`, `_UpstreamSetProfileNotReplayed` | FR-009/009b/010, Story 5.1/5.3 (incl. `set_profile` replayed before the held call; on `/mcp/s/<server>` and on a non-local target a `set_profile` tool runs exactly once) |
| `TestBridge_NonLocal404Uncertain` | FR-009: a `--url` handler that records the call and answers 404 runs it once; the client gets the uncertain error |
| `TestBridge_EndpointGone404` | Story 5.5: 404 → re-open refused → error, exit 1, request sent once |
| `TestBridge_UncertainNotResent`, `_TruncatedPOSTStream` | FR-009, Story 5.2 |
| `TestBridge_ProtocolVersionChanged`, `_CapabilitiesChanged` | Story 5.4 |
| `TestBridge_StatelessEra` | FR-009a |
| `TestBridge_ShutdownOnEOF`, `_ShutdownOnCancel`, `_ShutdownStdoutBlocked`, `_ShutdownPartialRead` | FR-012/015, SC-005: a client that reads a prefix of a large frame and stops still sees the bridge exit within 5 s |
| `TestImport_SkipsStdioBridgeEntry`, `TestIsMCPProxyCommand` (configimport) | FR-017 |
| Manual real-core check (recorded in the PR) | SC-001/003/006 against `mcpproxy serve` on a temp data dir: socket admin, agent token scope, bad token 401, core restart recovered |

Windows: the named-pipe dialer is the existing `internal/socket` one (covered by its Windows tests); the Windows CI leg builds the command and runs the TCP-based bridge tests; a named-pipe runtime smoke test is a follow-up if the Windows leg cannot host one.

## Project Structure

### Documentation (this feature)

```text
specs/141-stdio-command/
├── spec.md
├── plan.md              # this file
├── research.md
├── quickstart.md
├── contracts/cli.md
├── checklists/requirements.md
└── tasks.md
```

## Complexity Tracking

| Choice | Why needed | Simpler alternative rejected because |
|---|---|---|
| Own Streamable HTTP relay instead of the mcp-go client transport | Byte-faithful relay of every message (incl. unknown methods and server requests), the core's error body on 401/404, and the delivered/undelivered distinction FR-009 needs | mcp-go `SendRequest` maps a 404 on `initialize` to `ErrLegacySSEServer` and drops the body, routes server→client requests through a synchronous handler that would need its own id-matching layer, and does not expose whether a failed request reached the server (research R1) |
