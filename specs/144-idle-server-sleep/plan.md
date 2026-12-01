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

**Recommendation**: a new `types.StateSleeping`, reached only from `Ready`, set as a reservation before the process is stopped (decision F), never through `Disconnected`, and left only through `Connecting` (wake), `Error` (failed stop, decision P), or a requested disable/remove. `ShouldAutoReconnect` returns false for it. This one change stops the supervisor reconcile, `ConnectAll`, the health loop and the generic retry code from touching the server, because they already consult that function or the state.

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

**Recommendation**: health `healthy` / `sleeping` / `usable: true` / no action. `connected: false` stays truthful. A new `sleep` object gives the details. No attention item. (FR-025, FR-026.)

Alternatives:
- `level: degraded`. That reads as "something is a bit wrong", and sleeping is the intended state. Rejected.
- Report `connected: true` while sleeping, so that older clients see no change. Rejected: it is false, and `connected` drives the Web UI and tray fallbacks that decide whether a call can go through right now.
- A health action `wake`. Restart already wakes a sleeping server, and a new action enum value ripples into the TS and Swift mirrors and the tray priority table for little gain. Rejected for now. The Web UI may label the Restart button "Start now" while the server sleeps.

### E. The wake path: a front-door step, then run the request again through current registrations

**Recommendation**: a `Runtime.WakeServer(ctx, name, reason)` entry point, called at the **front door** of every route. That is after the caller is authenticated and its reach to the server is checked, and before anything that reads the server's live tool list (identity resolution, `toolIdentity.Unresolved`, the sandbox's `ToolGateFunc`, the resources scope check `resourceServerLive`, prompt handler lookup). The wake sites:

| Route | Wake site | Re-run after wake |
|-------|-----------|-------------------|
| `call_tool_read/write/destructive` | `handleCallToolVariant`, right after the server name is parsed and reach is checked (before `mcp.go:3491`) | The whole handler from the top, dispatch pinned (`dispatchOnEpoch`) |
| legacy `call_tool` | `handleCallTool`, same place | Same. The woken request uses `CallToolOnEpoch` instead of the unpinned `Manager.CallTool` at `mcp.go:4372` |
| direct mode, `/mcp/all`, `/mcp/s/<server>` | a wrapper around the registered handler (`makeDirectModeHandler`, `mcp_routing.go:595`; shared by `mcp_single_server.go:319`) | Looks up the **current** handler for the name in the republished catalog and calls it. Never the closure captured before the wake. A name no longer present gets "not offered" |
| `code_execution` sub-call | the bridge, before `ToolGateFunc` (`mcp_code_execution.go:305`) | `ToolGateFunc` (persisted gate plus profile policy) is evaluated again for the pair. The bridge dispatches on that gate (`CallToolWithGate`). The sandbox's earlier decision is not reused |
| `prompts/get` | a wrapper around the registered prompt handler | The current prompt registration is looked up again, then its handler runs (scope check, approval filter, pinned get) |
| `resources/read` | before the scope and stamp checks (`mcp_resources_scope.go:87`, `mcp_resources.go:624`) | The read path runs again against the rebuilt resource catalog and its new stamp |

A name that is not in the caller's view of the stored listing does not wake the server. Each request is re-run once. A re-run that finds the server not live gets the plain not-connected answer.

`WakeServer`:
1. Joins or starts the per-server wake flight (single flight).
2. Waits for any stop in progress to finish.
3. Connects through the normal connect path, with the same timeouts, Docker floor and diagnostics as a restart.
4. Runs the tool discovery for the new connection itself, as an **authoritative** pass: an empty result clears the old list (the path `MarkServersToolsDiscovered` uses for "discovered, nothing served"). It does not wait on the best-effort connect event (`supervisor.go:1724-1733`), so a dropped event cannot stall the wake.
5. Waits until the inventory is applied to the approvals for that client and epoch, and the direct-mode, prompt and resource catalogs are republished for that epoch (decision O).
6. Writes the `server_woke` row and emits `servers.changed`.

