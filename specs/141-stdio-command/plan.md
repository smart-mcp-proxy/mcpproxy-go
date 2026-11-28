# Implementation Plan: `mcpproxy stdio`

**Branch**: `141-stdio-command` | **Date**: 2026-11-28 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/141-stdio-command/spec.md`

## Summary

Add a `mcpproxy stdio` subcommand that copies newline-delimited JSON-RPC between stdin/stdout and the running core's Streamable HTTP MCP endpoint, over the Unix socket / named pipe by default. The bridge is a byte-level relay with a small amount of protocol knowledge: it remembers the session-era handshake so it can replay it after a core restart, adds the HTTP-only headers each protocol era needs, and tells provably-undelivered requests (safe to resend) from uncertain ones (answered with an error). It never opens `config.db`. One implementation PR; docs and the import self-reference guard ship with it.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: standard library `net/http`; `internal/socket` (`DetectSocketPath`, `CreateDialer`); `cmd/mcpproxy` `daemonEndpoint` / `resolveAPIKey` / `loadCLIConfig`; mcp-go `mcp` package helpers only (`mcp.IsModernProtocol`, `mcp.StandardHeaders`, `mcp.GenerateParamHeaders`, metadata key constants). The mcp-go client transport is **not** used (see research R1). **No new dependencies.**
**Storage**: none (reads the config file; never `config.db`)
**Testing**: `go test -race ./internal/stdiobridge/... ./cmd/mcpproxy/... ./internal/configimport/...`; bridge tests run against an mcp-go `server.NewStreamableHTTPServer` on a Unix socket and on TCP, plus a fault-injecting `httptest` handler; one binary-level test drives the built `mcpproxy stdio` against a real core (`internal/server` E2E style, skipped by the CI `-skip "E2E|Binary…"` regex like its siblings, run locally and in `scripts/test-api-e2e.sh` follow-up if cheap).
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

1. Validate flags: at most one of `--server`/`--profile`/`--routing`; `--url` excludes them; `--key` excludes `--key-file`; `--routing` ∈ {all, code, call}. Violations → exit 4 (`ExitCodeConfigError`, `cmd/mcpproxy/exit_codes.go:26`, through an error type `classifyError` maps to 4).
2. Credential: `--key` → `--key-file` (expand `~`, trim) → `MCPPROXY_STDIO_KEY`. `mcp_oat_` prefix → exit 4.
3. Path: `/mcp`, `/mcp/s/` + `url.PathEscape(name)`, `/mcp/p/` + `url.PathEscape(slug)`, `/mcp/<mode>`.
4. Transport: `--url` → TCP to that URL (credential = flag credential only). Otherwise `loadCLIConfig(configFlag)` then a non-probing variant of `daemonEndpoint` order (http `MCPPROXY_TRAY_ENDPOINT` → socket → `cfg.Listen`). The bridge needs the *candidate* endpoints, not a one-shot probe, because it waits (FR-007): `stdioCandidates(cfg) []endpoint` returns the ordered list, and the wait loop probes each in turn. Over TCP with no flag credential the key from `resolveAPIKey(cfg)` is used (FR-004). Under `--system` the socket candidate is probed like `daemonEndpoint` does.
5. Logger: zap to stderr, level `warn` default, `--log-level` honoured; `--log-to-file` ignored for stdout safety (file logging stays allowed, it never touches stdout).

### Bridge core (`internal/stdiobridge`)

- **Reader**: `bufio.Reader` with a 32 MiB per-line cap (custom `ReadSlice` loop); trims `\r\n`; blank lines skipped. Each line is parsed only shallowly: `json.RawMessage` + a struct `{jsonrpc, id (raw), method, params (raw), result/error presence}`. Arrays → `-32600`; invalid JSON → `-32700 id:null`.
- **Classification**: request (method + id), notification (method, no id), response (id, no method).
- **Writer**: single goroutine draining a channel of `[]byte`; each message is compacted (`json.Compact`) and written with one trailing `\n` in one `Write` call. Nothing else holds stdout; the command passes `os.Stdout` only to the bridge.
- **Dispatch**:
  - `initialize` (session era): handled synchronously — no other message is sent until its response returns; the raw request is cached; the session id from `Mcp-Session-Id` and `protocolVersion` from the result are stored; `capabilities.tools.listChanged` remembered.
  - `notifications/initialized`: cached, sent, then the GET stream is started.
  - Other requests: POST in their own goroutine; response body streamed back to stdout.
  - Notifications and client responses (to server requests): POST; a 202 is the normal answer; errors are logged.
- **POST response handling**: `202` → done; `application/json` → one message to stdout; `text/event-stream` → every `message` event's data to stdout until the stream ends (a POST stream may carry server requests/notifications before the response); `401/403/404/other 4xx/5xx` on a request → synthesize a JSON-RPC error with the client's id and the core's body text (trimmed to 1 KiB, credential-free since the core never echoes it). On `initialize` this is followed by orderly exit 1 (FR-013).
- **Standalone GET stream** (session era only): opened after `initialized`; `405` → none; on drop, reconnect with capped backoff while the session is current; every event → stdout.
- **Stateless era** (FR-009a): detected per request from `params._meta["io.modelcontextprotocol/protocolVersion"]` via `mcp.IsModernProtocol`; headers from `mcp.StandardHeaders(version, method, params)`; `tools/call` adds `mcp.GenerateParamHeaders(tool, params)` from a tool cache filled by inspecting `tools/list` results that pass through (only `result.tools[]` decoded). No session id, no GET stream.
- **Delivery classification** (`conn.go`, FR-009): `undelivered` ⇔ `httpClient.Do` failed with a dial error (`*net.OpError` with `Op == "dial"`, covers ECONNREFUSED / ENOENT on the socket path / pipe not found) **or** a `404` answered to a request that carried a session id (session unknown: the core rejects before dispatch). Everything else after the request line was written is `uncertain`.
- **Recovery** (`handshake.go`): an `undelivered` failure marks the connection broken (generation++) and enters the wait loop (`wait.go`); requests arriving meanwhile are held. Once a candidate answers `/ready`, session era: POST the cached `initialize` (fresh internal id `"mcpproxy-stdio-replay-<n>"`, response consumed internally), check `protocolVersion` equals the first (else FR-009 step 4: error all held, exit 1), POST cached `initialized`, restart the GET stream, then resend held requests, then emit `notifications/tools/list_changed` if remembered (FR-010). Stateless era: resend held requests. `uncertain` failures answer that request with `-32603` and do not trigger replay by themselves (the next request will discover whether the core is gone).
- **Wait** (`wait.go`): GET `/ready` on each candidate; backoff 100 ms doubling to 1 s; budget `--wait`; returns the first answering endpoint (the transport may change from socket to TCP across a restart; the credential rule of FR-004 is re-applied per endpoint).
- **Shutdown** (`bridge.go`, FR-015): stdin EOF or ctx cancel (signal) → stop dispatching, wait ≤2 s for in-flight, cancel the rest, DELETE with session id (≤2 s, session era only), flush writer, return. The command maps a second signal to `os.Exit(130|143)`.

### Import self-reference (`internal/configimport/self_reference.go`)

`matchesParsed` gains a stdio branch: `command` resolves (after `filepath.Base`, case-insensitive on Windows, `.exe` stripped) to `mcpproxy`, or `filepath.EvalSymlinks(command)` equals `os.Executable()`; and `args[0] == "stdio"`. The `--url` form keeps matching through the existing URL check on args.

## Test plan (all `-race`)

| Test | Covers |
|---|---|
| `TestStdioFlags_*` (cmd) | FR-004/005/006 mutual exclusion, `mcp_oat_` refusal, key-file errors, exit 4, no key in error text |
| `TestStdioCandidates_*` (cmd) | FR-003 order, TCP uses `resolveAPIKey`, socket sends no key, `--url` only |
| `TestBridge_RoundTrip_Socket` / `_TCP` | FR-001, Story 1: initialize/list/call/ping against mcp-go streamable server on a temp Unix socket and TCP; byte-identical results vs direct client |
| `TestBridge_ClientInfoUnchanged` | FR-011: server sees exact `clientInfo`; no `X-MCPProxy-Client` header |
| `TestBridge_CredentialHeader` | FR-005: `X-API-Key` on every POST/GET/DELETE, never in URL |
| `TestBridge_ServerRequestsAndNotifications` | Story 1.4: sampling request over POST SSE and GET stream reaches stdout; client response reaches server |
| `TestBridge_StdoutOnlyJSONRPC` | FR-012/SC-004: debug logging on; every stdout line parses |
| `TestBridge_ParseErrors` | FR-014: `-32700`, `-32600`, 32 MiB cap |
| `TestBridge_WaitForCore` / `_WaitExhausted` / `_WaitZero` | FR-007/008, Story 4 |
| `TestBridge_HTTPErrorOnInitialize` | FR-013: 401/404 body in JSON-RPC error, exit 1 |
| `TestBridge_ReplayAfterRestart` | FR-009/010, Story 5.1/5.3: server restarted on same socket; no client re-init; list_changed emitted |
| `TestBridge_UncertainNotResent` | FR-009, Story 5.2: handler that closes the connection after reading the body → `-32603`, handler call count 1 |
| `TestBridge_ProtocolVersionChanged` | Story 5.4 |
| `TestBridge_StatelessEra` | FR-009a: `Mcp-Method`/`Mcp-Name`/`MCP-Protocol-Version` headers, no session id, `Mcp-Param-*` after tools/list |
| `TestBridge_ShutdownOnEOF` / `_DeleteSession` | FR-015, SC-005 |
| `TestSelfReference_StdioBridgeEntry` (configimport) | FR-017 |
| `TestStdioBinary_RealCore` (cmd, Binary-tagged name) | SC-001/006 against a real `mcpproxy serve` on a temp data dir, with and without an agent token |

Windows: the socket-specific tests use the platform dialer helper; named-pipe round trip is covered by the existing `internal/socket` Windows tests plus a Windows-only bridge test that runs in the Windows CI leg.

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
