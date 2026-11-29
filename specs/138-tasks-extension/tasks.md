# Tasks: Long-running tool calls through MCP tasks (Spec 138)

**Input**: [spec.md](spec.md), [plan.md](plan.md)
**Tests**: required (TDD). Each test task comes before the code it covers and must fail first.

## Phase 1: PR-1 protocol model (`internal/mcptasks`, no behaviour change)

- [ ] T001 [P] Failing tests for constants, `Era`, `Status.Valid`/`IsTerminal` in `internal/mcptasks/protocol_test.go`
- [ ] T002 [P] Failing codec tests in `internal/mcptasks/task_test.go`: `AttachLegacyOutcome` / `LegacyOutcome` (successful, `isError`, failed with data, cancelled), 2025 create (wrapped) and get (flat), 2026 create and get (flat, `resultType`, `ttlMs`, `pollIntervalMs`, `result`/`error`/`inputRequests`), nil TTL, `FromLegacy`/`ToLegacy`, the ext-tasks spec examples decoded verbatim, round trips 2025 → neutral → 2026 → neutral
- [ ] T003 [P] Failing tests for `ParseToolCallResponse` and `ParseOrdinaryResponse` in `internal/mcptasks/parse_test.go` (pre-2025 `EraNone` cases with stray `resultType` included): plain result, `isError` result, 2025 task, 2026 task, `resultType: "complete"`, `task: null`, task without id, malformed JSON, wrong-era handles, MRTR, and for ordinary responses either handle shape next to `content` and a valid 2025 result with an unrelated `resultType`
- [ ] T004 [P] Failing tests for `DetectSupport` and `ParseToolSupport` in `internal/mcptasks/support_test.go`
- [ ] T005 [P] Failing table test for `Decide` in `internal/mcptasks/route_test.go`: every row of the plan's route table plus `absent` and `unknown`
- [ ] T006 [P] Failing tests for `NewTaskID`, `ValidTaskID`, `TaskRef`, `ClampTTL`, `ClampPollInterval` in `internal/mcptasks/ids_test.go`
- [ ] T007 Implement `protocol.go`, `task.go`, `parse.go`, `support.go`, `route.go`, `ids.go`, `doc.go` until T001–T006 pass
- [ ] T008 `go test -race ./internal/mcptasks/...`, both golangci-lint v2 runs, CLAUDE.md Recent Changes line

## Phase 2: PR-2 proxy-run tasks for clients (needs Spec 137 PR-1)

