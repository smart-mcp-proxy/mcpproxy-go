# Tasks: `mcpproxy stdio` (Spec 141)

**Input**: [spec.md](spec.md), [plan.md](plan.md), [research.md](research.md), [contracts/cli.md](contracts/cli.md)
**Tests**: required (TDD). Every implementation task is preceded by its failing test. All tests run with `-race`.
**PR**: one implementation PR (`feat(cli): add mcpproxy stdio bridge`, `closes #1958`).

## Phase 1: Setup

- [ ] T001 Create `internal/stdiobridge/` package skeleton (`doc.go`) and `cmd/mcpproxy/stdio_cmd.go` registering an empty `stdio` command in `cmd/mcpproxy/main.go`.
- [ ] T002 Test helper `internal/stdiobridge/testserver_test.go`: mcp-go `server.NewStreamableHTTPServer` with tools `echo` and `count` (call counter), served on a temp Unix socket and on TCP; a scripted stdio client (pipes) that sends lines and reads parsed messages.

## Phase 2: Foundational (blocks all stories)

- [ ] T003 [P] Test `TestReader_*`: line framing (`\n`, `\r\n`, blank lines), 32 MiB cap, `-32700`/`-32600` synthesis (FR-014). Implement reader + `errors.go`.
- [ ] T004 [P] Test `TestWriter_*`: compact one-line output, concurrent writers never interleave. Implement writer goroutine.
- [ ] T005 Test `TestConn_PostResponses`: 202 for a notification, `application/json`, `text/event-stream` with server request + notification before the response, all reach the sink in order; a response with another id on the stream is dropped (`_SSEWrongIDDropped`); for a request, 202 / empty 200 / a JSON body with another id → uncertain (`TestBridge_EmptyOrWrongResponse`). Implement `conn.go` POST + `sse.go` (event id reported only at the terminating blank line).
- [ ] T006 Test delivery classification (FR-009 ordered table): dial error → undelivered; 404 from a trusted core → undelivered (re-open once, two sends in total); 404 over TCP or from an untrusted IPC peer → uncertain (`TestBridge_TCP404Uncertain`, `_UntrustedIPC404Uncertain`: handler records the call, answers 404, runs once); 401/403/400 → refusal; 502 after dispatch → uncertain (`_GatewayErrorAfterDispatch`); first `initialize` 404 over IPC and TCP → refusal, exit 1 (`_Initial404`); reset after the body was read or a POST stream that ends before its response → uncertain. `TestPeerUser` per OS. Implement classification, peer-user check and redirect refusal.

## Phase 3: User Story 1 — Claude Desktop without Node.js (P1) 🎯 MVP

- [ ] T007 [US1] Test `TestBridge_RoundTrip_Socket` and `_TCP`: initialize → initialized → tools/list → tools/call → ping; results equal a direct mcp-go client's (FR-001).
- [ ] T008 [US1] Test `TestBridge_ClientInfoUnchanged`: server-side hook records `clientInfo` byte-equal; no `X-MCPProxy-Client` header; `User-Agent: mcpproxy-stdio/<v>` (FR-011).
- [ ] T009 [US1] Test `TestBridge_ServerRequestsAndNotifications`: server sends `sampling/createMessage` during a tool call (POST stream) and `notifications/tools/list_changed` on the GET stream; both reach stdout; the client's sampling response reaches the server (Story 1.4).
- [ ] T010 [US1] Implement `bridge.go` dispatch: before `initialize` `server/discover` → `-32601`, other requests → `-32600`; synchronous `initialize` with session id, protocol version and instance id capture; synchronous `notifications/initialized` under the 10 s handshake timeout before the ready gate opens (refused / stalled → held requests fail, exit 1); held requests released concurrently after it; client cancellations resolved against the client's own pending table; GET stream after initialized with the FR-009a outcome table (`Accept: text/event-stream`, 405 none, 404 / dial failure end the generation, 4xx stop, drop/5xx resume with `Last-Event-ID` of the last complete event). Tests first: `TestBridge_InitializedOrdering`, `_InitializedStalls`, `_InitializedRefused`, `_BeforeInitialize`, `_ModernFirstFallback`, `_CancelHeldRequest`, `_CancelIDOverlap`, `_GETStreamResume`, `_GETStreamMidEventDrop`.
- [ ] T011 [US1] Test + implement `cmd/mcpproxy` `stdioCandidates` and read-only config loading (FR-002/003/005b): `--url` alone, the API key never read or sent, discovered TCP without credential, userinfo/apikey refused, credential over http to non-loopback refused — the same for a non-loopback http tray endpoint (remote); exclusive http(s) `MCPPROXY_TRAY_ENDPOINT`; IPC from a `unix://` env endpoint, else config `tray_endpoint`, else the socket of `--data-dir` (readiness-probed, so a stale socket or a `--system` socket of another uid falls through); `cfg.Listen` as https when `tls.enabled`; no candidate carries the API key — `TestStdioNoAdminKey`: with `MCPPROXY_API_KEY_FILE` pointing at a missing file and an `api_key` in the config, discovery still works and no request carries a key. `TestStdioConfigReadOnly`: fresh HOME → no file written; bad explicit `--config` → exit 4 with a live default core.
- [ ] T012 [US1] Test `TestStdioCommand_StdoutClean`: run the cobra command in-process with `--log-level debug` against the test server; every stdout line parses; logs present on stderr (FR-012, SC-004). Implement logger wiring (stderr only).

