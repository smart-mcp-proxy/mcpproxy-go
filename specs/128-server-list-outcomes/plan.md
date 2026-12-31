# Implementation Plan: Server outcomes on tool search and tool lists

**Branch**: `128-server-list-outcomes` | **Date**: 2026-12-31 | **Spec**: [spec.md](spec.md)

## Summary

`retrieve_tools`, the `tools/list` of surfaces that list upstream tools, and `describe_tool` name the
servers in the caller's reach that are not usable now, each with one status from the existing display
vocabulary and one fixed sentence. One runtime reader gives `status` + first action per server from the
same health inputs the operator surfaces use. One collector in `internal/server` turns that into a capped,
ordered list for a scope that the calling surface passes in. Three slices, one PR each.

## Decisions (root session, open to Algis's veto)

These were not settled by the spec. The root triage session decided them on 2026-12-31 under the standing
rules (security first, no surprise after an update, no new schema work without a request). They are not
Algis's words; overrule them on this PR.

1. **`advertise_upstream_servers: false` means no outcomes at all**, on every surface, including the FR-006
   sentence and the FR-009 describe answer. That setting promises that server names stay out of client
   context, and an update must not break the promise.
2. **`describe_tool` answers `{id, error: "server_unavailable", status, remediation}`**. `status` is the
   fixed vocabulary and `remediation` the fixed sentence. `disabled` and `error` are not reused as codes. A
   server outside the caller's reach still answers `not_found`, never `server_unavailable`.
3. **No telemetry in this spec.** The edge case "telemetry carries only an aggregate count" is a limit on
   any later counter, not a request for one.
4. **Under `tool_response_limit`, the outcome keys are written first in the JSON** when outcomes are
   present, so the cut takes tools first. With every server ready the bytes do not change (golden test), and
   a cut response still carries the outcomes (delivered-text test).

5. **A connected server that is not `ready` keeps its definitions in `describe_tool`.** An id that returns
   its schema today still does; every other id on that server gets the same `server_unavailable` answer.
   While the server is not connected, every id gets it. No agent loses a schema, and held and unknown ids
   stay indistinguishable. FR-009 contradicted itself here and is reworded.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: mcp-go v1.6.0 (after-list hook, `ListToolsResult` result `_meta`), zap. **No new dependencies.**
**Storage**: none written. Health reads the stored OAuth row of a URL server, as the server list does today.
**Testing**: `go test -race` in `internal/health`, `internal/runtime`, `internal/config`, `internal/server`; `./scripts/test-api-e2e.sh`
**Target Platform**: both editions, shared code
**Project Type**: single Go backend
**Performance Goals**: no measurable p95 change of `retrieve_tools` on the 3,000-tool rig (SC-005)
**Constraints**: byte-identical responses when every server in reach is ready or the feature is off
**Scale/Scope**: at most 20 entries, at most 40 tokens each

No open clarification remains; see [research.md](research.md).

## Constitution Check

| Principle | Status | Notes |
|---|---|---|
| I. Performance at Scale | Pass | Only servers in reach are computed. No tool or approval record is read. |
| II. Actor-Based Concurrency | Pass | Reads snapshots. The readiness mark is one small map under a mutex, like the neighbouring per-server runtime state. |
| III. Configuration-Driven | Pass | `agent_server_outcomes` (default on, hot-reload) and its env override. |
| IV. Security by Default | Pass | Reach is the surface's own scope, no upstream text, no action for the agent; `advertise_upstream_servers: false` wins. |
| V. TDD | Pass | Each task pair starts with a failing test. |
| VI. Documentation Hygiene | Pass | Agent-instructions and configuration docs with each slice; the CLAUDE.md line is written by hand (the agent-context script truncates that file). |

Rechecked after the design: no violation.

## Project Structure