Alternatives:
- Wake at the "not connected" refusal (`mcp.go:3690`, `:4338`). This is too late. Identity resolution runs earlier and refuses a connected-but-undiscovered server. The sandbox and the resources scope check reject earlier still. And re-running only the remaining gate would reuse annotations and schemas captured before the wake. Rejected (review round 1).
- Turn on `reconnect_on_use` for sleeping servers and route all calls through `Manager.CallTool`. It covers only direct mode today, it dispatches before discovery (spec fact 5), and pinned calls refuse it by design. Rejected.
- Wake inside `managed.Client.CallTool`. The managed client cannot re-run the server-layer gate (approvals, tiers), so a changed tool could be dispatched. Rejected.

### F. Concurrency

**Recommendation**: four pieces, all per server, on the managed client.

- **Admission counter** (`activeRequests`). Incremented at the front door, before the wake check. Decremented when the request ends, at which point it also stamps `lastActivityAt`. The existing in-flight tool-call counter counts only tool calls, so it becomes one input to this counter rather than being replaced.
- **Lifecycle lock**. Held by the sleep check while it re-checks `activeRequests == 0`, moves the state `Ready → Sleeping` (the reservation), and stops the process. Held by `WakeServer` while it connects. Held by every automatic dial and client replacement while it checks the state and acts: `ConnectAll`'s dial, the supervisor's `ActionConnect`/`ActionReconnect` execution, and Docker recovery's replace-and-start (`manager.go:2692-2770`, `manager_generation.go:623-651`). A decision made before the reservation therefore finds `Sleeping` at the point it would act, and stands down.
- **Wake flight**. A `wakeFlight` struct holding a done channel, an error and the epoch it opened, shared by joiners. While a flight exists, the server reads as waking to every front door, even after the transport reports `Ready`, until decision O's publication is done.
- **Failure memo**. After a failed wake, the flight's error is kept until the backoff (`RetryAfter`) passes. Every on-demand path returns it without dialing: front doors, `reconnect_on_use` in `Manager.callTool` and `tryReconnectOnUse` (both route through `WakeServer` for a server with sleep on), and the scanner's `EnsureConnected`.

How the races resolve:
- A request admitted during a stop waits for the lock, finds `Sleeping`, and wakes.
- A sleep check that loses the race finds `activeRequests > 0` and skips the round.
- Fifty callers produce one `Connect` (SC-003).
- A caller's context bounds only its own wait. The wake runs on a context derived from the runtime, bounded by the decision K limit.
- A flight that fails after the handshake closes the connection it opened (only its own epoch, checked against the client instance) before publishing the error and the `error` state.

Alternatives:
- One global sleep/wake mutex. It would serialise unrelated servers, so a slow Docker wake would block every other wake. Rejected.
- Use `Disconnect` unchanged and then set `Sleeping`. That publishes the retryable `Disconnected` state in between, and any reconnector that looks in that window redials. Rejected (review round 1).

### G. Background work must not wake a sleeping server

**Recommendation**: each of these checks `Sleeping` under the lifecycle lock at the point it would dial (decision F), not only when it plans:
- supervisor reconcile (also through `ShouldAutoReconnect`);
- `ConnectAll`;
- the managed health loop;
- the periodic discovery sweep (it already skips non-connected servers);
- skills, prompts and resources refreshes (they already skip non-connected servers; listings use stored lists instead, decision I);
- informational and auto-baseline scans (they skip, or use `StartScanFromCachedContracts`, which never connects);
- network recovery (only network failures; unaffected);
- Docker recovery `ForceReconnectAll` (must skip `Sleeping`);
- the OAuth refresh fallback `ForceReconnect` (no stdio server uses OAuth today; the check keeps it safe if that changes).

Explicit person-driven actions do wake: restart, a scan started by a person, a quarantine inspection.

Alternatives:
- Let scheduled scans wake servers. That defeats the feature on every scan interval. Rejected.

### H. Core start

**Recommendation**: all servers start awake, as today. The idle clock starts at core start. A fresh start gives a fresh baseline and a rug-pull check, and the in-memory stored lists (decision I) are always filled before a server can sleep.

Alternatives:
- Start eligible servers asleep from a persisted tool list ("lazy start", as in Hermes `lazy`). It saves the start-up memory spike, but it needs a persisted list, a staleness rule, and a first-wake rug-pull path with no in-process baseline. Out of scope. This is listed as an owner decision.