## Phase 4: User Story 2 — scoped credentials (P1)

- [ ] T013 [P] [US2] Test `TestStdioFlags_Credential`: `--key`, `--key-file` (`~`, trim), `MCPPROXY_STDIO_KEY`, precedence, `--key`+`--key-file` → exit 4, empty/unreadable file → exit 4, `mcp_oat_` → exit 4, key never in output (FR-004/005).
- [ ] T014 [US2] Test `TestBridge_CredentialHeader`: `X-API-Key` on POST/GET/DELETE, never in the URL; socket candidate without a flag credential sends none.
- [ ] T015 [US2] Test `TestBridge_HTTPErrorOnInitialize`: 401 with body → JSON-RPC error with the core text, stderr line, `Run` returns the exit-1 error; 403 on a later request → error for that request only; a 404 from a trusted core re-opens the session instead; a first-`initialize` 404 is a refusal (T022a `EndpointGone404`) (FR-013, FR-009).
- [ ] T015b [US2] Test + implement the per-connection IPC peer check and credential containment: `TestBridge_ForeignPeerNoCredential`, `_PeerCheckEveryConnection`, `_DiscoveredTCPNoKey` (FR-003/004).
- [ ] T015c Test + implement `TestBridge_UntrustedGateway403Uncertain`, `_TwoUndeliveredTerminal`, `_CancelNotResent`, `_StateChangeUncertainNonRecoverable`, `_GETWithoutSessionID`, `_RedactionEnvelopeWithheld`, `_RedactionKeyCollision` (FR-005/009/009a), and `TestStdioFlagErrorStdoutEmpty` (FR-019).
- [ ] T015d Test + implement `TestStdioCredentialPinned`, `TestStdioCredentialShape`, `TestBridge_HandshakeJSONRPCError200`, `_HandshakeInvalidResult`, `_OldCoreNoScopedCredential`, `_AnswerWithoutInstanceID`, `_HTTPNoProxyLocalhostLiteral`, `_CutoverStateInFlightNonRecoverable`, `_ReplayWaitsOnClientReply` (FR-003/004/005b/009/009b), and the FR-017 root-flag case `mcpproxy --log-level warn stdio` in `TestSelfReference_Stdio`.
- [ ] T015e Test + implement `TestBridge_ScopedIPCReplacedAfterReady`, `_ScopedFastRestartUndelivered`, `_ScopedIdleRestartViaGET`, `_RedactionRebuiltCredential`, `_RedactionNumericCredential`, `_OldPOSTStreamAfterCutover`, `_InitializePingReply`, `_Notification202Accepted`, `TestStdioSystemPathOnly` (FR-002/003/005/009/009a); import matcher root-flag scan (`--flag=value`, shorthand, `--`).
- [ ] T015f Test + implement `TestBridge_ResponseQueuedAcrossCutover`, `_GETRequestQueuedAcrossCutover`, `_NoRecoveryAcrossTransportKind`, `_KeylessIPCReplacedByOlderCore`, `_RedactionEscapedRebuild`, `_ReplayUsesOriginalInitializeID`, `TestStdioURLContainsCredential`, `TestStdioPackagedHintNoArgv` (FR-002/003/005/005b/009a/009b).
- [ ] T015g Test + implement `TestBridge_SelectorCredentialRefused`, `_SessionIDCarriesCredential`, `_StderrRebuiltCredential`, `_StateFIFOOrder`, `_CancelRightAfterRequest`, `_UncertainStateBlocksQueue`, `_TCPGuardedDowngradeUncertain`, `_CutoverDuringPartialWrite`, `_ResumeAfterPrimingEvent`, `_ShutdownLetsCallFinishAndDeletes`, `_UntrustedRedirectUncertain`, `TestStdioDataDirEnvSelectsConfig`, `TestStdioFlagErrorNoEcho` (FR-002/005/009/009a/015/019).
- [ ] T015h Test + implement `TestBridge_StateFIFOResendKeepsSlot`, `_ServerRequestIDCarriesCredential`, `_InitializeConnResetUncertain`, `_GETRedirectAnd204Stop`, `_ShutdownInitializeAtGraceBoundary`, `_ExplicitHTTPSViaProxyReady`, `TestStdioDataDirLegacyAmbiguous` (FR-002/005/007/009/009a/015); `stdio` sets `SilenceUsage`.
- [ ] T015i Test + implement `TestBridge_OutboundCredentialRefused`, `_CancelledStateChangeKeepsSlot`, `_GETInstanceMismatchDiscarded`, `_ShutdownUnobservedSession`, `_InitializeResultWithheld`, `TestStdioDataDirReference` (FR-002/005/009/009a/015).
- [ ] T015j Test + implement `TestBridge_WithheldErrorIDFallback`, `_InstanceCheckBeforeTable`, `_SSEIDInvalidDiscarded`, `_ReplayCausalOrder`, `TestStdioTCPFallbackOnlyWhenSocketDisabled`, `TestStdioCredentialQuoteRefused`, and the `windows`-tagged `TestPipe_*` tests (FR-003/004/005/009/009a/009b/014/016).
- [ ] T015a [US2] Test `TestStdioFailClosed`: with discovery an unprefixed credential (a typo, and the API key itself) → exit 4; `mcp_agt_`/`mcp_cli_` are left to the core; with `--url` an unprefixed credential is sent (FR-005a). `TestStdioCredentialPinned`. Test `TestBridge_CredentialRedacted`, `_JSONRPCErrorBodyRelayed`, `_RedirectNotFollowed`, `_JSONRPCErrorRedacted`, `_SuccessRedacted` (also JSON-escaped), `_SSERedacted`, `_KeyInMemberName` (incl. a nested `id`), `_KeyInClientID`, `_RefusalTrimBoundary` (FR-005, FR-013, FR-005b).
- [ ] T016 [US2] Implement credential resolution, the prefix rule, redaction at the writer and error mapping.

