# Implementation Plan: Idle sleep for stdio servers

**Branch**: `144-idle-server-sleep` | **Date**: 2026-12-01 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/144-idle-server-sleep/spec.md`

## Summary

Add a `Sleeping` connection state for stdio servers. A per-server idle clock and a once-a-minute sleep check stop a server that has been idle for its timeout. Every background reconnector leaves a sleeping server alone. Listings keep showing its last discovered tools, prompts and resources. Any request that needs the server wakes it with one shared, single-flight wake. The wake connects, waits for discovery, applies the tool approvals, and re-runs the request's gate on the new connection before dispatching. Health reads `sleeping` as healthy and usable. Off by default.

## Technical Context

**Language/Version**: Go 1.26 (core), TypeScript 5.9 / Vue 3.5 (Web UI), Swift 5.9 (macOS tray)
**Primary Dependencies**: existing only (mcp-go, zap, bbolt, bleve). **No new dependencies.**
**Storage**: none new. The idle clock is in memory. Config fields live in the config file and the `UpstreamRecord` mirror.
**Testing**: `go test -race`, fixture stdio server (`tests/` Go fixture that can change its tool list between starts), `./scripts/test-api-e2e.sh`, Web UI sweep (`docs/development/web-ui-verification.md`), vitest.
**Target Platform**: macOS, Linux, Windows; personal and server editions.
**Performance Goals**: the wake adds under 3 s plus the server's own start time (SC-002). The sleep check is O(servers) once a minute.
**Constraints**: the default-off path must not change any existing behaviour or payload, except the new `sleep` field.

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| I. Performance at Scale | Pass | One ticker for all servers. The wake is single-flight. Listings come from data already held. |
| II. Actor-Based Concurrency | Pass | Sleep and wake are serialised per server on the managed client's lifecycle lock. No new long-lived goroutines per server. |
| III. Configuration-Driven | Pass | `idle_sleep_timeout` global and per server, hot reload, every config door. |
| IV. Security by Default | Pass | A wake always re-lists and re-checks approvals before dispatch (no window like `reconnect_on_use`'s). Off by default. |
| V. TDD | Pass | Every task starts with a failing test. |
| VI. Documentation Hygiene | Pass | `docs/features/idle-sleep.md`, `docs/configuration.md`, activity-log kinds, CLAUDE.md "Recent Changes" line by hand. |
| Upstream 3-layer design | Pass | core: unchanged `Disconnect`/`Connect`. managed: state, idle clock, single-flight wake. manager/runtime: sleep check, background exclusions, wake API. |
| Event-driven updates | Pass | `servers.changed` with reasons `server_slept` / `server_woke`. |

No violations.

## Decisions

Each decision gives the recommendation first, then the alternatives that were weighed. The letters are stable, so review rounds can refer to them.

### A. Where the "sleeping" fact lives: a new connection state

**Recommendation**: a new `types.StateSleeping`, reached only from `Ready` through a requested stop, and left only through `Connecting` (wake) or a requested disable/remove. `ShouldAutoReconnect` returns false for it. This one change stops the supervisor reconcile, `ConnectAll`, the health loop and the generic retry code from touching the server, because they already consult that function or the state.

Alternatives:
- A boolean flag on the managed client next to `userLoggedOut`. Every reconnector already checks `userLoggedOut`, so this would work too. But the state string feeds health, StateView, SSE, the tray and the CLI, and a flag would have to be threaded through each of them separately. Rejected.
- Persisting "sleeping" in config or storage. That would make sleep survive a core restart, which we do not want (decision H). Rejected.

### B. What counts as activity

**Recommendation**: the end of a dispatched tool call, `prompts/get`, `resources/read` or native skills upstream read (FR-007). Anything in flight blocks sleep (FR-008). Listings, MCPProxy's own background traffic, and upstream notifications do not count (FR-009). Subscriptions and tasks will block sleep when they exist (FR-010).

Alternatives:
- Count listing calls (`retrieve_tools`, `tools/list`). Clients list tools at every session start and often in a loop, so servers would rarely sleep. Rejected.
- Count upstream notifications. A server that logs every few seconds would never sleep. Rejected.
- Clock from the start of a call instead of its end. A 20-minute call with a 15-minute timeout would make the server eligible the moment the call ends. Rejected.

### C. Which servers are eligible

**Recommendation**: stdio servers only (with `command`, without `url`), Docker-isolated or not (FR-005).

Alternatives:
- Plain HTTP/SSE: there is no local process, so stopping saves almost nothing locally. For scale-to-zero remotes the remaining cost is MCPProxy's liveness pings. Stopping them is a different feature, closer to #1911. Rejected for this spec.
- HTTP/SSE with a launcher (`url` + `command`): these do own a process and would benefit. Their wake has two steps (the launcher, then the HTTP connect), and they can be OAuth servers whose refresh fallback reconnects (`manager.go:3811`). Deferred to keep PR-1 small. This is listed as an owner decision.
- OAuth servers: on `main` all of them are HTTP, so they are excluded by the rule above. The OAuth refresh manager runs from stored tokens and needs no connection. Its failure fallback `ForceReconnect` would wake a server, so it must skip `Sleeping` if launcher servers become eligible later.

### D. How a sleeping server looks

**Recommendation**: health `healthy` / `sleeping` / `usable: true` / no action. `connected: false` stays truthful. A new `sleep` object gives the details. No attention item. (FR-023, FR-024.)

Alternatives:
- `level: degraded`. That reads as "something is a bit wrong", and sleeping is the intended state. Rejected.
- Report `connected: true` while sleeping, so that older clients see no change. Rejected: it is false, and `connected` drives the Web UI and tray fallbacks that decide whether a call can go through right now.
- A health action `wake`. Restart already wakes a sleeping server, and a new action enum value ripples into the TS and Swift mirrors and the tray priority table for little gain. Rejected for now. The Web UI may label the Restart button "Start now" while the server sleeps.

### E. The wake path: a new step in the server layer, not `reconnect_on_use`

**Recommendation**: a `Runtime.WakeServer(ctx, name, reason)` entry point. It is called by every dispatch route at the point where it would otherwise refuse "not connected" (`mcp.go:3690`, `:4338`; `mcp_routing.go:833`; the `code_execution` bridge before `CallToolOnEpoch`; `manager_prompts.go:223`; `manager_resources.go:321`). After it returns, the route **restarts its gate** for the same request: identity resolution, approval, tier and permission. Then it dispatches pinned to the new connection epoch. The restart happens once per request. A request that finds the server not connected after a successful wake, because it slept again in between, gets the plain not-connected error. It does not loop.

`WakeServer`:
1. Takes the per-server wake lock (single flight). Joiners wait on the same result.
2. Waits for any in-progress stop to finish.
3. Calls `Connect` through the normal path. That is the same timeouts, Docker floor and diagnostics as a restart.
4. Waits for the discovery of the new connection epoch to be applied to the approvals (`applyInventoryGuarded` done for that epoch). That is the same completion signal the supervisor's `MarkServersToolsDiscovered` stamps.
5. Writes the `server_woke` row and emits `servers.changed`.

Alternatives:
- Turn on `reconnect_on_use` for sleeping servers and route all calls through `Manager.CallTool`. It covers only direct mode today, it dispatches before discovery (spec fact 5), and pinned calls refuse it by design. Rejected.
- Wake inside `managed.Client.CallTool`. The managed client cannot re-run the server-layer gate (approvals, tiers), so a changed tool could be dispatched. Rejected.

### F. Concurrency

**Recommendation**: three pieces, all per server, on the managed client.

- **Admission counter** (`activeRequests`). Incremented before the route checks connection state, decremented when the request ends; at that point it also stamps `lastActivityAt`. The existing in-flight tool-call counter counts only tool calls, so it becomes one input to this counter rather than being replaced.
- **Lifecycle lock**. Held by the sleep check while it re-checks `activeRequests == 0` and calls `Disconnect`. Held by `WakeServer` while it connects.
- **Wake result**. A `wakeFlight` struct holding a done channel and an error, shared by joiners.

A request that is admitted during a stop waits for the lock, finds `Sleeping`, and wakes. A sleep check that loses the race finds `activeRequests > 0` and skips the round. Fifty callers produce one `Connect` (SC-003). A caller's context bounds only its own wait. The wake runs on a context derived from the runtime, bounded by the decision K limit.

Alternatives:
- One global sleep/wake mutex. It would serialise unrelated servers, so a slow Docker wake would block every other wake. Rejected.

### G. Background work must not wake a sleeping server

**Recommendation**: each of these checks `Sleeping` and skips the server:
- supervisor reconcile (via `ShouldAutoReconnect`);
- `ConnectAll`;
- the managed health loop;
- the periodic discovery sweep (it already skips non-connected servers);
- skills, prompts and resources refreshes (they already skip non-connected servers; listings use stored lists instead, decision I);
- informational and auto-baseline scans (they skip, or use `StartScanFromCachedContracts`, which never connects);
- network recovery (only network failures; unaffected);
- Docker recovery `ForceReconnectAll` (must skip `Sleeping`).

Explicit person-driven actions do wake: restart, a scan started by a person, a quarantine inspection.

Alternatives:
- Let scheduled scans wake servers. That defeats the feature on every scan interval. Rejected.

### H. Core start

**Recommendation**: all servers start awake, as today. The idle clock starts at core start. A fresh start gives a fresh baseline and a rug-pull check, and the in-memory stored lists (decision I) are always filled before a server can sleep.

Alternatives:
- Start eligible servers asleep from a persisted tool list ("lazy start", as in Hermes `lazy`). It saves the start-up memory spike, but it needs a persisted list, a staleness rule, and a first-wake rug-pull path with no in-process baseline. Out of scope. This is listed as an owner decision.

### I. Listings while asleep

**Recommendation**: keep what is already held.
- **Tools**: the Bleve index and the supervisor's retained `Tools` already survive a disconnect. Direct mode's catalog builder (`buildDirectModeTools` → `DiscoverToolsWithFailures`) gains a "use the retained list for `Sleeping` servers" branch.
- **Prompts and resources**: the aggregated builders keep each server's last successful list in memory and reuse it while the server is `Sleeping`.
- **Skills**: already served from the stored approved copy.

Alternatives:
- Drop the server's tools from the listings while it sleeps and re-add them on wake. Clients would see `list_changed` churn and agents would lose the tools. Rejected; the issue asks for the opposite.

### J. Rug-pull and approvals on wake

**Recommendation**: nothing special is needed beyond the order in decision E. A wake is a reconnect, so the full discovery, the hash comparison and the Spec 120 structural gate run before the request is re-gated. Held or removed tools are refused with today's answers.

One regression test goes beyond a plain reconnect test: "changed while asleep, then called". That call is the first thing to touch the server after it changed, so the test checks that the call itself is the trigger and that the tool still gets held.

### K. Wake timeout and what the agent sees

**Recommendation**:
- The wake limit is the server's resolved connect timeout (`init_timeout`, default 30 s, with the existing 3-minute floor for Docker), plus up to 30 s for the first discovery.
- Each caller also waits no longer than its own request deadline.
- A failure gives the FR-020 text and moves the server to `error`, with today's backoff.
- A progress notification is sent after 2 s when the caller sent a progress token (FR-022, PR-3).

Alternatives:
- A separate `idle_wake_timeout` setting. It adds a knob before there is evidence it is needed. Rejected for now.
- Fail fast and let the agent retry ("server is starting, retry"). Agents handle retries badly, and the issue asks for "the agent waits a moment". Rejected.

### L. Config change while asleep

**Recommendation**: a change that `config/connection_equivalent.go` treats as needing a redial wakes the server once (`reason: config_change`), so that its listings reflect the new command. Any other change leaves it asleep. Setting the effective timeout to `0s` wakes it.

Alternatives:
- Keep it asleep and apply the change at the next wake. The listings would keep showing the old command's tools until a call arrived, and that call would see them change under it. Rejected.

### M. Activity rows and telemetry

**Recommendation**:
- Activity rows: the three `upstream_event` kinds of FR-028, plus the tool-call row fields of FR-029.
- A sleep is a requested disconnect, which today writes no row (`upstream_events.go:136`). The sleep path therefore writes its row explicitly instead of through `transitionEvent`.
- Telemetry schema 18, as in FR-030.

Alternatives:
- No rows. The reporter explicitly asks to "log every sleep and wake". Rejected.
- Log through `zap` only. That is invisible in the Web UI. Rejected.

### N. Field name and unit

**Recommendation**: `idle_sleep_timeout` as a duration string. This matches `tool_discovery_interval` and `init_timeout`, and uses the same `*config.Duration` type and the same `resolveInterval` helper. The minimum is `1m`.

Alternatives:
- `idle_timeout_minutes` (integer, as in the issue and mcp-hub). It is inconsistent with the other duration fields here. Rejected.
- `sleep_after`. Shorter, but less searchable. This is listed as an owner decision.

## Project Structure

### Documentation (this feature)

```text
specs/144-idle-server-sleep/
├── spec.md
└── plan.md
```

### Source code touched (PR-1)

```text
internal/config/config.go            # fields, Resolve, validation (min 1m)
internal/config/merge.go             # CopyServerConfig + MergeServerConfig clause
internal/config/config_hotreload.go  # diff clause (hot)
internal/storage/models.go, manager.go, async_ops.go   # record mirror
internal/oauth/serverfields.go       # mask table entry (NotSecret)
internal/upstream/types/types.go     # StateSleeping, transitions, ShouldAutoReconnect
internal/upstream/managed/client.go  # activeRequests, lastActivityAt, Sleep(), wakeFlight
internal/upstream/manager.go         # ConnectAll / ForceReconnectAll skip; direct-mode retained list
internal/upstream/manager_prompts.go, manager_resources.go  # stored lists + wake hook
internal/runtime/idle_sleep.go       # NEW: sleep check ticker, WakeServer, rows
internal/runtime/upstream_events.go  # three kinds, fixed messages, no collapse
internal/health/calculator.go, constants.go  # sleeping status
internal/server/mcp.go, mcp_routing.go, mcp_code_execution.go  # wake + re-gate
internal/server/scan_informational.go  # skip Sleeping
docs/features/idle-sleep.md          # NEW
```

## Testing strategy

- **Unit (managed)**: admission counter and sleep race. A table of interleavings (sleep check vs admit vs end), run with an injected clock and `-race -count=50`.
- **Unit (types)**: `ShouldAutoReconnect(Sleeping) == false`, and the transitions are valid.
- **Unit (health)**: `sleeping` produces healthy / usable / no action. Quarantined and disabled take precedence.
- **Runtime**: a fixture stdio server with a 1-minute timeout (clock injected) sleeps, and a fake supervisor tick does not reconnect it. Docker recovery skips it. Informational scan skips it.
- **Server (every route)**: a sleeping fixture plus a call through `call_tool_read`, `call_tool`, direct mode, `code_execution`, `prompts/get` and `resources/read` returns a result and writes one `server_woke` row.
- **Rug-pull**: the fixture changes `t`'s description while asleep. The call to `t` is refused as held, with 0 upstream `t` calls, under `manual`, `scan` and the default trust modes.
- **Concurrency**: 50 goroutines call a sleeping server. Exactly one process start (fixture counts its starts) and all succeed.
- **Wake failure**: the fixture command is removed while asleep. Every waiter gets the FR-020 error, the state is `error` with the backoff set, and an immediate second call gets the error without a start.
- **Default off**: existing golden payloads change only by the `sleep` field (SC-005).
- **E2E**: `scripts/test-api-e2e.sh` gains one sleep/wake round trip on the stdio fixture.
- **Web UI**: sweep screenshot of a sleeping server (PR-2).

## PR Split

As in the spec's PR table. PR-1 alone is usable: the health field already makes every surface read "Sleeping".

## Complexity Tracking

None.
