# Tasks: Server outcomes on tool search and tool lists

**Input**: [plan.md](plan.md), [spec.md](spec.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/](contracts/)
**Tests**: required. A test task comes before its implementation and must fail first.
**PRs**: slice 1 = phases 1–4, slice 2 = phase 5, slice 3 = phase 6. Phase 7 closes the spec.

## Phase 1: Setup

- [x] T001 [P] Write failing tests for `agent_server_outcomes` (nil = on, JSON round trip, invalid env value refused, env override not written to the file, change reported on hot reload) in `internal/config/agent_server_outcomes_test.go` and `internal/runtime/config_hotreload_test.go`
- [x] T002 Implement the field, accessor and `MCPPROXY_AGENT_SERVER_OUTCOMES` override in `internal/config/config.go`, the changed-field entry in `internal/runtime/config_hotreload.go`, and regenerate `schema/mcp_config.schema.json` (`TestSchemaInSync`)

## Phase 2: Foundational (blocks every story)

- [x] T003 [P] Write failing test in `internal/health/agent_messages_test.go`: every `StatusOrder` value except `ready` has a message of at most 20 words; one entry is at most 40 tokens; the two sentences fixed by the spec match
- [x] T004 Add `AgentMessages` in `internal/health/agent_messages.go`
- [x] T005 Write a characterization test of the `health` object `GetAllServers` returns for each state (ready, connecting, sign-in from missing, expired and undecryptable token, call-time sign-in, quarantined, quarantined and signed out, disabled, missing secret, config error, retry stopped, service wait) in `internal/runtime/server_health_test.go`; it passes before and after T006
- [x] T006 Extract the per-server calculator input from `GetAllServers` in `internal/runtime/runtime.go` into `internal/runtime/server_health.go`, as its own commit; point the source-level flag test in `internal/runtime/oauth_undecryptable_calltime_test.go` at the new file
- [x] T007 Write failing tests for `ServerStatuses` in `internal/runtime/server_statuses_test.go`: same status and first action as `GetAllServers` for every T005 state; a server `include` rejects is not read; a removed server is absent; no storage write, no activity row, no connection attempt; nothing without a supervisor
- [x] T008 Implement `ServerStatuses` in `internal/runtime/server_statuses.go`
- [x] T009 Write failing tests for `DiscoveryReady` in `internal/runtime/discovery_ready_test.go`: discovery pending, first index update running (hold the profile rebuild), empty-ready, all-held, stamp of an older connection, a later pass on a ready server never reports not ready, mark cleared when the pass fails
- [x] T010 Implement `DiscoveryReady` in `internal/runtime/discovery_ready.go` and set/clear the mark in `applyInventoryGuarded` in `internal/runtime/lifecycle.go`
- [x] T011 Write failing collector tests in `internal/server/server_outcomes_test.go`: order by action then name, cap 20 and count, `connecting` overlay, either switch off gives nothing, upstream error text never appears
- [x] T012 Implement the collector in `internal/server/server_outcomes.go`

**Checkpoint**: outcomes can be computed for any scope; nothing is client-visible.

## Phase 3: User Story 1 - The agent learns a server needs a sign-in (P1) 🎯 MVP

**Goal**: `retrieve_tools` carries the outcomes.
**Independent test**: a ready stdio fixture and an OAuth fixture without a token; exactly one outcome, `sign_in_required`.

- [x] T013 [US1] Write failing tests in `internal/server/server_outcomes_retrieve_test.go`: the independent test; key absent when all are ready; zero-result sentence at the front and absent with results; `server` selector (ready selected with another unavailable, unavailable selected without indexed tools, unknown); every surface that offers `retrieve_tools`, the code-execution surface included
- [x] T014 [US1] Add the golden `internal/server/testdata/retrieve_unavailable_servers.golden.json` and a test that the three existing goldens are unchanged with all servers ready and with either switch off
- [x] T015 [US1] Write failing delivered-text tests under a restrictive limit with zero, one and many tools: array, count and sentence complete; entries dropped from the end and counted; limit too small for one entry; `server_instructions` dropped first; the array fits but the back-up lands on its last `}` (seven entries, two tools, limit 1,500); one cache entry for two or more tools, none for zero or one, in `internal/server/server_outcomes_truncation_test.go`
- [x] T016 [US1] Add the protected length to `internal/truncate/truncator.go` (test in `internal/truncate/truncator_test.go`: output without it unchanged), then implement attach, key order and truncation fit in `internal/server/server_outcomes_retrieve.go` and call it from `handleRetrieveToolsWithMode` in `internal/server/mcp.go`