## Phase 5: User Story 3 — endpoint selection (P2)

- [ ] T017 [P] [US3] Test `TestStdioFlags_Endpoint`: `/mcp`, `--server` (escaped), `--profile` (escaped), `--routing all|code|call`, bad routing, two selectors, `--url` + selector → exit 4 (FR-006). Implement.

## Phase 6: User Story 4 — client starts first (P2)

- [ ] T018 [US4] Test `TestBridge_WaitForCore`: socket appears after 1 s; held `initialize` succeeds. `_WaitExhausted`: `--wait 300ms`, pending request gets the not-running error, stderr one line, exit 1. `_WaitZero`: fails at once with no core; `_WaitZeroLiveCore`: one sweep reaches a running core; `_WaitZeroTwoStalledCandidates`: ends within 4 s (FR-007/008, SC-002).
- [ ] T018a [US4] Test `TestBridge_ReadyHangsBounded` (a `/ready` that never answers does not exceed a positive wait budget; at `--wait 0` one 2 s attempt) and `TestBridge_URLWithoutReady` (a `--url` target without `/ready`), `_ExplicitAnswerAfter3s` (one POST, success), `_ExplicitSlowPreSend` (pre-send stall bounded by the attempt timeout, retried), `_HandshakeStalls` (a `--url` target that accepts and never answers `initialize`: uncertain error, exit 1 after 10 s), `_ReplayStalls`, `_SlowCallNotCut` (a 12 s call on an established session completes).
- [ ] T019 [US4] Implement the wait loop (`GET /ready` = 200 for IPC and discovered TCP candidates, for explicit ones the first `initialize` POST on the MCP transport (pre-send phase under the attempt timeout, the answer under the 10 s handshake timeout; no separate TCP probe), attempt timeout `min(2 s, remaining)`, backoff 100 ms→1 s, candidates re-evaluated per attempt), the 10 s handshake timeout, and request holding.

## Phase 7: User Story 5 — core restart (P2)

