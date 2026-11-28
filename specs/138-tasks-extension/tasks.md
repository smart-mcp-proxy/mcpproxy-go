# Tasks: Long-running tool calls through MCP tasks (Spec 138)

**Input**: [spec.md](spec.md), [plan.md](plan.md)
**Tests**: required (TDD). Each test task comes before the code it covers and must fail first.

## Phase 1: PR-1 protocol model (`internal/mcptasks`, no behaviour change)

- [ ] T001 [P] Failing tests for constants, `Era`, `Status.Valid`/`IsTerminal` in `internal/mcptasks/protocol_test.go`
- [ ] T002 [P] Failing codec tests in `internal/mcptasks/task_test.go`: 2025 create (wrapped) and get (flat), 2026 create and get (flat, `resultType`, `ttlMs`, `pollIntervalMs`, `result`/`error`/`inputRequests`), nil TTL, `FromLegacy`/`ToLegacy`, the ext-tasks spec examples decoded verbatim, round trips 2025 → neutral → 2026 → neutral
- [ ] T003 [P] Failing tests for `ParseToolCallResponse` in `internal/mcptasks/parse_test.go`: plain result, `isError` result, 2025 task, 2026 task, `resultType: "complete"`, `task: null`, task without id, malformed JSON
- [ ] T004 [P] Failing tests for `DetectSupport` and `ParseToolSupport` in `internal/mcptasks/support_test.go`
- [ ] T005 [P] Failing table test for `Decide` in `internal/mcptasks/route_test.go`: every row of the plan's route table plus `absent` and `unknown`
- [ ] T006 [P] Failing tests for `NewTaskID`, `ClampTTL`, `ClampPollInterval` in `internal/mcptasks/ids_test.go`
- [ ] T007 Implement `protocol.go`, `task.go`, `parse.go`, `support.go`, `route.go`, `ids.go`, `doc.go` until T001–T006 pass
- [ ] T008 `go test -race ./internal/mcptasks/...`, both golangci-lint v2 runs, CLAUDE.md Recent Changes line

## Phase 2: PR-2 proxy-run tasks for clients

- [ ] T009 Failing registry tests in `internal/mcptasks/registry_test.go`: create/get/wait/cancel, binding mismatch = not found, limits per principal and global, TTL expiry + expired-id answer + ring bound, cancel of an ended task, `Wait` returns on caller cancel, `OnEnd` exactly once, `CancelServer`, `Close`
- [ ] T010 Implement `internal/mcptasks/registry.go`
- [ ] T011 Failing config tests: `tasks.*` defaults, validation, env `MCPPROXY_TASKS_ENABLED`, hot reload (`internal/config`)
- [ ] T012 Implement the `tasks` config object (all wiring points)
- [ ] T013 Failing e2e tests in `internal/server/mcp_tasks_e2e_test.go`: User Story 1 (1–5), capability only on `2025-11-25` sessions, `tasks/list` not found, listing with and without tasks
- [ ] T014 Failing gate-matrix test (US3-1, SC-002): ≥ 10 refusals byte-for-byte equal with and without `params.task`, no task created
- [ ] T015 Failing activity tests: one row per ending (result, client, ttl, server_change, shutdown), task metadata, no rows for polls
- [ ] T016 Failing AST guard: each call entry point has exactly one task hand-off before its upstream dispatch; failing route-list test: interceptor on every Streamable HTTP route
- [ ] T017 Implement `internal/server/mcp_tasks_intercept.go` and `mcp_tasks_handoff.go`, wire the hand-off into `handleCallToolVariant`, the direct handler, the `/mcp/s/<server>` handler and `handleCodeExecution`, listing projection, server-change and shutdown cancellation
- [ ] T018 `docs/features/tasks.md`, activity-log docs, config reference, CLAUDE.md

## Phase 3: PR-3 upstream tasks (needs Spec 137 PR-1)

- [ ] T019 Failing tests with a fixture upstream built on mcp-go task tools: US2 1–6, unsolicited task → error, epoch change → `failed`/`upstream_reset`, `await_upstream_task` timeout cancels upstream
- [ ] T020 Implement `internal/upstream/core/tasks.go` (support capture, `CallToolAsTask`, get/result/cancel) and `internal/server/mcp_tasks_upstream.go`; enable "forwarding available" in `Decide`'s input
- [ ] T021 Docs

## Phase 4: PR-4 input during a task (`closes #2043`)

- [ ] T022 Failing relay tests: US4 1–3, unknown upstream task id declined
- [ ] T023 Implement the clientrelay task resolver
- [ ] T024 Docs

## Phase 5: PR-5 2026 era (blocked on Spec 058 T041)

- [ ] T025 Failing tests with 2026 fixtures: US5 1–3, `Mcp-Name` check, `tasks/update` forwarding
- [ ] T026 Implement the per-leg 2026 switch
- [ ] T027 Docs

## Dependencies

PR-1 → (PR-2 ∥ PR-3) → PR-4. PR-3 also needs Spec 137 PR-1. PR-5 needs Spec 058 T041 and PR-4.