- [ ] T009 Write `addendum-proxy-run.md` (plan "PR-2 design addendum") and run its review to clean, then failing registry tests in `internal/mcptasks/registry_test.go`: create/get/wait/cancel; binding mismatch and malformed id = not found; per-principal (shared across surfaces) and global limits, with slots released only when the worker has returned and the create response has settled, in both orders (worker first, settle first); `max_retained` / global and per-principal record slots without early eviction and one-time global and per-principal byte charges; TTL expiry and expired answer only for the owner's binding; tombstone bound; cancel of an ended task; races of cancel against completion, TTL and `CancelServer` with exactly one `OnEnd`; late worker return discarded; panic → `failed`; waiter limit and `Wait` on caller cancel; `Close`
- [ ] T010 Implement `internal/mcptasks/registry.go`
- [ ] T011 Failing config tests: `tasks.*` defaults, validation (`max_retained` below `max_active`, `max_retained_bytes` below the largest response limit and non-positive TTLs rejected), env `MCPPROXY_TASKS_ENABLED`, hot reload (`internal/config`)
- [ ] T012 Implement the `tasks` config object (all wiring points)
- [ ] T013 Failing e2e tests in `internal/server/mcp_tasks_e2e_test.go`: User Story 1 (1–5) incl. the staged-rotation, other-surface and lost-reach cases; capability only on task-capable sessions; task-capability by negotiated version on every surface incl. `/mcp/s/<server>` (an older session with a `2025-11-25` header gets nothing), task methods on every task-capable request and `-32601` elsewhere; anonymous vs API key vs replaced API key on one surface; `params.task` stripped on every transport incl. stdio; `tasks/list` not found; FR-016 wire fixtures (completed, `isError`, failed with error data, cancelled, waiter cancel); listing with and without tasks (forbidden and required tools); hot disable: an opted-in call on a task-capable session gets `-32601` with nothing run, a plain call runs synchronously (charged once), both sides of the race; existing handles still answer get/result/cancel, also from a session opened after the disable; a task whose TTL passes before its create response is written gets the expiry error (running and already-completed cases); slow `tasks/result` readers while tasks complete and expire stay within `max_retained_bytes`; waiter disconnect vs explicit cancel
- [ ] T014 Failing gate-matrix test (US3-1, SC-002): ≥ 10 admission refusals with and without `params.task`, split by shape (a JSON-RPC refusal identical; an `isError` refusal arriving on opt-in as the D7 `-32603` error carrying the same message and the tool result), no task allocated, nothing dispatched; US3-2 send-time refusal (a JSON-RPC error → `failed`, an `isError` result → `completed`) and replacement between admission and send; token-rate refusal gives no handle; a queue shed inside a task gives one row
- [ ] T015 Failing activity and logging tests: a truncated task result has no `read_cache` page; scoped callers see a task row's metadata without its payload; a forwarding-policy change between admission and the first send, and between retries, fails the task before sending; one row per ending (result, client, ttl, server_change, shutdown) with request id and work session; `task.ref`, never the id; no rows for task methods; debug logs name ref, server, tool, mode, transitions; no proxy id or `Mcp-Name` value in any log line
- [ ] T016 Failing guard tests: AST check that each eligible entry point (`handleCallToolVariant`, `makeDirectModeHandler`) calls `taskHandoff` once before dispatch; route-list test requiring the interceptor on every Streamable HTTP mount; probe and response-seam tests on the stateful transport with JSON and SSE framings and interleaved notifications; blocked and failed create-response writes; rate charge taken once for task routes and still taken for `code_execution` sub-calls
- [ ] T016a Extract `Manager.PrepareCall` and the shared dispatch-and-result continuation for both entry points first, with parity tests over every dispatch-error branch (queue shed, stale target, disconnected, output-policy refusal, ordinary failure) on the synchronous path, before the hand-off is wired in
- [ ] T017 Implement `internal/server/mcp_tasks_intercept.go` (interceptor, response seam with typed decisions, initialize and before-call-tool hooks, fresh reach snapshot, task principal, surface table, proxy-run relay liveness, the pre-PR-4 task-input guard in clientrelay, `notifications/cancelled` for intercepted waiters, write deadlines with `Unwrap` on every writer wrapper, the response lease, delivery queue bounds, the single locked decision point, the shared-ingress ambiguity rule, the frozen forwarded header set and its digest with a live-policy comparison before every send and retry (also carried into PR-3 control sends), cache-free truncation of task results (no `read_cache` page or key), administrator-only task payloads in activity and history, authorization-fact re-checks, progress suppression, the send-commit gate, the result-size cap, the egress-only related-task merge, probe marking, the upstream HTTP trace bypass for proxy-run exchanges (trace-enabled tests; ordinary calls still traced), the D7 JSON-RPC mapping of tool-result refusals on opted-in calls, redaction of proxy-id-shaped strings in every recorded and diagnostic copy, the draining `capabilities.tasks {cancel}` advertisement, the `refuseTaskOptIn` helper in every non-eligible built-in with its AST guard, raw classification of ordinary `tools/call` responses (FR-014), the support-change listing projection, the `AddBeforePing` probe cell, result-metadata removal), the charged-dispatch marker in managed admission and `mcp_tasks_handoff.go` (hand-off at the two seams (`handleCallToolVariant`, `makeDirectModeHandler`), listing projection, server-change and shutdown cancellation, `OnEnd` activity writer)
- [ ] T018 `docs/features/tasks.md`, activity-log docs, config reference, CLAUDE.md

## Phase 3: PR-3 upstream tasks (needs PR-2)

- [ ] T019 Write `addendum-upstream.md` (plan D-D) and run its review to clean, then failing tests with a fixture upstream built on mcp-go task tools: the PR-3 list in plan.md "PR breakdown" and the addendum's
- [ ] T020 Implement `internal/upstream/core/tasks.go` (support captured with the session generation, raw-decode `CallTool`, `CallToolTask` with TTL and tuple checked at send, get/result/cancel under the session gate with tuple checks at send and no retry, claim reservations before the create and claims held until the upstream task is confirmed terminal and every control exchange has ended, stored upstream auth context, response limits on task responses, result consistency, raw `tasks/result`, `ResetUpstream` on invalidation), `internal/upstream/managed/tasks.go`, and `internal/server/mcp_tasks_upstream.go` (closure, related-task metadata removed before history/cache/logs and added only when served, awaited route with internal cancel and settle, listing refresh on support change); extend the trace bypass to creates and control exchanges; the era gate; set "forwarding available"
- [ ] T021 Docs

## Phase 4: PR-4 input during a task (`closes #2043`)

- [ ] T022 Write `addendum-input.md` (plan D-E) and run its review to clean, then failing relay tests: the PR-4 list in plan.md "PR breakdown"
- [ ] T023 Implement the addendum
- [ ] T024 Docs

## Phase 5: PR-5a client leg (after Spec 058 T041) and PR-5b upstream leg (after T044)

- [ ] T025 Write `addendum-2026.md` (plan D-F) and run its review to clean
- [ ] T026 PR-5a: failing tests for the client leg (US5 1–3, the FR-027 client items; if it lands first, the mixed pair it makes possible; if second, both mixed pairs and modern/modern), then the switch
- [ ] T027 PR-5b: failing tests for the upstream leg (the FR-027 upstream items; if it lands first, the mixed pair it makes possible; if second, both mixed pairs and modern/modern), then the switch
- [ ] T028 Docs

## Dependencies

Spec 137 PR-1 → PR-2. PR-1 → PR-2 → PR-3 → PR-4. PR-5a needs PR-4, T025 and Spec 058 T041; PR-5b needs PR-4, T025 and Spec 058 T044.