### I. Listings and counts while asleep

**Recommendation**: a sleeping server is "live" for every listing, count and eligibility check. Each one reads the last list published before it slept:
- **Tools**: the Bleve index and the supervisor's retained `Tools` already survive a disconnect. Direct mode's catalog builder (`buildDirectModeTools` → `DiscoverToolsWithFailures`) and `GetTotalToolCount` (`manager.go:2333-2358`) gain a "use the retained list for `Sleeping` servers" branch.
- **Advertising**: upstream-name advertising (`mcp_agent_access.go:186-204`, `:416-443`) treats a sleeping server as reachable, so `server_slept` does not change the reachable-server key.
- **Prompts and resources**: the aggregated builders keep each server's last published list and stamp in memory and reuse them while the server is `Sleeping`. `resourceServerLive` / `ServerOffersResources` answer from that stored state.
- **No churn**: a `servers.changed` event with reason `server_slept` must not republish unchanged registrations or send `list_changed`. Each rebuild compares with what it last published, as the prompts and resources builders already do for their own lists. The tests assert notification counts.
- **Skills**: already served from the stored approved copy.

Alternatives:
- Drop the server's tools from the listings while it sleeps and re-add them on wake. Clients would see `list_changed` churn and agents would lose the tools. Rejected; the issue asks for the opposite.

### J. Rug-pull and approvals on wake

**Recommendation**: the order in decisions E and O is the protection. The full authoritative discovery, the hash comparison and the Spec 120 structural gate are applied and published before any waiting request is run again. Held, changed and removed tools are refused with today's answers. A wake gives exactly the verdict an ordinary reconnect would give. In `scan` trust mode, that means a clean description-only change can be auto-approved there too, as today.

The tests:
- "Changed while asleep, then called" with a **structurally held** change (a new required parameter, `GATE-SCHEMA-SHAPE`). The call is refused with zero upstream calls under `manual`, `scan` and the default trust mode.
- A clean description-only change gets the same verdict on wake as on an ordinary reconnect, in each trust mode.
- The last tool is removed while asleep. The call gets "not offered", not "retry".
- A tier change (read → write) that the trust mode auto-approves. A read-only agent token calling it after the wake is refused on `/mcp/all` and on `/mcp/s/<server>`.

### K. Wake timeout and what the agent sees

**Recommendation**:
- The wake limit is the server's resolved connect timeout (`init_timeout`, default 30 s, with the existing 3-minute floor for Docker), plus up to 30 s for discovery and publication.
- Each caller also waits no longer than its own request deadline.
- A failure gives the FR-022 text and moves the server to `error`, with today's backoff.
- A progress notification is sent after 2 s when the caller sent a progress token (FR-024, PR-3).

Alternatives:
- A separate `idle_wake_timeout` setting. It adds a knob before there is evidence it is needed. Rejected for now.
- Fail fast and let the agent retry ("server is starting, retry"). Agents handle retries badly, and the issue asks for "the agent waits a moment". Rejected.

### L. Config change while asleep

**Recommendation**, in order of precedence:
1. Disable, removal or quarantine wins. The server stays stopped and takes that state, whatever else the same commit changed.
2. Otherwise, a change that `config/connection_equivalent.go` says needs a redial (command, args, env, isolation and so on) is handled by the supervisor's existing `ActionReconnect`, which is its single owner. For a `Sleeping` server that action connects the replacement through `WakeServer` with reason `config_change`, so the listings reflect the new command. The server sleeps again after its timeout.
3. Otherwise, if the effective timeout became `0s`, the supervisor wakes it (reason `config_change`).
4. Anything else leaves it asleep.

Alternatives:
- Keep it asleep and apply the change at the next wake. The listings would keep showing the old command's tools until a call arrived, and that call would see them change under it. Rejected.

### M. Activity rows and telemetry

**Recommendation**:
- Activity rows: the three `upstream_event` kinds of FR-030, plus the tool-call row fields of FR-031.
- A sleep is a requested disconnect, which today writes no row (`upstream_events.go:136`). The sleep path therefore writes its row explicitly instead of through `transitionEvent`.
- Telemetry schema 18, as in FR-032.