```text
specs/128-server-list-outcomes/
├── spec.md, plan.md, research.md, data-model.md, quickstart.md, tasks.md
├── checklists/requirements.md
└── contracts/  retrieve-tools.md, tools-list.md, describe-tool.md

internal/health/agent_messages.go          # NEW: status -> agent sentence (beside StatusLabels)
internal/runtime/server_health.go          # NEW: health inputs of one server, extracted from GetAllServers
internal/runtime/server_statuses.go        # NEW: ServerStatuses(include) read for outcomes
internal/runtime/discovery_ready.go        # NEW: DiscoveryReady + the first-index mark
internal/runtime/lifecycle.go              # set / clear the mark around publish and profile reindex
internal/runtime/runtime.go                # GetAllServers calls the extracted function
internal/config/config.go                  # agent_server_outcomes, env override
internal/server/server_outcomes.go         # NEW: collector, cap, order, switches
internal/server/server_outcomes_retrieve.go # NEW: attach, key order, truncation fit
internal/server/server_outcomes_list.go    # NEW (slice 2): after-list hook
internal/truncate/truncator.go             # protected length for the break-point back-up
internal/server/mcp.go                     # attach call in handleRetrieveToolsWithMode
internal/server/mcp_describe_tool.go       # slice 3
internal/server/mcp_single_server.go       # slice 3
docs/features/agent-instructions.md, docs/configuration.md, docs/configuration/config-file.md
```

**Structure Decision**: new behaviour in new files; `mcp.go` and `runtime.go` get call sites only.

## Design

### D1. Message table (`internal/health`)

`AgentMessages` sits beside `StatusLabels`; `ready` has none. A test walks `StatusOrder` and fails for any
other status without a message, over 20 words, or, as a JSON entry with a typical name, over 40 tokens
(FR-010, SC-003). Wording: [data-model.md](data-model.md).

### D2. One health computation (`internal/runtime`)

`GetAllServers` builds the calculator input inside its loop. Extract the parts that decide the input (OAuth
row lookup, OAuth error detection, sign-in state, refresh state, network retry, service wait, call stats)
into one function returning the facts plus the input. `GetAllServers` keeps rendering its map from those
facts. `ServerStatuses(include func(name string) bool) []ServerStatus` calls the same function only for
configured servers `include` accepts, and returns name, `Status` and the first action, empty when there is
none (ready and connecting servers have an empty action list).

- The caller's `include` runs before any per-server read, so a server out of reach costs nothing and
  cannot influence the result.
- `ToolCount` only shapes the summary text, so the outcome read leaves it at zero and skips the
  per-tool work.
- The extracted function logs nothing above Debug (today's "OAuth token found" Info line stays in
  `GetAllServers`), and it writes nothing (FR-011).
- Equivalence test: for every fixture state, `ServerStatuses` and `GetAllServers` give the same status and
  first action.
- Without a supervisor or state view (startup, some fixtures) it returns nothing, so no outcomes.

### D3. Discovery readiness (FR-011a)

`Runtime.DiscoveryReady(name)` is true when the state view's `ToolsDiscovered` stamp belongs to the live
connection (`DiscoveryEpoch` equals the client's `ConnectionEpoch`, same incarnation; the checks
`DiscoveredToolNames` makes) **and** the first index update of that connection is finished.

The stamp is published after the shared index is written, but `reindexAffectedProfiles` runs after the
stamp. A profile-scoped search in between finds nothing for a server that looks ready. So the pass that
stamps a connection for the first time sets a per-server mark before `complete()` and clears it after the
profile rebuild, on every return path. Later passes on the same connection set no mark, so a ready server
never flips back to `connecting`. A profile rebuild that fails is logged, as today, and still clears the
mark: nothing retries it until the tools change, so keeping the mark would report `connecting` for good. An empty non-authoritative list stamps through
`markServerZeroToolsDiscovered` and has nothing to index, so it needs no mark.

A reconnected server that answers an empty list while its old tool set is retained is not stamped, by
Spec 105. It reads `connecting` until the next full pass; dispatch refuses its tools for the same reason.

### D4. Collector (`internal/server/server_outcomes.go`)

`serverOutcomes(inReach func(string) bool) (entries []serverOutcome, more int)`:

1. nothing when `agent_server_outcomes` or `advertise_upstream_servers` is off (live config);
2. `runtime.ServerStatuses(inReach)`;
3. a `ready` server that is not `DiscoveryReady` becomes `connecting`; other `ready` servers are dropped;
4. sort by the position of the first action in `health.ActionPriority` (no action last), then by name;
5. keep 20; `more` counts the rest.

It never resolves a profile. Callers pass the predicate:

| Surface | Predicate |
|---|---|
| `retrieve_tools`, no selector | `serverInScope(authCtx, profileScope, name)` with the scope the handler already resolved |
| `retrieve_tools`, `server` selector | the same, and `name == selectedServer` |
| direct `tools/list` | `directScopeAllows` with the scope `filterDirectModeToolsForAuth` uses for the listing |
| `/mcp/s/<server>` | the direct predicate, and `name` is the instance's own server |

The listing scope is `resolveActiveProfileWithIndex` plus `ResolveProfileV3` on `listOnlyProfileResolution(ctx)`.
Slice 2 moves those lines of the filter into one helper that both call. `directProfileViewFor` must not be
used: it skips `ResolveProfileV3` for named callers, so a client bound to one profile that lists on another
profile's URL would be told about servers of the wrong one.

### D5. `retrieve_tools` (slice 1)

The keys are attached after the rest of the response is built. With zero tools the FR-006 sentence goes at
the **front** of `usage_instructions`, so a cut of the long guide cannot lose it. When any entry exists the
JSON is written in this order: `unavailable_servers`, `unavailable_servers_more`, `usage_instructions`,
then the other keys sorted as today. Without entries the existing `json.Marshal(response)` runs unchanged.

The existing step that drops `server_instructions` over the limit runs first. If the text is still over the
limit, find the largest number of entries whose array, count and sentence are complete in the **delivered**
text: a binary search that truncates with a nil cache store. The chosen text is then truncated once with the
real store, so one cache entry is written. Dropped entries move to `unavailable_servers_more`. If not even
one entry fits, the array is empty and the count holds them all; if that does not fit either, the plain cut
stands. The code-execution surface is not truncated today and stays so.

The banner path backs up to the last `}` in the kept text, which can be the one just before the array's `]`.
The truncator gets a protected length (the outcome head), and the back-up never goes below it. Callers that
pass none are unchanged.

The full response goes to the activity log as today, so the row already shows the outcomes. No new field.

### D6. `tools/list` (slice 2)

One after-list hook on `p.hooks`. It acts only when the request has no cursor and the serving instance
(`ServerFromContext`) is the direct server, a cached single-server instance, or an `auto` rung that lists
upstream tools. It never acts on the default, call-tool or code-execution surfaces (FR-008). It sets the
two `_meta` keys on the **result** and touches no tool. A `_meta` already on the result is copied, not
changed in place. The rung-cost listing of `auto` uses its own hooks and is unaffected.

### D7. `describe_tool` (slice 3)

On the indexed surface, after `splitServerTool`: scope, then the existing tool-policy gate, then the
outcome, then today's path. The two gates are the ones `toolVisibleToSession` uses, moved into a shared
helper, not copied. The policy gate reads annotations from the state snapshot, not from the index, so a
denied id is denied with and without its index document. For a denied id on an unavailable server the answer
is the plain `not_found` entry, without the case-correction hint: today's path offers that hint only when the
id is not indexed, which would tell the two cases apart. An id whose server is out of reach, ready or not
configured takes today's path unchanged, including the hint.

On `/mcp/s/<server>` the wrapper that qualifies ids runs the same step for its own server before the direct
handler. The step is bound where MCPProxy registers its built-in, so an upstream tool named
`describe_tool` is untouched. The direct surface and `check: true` do not run it. The server outcomes are
read once per request, not once per id.

When the live client is connected, the step first asks `toolVisibleToSession` (on `/mcp/s/<server>`, the
direct resolver) and returns the definition if today's path does; any refusal becomes the outcome. When it is
not connected, the step does not ask.

### D8. Configuration

`AgentServerOutcomes *bool` (`agent_server_outcomes`, nil = on), hot-reload, reported as a changed field
like `advertise_upstream_servers`; `MCPPROXY_AGENT_SERVER_OUTCOMES` is a process override that is never
written to the file.

## Slices

| PR | Content | Requirements |
|---|---|---|
| 1 | D1–D5, D8, docs | FR-001–006, 008a, 010–013; US1, US2 |
| 2 | D6, docs | FR-007, 008; US3 |
| 3 | D7, docs | FR-009; US4 |

Slices 2 and 3 depend only on slice 1.

## Risks

- **A fleet with many disabled servers** gets up to 20 entries (under 800 tokens) on every search, because
  the spec lists disabled servers and is on by default. The operator's way out is the profile or the switch.
- **The `GetAllServers` extraction** touches every operator surface. It lands as its own commit with the
  equivalence test, before anything uses it.

## Complexity Tracking

None.