## Phase 4: User Story 2 - A scoped agent never learns about servers outside its reach (P1)

**Goal**: reach is a hard boundary for the new keys.
**Independent test**: the Spec 118 pinned-token fixture with every out-of-reach server unavailable; no byte differs from the same call with those servers ready.

- [x] T017 [US2] Write the reach matrix in `internal/server/server_outcomes_reach_test.go`: agent token, pinned token, stale pin (no key), profile-bound client, URL profile, `set_profile` that differs from binding and URL, anonymous, administrator; out-of-reach selector; byte comparison (SC-002); `hidden_by_profile` unchanged. Prove that it bites by widening the predicate once
- [x] T018 [US2] Fix what T017 finds in `internal/server/server_outcomes_retrieve.go`
- [x] T019 [P] Document the keys, statuses, both switches and the disabled-server cost in `docs/features/agent-instructions.md`, `docs/configuration.md` and `docs/configuration/config-file.md`; add the line to `CLAUDE.md` by hand; run `make swagger` if the config schema is exposed there
- [x] T020 Measure `retrieve_tools` p95 on the 3,000-tool fixture with the feature on and off (SC-005) and put the numbers in the PR body

**Checkpoint**: slice 1 PR.

## Phase 5: User Story 3 - Direct-mode clients see the outcomes on tools/list (P2)

**Goal**: result `_meta` on surfaces that list upstream tools.
**Independent test**: direct `tools/list` with one connecting server in reach; `_meta` set, `tools` bytes unchanged.

- [x] T021 [US3] Write failing tests in `internal/server/server_outcomes_list_test.go`: direct, single-server (own server only), `auto` direct rungs, profile URL; request with a cursor carries nothing; default, call-tool and code-execution surfaces never carry it; `tools` bytes equal; `set_profile` choice does not change the listing's reach; a client bound to one profile that lists on another allowed profile URL sees only servers of the URL profile; agent and pinned tokens; both switches
- [x] T022 [US3] Move the listing scope of `filterDirectModeToolsForAuth` in `internal/server/mcp_direct_scope.go` into a helper both use, then implement the hook in `internal/server/server_outcomes_list.go` and register it with the other hooks in `internal/server/mcp_routing.go`
- [x] T023 [P] [US3] Document the `_meta` keys in `docs/features/agent-instructions.md`

**Checkpoint**: slice 2 PR.

## Phase 6: User Story 4 - describe_tool explains why a known id is missing (P3)

**Goal**: `server_unavailable` for an in-reach id on an unavailable server.
**Independent test**: a disconnected server; two ids, one real and one invented, differ only in `id`.

- [X] T024 [US4] Write failing tests in `internal/server/server_outcomes_describe_test.go` for every row of `contracts/describe-tool.md`, on both surfaces; the same denied id with and without its index document, byte for byte, also with an admitted sibling that differs only in case; an indexed held tool and an unknown name give the same answer (equal but for the id), on a disconnected server and on a connected one that is `sign_in_required`; on the latter a usable tool still returns its definition; the case-correction hint is unchanged for a ready server
- [X] T025 [US4] Move the scope and policy gates of `toolVisibleToSession` into a shared helper in `internal/server/mcp_visibility.go` with no behaviour change
- [X] T026 [US4] Implement the outcome step in `internal/server/mcp_describe_tool.go` and in `singleServerDescribeHandler` in `internal/server/mcp_single_server.go`
- [X] T027 [P] [US4] Document the answer in `docs/features/agent-instructions.md`

**Checkpoint**: slice 3 PR.

## Phase 7: Polish

- [x] T028 Run `quickstart.md` against a scratch instance, including the SC-001 agent trial, and record the result in `specs/128-server-list-outcomes/quickstart.md`

## Dependencies

- Phase 1 and 2 before every story. T006 before T008; T008 and T010 before T012.
- US1 before US2 (US2 tests what US1 attaches). US3 and US4 need slice 1 only and are independent of each other.

## Parallel examples

- T001 and T003 (different packages). T019 beside T017. In slices 2 and 3 the docs tasks beside the code.

## Implementation strategy

Slice 1 is the MVP and is useful alone. Slices 2 and 3 follow as separate PRs.
Before each PR: race tests of the touched packages, both lint runs, and one codex round.