- [ ] T020 [US5] Test `TestBridge_ReplayAfterRestart`: stop and restart the server on the same socket between two `tools/call`; second call succeeds; server saw a second `initialize` with the cached params; client received `notifications/tools/list_changed`; client never re-initialised (FR-009/010, SC-003). `_FastRestartOldIDAccepted`: the fixture accepts any well-formed session id (as mcp-go's default manager does) and is already listening when the call is sent; the instance guard's 404 makes the bridge replay `initialize` and `set_profile` first, and the call runs on the replayed profile (FR-009c). `_IdleRestartViaGET`: no client message after the restart; the GET stream's 404 re-opens the session and a later server notification reaches stdout.
- [ ] T021 [US5] Test `TestBridge_UncertainNotResent`: handler reads the body, increments the counter, hijacks and closes → client gets `-32603` "may have been processed"; counter stays 1.
- [ ] T022 [US5] Test `TestBridge_ProtocolVersionChanged`: replay answered with a different `protocolVersion` → pending requests error, exit 1.
- [ ] T022a [US5] Test `TestBridge_CapabilitiesChanged`, `TestBridge_EndpointGone404` (Story 5.5), `TestBridge_TruncatedPOSTStream` (uncertain, not resent), `TestBridge_StaleServerRequestResponseDropped`, `_ServerRequestIDReused` (new core reuses the id; old reply after the new request), `_ReplyPOSTFindsRestart` (the reply's own POST hits the restart: dropped, not resent), `_CoreCancelTranslated` (FR-001), in `TestBridge_ReplayAfterRestart` a `set_profile` call replayed before the held request, `_UpstreamSetProfileNotReplayed` (`/mcp/s/<server>`: call counter stays 1), `_DirectModeSetProfile`, `_TCPSetProfileNonRecoverable`, `_IPCLostTCPFallbackWithProfile`, `_LateStateAnswerAfterCutover`, `_StateRequestsSerialised`, `_ReplayedSetProfileIsError` (FR-009/009b).
- [ ] T023 [US5] Implement re-open with session-state replay (FR-009b: `set_profile` off `/mcp/s/`, replayed with a trusted core only, a recorded profile blocks recovery onto an untrusted target), capability comparison, the serialised state-change queue, generation cutover for in-flight state-changing requests, bridge-unique server-request ids bound to their generation, resend of undelivered requests and notifications (two sends in total).
- [ ] T024 [US5] Test `TestInstanceGuard` in `internal/server` (header on MCP paths and `/ready`; mismatching request header → 404 before auth, handler never called; no header → unchanged), then implement `internal/server/instance_guard.go` and wire it in front of the MCP mux (FR-009c). The bridge sends the recorded id on every POST/GET/DELETE.

## Phase 8: User Story 6 — clean exit (P1)

- [ ] T025 [US6] Test `TestBridge_ShutdownOnEOF`: in-flight slow call completes within 2 s grace, DELETE sent with session id, `Run` returns nil within 5 s (SC-005). `_ShutdownOnCancel`: ctx cancel behaves the same. `_ShutdownStdoutBlocked`: stdout never read → still returns within 5 s. `_ShutdownPartialRead`: the client reads a prefix of a large frame, stops, closes stdin → returns within 5 s (the frame may stay truncated, FR-012).
- [ ] T026 [US6] Implement shutdown; command installs SIGINT/SIGTERM handler, second signal → `os.Exit(130|143)`.

## Phase 9: Import guard, binary check, docs

- [ ] T027 [P] Test `TestImport_SkipsStdioBridgeEntry` / `TestIsMCPProxyCommand` in `internal/configimport`: `mcpproxy stdio`, `/abs/path/mcpproxy stdio --key-file x`, `…\\mcpproxy.exe stdio`, `--url <this instance>` and `--url=<this instance>` match; `--url <other host>`, `mcpproxy serve`, `other stdio`, `mcpproxy` without args do not (FR-017). Implement in `self_reference.go`.
- [ ] T028 Manual real-core check: build `mcpproxy`, start `serve` on a temp data dir, bridge with no key (admin), with an agent token (scoped tool list), with a bad token (401, exit 1), and across a core restart (re-open + `list_changed`); record the result in the PR (SC-001/003/006).
- [ ] T029 [P] Docs: `docs/cli/stdio-command.md` (flags, auth over socket vs TCP, endpoints, waiting/restart, exit codes, difference from `serve --listen ""`, security note); `docs/setup.md` Claude Desktop section leads with `mcpproxy stdio`, keeps `mcp-remote`; link from `docs/cli-management-commands.md`; docs site sidebar/allowlist if the page is published (FR-018).
- [ ] T030 `--help` text and `--help-json` check (FR-019); `TestStdioCommand_HelpJSON` (through the real root command: exits 0, reads no config, dials nothing, also with `--system`).

## Phase 10: Polish

- [ ] T031 Both golangci-lint v2 runs (bare and `--build-tags server`), `go test -race ./internal/stdiobridge/... ./internal/configimport/... ./cmd/mcpproxy/...`, `./scripts/test-api-e2e.sh`, Windows build `GOOS=windows go build ./cmd/mcpproxy`; the `windows`-tagged named-pipe tests (`TestPipe_RoundTrip`, `TestPipe_PeerCheckEveryConnection`, `TestPipe_ReconnectAfterServerRestart`) pass in the Windows CI job.
- [ ] T032 File follow-up issues: Connect wizard writes `mcpproxy stdio` for Claude Desktop (+ status/disconnect/undo recognition); runtime loop guard for a hand-added `mcpproxy stdio` upstream; `mcp_oat_` support.
- [ ] T033 CLAUDE.md "Recent Changes" entry at merge.

## Dependencies

- Phase 2 blocks all stories. US1 (T007–T012) is the MVP and blocks US4/US5 (they extend `bridge.go`). US2, US3, T027 and T029 are independent of each other ([P]).
