# Implementation Plan: `mcpproxy stdio`

**Branch**: `141-stdio-command` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/141-stdio-command/spec.md`

## Summary

Add a `mcpproxy stdio` subcommand that copies newline-delimited JSON-RPC between stdin/stdout and the running core's Streamable HTTP MCP endpoint, over the Unix socket / named pipe by default. The bridge is a relay with a small amount of protocol knowledge: it remembers the session-era handshake so it can replay it after a core restart, tells provably-undelivered requests (safe to resend) from uncertain ones (answered with an error), rewrites server-request ids per generation and redacts the credential. It never opens `config.db`. One small core change (FR-009c): a per-process instance id header and a guard that refuses a session id carried over from an earlier core process. One implementation PR; docs and the import self-reference guard ship with it.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: standard library `net/http`; `internal/socket` (`GetDefaultSocketPath`, `CreateDialer`); an endpoint-only config decode (no `config.Validate`); `cmd/mcpproxy` `tcpFallbackEndpoint`; `golang.org/x/sys` (already a dependency) for peer credentials. The mcp-go client transport is **not** used (see research R1). **No new dependencies.**
**Storage**: none (reads the config file; never `config.db`)
**Testing**: `go test -race ./internal/stdiobridge/... ./cmd/mcpproxy/... ./internal/configimport/... ./internal/server/...` (instance guard); bridge tests run against an mcp-go `server.NewStreamableHTTPServer` wrapped by the same instance middleware the core uses — so a restarted fixture, like a real core, *accepts* an old session id unless the guard refuses it — on a Unix socket and on TCP, plus fault-injecting `httptest` handlers; a manual check against a real core is recorded in the PR.
**Target Platform**: macOS, Linux, Windows (named pipe); personal and server editions
**Project Type**: single Go module (CLI command + internal package)
**Performance Goals**: relay overhead not noticeable next to an upstream tool call (one extra local hop; no buffering beyond one message)
**Constraints**: stdout carries only JSON-RPC; message cap 32 MiB; exit within 5 s of stdin EOF
**Scale/Scope**: one client per bridge process; many concurrent requests per client

## Constitution Check

| Principle | Status | Note |
|---|---|---|
| I. Performance at Scale | PASS | One header compare per MCP request in the core. Bridge streams each message; no per-request state beyond an in-flight map. |
| II. Actor-Based Concurrency | PASS | One reader goroutine (stdin), one writer goroutine (stdout, owns the encoder), one goroutine per in-flight POST, one for the standalone GET stream; connection state behind one mutex-guarded `conn` struct with a generation counter. Context cancellation for shutdown. |
| III. Configuration-Driven | PASS | No new config field. One new env var (`MCPPROXY_STDIO_KEY`) read only by this command. |
| IV. Security by Default | PASS | Credential only in a header, never in the URL or logs; `mcp_oat_` refused; docs state the socket-admin consequence and recommend a scoped key for untrusted clients. Import treats the entry as a self-reference (no loop). |
| V. TDD | PASS | Every task below starts with a failing test. |
| VI. Documentation Hygiene | PASS | New `docs/cli/stdio-command.md`, `docs/setup.md` Claude Desktop section, `docs/cli-management-commands.md` index, CLAUDE.md "Recent Changes" at merge. |
| Core + Tray split | PASS | Tray untouched; the core gains only the FR-009c middleware (`internal/server/instance_guard.go`). |
| 3-layer upstream | N/A | Not an upstream client. |

## Design

### Package layout

```text
cmd/mcpproxy/
├── stdio_cmd.go            # cobra command, flags, credential + endpoint resolution, exit codes
└── stdio_cmd_test.go
internal/stdiobridge/
├── bridge.go               # Bridge: Run(ctx, stdin, stdout) — reader, writer, dispatch, shutdown
├── conn.go               # HTTP side: POST/GET/DELETE, session + instance headers, delivery classification
├── sse.go                  # minimal text/event-stream reader (data lines → one message)
├── handshake.go            # cached initialize/initialized, replay, protocol-version check
├── wait.go                 # readiness wait with capped backoff (GET /ready)
├── errors.go               # JSON-RPC error synthesis (-32700, -32600, -32603, not-running text)
└── *_test.go
internal/configimport/self_reference.go   # FR-017: recognise `mcpproxy stdio` entries
internal/server/instance_guard.go         # FR-009c: X-MCPProxy-Instance header + stale-instance 404
docs/cli/stdio-command.md                 # FR-018
```

### Endpoint and credential resolution (`stdio_cmd.go`)

1. Validate flags: at most one of `--server`/`--profile`/`--routing`; `--url` excludes them; `--key` excludes `--key-file`; `--routing` ∈ {all, code, call}; `--wait` ≥ 0. Violations → exit 4 (`ExitCodeConfigError`, `cmd/mcpproxy/exit_codes.go:26`; `classifyError` maps `*stdiobridge.ExitError` to its code).
2. Credential (FR-004/005): `--key` → `--key-file` (expand `~`, trim; empty file = exit 4) → `MCPPROXY_STDIO_KEY`. `mcp_oat_` → exit 4.
3. Path (FR-006): `/mcp`, `/mcp/s/` + `url.PathEscape(name)`, `/mcp/p/` + `url.PathEscape(slug)`, `/mcp/<mode>`.
4. Config (FR-002), read-only: never `config.LoadFromFile` (it runs `os.MkdirAll` on `data_dir`) and never `loadCLIConfig` / `resolveCLIConfigPath` (the legacy branch can create a config file, and `resolveCLIConfigPath` treats a permission error like absence). Path: `--config`, else `<--data-dir>/mcp_config.json`, else the default config path. `os.Stat`: not-exist → built-in defaults rooted at the data dir (an explicit `--config` that does not exist is exit 4); any other error, a non-regular file, or invalid JSON → exit 4. The file is decoded into a bridge-local struct holding only `listen`, `tls.enabled`, `tray_endpoint`, `data_dir` (no `config.Validate`, which resolves `api_key` secrets and `MCPPROXY_API_KEY_FILE`); the matching env overrides (`MCPPROXY_LISTEN`, `MCPPROXY_TLS_ENABLED`, `MCPPROXY_TRAY_ENDPOINT`, data dir) applied in memory; `--data-dir` applied on top; `checkPackagedInstall` honoured. Candidates (FR-003): `--url` or an http(s) `MCPPROXY_TRAY_ENDPOINT` → the only candidate, `Kind=Explicit`, carrying the explicit credential (plain `http` with a credential only to a loopback host, else exit 4; userinfo / `apikey` query → exit 4), no probe. Otherwise the IPC endpoint (`unix://`/`npipe://` env, else `cfg.TrayEndpoint`, else `socket.GetDefaultSocketPath(dataDir)`; `Kind=IPC`, carries the explicit credential) then `cfg.Listen` via `tcpFallbackEndpoint`, `https` when `cfg.TLS.Enabled` (`Kind=DiscoveredTCP`, probe, never a credential; omitted with one warning when an explicit credential is set). The API key is never read. Candidates are a function re-evaluated on every connection attempt; the credential is read and checked once at startup (FR-004: prefix, `mcp_oat_`, ≥16 printable non-space ASCII, not in the fixed protocol text). Transport: `Proxy: nil` except for explicit `https` targets (`http.ProxyFromEnvironment`); `localhost` dialed as `127.0.0.1`, then `::1`; a credentialed plain-`http` dial whose remote address is not loopback is closed unused.
5. Fail closed (FR-005a): with discovery (no `--url`, no http(s) tray endpoint), an explicit credential without the `mcp_agt_` / `mcp_cli_` prefix → exit 4 at startup. No key comparison.
6. Logger: zap console encoder to stderr, `warn` default, `--log-level` honoured.
7. Signals: first SIGINT/SIGTERM cancels the bridge context; the second exits 130/143.