Alternatives:
- No rows. The reporter explicitly asks to "log every sleep and wake". Rejected.
- Log through `zap` only. That is invisible in the Web UI. Rejected.

### N. Field name and unit

**Recommendation**: `idle_sleep_timeout` as a duration string. This matches `tool_discovery_interval` and `init_timeout`, and uses the same `*config.Duration` type and the same `resolveInterval` helper. The minimum is `1m`.

Alternatives:
- `idle_timeout_minutes` (integer, as in the issue and mcp-hub). It is inconsistent with the other duration fields here. Rejected.
- `sleep_after`. Shorter, but less searchable. This is listed as an owner decision.

### O. When a wake is complete

**Recommendation**: a wake completes when the new connection's results are **published**, not when the transport is up. That means:
- the authoritative tool inventory has been applied to the approvals for that exact client instance and epoch, with the StateView stamped (`ToolsDiscovered`, `DiscoveryEpoch`);
- the direct-mode catalog (if direct mode is in use), the prompt registrations, and the resource catalog (if resources are on) have been rebuilt from that epoch.

Each catalog rebuild reports the epoch it was built from, so the flight can wait for "built from epoch ≥ mine".

Alternatives:
- Complete on `Ready`. Requests would then race identity resolution (connected but not discovered → "retry"), and prompt and resource handlers registered before the wake could forward a get or read that the fresh scan would withhold. Rejected (review round 1).

### P. A sleep needs a confirmed stop

**Recommendation**: the sleep path calls a teardown variant that reports the stop's outcome. That is either "process (or container) confirmed gone" or a failure. Today's `DisconnectWithContext` logs a failed Docker kill and still returns success (`connection_lifecycle.go:426-459`), so it needs a variant that reports the outcome. A confirmed stop publishes `Sleeping` and writes the `server_slept` row. A failed or unknown stop publishes `error` with the teardown's diagnostic code (`MCPX_DOCKER_DAEMON_DOWN` and so on) and keeps the container identity that Docker recovery needs. Recovery stays in charge, and nothing reads as calm while a process may still be alive.

Alternatives:
- Trust `Disconnect`'s return. A container can stay alive while the server reads "Sleeping" and is excluded from Docker recovery. Rejected (review round 1).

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
- **Rug-pull**: the four cases of decision J.
- **Concurrency**: 50 goroutines call a sleeping server. Exactly one process start (the fixture counts its starts) and all succeed. Callers arrive during the dial, and again after `Ready` but before publication. One waiter's deadline expires while the others succeed.
- **Paused background actions**: a `ConnectAll` dial, a supervisor `ActionConnect` and a Docker-recovery replacement are each paused (test hook) after deciding and before acting. The server sleeps, the action resumes, and it stands down.
- **Wake failure**: (a) the fixture command is removed while asleep; (b) the handshake succeeds but discovery fails, with `reconnect_on_use: true`. Every waiter gets the FR-022 error, the opened connection is closed, the state is `error` with the backoff set, and a direct-mode call and a `prompts/get` during the backoff get the error without a start. (c) A config replacement during the failing wake does not let the failed flight touch the new client.
- **Confirmed stop**: the Docker daemon is unavailable at sleep time (fake runner). The state is `error` with `MCPX_DOCKER_DAEMON_DOWN`, not `Sleeping`.
- **No churn**: across a sleep, the `tools/list` answer, the tool count, the prompts and resources lists and the advertised servers are byte-identical, and no `list_changed` is sent.
- **Front door per route**: a sleeping fixture answers through `call_tool_read`, `call_tool`, direct mode on `/mcp/all` and `/mcp/s/<server>`, a `code_execution` single call and batch, `prompts/get`, and `resources/read` for an exact resource and a template. One `server_woke` row per wake. A resource withheld by the fresh scan after the wake is refused.
- **Default off**: existing golden payloads change only by the `sleep` field (SC-005).
- **E2E**: `scripts/test-api-e2e.sh` gains one sleep/wake round trip on the stdio fixture.
- **Web UI**: sweep screenshot of a sleeping server (PR-2).

## PR Split

As in the spec's PR table. PR-1 alone is usable: the health field already makes every surface read "Sleeping".

## Complexity Tracking

None.
