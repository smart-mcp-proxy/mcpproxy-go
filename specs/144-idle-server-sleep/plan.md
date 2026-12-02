# Implementation Plan: Idle sleep for stdio servers

**Branch**: `144-idle-server-sleep` | **Date**: 2026-12-01 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/144-idle-server-sleep/spec.md`

## Summary

Add a `Sleeping` connection state for stdio servers. A per-server idle clock and a once-a-minute sleep check stop a server that has been idle for its timeout. Every background reconnector leaves a sleeping server alone. Listings keep showing its last discovered tools, prompts and resources. Any request that needs the server wakes it with one shared, single-flight wake. The wake connects, waits for discovery, applies the tool approvals, and re-runs the request's gate on the new connection before dispatching. Health reads `sleeping` as healthy and usable. Off by default.

## Technical Context

**Language/Version**: Go 1.26 (core), TypeScript 5.9 / Vue 3.5 (Web UI), Swift 5.9 (macOS tray)
**Primary Dependencies**: existing only (mcp-go, zap, bbolt, bleve). **No new dependencies.**
**Storage**: one small bbolt bucket, `launch_fences`, with two kinds of record (decision P): a **pending stop**, written before a sleep teardown and cleared on confirmation, and an **unresolved fence** (pid + start time), kept until boot or a dial verifies it. A core restart verifies every record before dialing that server. Records live until the launch they describe is confirmed gone, whatever happens to the timeout meanwhile: setting `0s` does not clear them. The bucket is empty unless a sleep stop or a failed wake's cleanup is running or unconfirmed (a failed wake's record is keyed to the flight's own launch, even without an epoch). The idle clock is in memory. Config fields live in the config file and the `UpstreamRecord` mirror.
**Testing**: `go test -race`, fixture stdio server (`tests/` Go fixture that can change its tool list between starts), `./scripts/test-api-e2e.sh`, Web UI sweep (`docs/development/web-ui-verification.md`), vitest.
**Target Platform**: macOS, Linux, Windows; personal and server editions.
**Performance Goals**: a call to a sleeping fixture that starts in under 1 s returns in under 3 s end to end (SC-002). The sleep check is O(servers) once a minute.
**Constraints**: the default-off path must not change any existing behaviour. Payloads change only by the REST `sleep` field and the `idle_sleep_timeout` parameter of the MCP `upstream_servers` tool schema (both PR-2), and telemetry schema 18 (PR-3).

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| I. Performance at Scale | Pass | One ticker for all servers. The wake is single-flight. Listings come from data already held. |
| II. Actor-Based Concurrency | Pass | Sleep and wake are serialised per server on the managed client's lifecycle lock. No new long-lived goroutines per server. |
| III. Configuration-Driven | Pass | `idle_sleep_timeout` global and per server, hot reload, every config door. |
| IV. Security by Default | Pass | A wake always re-lists and re-checks approvals before dispatch (no window like `reconnect_on_use`'s). Off by default. |
| V. TDD | Pass | Every task starts with a failing test. |
| VI. Documentation Hygiene | Pass | `docs/features/idle-sleep.md`, `docs/configuration.md`, activity-log kinds, CLAUDE.md "Recent Changes" line by hand. |
| Upstream 3-layer design | Pass | core: the ordinary `Disconnect`/`Connect` stay unchanged; the sleep and wake paths use variants that own process cleanup, so neither can reap the leader or discard the launch identity before the stop is confirmed (`connection_stdio.go:330-342`, `connection_lifecycle.go:398-423`). managed: state, idle clock, single-flight wake. manager/runtime: sleep check, background exclusions, wake API. |
| Event-driven updates | Pass | `servers.changed` with reasons `server_slept` / `server_woke`. |

No violations.

## Decisions

Each decision gives the recommendation first, then the alternatives that were weighed. The letters are stable, so review rounds can refer to them.

### A. Where the "sleeping" fact lives: a new connection state

**Recommendation**: a new `types.StateSleeping`, reached only from `Ready`, set as a reservation before the process is stopped (decision F), never through `Disconnected`, and left only through `Connecting` (wake), `Error` (failed stop, decision P), a requested `Ready` (the pending-stop record could not be written and the same client is still current, so the sleep is abandoned before anything is signalled), or a requested disable/remove. `ShouldAutoReconnect` returns false for it. This one change stops the supervisor reconcile, `ConnectAll`, the health loop and the generic retry code from touching the server, because they already consult that function or the state.

Alternatives:
- A boolean flag on the managed client next to `userLoggedOut`. Every reconnector already checks `userLoggedOut`, so this would work too. But the state string feeds health, StateView, SSE, the tray and the CLI, and a flag would have to be threaded through each of them separately. Rejected.
- Persisting "sleeping" in config or storage. That would make sleep survive a core restart, which we do not want (decision H). Rejected.

### B. What counts as activity

**Recommendation**: the end of a request that reached the upstream: a tool call by any route, `prompts/get` or `resources/read`. An upstream error counts; a refusal before dispatch does not (FR-007). Skills reads do not count today, because none reach the upstream. Any held front-door reservation blocks sleep (FR-008). Listings, MCPProxy's own background traffic, and upstream notifications do not count (FR-009). Subscriptions and tasks will block sleep when they exist (FR-010).

Alternatives:
- Count listing calls (`retrieve_tools`, `tools/list`). Clients list tools at every session start and often in a loop, so servers would rarely sleep. Rejected.
- Count upstream notifications. A server that logs every few seconds would never sleep. Rejected.
- Clock from the start of a call instead of its end. A 20-minute call with a 15-minute timeout would make the server eligible the moment the call ends. Rejected.
- Advance the clock on every front-door request, including refused ones. Repeated bad-argument calls would keep a server awake without ever reaching it. Rejected (review round 2).

### C. Which servers are eligible

**Recommendation**: stdio servers that MCPProxy runs directly (with `command`, without `url`, without Docker isolation) (FR-005). Docker isolation is left for a follow-up: confirming a container stop, and proving that a launch cut short by a core crash cannot still create a container, needs a design of its own (stable container name as a lock, the daemon's immutable identity, a record written before Docker starts). Eligibility is decided on the resolved launch. A command whose basename is a known container CLI (one list: `docker`, `podman`, `nerdctl`, `finch`) is excluded in every form (`docker run`, `docker container run`, global options such as `--context`, `podman run`), because MCPProxy cannot prove it owns the container or that it stopped. Containers started indirectly by a shell or script cannot be detected: the docs say not to set the timeout for them, and `doctor` warns when a sleep-enabled server's command or arguments mention one of those CLIs.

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
| REST `POST /api/v1/tools/call` | dispatches to the same variant handlers (`mcp.go:7884-7933`) | As for `call_tool_*`, with the FR-021a cutoff |
| direct mode, `/mcp/all`, `/mcp/s/<server>` | a wrapper around the registered handler (`makeDirectModeHandler`, `mcp_routing.go:595`; shared by `mcp_single_server.go:319`) | Looks up the **current** handler in the republished catalog. It must name the same `(server, tool)`; on `/mcp/s/<server>` an upstream name that disappeared must not fall through to a built-in of the same name (`mcp_single_server.go:334`). Never the closure captured before the wake. The handler's annotations and schema come from the applied capture (FR-019.3), and its dispatch pins the epoch of that capture, not a later read of the live epoch |
| `code_execution` sub-call, single and batch | a new context-aware, error-returning hook in the sandbox's sub-call admission, after its budget and scope checks and before `ToolGateFunc` (`internal/jsruntime/runtime.go:824-843`, `:918-940`) | The sandbox's whole sub-call authorization runs again with a freshly resolved profile: the profile's `code_execution` switch (today checked only at the outer handler, `mcp_code_execution.go:96-108`), `ToolGateFunc` (persisted gate plus profile policy), then `HasPermission`. Only the resulting gate goes to the bridge (`CallToolWithGate`) |
| REST replay `POST /api/v1/tool-calls/{id}/replay` | after its reach check and before its exact tool gate (`internal/server/server.go:4848-4885`) | Its existing gate runs again; the dispatch is pinned to the re-certified epoch (`server.go:4928-4965`) |
| `prompts/get` | a wrapper around the registered prompt handler | The current registration is looked up again and must name the same `(server, prompt)`. Published names can collide (`a:b__c` and `a__b:c`), so a name-only match is not enough. Then its handler runs (scope check, approval filter), and the get is pinned to the registration's epoch |
| `resources/read` | split around the wake. Before it, with no process start: the caller's fresh reach (token scope and profile) and every current-config check (`aggregate_upstream_resources`, enabled, quarantine, `expose_resources`, `mcp_resources_scope.go:78-103`), with retained data used only to match the address and apply withholds. The persistent skill-history check (`mcp_resources_skills.go:9-19`, fail-closed on a lookup error) also needs no connection; on the wake and stored-failure paths it reads an in-memory view of that history (loaded at start, updated on every marker write and skill approval write, plus the pending-marker latch, fail-closed until loaded; bound to the server incarnation and cleared with the committed purge of the server, `purge.go:85-114`, so a same-name re-add starts with none) instead of `HasSkillHistory`'s storage read lock (`skills_announced.go:63-69`). The handshake keeps today's rule: while the marker write is pending, every handshake for that server retries it, even if the extension is gone, and is refused until it succeeds (`connection_lifecycle.go:133-138`), so a wake cannot pass the barrier with the marker pending. A latch lost on a core restart is today's behaviour and out of scope. A failed marker write today only latches `skillsSeen`/`skillsUndurable` on the core client (`core/client.go:1317-1341`, `core/resources.go:149-162`), which a wake's rebuilt core would lose, so the latch moves to the server's runtime record and survives wake attempts and client replacement until the marker is durable. The check so it runs here and on every retained listing: a server whose handshake recorded the skills marker contributes no resources, even when that wake then failed before publication. After publication: the full gate runs again (FR-020), re-resolving the caller's reach and every current-config check, then the checks that need the new connection, its capabilities and the stamp (`mcp_resources.go:624-635`). Only the connection-dependent checks are deferred on the first pass. A read hidden by current config, or out of reach, never wakes the server | The read path runs again against the rebuilt resource catalog and its new stamp |

A name that is not in the caller's view of the stored listing does not wake the server. Each request gets exactly one post-wake re-run, plus at most one mandatory retry when the revision moves before send (decision O.4). A re-run that finds the server not live gets the plain not-connected answer.

`WakeServer`:
1. Joins or starts the per-server wake flight (single flight).
2. Waits for any stop in progress to finish, and for any apply left running by an expired flight.
2a. Resolves the launch afresh (secrets included) and re-checks eligibility (FR-005); an ineligible launch starts nothing, closes the obligation and answers "reconfigured; retry" (FR-021b).
3. Connects through the wake-specific connect variant: it shares the normal handshake, timeouts and diagnostics with a restart, but not its failure cleanup. Ordinary `Connect` kills the group, clears the PGID and untracks the child when a handshake fails (`connection.go:394-411`); the wake variant leaves the launch identity to the flight's stop flight, which writes ahead before any signal (FR-022). Ownership starts at a successful spawn: `connectStdio`'s own initialize-failure cleanup (`connection_stdio.go:297-342`) and the retirement-before-registration kill (`dialgate/gate.go:248-259`, `connection_stdio.go:577-592`) are routed to the stop flight in the wake variant.
4. Applies the connected edge to the supervisor state and StateView itself, synchronously (decision O).
5. Runs the tool discovery for the new connection itself, through the authoritative `RefreshServerTools` path (`lifecycle.go:562-576`, `:1394-1432`), so that an empty result clears the old list. It does not use the lenient connect-time path (`MarkServersToolsDiscovered`, which keeps a retained set), and it does not wait on the best-effort connect event (`supervisor.go:1724-1733`).
6. Runs target-scoped rebuilds of the direct-mode, prompt and resource catalogs from the applied captures and waits for each to acknowledge the epoch (decision O).
7. Writes the `server_woke` row and emits `servers.changed` (as a notification only, never as the completion signal).

Alternatives:
- Wake at the "not connected" refusal (`mcp.go:3690`, `:4338`). This is too late. Identity resolution runs earlier and refuses a connected-but-undiscovered server. The sandbox and the resources scope check reject earlier still. And re-running only the remaining gate would reuse annotations and schemas captured before the wake. Rejected (review round 1).
- Turn on `reconnect_on_use` for sleeping servers and route all calls through `Manager.CallTool`. It covers only direct mode today, it dispatches before discovery (spec fact 5), and pinned calls refuse it by design. Rejected.
- Wake inside `managed.Client.CallTool`. The managed client cannot re-run the server-layer gate (approvals, tiers), so a changed tool could be dispatched. Rejected.

### F. Concurrency

**Recommendation**: four pieces, all per server, on the managed client.

- **Admission counter** (`activeRequests`). Incremented at the front door, before the wake check, and decremented on every exit. `lastActivityAt` is stamped only when a request that reached the upstream ends (decision B). The existing in-flight tool-call counter counts only tool calls, so it becomes one input to this counter rather than being replaced.
- **Lifecycle lock**. Held by the sleep check only while it re-checks `activeRequests == 0`, moves the state `Ready → Sleeping` (the reservation), and publishes a cancellable stop-completion signal. The teardown itself runs outside the lock. A request that arrives during the stop waits on that signal with its own context, never on the lock. Held by `WakeServer` while it connects. Held by every automatic dial and client replacement while it checks the state and acts: `ConnectAll`'s dial, the supervisor's `ActionConnect`/`ActionReconnect` execution, and Docker recovery's replace-and-start (`manager.go:2692-2770`, `manager_generation.go:623-651`). A decision made before the reservation therefore finds `Sleeping` at the point it would act, and stands down.
- **Wake flight**. A `wakeFlight` struct holding a done channel, an error and the epoch it opened, shared by joiners. While a flight exists, the server reads as waking to every front door, even after the transport reports `Ready`, until decision O's publication is done.
- **Open obligation**. After a sleep, and after a failed wake, the server carries a wake obligation until a wake passes the barrier. When backoff allows a retry, the supervisor's `ActionConnect`, `ConnectAll` and requests all route it through `WakeServer`. The one exception is the first `config_change` wake of a redial-worthy commit or of a commit that changed the effective timeout to `0s`: `ActionReconnect` owns it and it skips backoff; until it has run, `ConnectAll` and requests do not dial that generation. After it fails, the obligation follows this retry rule; a newer redial-worthy commit during that backoff gets its own first wake. None of them uses the ordinary connect that publishes `Ready` before discovery (`managed/client.go:780-805`). The obligation is carried across config commits, and reconciliation plans the `config_change` wake from it (decision L).
- **Failure memo**. After a failed wake, the flight's error is kept until the server's effective retry policy would allow a retry: the same `ShouldAutoReconnect` clock, built from `LastRetryTime` and `RetryCount` plus terminal parking, not `RetryAfter` (which is an upstream rate-limit hint and is normally zero for stdio, `types.go:178-213`). A handshake that succeeds moves the state to `Ready`, which resets the retry count (`types.go:335`). For a wake, that reset is deferred until the barrier is passed, so repeated post-handshake failures still climb the ladder. Every on-demand path without manual authority returns it without dialing: front doors, `reconnect_on_use` in `Manager.callTool` and `tryReconnectOnUse`, and a scheduled scan's `EnsureConnected`. A path with manual authority (FR-023), a person-started scan included, skips the memo and the backoff and wakes through the barrier, still behind the launch fence. The two manager fallbacks are intercepted only while the server has an open sleep or wake obligation. There they never dial and never resume the manager's original dispatch: they return a typed "wake required" result, and the server layer sends the request back through its front door (wake, then the full re-run). An ordinary awake crash keeps today's `reconnect_on_use` behaviour.

How the races resolve:
- A request admitted during a stop waits on the stop-completion signal with its own context (never on the lock), then branches on the stop's result: confirmed → it joins the wake flight with its own context; not confirmed → the `error` answer; abandoned → it is re-run from the front door against whatever is current. Before any of these, a waiter whose obligation a config change to an ineligible launch closed gets "reconfigured; retry".
- A sleep check that loses the race finds `activeRequests > 0` and skips the round.
- Fifty callers produce one `Connect` (SC-003).
- A caller's context bounds only its own wait. The wake runs on a context derived from the runtime, bounded by the decision K limit.
- A flight that fails after the handshake closes the connection it opened (only its own epoch, checked against the client instance). It installs the in-memory fence (no dispatch on that launch, no replacement dial) and publishes the error and the `error` state at once, with no storage write on that path; a cleanup worker then writes the pending-stop record before any process action and runs the confirmed teardown outside the wake bound, and no replacement dials until it is confirmed (FR-022). Before a waiter or later caller gets the stored failure, its reach, profile, deny lists, exposure and retained-name visibility are checked again without a wake; a caller that fails them gets today's answer for that name.

Alternatives:
- One global sleep/wake mutex. It would serialise unrelated servers, so one slow wake would block every other wake. Rejected.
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
- Docker recovery `ForceReconnectAll`: it checks the open wake obligation before any teardown, replacement or dial. It skips `Sleeping`, and for a server whose wake failed it stands down until backoff allows the retry through `WakeServer`;
- a keyring secret change (`NotifySecretsChanged`): it skips a sleeping server instead of calling `RestartServerCtx`. Every wake rebuilds the core client with freshly expanded secrets before dialing (`core/client.go:295-345`, `manager_generation.go:435-451`), so the change is picked up then, as are CLI keyring writes the core never hears about;
- the OAuth completion monitor's `RetryConnection` (`manager.go:2527-2561`, `:2879-2898`): it checks `Sleeping` and the obligation **before** its `Disconnect`, because the `Disconnect` would erase `Sleeping`;
- supervisor reconciliation's own snapshot and StateView writes (ordering, decision O.2);
- the OAuth refresh fallback `ForceReconnect` (no stdio server uses OAuth today; the check keeps it safe if that changes).

Explicit person-driven actions do wake, with manual authority (FR-023): restart, bulk `restart_all`, `upstream_servers restart`, REST `servers/reconnect`, tool refreshes (Fetch definitions, `discover-tools`, `refresh`, `upstream_servers refresh`), and a scan started by a person (single or Scan all). This is the same list as FR-023. Quarantine inspection is not on it: it inspects only quarantined servers, which never sleep (FR-006), under its existing exemption. Manual authority skips the failure backoff and terminal parking, but not the launch fence. Wake logic is not put in the shared `RefreshServerTools` helper, so its background callers (the approval reindex fallback, `tool_quarantine.go:2816-2825`) gain no authority. Wake authority is a value passed explicitly from the entry point. A person-started scan passes it to both of its `EnsureConnected` calls (before export, and on an empty-export retry; `service.go:1597-1632`). A scheduled scan passes none. Each `EnsureConnected` checks it under the lifecycle lock (FR-012): a scheduled scan that was queued before the sleep, or paused in between, stands down; a person-started one, queued or not, wakes the server. The retained liveness of decision I applies to listings, counts and advertising only, not to the scanner's transport check (`service.go:1602-1605`).

Alternatives:
- Let scheduled scans wake servers. That defeats the feature on every scan interval. Rejected.

### H. Core start

**Recommendation**: all servers start awake, as today. The idle clock starts at core start. A fresh start gives a fresh baseline and a rug-pull check, and the in-memory stored lists (decision I) are always filled before a server can sleep.

Alternatives:
- Start eligible servers asleep from a persisted tool list ("lazy start", as in Hermes `lazy`). It saves the start-up memory spike, but it needs a persisted list, a staleness rule, and a first-wake rug-pull path with no in-process baseline. Out of scope. This is listed as an owner decision.

### I. Listings and counts while asleep

**Recommendation**: a sleeping server is "live" for every listing, availability count and advertising check (not for transport-connection counts, nor for checks that need a transport, such as the scanner's). Each one reads the last list published before it slept:
- **Tools**: the Bleve index and the supervisor's retained `Tools` already survive a disconnect. The StateView's tool list (with the annotations profile filtering reads, `mcp.go:2594-2604`) is cleared on disconnect today. For a `Sleeping` server it is kept, marked not hydrated, so profile tiers in search do not fall to the destructive fallback, and identity resolution still refuses to certify from it. Direct mode's catalog builder (`buildDirectModeTools` → `DiscoverToolsWithFailures`) and `GetTotalToolCount` (`manager.go:2333-2358`) gain a "use the retained list for `Sleeping` servers" branch.
- **Advertising**: upstream-name advertising (`mcp_agent_access.go:186-204`, `:416-443`) treats a sleeping server as reachable, so `server_slept` does not change the reachable-server key.
- **Prompts and resources**: the aggregated builders keep each server's last published list and stamp in memory and reuse them while the server is `Sleeping`. `resourceServerLive` / `ServerOffersResources` and the list filter's stamp check answer from that stored state for listings. A read goes through the wake first and then checks against the new stamp.
- **No churn**: a `servers.changed` event with reason `server_slept` must not republish unchanged registrations or send `list_changed`. Each rebuild compares with what it last published, as the prompts and resources builders already do for their own lists. The tests assert notification counts.
- **Skills**: already served from the stored approved copy.

Alternatives:
- Drop the server's tools from the listings while it sleeps and re-add them on wake. Clients would see `list_changed` churn and agents would lose the tools. Rejected; the issue asks for the opposite.

### J. Rug-pull and approvals on wake

**Recommendation**: the order in decisions E and O is the protection. The full authoritative discovery, the hash comparison and the Spec 120 structural gate are applied and published before any waiting request is run again. Absent tools are refused. Held tools are refused, and a `changed` tool is refused only where the ordinary gate holds it, so with global quarantine off it dispatches as after an ordinary reconnect. A wake gives exactly the verdict an ordinary reconnect would give. In `scan` trust mode, that means a clean description-only change can be auto-approved there too, as today.

The tests:
- "Changed while asleep, then called" with a **structurally held** change (a new required parameter, `GATE-SCHEMA-SHAPE`). The call is refused with zero upstream calls under `manual`, `scan` and the default trust mode.
- A clean description-only change gets the same verdict on wake as on an ordinary reconnect, in each trust mode.
- The last tool is removed while asleep. The call gets "not offered", not "retry".
- A tier change (read → write) that the trust mode auto-approves. A read-only agent token calling it after the wake is refused on `/mcp/all` and on `/mcp/s/<server>`.

### K. Wake timeout and what the agent sees

**Recommendation**:
- The wake limit is the server's resolved connect timeout (`init_timeout`, default 30 s), plus up to 30 s for discovery and publication.
- Each caller also waits no longer than its own request deadline. A route with a fixed response deadline bounds its wait by FR-021a's cutoff, using FR-021a's formula only (the handler deadline, the socket write deadline, the caller's CLI budget, and for sandbox sub-calls the effective execution deadline, minus one margin). A request is never admitted to the transport past it. The rule applies only to latched requests (FR-019), and a request's latch wins over the current timeout, so a waiter on the wake that a `0s` change triggers keeps its cutoff; unlatched requests are unchanged. For a stdio write blocked after admission, the REST handler answers at its cutoff, which keeps the margin before the earliest socket or caller deadline, without waiting for the dispatch to return. For `/api/v1/code/exec` the route deadlines are its own 630 s ceiling and handler deadline, not the ordinary 60 s / 120 s. The docs say that servers with a slow first start (large `npx`/`uvx` installs) should use `0s` when called over REST.
- `<reason>` in the failure text is the fixed catalog message of the `MCPX_*` code for scoped callers. Stored as a typed failure, it is rendered per caller, because Docker errors can name another server's container (`connection_lifecycle.go:86`, `mcp.go:7463`).
- A failure gives the FR-022 text and moves the server to `error`, with today's backoff.
- A progress notification is sent after 2 s when the caller sent a progress token (FR-024, PR-3).

Alternatives:
- A separate `idle_wake_timeout` setting. It adds a knob before there is evidence it is needed. Rejected for now.
- Fail fast and let the agent retry ("server is starting, retry"). Agents handle retries badly, and the issue asks for "the agent waits a moment". Rejected.

### L. Config change while asleep

**Recommendation**, in order of precedence:
1. Disable, removal or quarantine wins. The server stays stopped and takes that state, whatever else the same commit changed.
2. Otherwise, and only when the replacement's resolved launch is still eligible (an ineligible one takes the exception below first, whatever else the commit changed, and `ActionReconnect` redials it through today's ordinary path), a change that `config/connection_equivalent.go` says needs a redial (command, args, env, isolation and so on) is handled by the supervisor's existing `ActionReconnect`, which owns the first wake for each commit (retries follow the open-obligation rule above). Before the commit unregisters the old client, it records a wake obligation keyed by the server and the committed generation (`commit.go:970-1002`, `manager_generation.go:144-153`). Both installation paths install that generation **without dialing**: the commit worker's `AddServerAt` (`commit.go:1434-1480`, `manager_generation.go:516-530`) and `ActionReconnect`'s own `AddServerAt`. `ConnectAll` skips it. `ActionReconnect` then connects it through `WakeServer` with reason `config_change`, so the listings reflect the new command. The server sleeps again after its timeout.
3. Otherwise, if the effective timeout became `0s`, the supervisor's `ActionReconnect` wakes it (reason `config_change`); this is that commit's generation-bound first wake, so requests wait on it rather than starting a `call` wake.

Eligibility is decided on the launch that will actually run, however the change was detected. A global launch setting such as `docker_isolation.enabled` (`PATCH /config/docker-isolation`, `httpapi/server.go:6287-6295`) changes no `ServerConfig`, so `ConnectionEquivalent` and the supervisor's `ActionReconnect` branch do not see it (`connection_equivalent.go:23-41`, `supervisor.go:560-568`), yet a rebuilt core uses it (`core/client.go:405-407`). The commit therefore re-resolves the launch of every server with an open obligation when a global launch setting changes: sleeping, stopping, waking (the wake flight is superseded before activation or release, only if its effective launch changed, since the managed client may already show `Ready`, `managed/client.go:780-805`) or failed. Superseding a wake hands every process action on the old child to its stop flight, so `Retire` never signals or reaps it; the flight writes the pending-stop record first and, if that write fails, installs an in-memory fence and runs the confirmed stop anyway (today `Retire` signals at once, `manager_generation.go:315-340`, `dialgate/gate.go:314-342`). For a global-only change the commit re-resolves every open obligation but replaces and schedules one generation-bound redial only for a server whose effective launch changed (a per-server override such as `isolation.mode: none` keeps it unchanged, `isolation_resolve.go:255-264`), owned by `ActionReconnect` like a per-server `Reconnect` change (`commit.go:1434-1455`); every other dialer, `ActionConnect` included, honours the predecessor's stop and fence first. The replacement may be installed at once, but its first dial waits on the old client's stop flight (`manager_generation.go:643-668` can install before the old disconnect ends) and honours its outcome. A global-only change keeps the generation, schedules no reconnect worker and selects no `ActionReconnect` (`configsvc/generations.go:186-215`, `commit.go:1434-1439`), and `AddServerAt` may reuse the old client (`manager_generation.go:435-451`), so an ineligible sleeper gets an explicit replacement: a new generation built from the changed launch, installed before the obligation closes, and handed to the ordinary connect path below. Before case 2 dials, the replacement's launch is resolved. If it is no longer eligible (Docker isolation turned on, or a container CLI as the command), the obligation closes without `WakeServer` whatever the old launch's stop result, the replacement stays non-dialable until the predecessor's fence clears, waiters get "reconfigured; retry" without dispatch, and the replacement takes today's ordinary config-redial path (its own connect budget, Docker floor, cleanup and `ActionReconnect` as retry owner).

In cases 2 and 3 `ActionReconnect` carries **config wake authority** for that committed generation (FR-015). That authority is what lets it pass the lifecycle check that makes other automatic dials stand down on `Sleeping`. It does not pass the launch fence, and a later disable, removal or quarantine cancels it.
4. Anything else leaves it asleep.

Alternatives:
- Keep it asleep and apply the change at the next wake. The listings would keep showing the old command's tools until a call arrived, and that call would see them change under it. Rejected.

### M. Activity rows and telemetry

**Recommendation**:
- Activity rows: the three `upstream_event` kinds of FR-030, plus the FR-031 wake fields (waker, joiner, failed wait) on `tool_call`, `prompt_get` and `resource_read` rows.
- The sleep edge is a requested `Ready → Sleeping` transition (`Requested` set, as the requested reset does, `types.go:724-770`). The wake's `Connecting → Ready` edge after `Sleeping` is mapped to no event in `transitionEvent` and the collapser (`upstream_events.go:119-160`, `:398-424`). An intentional sleep/wake cycle therefore never yields a `connection_lost` / `connection_restored` pair. The sleep and wake paths write their own rows explicitly.
- Telemetry schema 18, as in FR-032.

Alternatives:
- No rows. The reporter explicitly asks to "log every sleep and wake". Rejected.
- Log through `zap` only. That is invisible in the Web UI. Rejected.

### N. Field name and unit

**Recommendation**: `idle_sleep_timeout` as a duration string. This matches `tool_discovery_interval` and `init_timeout`, and uses the same `*config.Duration` type and the same `resolveInterval` helper. The minimum is `1m`.

Alternatives:
- `idle_timeout_minutes` (integer, as in the issue and mcp-hub). It is inconsistent with the other duration fields here. Rejected.
- `sleep_after`. Shorter, but less searchable. This is listed as an owner decision.

### O. When a wake is complete: the publication barrier

**Recommendation**: the three invariants of FR-019, implemented this way.

1. **Barrier.** `WakeServer` drives every step itself, synchronously and scoped to the one server, under the decision K deadline:
   - it applies the connected edge (the supervisor's connect handling for that client instance and epoch);
   - it runs `RefreshServerTools` (authoritative, empty included) and waits for `applyInventoryGuarded` to commit for that epoch;
   - it calls target-scoped rebuilds `RebuildDirectServer(name, capture)`, `RefreshPromptsFor(name, epoch)` and `RefreshResourcesFor(name, epoch)`. Each stages its result and returns an acknowledgement of `staged`, `unchanged`, `empty` or `not_in_use`. Staged registrations are not active yet: the SDK keeps serving the pre-wake ones (`mcp_routing.go:1688-1695`, `:2107-2114`), so a retained name still reaches its handler and the front door. Because the SDK's registry and catalog swaps are separate calls (`mcp_routing.go:1643-1646`, `:1877-1883`, `mcp_resources.go:486-513`), a server with an open obligation registers each of its names as a stable dispatcher that resolves against one active generation; activation adds new names, switches the generation pointer, then removes dropped names, and each list read pins the active generation at its start and replaces the server's entries from it (never filtering the SDK snapshot, `mcp_resources_scope.go:18-37` skips empty results today). Staging is silent: `AddTools` and friends would send `list_changed` at once (`mcp_routing.go:1782-1789`), so notifications are suppressed while staging and one is sent after a switch that changed the published lists (none when the lists are unchanged, even though the switch moves the registrations to the new epoch); after such a changed switch, a list reply pinned to an older generation and handed to the transport after that notification is followed by one more; an unchanged switch sends none. Wire names shared with another server are resolved for the whole surface in the same generation, including the affected peers (`mcp_direct_catalog.go:205-245`, `mcp_routing.go:1901-1957`). The SDK's call-time filters (`mcp_routing.go:1410-1424`, `:1464-1495`, `mcp_direct_callability.go:113-132`, `:321-335`) see a retained name by its retained identity for visibility only, so a caller that could see the name in the retained listing under current scope, profile and deny lists gets the stored wake error, not `not found`; every other caller gets today's answer (FR-018). No request is handled in front of the SDK: the SDK keeps validating the original request on every transport (HTTP mounts and `ServeStdio`, `server.go:1572-1579`), registering it in flight and owning its cancellation (`mcp.go:586-607`), and a waiter waits inside its handler. It applies on every existing mount that exposes the method and adds none;
   - last, it activates the staged registrations and switches this server's listing readers from the retained view to the new lists, as one atomic step. While the obligation is open, `retrieve_tools`, the direct catalog, `prompts/list`, `resources/list` and `resources/templates/list` answer for this server from the retained view, whatever the live index and catalogs hold. On every one of these surfaces, visibility of a retained name comes from its retained identity (including the approval it had when it was published, which `retrieve_tools`' callability filter reads, `mcp_visibility.go:206-229`), filtered by current config, scope, profile and deny lists. An explicit operator review (approve or block, `tool_quarantine.go:3627-3644`) updates that retained visibility at once (FR-017); only the changes made by the wake's own capture are kept out of it; the approval status shown comes from the current records; dispatch is authorized only by the re-run gate. So a failure anywhere in the barrier, including a partial index removal (`lifecycle.go:1930-1956`, `absent_tool_removal.go:99-134`) or a failed registry swap, leaves the retained names listed, listing-only, with the approval status of the current records (FR-022). Approval records are applied at once by `applyInventoryGuarded` and are not rolled back.

   Today's fleet-wide rebuilds on `servers.changed` keep running for every other reason they run. Collection and publication are separated. Upstream listing happens outside any shared lock. Publication is a short commit section, with no upstream I/O under it, that validates and merges per-server results by their ordering key. Today `directRefreshMu` and the resources `refreshMu` are held across fleet listing (`mcp_routing.go:1612-1635`, `mcp_resources.go:267-332`). A wake therefore takes only the commit section, and an unrelated stalled upstream cannot delay it.
2. **Ordering** (for servers inside FR-019's latch: sleep on, an open obligation, or a wake-certified request; every other server keeps today's producers unchanged). Each producer records the `(client instance, lifecycle-state revision, capture revision)` it observed and publishes only if that is not older than what is already published for the server. The lifecycle-state revision is a per-server counter bumped on every state transition, the sleep reservation and the wake included. So two observations on the same epoch are still ordered. The manager hands out one coherent observation (state, epoch, connection info and revision read together under the client's lock) instead of three separate samples:
   - the supervisor's connect and disconnect event handling (`supervisor.go:1491-1508`, `:1566-1598`, `:1632-1683`);
   - reconciliation, which samples manager state before it takes `stateMu` and then writes the snapshot and the StateView (`supervisor.go:434-453`, `:515-516`, `:783-871`). A reconcile that sampled `Sleeping` and resumes after the wake must not write back `Connected: false` or clear the stamp;
   - `discoverAndIndexToolsForServer`;
   - the prompt refresh (`mcp_routing.go:2073-2093`, `prompt_quarantine.go:173`);
   - the resource refresh;
   - the direct rebuild.

   Connect and disconnect events are bound at emission to the client instance and lifecycle-state revision they came from (today `actor_pool.go:70-82` carries only the name, time and a `connected` bit, and `supervisor.go:1545-1571`, `:1677-1683` apply it to the current client). An event older than the published observation is dropped. A connect event for epoch *E* that arrives after the wake published *E* is a no-op for the stamp. A refresh that captured epoch *E-1* and finishes late is discarded. This also closes today's narrower versions of the same race on ordinary reconnects.
3. **One capture.** The direct registrations of the woken server are built from the `InventoryCapture` that was applied to the approvals. No direct publisher runs its own second `tools/list` for that server. The fleet-wide rebuild (`mcp_routing.go:121-143`, which today drops the capture at `manager.go:1399-1402`) takes each latched server's tools from its latest applied capture; default-off servers keep today's independent listing. Prompt and resource approvals likewise bind to the capture that is published. A dispatch through such a registration pins that capture's epoch.
4. **Revision at send, on every route.** The re-run gate of every route (`call_tool_*`, direct, replay, sandbox, `prompts/get`, `resources/read`) records the capture revision it authorized against, together with the contract and the tier that `DeriveCallWith` gives (which keeps an omitted hint distinct from an explicit `false`, `contracts/intent.go:211-230`). The send is refused if the published revision has moved. The check sits at the handoff into the upstream transport, after the core client's admission and preparation (`managed/client.go:1645-1672`, `core/client.go:726-750`, `:828-842`): the transport wrapper (`dialgate/wrap.go:73-78`) takes the server's publication read lock, compares the revision, registers the request as in flight, and releases the lock **before** delegating to the SDK. No upstream I/O happens under the lock, so a child that stops reading stdin cannot block a capture. A capture apply takes the same lock for writing when it bumps the revision. A request registered before the bump is in flight, exactly like a call in flight during an ordinary rediscovery; one that reaches the wrapper after the bump is refused having sent no bytes, so its retry is safe. Wrapper admission is the linearization point by design: the gap between admission and the SDK's write is in-memory, and a request in it is in flight like any other. The wrapper also checks the FR-021a cutoff at the same admission and refuses a request that arrives after it, sending nothing. It does not try to withdraw an admitted request: the stdio transport's write cannot be cancelled part-way, and a frame half written cannot be retried as unsent. An admitted request whose write is blocked by a child that stops reading stdin may therefore reach the child after the cutoff. The caller already has its timeout, the late result is discarded, and the activity row records the call as sent with an unknown outcome. A gate never certifies against a capture that is still being applied: while an apply is in progress, a re-run waits for it to finish. The prompt and resource send paths get the same check at their final send boundary; the resource stamp alone (client, epoch, session, `manager_resources.go:99-106`) cannot tell two captures on one epoch apart. Linearization: the capture revision is bumped under the server's publication lock **before** the first approval write of a new capture (approval writes precede index writes and publication today, `lifecycle.go:1782-1791`, `:2053-2057`), and the send check above reads it under the same lock, after the token-rate and concurrency admission (`managed/admission.go:65-77`). A request refused for a typed revision mismatch before its cutoff is run once more from the top, as a mandatory retry; a cutoff refusal is terminal and takes precedence. The retry reuses the rate unit already charged for this logical call, re-runs authorization, and reacquires a concurrency slot if it released one. A second move before send ends the request with a plain "changed while waiting; retry" error and nothing sent. Invariants 2–4 stay in force while an obligation is open and for requests certified through a wake, even if the timeout was just set to `0s`. The comparison is against the applied capture's current contract. A match to the approved contract (the versioned approval hash, `tool_quarantine.go:1319-1330`) is required only where the ordinary gate requires approval. With global quarantine off, a `changed` tool therefore passes after a wake exactly as after an ordinary reconnect. The catalog `Hash` (`ToolMetadata.Hash`, which excludes annotations, `mcp_direct_catalog.go:248-258`) is not used for any of this.

Alternatives:
- Complete on `Ready`. Requests would then race identity resolution (connected but not discovered → "retry"), and prompt and resource handlers registered before the wake could forward a get or read that the fresh scan would withhold. Rejected (review round 1).
- Complete on "catalogs rebuilt from epoch ≥ mine". Two listings on the same epoch can differ, and `servers.changed` is lossy and coalesced (`event_bus.go:206-220`). Rejected (review round 2).

### P. A sleep needs a confirmed stop, and an unknown stop fences the next launch

**Recommendation**: the sleep path calls a teardown variant that reports the stop's outcome. It reports either "confirmed gone" (Unix: no live member, leader reaped, zombie descendants may still hold the group id; Windows: job object empty) or a typed failure. Today's `DisconnectWithContext` skips the group kill after a clean close and treats group release as a no-op on Unix, and returns `nil` either way (`connection_lifecycle.go:419-563`, `process_unix.go:161-167`). So the variant needs three things:
- on Unix it follows the launcher's sequence (`launcher_unix.go:112-183`, `launcher.go:382-401`): observe the leader's exit without reaping, signal the group repeatedly while the zombie leader pins its id until the drain shows no live member other than the leader, then reap. Launcher completion is not proof (`launcher_unix.go:147-162`, `:213-231`: the drain returns early on a scan error and the fallback reaper skips it), so the variant returns its own result: confirmed only when, leader pinned, two complete scans each after a further group SIGKILL and one poll interval apart find no live member besides the zombie leader; a scan is complete only if every entry was read (a vanished entry is skipped; `EACCES` or a `/proc` mounted with `hidepid`/`subset=pid` makes it incomplete, unlike today's `groupscan_linux.go:25-27`, which skips every unreadable entry; a zombie entry, the pinned leader included, counts as live if any of its `/proc/<pid>/task/<tid>/stat` threads is not `Z`/`X`), and a failed group signal is unconfirmed; any degraded path is unconfirmed and keeps the fence. On Windows it waits for the job object to be empty;
- it returns the evidence;
- it keeps the launch identity (pid/pgid, or the job object) when the stop is not confirmed.

A pending-stop record is written to `launch_fences` **before** teardown and cleared on confirmation, so a crash mid-stop still leaves a fence. All teardown paths of the client (sleep, disable, removal, replacement from `manager_generation.go:129`, `:315`, `commit.go:1428`, shutdown) join one per-client stop flight, so no second `Disconnect` reaps the child under the first. That includes retirement: `Retire` runs synchronously under manager locks and cancels the launch context and signals tracked children directly (`manager_generation.go:315-340`, `dialgate/gate.go:314-342`, `connection_stdio.go:577-588`). While a sleep stop flight is open, `Retire` still marks the client refused for new traffic at once, but hands its cancellation, signals and reaping to the flight, which runs them only after the pending-stop record is durable. Nobody waits for the flight under the manager locks.

If writing the pending-stop record fails, the flight is abandoned before any process-affecting action, and the error is logged. If the same client is still current and eligible, the state returns `Sleeping → Ready` as a requested transition with a new lifecycle revision, and waiters re-run against it. If retirement has already won, the joined teardown still uses the confirmed stop, with an in-memory fence that blocks the replacement's dial until the stop is confirmed (today a replacement can be installed before the old disconnect finishes, `manager_generation.go:643-668`). Waiters then re-run from the front door against whatever is current. A core crash in that window leaves no durable record of the old process; that is today's behaviour for every stdio server, since a child's group does not die with the core (`process_unix.go:21-38`). It is noted as a follow-up, not solved here.

The same confirmed teardown and fence apply to the cleanup of a **failed or superseded wake** that may have started a process, even one that never produced an epoch (`connection.go:362-411`), with one difference: such a flight is never abandoned. If its pending-stop write fails, it keeps the in-memory fence and runs the confirmed teardown anyway, and `Ready` is never restored (FR-013, FR-022). The same crash window applies before its record is durable.

A confirmed stop keeps `Sleeping` and writes the `server_slept` row. An unknown or failed stop publishes `error` with the matching code. It also sets a **launch fence** on the server: every dial path checks the fence first, automatic or on demand, `Connect` (`managed/client.go:610-643`) included. The dial re-verifies that the recorded launch is gone, or kills it, before it proceeds.

The fence keeps ownership proof that stays valid through any signal, not a bare number. On Unix, the core keeps the process-group leader **unreaped** until the drain above has succeeded. Today MCP close can reap it first (`connection_lifecycle.go:398`). An unreaped leader keeps the PGID from being reused, so a group signal cannot hit an unrelated group. If the leader was already reaped, the group is "not confirmed" and is never signalled by number. On Windows, the fence keeps the job object handle. Across a core restart the unreaped leader is lost, so the persisted fence is the PGID plus the leader's pid and start time. Boot clears it only on a group probe `kill(-pgid, 0)` returning `ESRCH` (no process has that group id). A `/proc` scan such as `groupHasOtherMember` (`groupscan_linux.go:11-42`) is a single pass that can miss a member that forks and exits between reads, so `doctor` reports only what it observed (zombie members seen, no live member observed, group still unconfirmed) and never suggests ending the group by number; restarting the container or host whose PID 1 holds the zombies is the recovery; leader absence or a start-time mismatch proves nothing, since descendants can outlive the leader (`process_unix.go:190-205`). Every other result is "not confirmed", and after a restart no real signal is sent to a group by number. The recovery path is the probe: `doctor` names the group, a person ends it, and the next manual restart or retry tick re-probes and clears the fence. On Windows the job object is created with kill-on-close, so a core crash ends it; a job without that flag stays "not confirmed". Today's teardown untracks the group before reaping, because the id may be reused, and its kill helper does not tell `ESRCH` from other errors (`connection_lifecycle.go:398-405`, `process_unix.go:59-88`). The fence therefore signals only while the proof still matches, and treats an ambiguous probe as "not confirmed". A fence that cannot be cleared stays in `error`, with the diagnostic. Unresolved fences are persisted in `launch_fences`, and boot verifies each before the first dial of that server (`lifecycle.go:211-229`).

Alternatives:
- Trust `Disconnect`'s return. A descendant can stay alive while the server reads "Sleeping". Rejected (review round 1).
- Report `error` but let normal retries proceed. The old process can then run beside its replacement. Rejected (review round 2).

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
- **Concurrency**: 50 goroutines call a sleeping server. Exactly one process start (the fixture counts its starts) and all succeed. Callers arrive during the dial, and again after `Ready` but before publication. A second run gives one waiter a short deadline: it times out, the other 49 succeed, and there is still exactly one process start.
- **Paused background actions**: a `ConnectAll` dial, a supervisor `ActionConnect` and a Docker-recovery replacement are each paused (test hook) after deciding and before acting. The server sleeps, the action resumes, and it stands down.
- **Wake failure**: (a) the fixture command is removed while asleep; (b) the handshake succeeds but discovery fails, with `reconnect_on_use: true` and no `Retry-After`, repeated across two backoff windows. Every waiter gets the FR-022 error, the opened connection is closed, the state is `error` with the backoff set, and a direct-mode call and a `prompts/get` during the backoff get the error without a start. (c) A config replacement during the failing wake does not let the failed flight touch the new client.
- **Confirmed stop**: a fixture whose descendant ignores SIGTERM and SIGKILL fails (fake kill). The state is `error` with the fence set, not `Sleeping`.
- **No churn**: across a sleep, the `tools/list` answer, the tool count, the prompts and resources lists and the advertised servers are byte-identical, and no `list_changed` is sent.
- **Front door per route**: with the sleeping state confirmed before each case, the fixture answers through `call_tool_read`, `call_tool_write`, `call_tool_destructive`, REST `tools/call`, replay, direct mode on `/mcp/all` and `/mcp/s/<server>`, a `code_execution` single call and batch, `prompts/get`, and `resources/read` for an exact resource and a template. One `server_woke` row per wake. A resource withheld by the fresh scan after the wake is refused.
- **Ordering**: a fleet-wide direct rebuild that runs after the wake applied and acknowledged A uses capture A and issues zero additional `tools/list` calls to that server (the fixture would return B if asked). Separately, a result captured before the wake and released after it is not published. With quarantine on, a call through the registration is refused if its contract differs from the approval; with quarantine off, it is refused only if it differs from the applied capture. A delayed **disconnect** event emitted before the wake and dequeued after it does not clear the fresh stamp. A delayed, duplicated and dropped connect event around a wake; a prompt refresh and a resource refresh paused after capturing the pre-sleep list and released after the wake. None of them undoes the wake's publication, and the initiating call succeeds.
- **One capture**: the fixture returns contract A to the wake's discovery and B to any second listing on the same connection. The direct handler uses A's schema and approval, and B is never dispatched.
- **Prompt name collision**: servers `a` (prompt `b__c`) and `a__b` (prompt `c`). The winner is held on wake, and the request is not answered by the other prompt: it gets "not offered" for its original canonical target, and neither upstream `prompts/get` is sent for it.
- **code_execution**: a read-only token calls a tool on a sleeping server whose wake auto-approves a read → write change. It is refused for a single call and for a batch. A wake failure and a sub-call deadline come back through the sandbox's error channel.
- **Stop waiters**: a short-deadline request during a slow stop times out on time; one during an unconfirmed stop gets the `error` answer.
- **Initial publication**: a slow and a failed first discovery after start; the server does not sleep. A manual wake with no follow-up call sleeps one timeout after its publication.
- **Attention**: a server with a held change keeps its `tool_review` item across sleep.
- **Activity**: a joiner's `tool_call` row, a `prompt_get` and a `resource_read` row that waited all carry `woke_server`; a failed wait carries `wake_failed`.
- **Reconcile ordering**: a reconcile that sampled `Sleeping` and publishes after the barrier leaves `Connected` and the stamp intact.
- **Same-hash tier change**: a call queued on registration A while a same-epoch republish B changes only the derived tier (omitted vs explicit `readOnlyHint: false`) is refused at send.
- **REST routes**: replay against a sleeping server succeeds for an unchanged tool and makes zero upstream calls for a held change. Over a real HTTP listener, for both `POST /api/v1/tools/call` and replay: (a) a wake longer than the cutoff returns the timeout and sends nothing, with the 60 s API timeout expiring first; (b) a wake that finishes just before the cutoff, followed by an admission wait that runs past it, sends nothing.
- **Scan authority**: a scheduled scan queued, or paused between its first check and `EnsureConnected`, does not wake the server; a person-started scan, queued the same way, does.
- **Config wake**: setting the timeout to `0s` while a server sleeps wakes it through `ActionReconnect`'s config authority, and so does a redial-worthy edit.
- **Mixed fleet rebuild**: a fleet-wide direct rebuild over one sleep-enabled server and one default-off server publishes the default-off server's fresh listing as today.
- **Clock**: repeated bad-argument calls let the server sleep on time; an upstream error result advances the clock.
- **Silent edges**: a sleep/wake cycle writes `server_slept` and `server_woke` and no `connection_lost` / `connection_restored` pair; the "retrying" status line leaves the sleeper out.
- **Error text**: a scoped caller and an administrator join the same failed wake whose child wrote stderr. The scoped caller sees only the catalog message.
- **Launch fence**: an unconfirmed stop, then a retry while the original is still alive. Also a publication failure in a wake followed by an unconfirmed cleanup and a retry, and a core restart with the fence persisted. No second launch starts until the first is gone. A simulated pid/pgid reuse sends zero signals to the unrelated group.
- **Retry through the barrier**: after a failed wake, the supervisor, `ConnectAll` and Docker recovery each win the retry in a separate case. Each retry runs the barrier, publication fails again, and the backoff grows.
- **Unrelated stall**: server B's fleet listing is blocked; server A wakes and dispatches within its bound.
- **Config race**: a redial-worthy commit while asleep, with the commit worker winning, and again with `ActionReconnect` winning. Exactly one `config_change` wake each time. A metadata-only commit while the first action is paused does not strand the wake. Disable, removal and quarantine in the same commit win.
- **Legacy name**: a call to the unregistered `call_tool` stays unknown and does not wake the server.
- **Quarantine-off parity**: with `quarantine_enabled: false`, a tool changed while asleep is callable after the wake on every route, exactly as after an ordinary reconnect.
- **Revision move on every route**: a `call_tool_read`, a replay and a sandbox sub-call each pass the re-run gate on capture A and queue; a same-epoch discovery publishes B, which holds the tool. The send is refused, the request runs once more, and it gets the held answer. Variants: B is paused after its hold is written but before publication (the send is still refused); the call is paused after the managed check and before wrapper admission while B applies (refused at admission); the call is paused after wrapper admission and before the SDK write while B applies (sent, as an in-flight call); a same-epoch resource replacement refuses a queued `resources/read`; the timeout is set to `0s` while the server sleeps and a queued call is overtaken the same way; a one-call rate burst with a replacement capture that still permits the call (the retry is not rate-limited); a second move before send gives the "changed while waiting" error.
- **Resource exposure off**: `expose_resources: false` is set while the server sleeps; a read of a retained exact resource and of a retained template is refused with zero process starts.
- **Skills marker on a failed wake**: a wake records the skills marker in its handshake and then fails before publication. `resources/list` no longer lists that server's retained resources, and a read of one is refused without a process start. A history lookup error hides them too. Variant: the marker write fails while reads work, and the next wake's handshake drops the skills extension; the marker write is retried, a second failure fails the wake, and the former skill files are not published as resources; a later wake whose write succeeds publishes normally.
- **Fresh profile**: the server is removed from the caller's profile (`/mcp/p/<slug>` and `code_execution`) while the wake is pending. The re-run refuses.
- **Scan during backoff**: after a failed wake, a scheduled scan gets the memo without a dial; a person-started scan wakes the server through the barrier.
- **Manual after parking**: a failed wake parks the server. Restart after the cause is fixed wakes it through the barrier at once.
- **CLI budget**: `mcpproxy call --timeout 10s` on a slow wake gets the server's wake-timeout answer before the CLI's own deadline, and nothing is sent.
- **Progress per waiter**: a timed-out joiner stops receiving progress; the starter keeps receiving it until dispatch.
- **Tool-less server**: a prompt-only fixture sleeps on time without an operator refresh.
- **Discovery blocks sleep**: a discovery paused after its capture check holds off the sleep reservation, and no approval or index write lands after a reservation.
- **Approve while asleep**: approving a pending tool on a sleeping server makes it findable in `retrieve_tools` without a dial.
- **Keyring**: a referenced secret is rotated, and in another case deleted, while asleep. The woken child sees the new value, or the wake fails with the missing-secret code; the old value never reaches it.
- **Reverse reconcile race**: a reconcile samples `Ready` just before the reservation and publishes after `Sleeping`. The write is discarded.
- **PGID reuse**: the leader is kept unreaped. A simulated reuse between the proof and the signal cannot happen, and an already-reaped leader yields "not confirmed" with zero signals.
- **Restart with a fence**: the core restarts with an unresolved fence for a still-running orphan. Boot verifies it before the first dial. Variant: the leader is gone but a descendant still holds the group; the fence stays "not confirmed", no signal is sent, and it clears once the descendant ends. Linux variant: the descendant ends but stays a zombie under a PID 1 that does not reap; the fence stays and `doctor` reports the observed zombies, with the group still unconfirmed.
- **Config to ineligible during a stop or wake**: isolation is enabled (a) while a sleep stop is paused before confirmation: the replacement's first dial waits on the stop and honours its outcome, and the stop's waiters get "reconfigured; retry" whatever the stop's result; (b) while a wake is paused after handshake and before activation: the wake is superseded, no waiter is released onto the local child; paused before the pending-stop record is written, nothing is signalled or reaped and no replacement dials.
- **Config to ineligible (global)**: `PATCH /config/docker-isolation` enables isolation globally while a server that inherits it sleeps. Same assertions as below, and the replacement actually launches under Docker (a container is created; no local process starts).
- **Config to ineligible**: Docker isolation is turned on for a sleeping server. Nothing is dialed through `WakeServer`; waiters get "reconfigured; retry"; the replacement connects through the ordinary config-redial path.
- **Containers**: servers whose command is `docker run …`, `docker container run …`, `docker --context x run …` and `podman run …` never sleep, nor does a server under Docker isolation; `doctor` reports why for each, and warns for a shell command that mentions `docker`.
- **Stop record fails**: (a) the pending-stop write fails and the client is still current: no signal is sent, the state returns to `Ready`, and the waiter re-runs against it. (b) A disable retires the client before the write fails: the state never returns to `Ready`, one confirmed teardown runs, and the waiter re-runs against the current state. (c) A replacement retires the client before the write fails: the replacement does not dial until the old process is confirmed gone.
- **Wire-level retained names**: a wake whose fresh capture drops tool `T` and prompt `P`, and whose resource publication then fails. A new `tools/call` for `T` in direct mode and a `prompts/get P` still reach their handlers and get the stored failure.
- **Timeout set to 0s during an unconfirmed stop**: the fence record survives, and the next boot verifies it. A retirement that arrives before the record is written sends no signal until it is durable.
- **Reconnect fallback**: an ordinary awake crash under direct mode still uses `reconnect_on_use`. With an open obligation, a genuinely unpinned call (direct mode sampling a not-connected client, and `call_tool_read` before certification) gets "wake required" from the manager fallback and is re-gated at the front door; a held tool is refused with zero upstream calls. Separately, a pinned call that loses its epoch is refused and does not reconnect.
- **Missing stdio secret**: a keyring reference in `env` is deleted while asleep. The wake fails with `MCPX_CONFIG_MISSING_SECRET` and zero child starts.
- **code/exec cutoff**: a `/api/v1/code/exec` script that reaches a sleeper after 130 s of a 300 s budget is not cut off by the ordinary 120 s write deadline. A script with a short execution budget reaches a sleeping server late; the sub-call times out before its cutoff and sends nothing. The same with `timeout_ms` omitted and a short configured execution timeout, and through `tools/call` naming `code_execution`.
- **Crash mid-stop**: the core is killed during a sleep stop. The next boot finds the pending-stop record and verifies before dialing.
- **Competing teardown**: a disable commit lands during a sleep stop. One teardown runs, and the child is reaped once.
- **CLI keyring change**: `mcpproxy secrets set` rotates a referenced secret while the server sleeps, with no notification to the core. The woken child sees the new value.
- **Chatty server**: a fixture sends `tools/list_changed` every 5 s with no calls. It still sleeps one timeout after its last counted request.
- **Hot enable**: sleep is turned on for an already-`Ready` prompt-only server. It sleeps on time without a reconnect.
- **Exposure while asleep**: `expose_prompts: false` while asleep removes the prompts from `prompts/list` at once, without a wake.
- **Config wake fails twice**: a redial-worthy commit whose wake fails. The next reconcile waits for backoff.
- **Held prompt at send**: a `prompts/get` re-gated on capture A is refused after a same-epoch capture B holds the prompt.
- **Profile code_execution off**: `code_execution` is switched off in the profile during a wake. The sub-call is refused.
- **Failed wake keeps listings**: after a failed wake, a direct-mode call and a `prompts/get` still reach the front door and get the stored error. Also a wake whose tool capture is empty and applies, then whose resource publication times out, and a wake whose second index removal fails after the first succeeded: `retrieve_tools`, `resources/list` and `resources/templates/list` still list the old names, they get the stored error, and approval records keep the fresh decisions. Activation on the wire, `/mcp/s/<server>`: when the final activation fails, a request arriving during it is answered from the retained generation and gets the stored wake error. When it succeeds, a request that reads the new generation gets `not found` only for a name absent from it, and never a spurious `not found` for a name present in the generation it reads; a request that waited through the wake on a name the wake removed gets `not offered` from its re-run.
- **Legacy cancel of a held request**: two legacy requests wait on one wake; a `notifications/cancelled` for one ends it with zero upstream dispatches, while the other completes.
- **SDK parity for retained names**: a request with a missing legacy session id, one with an unsupported protocol version, and one with malformed parameters, for a retained name of a sleeping server, are refused exactly as the SDK refuses them, with zero process starts; also over downstream stdio.
- **Activation order**: a call for a dropped name between the generation switch and its removal gets `not offered`; a call for an added name never gets `not found` after the switch.
- **List across activation**: a `resources/list` paused after the SDK snapshot and resumed after the switch returns exactly one generation's entries; an addition-only wake sends one `list_changed`, after the switch; an unchanged wake switches epochs and sends none; on stdio (an ordered stream), a list reply pinned to the old generation and released after the notification is followed on the wire by one more `list_changed`; the same paused reply around an unchanged wake gets no notification.
- **Shared names**: a wake that introduces, and one that removes, a direct tool name and a prompt name already owned by another server; fresh lists and calls during the switch, with callers scoped to each owner, see one resolution and never the peer's entry overwritten.
- **Scoped caller, approval removed, publication fails**: an agent token in reach calls a retained tool whose approval the fresh capture deleted; it gets the stored wake error, not `not found`; an out-of-scope token gets the non-disclosing refusal; a token that reaches the server but whose profile hides that tool gets today's answer for an invisible name, not the wake error.
- **Zombie leader with a live thread**: a group member whose thread-group leader is a zombie while a worker thread stays alive is found live by both scans; the stop stays unconfirmed.
- **Failed wake with a stalled store**: the storage writer is held past the wake deadline when the wake fails; waiters get the failure within the bound, no dispatch or replacement dial happens, and no process action precedes the pending-stop record.
- **Revoked during a failed wake**: `expose_resources: false`, a profile change and a deny-list entry made while a call and a read wait on a wake that then fails; those callers get today's answer for the name, not the wake failure. Direct mode: a token whose profile excludes the tool, and a read-only token naming a destructive tool, each get today's exact descriptive refusal and zero wakes.
- **Collision restore**: the waking owner drops a contested direct tool and a prompt name while the peer sleeps; the peer's entry is restored from the retained candidates with no dial or listing to the peer.
- **Retained visibility per surface**: after an empty capture deletes approvals and publication fails, a scoped caller that could see a tool before the wake still finds it in `retrieve_tools` and the direct catalog, with the current (deleted) approval status shown.
- **Wake cleanup owned from spawn**: an initialize timeout, and a retirement that wins after spawn but before registration, each leave the child signalled only by the stop flight after its pending-stop record (or in-memory fence) is in place.
- **Recheck under a held storage lock**: the storage manager's write lock is held by a stalled approval write while a wake fails; waiters still get their answer by their cutoff; a scoped REST waiter whose profile changed and whose recheck is still incomplete at its cutoff gets a timeout that names neither the server nor the wake.
- **Block during a failing wake**: an administrator blocks the tool while a call waits on a wake that then fails; the tool disappears from listings and the caller gets today's answer, not the wake failure. An approve during sleep makes the tool findable at once.
- **Permission before wake**: a read-only token submits a destructive tool through `call_tool_read`, and a sandbox call without permission; each gets today's refusal with zero wakes, also when the server is in `error` after a failed wake.
- **Barrier write stalls past the deadline**: an approval write is held past the wake deadline; waiters get the failure on time; when released, the apply's generation is never activated, and a retry waits for it.
- **Block after the capture deleted the record**: an empty capture deletes an approved tool's record, publication fails, then an administrator blocks (and separately disables, singly and in bulk) the retained name: it is hidden and a call gets today's answer with zero wakes; no stale contract is approved.
- **Resource recheck under a held lock**: the held-storage-lock case also runs through `resources/read` on a server with skill history, which stays hidden.
- **Secret rotation to an ineligible launch**: a keyring value turns a sleeper's resolved command into `docker`; the next call starts nothing and gets "reconfigured; retry".
- **Global change overridden per server**: global Docker isolation is enabled while a sleeper sets `isolation.mode: none`; zero starts, the server stays asleep.
- **Disabled while deleted, then reappears**: a retained tool whose record the capture deleted is disabled; a later successful wake rediscovers it; zero dispatch until an explicit re-enable, also with quarantine off.
- **Expired apply publishes nothing**: in the stalled barrier-write case, after release the StateView stamp and the last-good capture are unchanged, as well as the catalog.
- **Secret rotation handoff**: after the rotation case, a replacement client built from the new resolved launch is installed and dialed once by `ActionReconnect`; the old client is never redialed.
- **Overridden global change during a wake**: global Docker isolation is enabled while a wake of a server with `isolation.mode: none` is paused after handshake; the wake continues and its waiters succeed.
- **Skill history after remove and re-add**: a server with skill history is removed and re-added under the same name without history; its retained resources are listed while it sleeps.
- **`0s` race**: a call arriving after a `0s` commit and before `ActionReconnect` runs waits on the config wake; one start in total.
- **Counts**: a sleeper raises the Home "available" count and leaves the `connected` count and the status line unchanged.
- **Degraded drain**: a scan error, an incomplete scan (an unreadable entry, a `hidepid` view) and a failed group signal each leave the stop unconfirmed with the fence set. A single apparently empty scan never confirms. A member missed by one scan and killed by a later signal still confirms after two complete clean scans. No two complete clean scans before the bound keeps the fence.
- **Resource read revoked during the wake**: `expose_resources: false` or a profile change that removes the caller's reach, made while the read waits, ends with zero upstream reads.
- **First kill misses a descendant**: a descendant forked during the first group signal survives it; the drain signals again and the stop is confirmed only after it is gone; when it cannot be drained within the bound the stop is unconfirmed.
- **Failed-wake record write fails**: after handshake and before activation the cleanup's record write fails; the launch is never published as usable or dispatchable and does not return to `Ready` during cleanup (the internal managed `Ready` after handshake is allowed), and no redial starts until the stop is confirmed. Same case for a supersession by a config change.
- **Cutoff is terminal**: a request reaching admission after its cutoff while the revision also moved returns the timeout and does not re-enter the gate.
- **Cutoff across `0s`**: a REST request waits on the wake triggered by setting the timeout to `0s` and still gets its cutoff; a request on a server that had sleep off all along keeps today's behaviour.
- **Response cutoff with a short socket deadline**: over a real listener with `http_write_timeout: 5s`, a request admitted with stdin blocked still receives the timeout response.
- **Cutoff after admission**: a request admitted just before its cutoff with the child's stdin blocked counts as in flight; the REST caller receives the timeout response **before** stdin is unblocked, and the activity row then records an unknown outcome. A request reaching admission after the cutoff is refused with nothing written. A default-off REST call keeps today's deadline behaviour.
- **Config wake owner**: a failed first `config_change` wake, then (a) `ConnectAll` after backoff retries through `WakeServer`, (b) a newer redial-worthy commit during backoff gets an immediate `ActionReconnect` wake, (c) before the first wake runs `ConnectAll` does not dial.
- **Default off**: existing golden payloads are unchanged by PR-1, change only by the `sleep` field and the `upstream_servers` tool-schema parameter in PR-2, and by the schema-18 telemetry counters in PR-3 (SC-005).
- **E2E**: `scripts/test-api-e2e.sh` gains one sleep/wake round trip on the stdio fixture.
- **Web UI**: sweep screenshot of a sleeping server (PR-2).

## PR Split

As in the spec's PR table. PR-1 alone is usable: the health field already makes every surface read "Sleeping".

## Complexity Tracking

None.