### Bridge core (`internal/stdiobridge`)

- **Reader**: `bufio.Reader`, per-line cap 32 MiB (`ReadSlice` loop), `\r\n` trimmed, blank lines skipped, shallow parse (`id`, `method`, `params` raw). Arrays → `-32600`; invalid JSON → `-32700 id:null`.
- **Writer**: one goroutine owns stdout; each message is compacted and written with `\n` in one `Write` (never interleaved; a pipe may still take it in parts). Redaction (FR-005) runs in front of it on every frame from the core: decode, replace the credential in member names and string values at every depth except the top-level `jsonrpc`/`id`, re-encode only when something changed; refusal text is redacted before trimming. When a replacement would rename a top-level member or `error.code|message|data`, or collide two names in one object, the frame is withheld (response → `-32603` withheld error with its id; server request → that error posted back to the core; notification → dropped). `emit` never blocks past the shutdown deadline (it selects on a stop channel); a write the client stopped reading part-way through is abandoned at the deadline and stays truncated (FR-012).
- **Dispatch**: every message runs in its own goroutine (tracked by a WaitGroup). Before the client's `initialize`: `server/discover` → `-32601`, other requests → `-32600`, notifications dropped (FR-009a). `initialize` runs synchronously; `notifications/initialized` is posted synchronously after it, both under the 10 s handshake timeout; only when the core accepted the notification does the "ready gate" open for everything else and the GET stream start. Messages that arrive meanwhile are registered in a pending table and held; when the gate opens they are released concurrently. A refused or timed-out `initialized` fails every held request and ends the bridge (FR-007). A client `notifications/cancelled` whose `requestId` is still held removes that request (no response, nothing forwarded); one for a request sent on an older generation is dropped. `initialize` success records the raw request, protocol version, `capabilities` (raw JSON), `tools.listChanged`, `Mcp-Session-Id` and `X-MCPProxy-Instance`.
- **POST answer handling**: for a notification or reply, any 2xx completes it. For a request: `application/json` → must be the matching response, else uncertain; `text/event-stream` → notifications and server requests to stdout as they arrive, a response with another id dropped (debug log), until the matching response (then the stream is closed); 202/204/empty body or a stream that ends first → uncertain. Non-2xx → `classify` (FR-009). Redirects are disabled (`CheckRedirect` → `http.ErrUseLastResponse`), so a 3xx is a refusal.
- **Server→client requests** (FR-001): when a message from the core has `method` and `id`, the bridge rewrites its id to `"mcpproxy-stdio-s<gen>-<n>"` and records `{gen, original id}` under it (bounded table); a core `notifications/cancelled` whose `params.requestId` is a recorded original id of the current generation is written with the bridge id, else dropped. A client *response* with a bridge id is bound to that `gen`: posted with the original id only if `gen` is still current; if its POST is undelivered it is dropped (recovery still runs), never resent. Any other client response id is dropped (debug log). Client requests and client cancellations never consult this table: a client cancellation is resolved against the client's pending table (held / sent + generation).
- **Standalone GET stream**: attempted after `notifications/initialized` whether or not a session id was issued, with `Accept: text/event-stream`, `MCP-Protocol-Version`, the session id when there is one, and the instance header. Outcomes (FR-009a): 405 → none; 404 → end the generation, re-open at once for a trusted core (idle restart), else at the next client message; 401/403/other 4xx → stop for this session, log once; dial failure → like 404; a drop or 5xx while the generation is current → retry with backoff 200 ms→5 s and `Last-Event-ID` = the id of the last complete event handed to the writer (the SSE reader reports an event's id only at its terminating blank line).
- **Instance guard** (FR-009c, core): `internal/server/instance_guard.go` — a process-wide random id (16 bytes hex) set at startup; middleware in front of every MCP path (outside auth) sets `X-MCPProxy-Instance` on the response and answers 404 when the request carries the header with another value; `/ready` sets the header too.
- **Delivery** (FR-009): `classify(resp, err, established)` implements FR-009's ordered table: handshake → refusal/exit 1; matching JSON-RPC body → relay; 404 ∧ `conn.trusted` → undelivered; 3xx / 4xx∖{404,408} ∧ `conn.trusted` → refusal; rest → uncertain, the status and redacted text in `data` (404 from an untrusted target also ends the generation). A dial error or `errPeerRejected` is undelivered. Undelivered request/notification → end the generation, `connection()` re-opens, the message is sent once more (two sends in total); a second undelivered → end the generation again, the request gets the "not delivered" error, a notification is dropped; no third send. Client cancellations are never resent: forwarded only if the named request's generation is still current (checked right before the write), dropped on any non-success. A state-changing request that ends uncertain or late sets `session.nonRecoverable`; so does `endGeneration` itself, atomically with the cutover and before `connection()` may replay, when a state-changing request of that generation is in flight and not provably undelivered. During replay the ready gate stays shut for client requests, but a client reply to a server request of the replaying generation is posted at once. Undelivered reply → end the generation, drop it. When a generation ends, in-flight state-changing requests of it are marked so their late answer becomes the uncertain error and is not recorded. State-changing requests pass through one `stateMu`-style queue: each is sent only after the previous one completed.
- **Connection** (`connection()`): single-flight; the first caller runs `connect(gen)`, others wait. `connect` sweeps the candidates until the deadline: IPC and discovered TCP candidates must pass `GET /ready` (200), an explicit candidate needs a TCP connect; each attempt's timeout is `min(2 s, remaining)` (one sweep with 2 s per candidate at `--wait 0`), backoff 100 ms→1 s between sweeps. Trust (FR-003): the IPC dialer checks the peer's user on *every* new physical connection before returning it (`unix.GetsockoptUcred` on Linux, `unix.GetsockoptXucred` on macOS/BSD, `windows.GetNamedPipeServerProcessId` + the process token's user on Windows); another user or an undeterminable one → the connection is closed and the dial fails (`errPeerRejected`), so no byte — credential included — is written to it. `conn.trusted` = IPC ∧ `/ready` carried `X-MCPProxy-Instance`. With a credential, an IPC candidate whose `/ready` has no instance id is skipped (core too old for scoped credentials over the socket), and every answer of the session is checked for the same instance id (missing or different → end the generation, uncertain). With a cached handshake it then replays (FR-009b), each step under the 10 s handshake timeout: `initialize` with id `"mcpproxy-stdio-replay-<n>"` (response consumed; protocol version and `capabilities` compared to the first; new session id and instance id recorded), `notifications/initialized`, the last successful `logging/setLevel`, live `resources/subscribe`s, the last successful `set_profile` `tools/call` (trusted only; a JSON-RPC error or `isError: true` is fatal); a dial failure during replay keeps waiting, any refusal (incl. 404) is fatal. A session that is non-recoverable, or has a recorded profile and would re-open on an untrusted target, is not re-opened: held requests get the lost-connection error, exit 1. Then the GET stream restarts and `notifications/tools/list_changed` is emitted when advertised. Wait exhausted → fatal `ExitError{1, "MCPProxy is not running (waited …). Open the MCPProxy app or run 'mcpproxy serve'."}`.
- **Session-state tracking**: after a successful response *of the current generation*, `logging/setLevel` (last wins), `resources/subscribe` / `unsubscribe` (set by uri) and `tools/call` with `params.name == "set_profile"` and no `isError` (last wins) are recorded as raw requests — `set_profile` only when the path is not `/mcp/s/…`; on an untrusted endpoint it is not recorded but marks the session non-recoverable; so does an uncertain or late state-changing request (FR-009).
- **Shutdown** (FR-015): stdin EOF / ctx cancel / fatal → stop reading; wait ≤2 s for in-flight; DELETE (≤2 s) when a session exists; cancel all requests; wait ≤500 ms more; stop the writer (pending output dropped after a 500 ms drain). Total ≤5 s.

### Import self-reference (`internal/configimport/self_reference.go`)

`matchesParsed` gains a stdio branch (FR-017): the command's file name (split on `/` and `\\`, lower-cased) is `mcpproxy` or `mcpproxy.exe`, or `filepath.EvalSymlinks(command)` equals the running executable; `args[0] == "stdio"`; no `--url` → self; `--url <u>` / `--url=<u>` → the existing URL check decides. The inert rule (no listen address → nothing matches) is unchanged.

## Test plan (all `-race`)

| Test | Covers |
|---|---|
| `TestStdioPath`, `TestStdioCredential`, `TestExpandUserPath` (cmd) | FR-004/005/006: selectors, mutual exclusion, key sources, `mcp_oat_`, empty file, no credential in errors, exit 4 |
| `TestStdioCandidates`, `TestStdioConfigReadOnly`, `TestStdioConfigNoMkdir`, `TestStdioConfigInaccessibleNoFallback`, `TestStdioLoopbackURLKey` (cmd) | FR-002/003/004/005b: IPC (env `unix://`, config `tray_endpoint`, default socket) then TCP, https with `tls.enabled`, exclusive http(s) tray endpoint, `--url` only; no candidate ever carries the API key; discovered TCP carries no credential and is omitted when one is set; URL with userinfo/apikey refused; credential over http to a non-loopback `--url` / tray endpoint → exit 4, to `http://127.0.0.1:…` allowed; a fresh HOME gets no config file and a config naming a nonexistent `data_dir` creates no directory; a bad explicit `--config`, or an unreadable `<data-dir>/mcp_config.json`, → exit 4 even with a live default core; a missing one → defaults rooted at that data dir |
| `TestStdioFailClosed`, `TestStdioCredentialPinned`, `TestStdioCredentialShape`, `TestStdioFlagErrorStdoutEmpty` (cmd) | FR-005a/004/019: with discovery an unprefixed credential (also the API key itself) → exit 4, prefixed → passed on; with `--url` an unprefixed credential is sent; a `--key-file` rewritten while the bridge runs (to another scoped value and to an unprefixed one) is not read again and no request carries the new value; a credential under 16 characters, `2.0` or `mcpproxy-stdio-s…` → exit 4; a malformed `--wait` through the root command → exit 4, stdout empty, no usage; `--help` / `--help-json` still print |
| `TestBridge_ForeignPeerNoCredential`, `_PeerCheckEveryConnection`, `_DiscoveredTCPNoKey` | FR-003: an IPC listener of another user (simulated peer-uid hook) never receives a byte; a listener replaced between `/ready` and a later exchange is rejected on the new connection; a foreign loopback listener answering `/ready` sees no `X-API-Key` |
| `TestBridge_HandshakeJSONRPCError200`, `_HandshakeInvalidResult`, `_OldCoreNoScopedCredential`, `_AnswerWithoutInstanceID`, `_HTTPNoProxyLocalhostLiteral`, `_CutoverStateInFlightNonRecoverable`, `_ReplayWaitsOnClientReply` | FR-009/003/005b/009b: a JSON-RPC error in a 200 to the first `initialize` → relayed, exit 1; an empty / wrong-id / malformed 2xx → uncertain, exit 1, held messages never released; an IPC core without instance id gets no scoped request; an answer missing the session's instance id ends the generation; plain http with a credential ignores `HTTP_PROXY` and never dials a non-loopback address for `localhost`; a GET-detected restart while `set_profile` is in flight → no replay, no held call reaches the new core, exit 1; a replayed subscription that needs `roots/list` completes |
| `TestBridge_UntrustedGateway403Uncertain`, `_TwoUndeliveredTerminal`, `_CancelNotResent`, `_StateChangeUncertainNonRecoverable`, `_GETWithoutSessionID`, `_RedactionEnvelopeWithheld`, `_RedactionKeyCollision` | FR-009/009a/005: a `--url` handler that records the call then answers 403 → uncertain, not resent; two pre-dispatch 404s around a successful replay → "not delivered", no third send; a cancellation whose POST hits the restart is dropped; a `set_profile` applied before its answer is dropped → the next restart exits 1 instead of replaying the old profile; a target without session ids still delivers a GET notification; a credential `result` → withheld error, valid JSON-RPC; renaming that merges two keys → withheld |
| `TestBridge_RoundTrip_Socket` / `_TCP` | FR-001, Story 1 |
| `TestBridge_ClientInfoUnchanged` | FR-011 |
| `TestBridge_CredentialHeader` | FR-005: header on every POST/GET/DELETE, never in URL or logs |
| `TestBridge_ServerRequests`, `_GETStreamNotifications` | Story 1.4 |
| `TestBridge_StaleServerRequestResponseDropped`, `_ServerRequestIDReused`, `_ReplyPOSTFindsRestart`, `_CoreCancelTranslated` | FR-001: response to an old-generation server request not posted, also when the new core reuses the id; a reply whose own POST hits the restart is dropped, not resent; a core cancellation is written with the bridge id |
| `TestBridge_InitializedOrdering`, `_CancelHeldRequest`, `_CancelIDOverlap`, `_InitializedStalls`, `_InitializedRefused`, `_BeforeInitialize` | FR-009a/009/007: no request reaches the core before a delayed `notifications/initialized`; a cancelled held request is never sent; a client cancellation whose id equals an outstanding bridge server-request id cancels the client's own request and leaves the server request alone; a stalled or refused `initialized` fails held requests, exit 1; `server/discover` → `-32601`, other early request → `-32600` |
| `TestBridge_GETStreamResume`, `_GETStreamMidEventDrop` | FR-009a: a dropped GET stream reopens with `Last-Event-ID` of the last complete event; a drop in the middle of an event does not advance it |
| `TestBridge_ModernFirstFallback` | FR-009a: `server/discover` answered `-32601` by the bridge (never sent), then legacy `initialize` and a session-bound call through the same bridge |
| `TestBridge_ParseErrors`, `_CRLFInput`, `_MessageTooLarge`, `_StdoutOnlyJSONRPC` | FR-012/014, SC-004 |
| `TestBridge_WaitForCore`, `_WaitExhausted`, `_WaitZero`, `_WaitZeroLiveCore`, `_WaitZeroTwoStalledCandidates`, `_ReadyHangsBounded`, `_HandshakeStalls`, `_ReplayStalls`, `_SlowCallNotCut` | FR-007/008, Story 4: one sweep at zero wait reaches a live core; two stalled candidates at `--wait 0` end within 4 s; a hanging `/ready` never exceeds a positive `--wait`; an explicit target that accepts and never answers `initialize` and a stalled replay are bounded; a slow call on an established session is not |
| `TestBridge_URLWithoutReady` | FR-007: `--url` target with no `/ready` route works |
| `TestBridge_HTTPErrorOnInitialize`, `_HTTPErrorOnLaterRequest`, `_JSONRPCErrorBodyRelayed`, `_RedirectNotFollowed`, `_CredentialRedacted`, `_JSONRPCErrorRedacted`, `_SuccessRedacted`, `_SSERedacted`, `_KeyInMemberName`, `_KeyInClientID`, `_RefusalTrimBoundary` | FR-013, FR-005, FR-005b: the key echoed in a non-2xx error, a 200 JSON-RPC error, a successful result (also JSON-escaped), a member name, a nested `id` and an SSE event is redacted; a client id containing the key → `-32600`, not forwarded; a key across the 1 KiB trim boundary never appears |
| `TestBridge_ReplayAfterRestart`, `_FastRestartOldIDAccepted`, `_IdleRestartViaGET`, `_UpstreamSetProfileNotReplayed`, `_DirectModeSetProfile`, `_TCPSetProfileNonRecoverable`, `_IPCLostTCPFallbackWithProfile`, `_LateStateAnswerAfterCutover`, `_StateRequestsSerialised`, `_ReplayedSetProfileIsError` | FR-009/009a/009b/009c/010, Story 5.1/5.3: `set_profile` replayed before the held call; a fixture that accepts old session ids and is already listening when the call is sent still gets the replay first and the first post-restart call runs on the replayed profile; an idle client is re-opened from the GET stream's 404; on `/mcp/s/<server>` a `set_profile` tool runs once; direct-mode `/mcp` (no bare `set_profile`) records nothing; a profile set over TCP, or over IPC when only TCP comes back, → exit 1 without releasing held calls; an old-generation `set_profile` answer after replay → uncertain; two `set_profile` calls with reversed handler latency are sent one after the other and the replay restores the last applied; a replayed `set_profile` with `isError: true` → exit 1 |
| `TestBridge_TCP404Uncertain`, `_UntrustedIPC404Uncertain`, `_GatewayErrorAfterDispatch`, `_Initial404` | FR-009: a `--url` handler, a loopback `listen` handler and an IPC fixture that sends no instance header record the call and answer 404: run once, uncertain error; a 502 after the handler ran → uncertain; a first `initialize` answered 404 over IPC and TCP → core text, exit 1 |
| `TestBridge_EmptyOrWrongResponse`, `_SSEWrongIDDropped` | FR-009/009a: 202, empty 200 and a JSON body with another id for a request → uncertain, not resent; on a POST stream a response for another in-flight request is not written and that request still completes from its own POST |
| `TestBridge_EndpointGone404` | Story 5.5: 404 → re-open refused → error, exit 1, request sent once |
| `TestBridge_UncertainNotResent`, `_TruncatedPOSTStream` | FR-009, Story 5.2 |
| `TestBridge_ProtocolVersionChanged`, `_CapabilitiesChanged` | Story 5.4 |
| `TestInstanceGuard` (internal/server), `TestPeerUser` (stdiobridge, per OS) | FR-009c: header on MCP paths and `/ready`; mismatching header → 404 before auth and dispatch (handler not called); no header → unchanged. FR-003: the peer user of a socket served by the test process is the current user |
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
