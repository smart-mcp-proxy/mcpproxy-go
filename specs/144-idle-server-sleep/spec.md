# Feature Specification: Idle sleep for stdio servers

**Feature Branch**: `144-idle-server-sleep`
**Created**: 2026-12-01
**Status**: Draft
**Input**: GitHub issue [#2098](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/2098) "Let enabled MCP servers sleep when idle (per-server timers, optional smart mode)". On the reporter's machine 19 of 21 servers are small Python/Node programs that together hold about 2.4 GB of memory while sitting unused for hours. The issue asks for a third state, *sleeping*: the server stays enabled and visible, its process is stopped, the first call wakes it, and it sleeps again after N idle minutes. N is global with a per-server override, `0` means never, default off.

**Scope approved by the owner**: the basic idle timer only. The issue's optional "smart timers" step is out of scope (see [Out of scope](#out-of-scope)).

**Related**: #354 / #363 (`reconnect_on_use`), #608 / #609 (ping liveness, discovery intervals, spec 074), #1013 (reconnect backoff, slow probes), #1910 / #1911 (fewer upstream requests; scale-to-zero remotes), Spec 032 / 117 / 120 (tool-level quarantine, capture-ordered inventories, structural change gate), Spec 105 (tool identity certified per connection generation), Spec 124 (activity attempts, `upstream_event` rows), Spec 125 (skills), Spec 139 (upstream resources), Spec 126 (telemetry schema 17).

Code references are to `origin/main` at `47c747b28`.

---

## What exists today, checked against `main`

The issue says MCPProxy "already has half of the answer". It has less than that. These are the facts this spec is built on.

1. **There is no "stopped but enabled" state.** Connection states are `Disconnected`, `Connecting`, `PendingAuth`, `Authenticating`, `Discovering`, `Ready`, `Error` (`internal/upstream/types/types.go:12-27`). `ShouldAutoReconnect` returns `true` for a plain `Disconnected` client (`types.go:213`).
2. **Several triggers redial every enabled server that is not connected.**
   - The supervisor reconcile runs every 30 s and plans `ActionConnect` for "enabled, not quarantined, not connected" unless backoff says no (`internal/runtime/supervisor/supervisor.go:352`, `:563-583`).
   - `Runtime.backgroundConnections` runs `ConnectAll` every 60 s (`internal/runtime/lifecycle.go:238-282`).
   - `postConfigReload` runs `ConnectAll` after a successful reload from disk (`lifecycle.go:2339-2401`). A config applied through the API emits `config.reloaded` but does not call it (`runtime.go:2484-2515`).
   - `ConnectAll` applies the same backoff gate (`internal/upstream/manager.go:2015`). The 60 s loop decides from raw connected counts, before that gate, and logs "Connected to N/M servers, retrying...".

   An eligible disconnected server is normally retried on the next sweep, so a server stopped by hand comes back, as the issue says.
3. **Other code also reconnects a disconnected server**:
   - security scans, through `EnsureConnected` → `RestartServerCtx`, before export and again on an empty export (`internal/security/scanner/service.go:1597-1632`, `internal/server/server.go:5965`);
   - Docker recovery, through `ForceReconnectAll` (`manager.go:2668-2800`);
   - the OAuth refresh fallback `ForceReconnect`, for any server with OAuth config or stored tokens (`manager.go:3763-3818`);
   - the OAuth completion monitor, which calls `RetryConnection` (a `Disconnect` then `Connect`) for a matching or unbound completion event when the named client is neither connected nor connecting (`manager.go:2527-2561`, `:2879-2898`);
   - a keyring secret change, which restarts every enabled server that references the secret (`NotifySecretsChanged` → `RestartServerCtx`, `runtime.go:1578-1618`, `lifecycle.go:2748-2805`).
4. **`reconnect_on_use` does not cover the default call path.** It lives only in `upstream.Manager.CallTool` (`manager.go:1735`) and `GetPrompt` (`manager_prompts.go:228`). These routes refuse a client that is not connected before they dispatch, and never reach it:
   - `call_tool_read|write|destructive` (`internal/server/mcp.go:3690`). Such a call enters the unpinned manager path only before certification: when the server is absent from the StateView or `liveIdentityRefusal` otherwise stands aside, no epoch is certified (fact 6). If the client then disconnects before the manager's check, `reconnect_on_use` can run (`mcp.go:3693-3734`, `:8955-8978`, `manager.go:1715-1737`). A call that already holds a certified epoch stays pinned: if the connection drops, the manager refuses the moved epoch rather than reconnecting;
   - REST replay `POST /api/v1/tool-calls/{id}/replay` (`internal/server/server.go:4848-4965`).

   The legacy `handleCallTool` (`mcp.go:4148-4372`) still exists but is not registered; the three variants replaced it (`mcp.go:1741-1751`). It is not a live route and this spec does not cover it. `code_execution` dispatches through `managed.Client.CallToolOnEpoch`, which never reconnects (`internal/server/mcp_code_execution.go:1068`). Direct mode (`server__tool`) pins when it samples a connected live client and enters the unpinned manager path otherwise (`internal/server/mcp_routing.go:832-835`, `mcp.go:8832-8839`). Entering that path is not the same as reconnecting: the manager attempts a reconnect only when the client is not connected and not already connecting (`manager.go:1715-1737`). `call_tool_*` enters it only in the pre-certification case above.
5. **Connect-time discovery is asynchronous and lenient.** When `reconnect_on_use` reconnects, `Manager.callTool` dispatches as soon as the client is connected (`manager.go:1744-1790`). The fresh `tools/list` and the quarantine comparison run later, from the supervisor's best-effort connect event (`lifecycle.go:716-737`, `supervisor.go:1724-1733`). That connect-time pass is also lenient on an empty result: it keeps the previous tool set rather than wiping it (`supervisor.go:1341-1358`). Only `RefreshServerTools` commits an authoritative result, empty included (`lifecycle.go:562-576`, `:1394-1432`). The wake path in this spec must not copy any of that.
6. **Tool identity is certified per connection, but not every route pins.** A reconnect bumps the connection epoch (`internal/upstream/managed/client.go:793`, `:893`).
   - `call_tool_*` and `code_execution` admit only a name listed by a completed discovery of the current epoch, and pin the dispatch to it (`mcp.go:8657`, `:8678`, `:8974`). This is conditional: when the server is absent from the StateView, `liveIdentityRefusal` stands aside and both routes fall back to an unpinned dispatch (`mcp.go:8955-8978`, `mcp_code_execution.go:1018-1071`). A request run again after a wake refuses instead of taking either fallback (FR-020).
   - Direct mode checks the annotations and schema captured when its handler was registered, then samples the live epoch separately (`mcp_routing.go:709-771`, `:832-835`).

   Discovery after a connect, from the connect event or from a reconcile that noticed a missed edge (`supervisor.go:834-885`), re-lists tools and re-compares hashes. Whether a changed tool is then blocked depends on the trust mode and on global `quarantine_enabled`:
   - an effective `auto` re-baselines (the legacy per-server `auto_approve_tool_changes` counts only when `trust_mode` is unset; an explicit `manual` wins, `config.go:1455-1468`, `:2341-2359`). It re-baselines a genuine change whatever the global flag: `ApprovedHash` and `CurrentHash` both move, and the record stays `approved` (`tool_quarantine.go:850-859`, `:1824-1841`);
   - with global quarantine off, `manual` and `scan` record a change as `changed` (`CurrentHash` moves, `ApprovedHash` does not), and the gate still lets the call through (`internal/preflight/classify.go:122-142`);
   - `manual` blocks it while quarantine is on;
   - `scan` auto-approves a clean change that is not structural (Spec 120), but only while global quarantine is on (`tool_quarantine.go:915-920`);
   - `auto` approves it.

   (`internal/runtime/tool_quarantine.go:1824-1964`, `internal/server/tool_gate.go:214-289`.) The parity baseline in this spec is "a successfully applied discovery under the same trust mode and the same global quarantine setting".
7. **What a client sees for a disconnected, still-enabled server:**
   - `retrieve_tools` still finds its tools. The search index keeps them; disable, removal, quarantine and same-name replacement purge them (`internal/runtime/commit.go:1121-1168`), and the visibility filter never checks connection state (`internal/server/mcp_visibility.go:206-229`). But the disconnect event clears the StateView's tool list until a later reconcile copies the supervisor's retained set back, uncertified (`supervisor.go:812-831`, `:909-919`, `:1642-1683`). Profile policy reads annotations from the StateView. So a read-only tool can fall to the destructive tier in a profile-filtered search (`mcp.go:2594-2604`, `internal/profile/policy.go:42-53`).
   - Direct mode drops its tools at the next catalog rebuild (`manager.go:1519-1525`).
   - Its prompts stay in downstream `prompts/list` until the next `RefreshPrompts` replaces the registrations, which then skips it (`manager_prompts.go:127`, `mcp_routing.go:2076-2114`, `mcp_direct_scope.go:568-610`). Resources listings and reads require a live client and a current session stamp (`internal/upstream/manager_resources.go:210-221`, `:301-346`; `internal/server/mcp_resources_scope.go:87-168`).
   - Skills are served from the stored approved copy and never reconnect a server (`internal/upstream/manager_skills.go:13-45`). Native `skills/get` and skill-file reads answer from the local catalog (`internal/server/skills_native.go:765-784`, `internal/runtime/skills_agent.go:168`). The only upstream skill reads happen during catalog refresh (`internal/runtime/skills_catalog.go:908`).
8. **Health reads a disconnected server as broken**: level `unhealthy`, summary "Disconnected", action `restart`, status `error`, `usable: false` (`internal/health/calculator.go:442-466`). After a threshold that becomes a `server_error` attention item (`internal/runtime/attention.go:203-218`).
9. **A requested disconnect writes no loss row, because of how it transitions.** The requested reset goes through `Disconnected` with `Requested` set (`types.go:724-770`). `transitionEvent` returns no generic loss event for `Ready → *` with `Requested` (`internal/runtime/upstream_events.go:136-141`); the login classification runs first, so a requested OAuth logout still records `login_required` (`:124-135`, `upstream_events_requested_test.go:44-50`). A plain `TransitionTo` does not set `Requested` (`types.go:320-369`). A new state entered that way would record `connection_lost`, and the next `Ready` would record `connection_restored` (`upstream_events.go:119-160`, `:398-424`).
10. **Process cleanup is best effort and does not report its outcome.**
    - `Disconnect` closes stdin and waits.
    - After a clean MCP close it skips the process-group kill, and on Unix releasing the group is a no-op (`internal/upstream/core/connection_lifecycle.go:419-525`, `process_unix.go:161-167`).
    - For Docker it tries stop, then kill. Docker isolation adds `--rm` (`isolation.go:563`), but an explicit `docker run` command uses the user's own arguments and may leave a stopped container record (`connection_stdio.go:176-212`). "Gone" in this spec therefore means "the owned container is no longer running", not "Docker removed its record". Failures are logged, the launch identity is cleared, and the function returns `nil` (`connection_lifecycle.go:539-563`).
    - A wrapper can exit while a descendant survives, and a failed Docker stop can leave the container alive. The next dial runs the same best-effort cleanup and continues (`managed/client.go:610-643`).
11. **There is no per-server "last used" time.** The managed client counts in-flight tool calls only (`managed/client.go:297-330`).

Prior art (for reference only, nothing is copied):

- **mcp-snooze** stops a server after `--idle` seconds (default 600) with nothing in flight. It answers list calls from an on-disk cache and wakes on any other request. The caller waits, up to a 60 s start timeout.
- **mcp-ondemand** has a per-server `idle` (default 600 s, `0` = keep running) and a global default. It never stops a server while a call runs, and callers that arrive during a start wait for that same start. A server that fails to start is retried after 5 s, 10 s, 20 s and so on, up to 5 minutes. Calls made meanwhile get its last error straight away.
- **mcp-hub** uses one global `IDLE_TIMEOUT_MINUTES` (default 60, `0` = off) plus per-server `keepAlive`. It answers from a saved tool list and has `sleep_server` / `wake_server` meta-tools.
- **Hermes Agent** has per-server `idle_timeout_seconds` for stdio servers only, plus `lazy: true` start from a schema cache.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - An idle stdio server stops and frees its memory (Priority: P1)

I set `idle_sleep_timeout: "15m"` once at the top of my config. Every stdio server that nobody has called for 15 minutes is stopped, but it stays enabled and keeps its place in my server list.

**Why this priority**: this is the point of the feature. It saves the memory of the idle processes.

**Independent Test**: start the core with a stdio fixture server and a 1-minute timeout, make no calls, drive the idle clock and the sleep check explicitly (injected clock), and check after the reservation and confirmation bounds of SC-001 that the fixture's process is gone, the server is still `enabled`, and its health reads "Sleeping".

**Acceptance Scenarios**:

1. **Given** the global timeout is 15 minutes and a stdio server had its last call 15 minutes ago with nothing in flight, **When** the sleep check runs, **Then** the server's process is stopped, its state is `sleeping`, and it stays enabled.
2. **Given** a server is sleeping, **When** 30 s, 60 s or 10 minutes pass, **Then** neither the supervisor, nor `ConnectAll`, nor the health loop, nor a scheduled scan, nor Docker recovery starts it again, and no log or status line says it is being retried.
3. **Given** no timeout is configured anywhere, **When** the core runs for hours, **Then** nothing changes from today: no server sleeps, and no new activity rows or events appear. Two things still change: the always-present `sleep` field in the REST answer (FR-026), which reads `{ "enabled": false, "sleeping": false }`, and the telemetry heartbeat, which moves to schema 18 with `idle_sleep_enabled: false` (FR-032).
4. **Given** the global timeout is 15 minutes and server `big` has `idle_sleep_timeout: "0s"`, **When** `big` is idle for hours, **Then** `big` never sleeps.
5. **Given** the global timeout is off and server `rare` has `idle_sleep_timeout: "5m"`, **When** `rare` is idle for 5 minutes, **Then** only `rare` sleeps.

### User Story 2 - An agent still sees a sleeping server's tools and its first call wakes it (Priority: P1)

My agent searches for a tool on a sleeping server, finds it, and calls it. The call takes a few seconds longer and then returns the normal result. The agent does not need to know the server was asleep.

**Why this priority**: without this, sleeping is just "disabled with extra steps", which the issue explicitly rejects.

**Independent Test**: for each live route (`call_tool_read`, `call_tool_write`, `call_tool_destructive`, direct mode `server__tool`, `code_execution`, REST tools/call and replay), confirm the fixture is asleep, make one call, and check that exactly one new wake happened, the expected upstream call ran, and the result came back.

**Acceptance Scenarios**:

1. **Given** a server is sleeping, **When** an agent calls `retrieve_tools`, `tools/list` (direct mode), `prompts/list` or `resources/list`, **Then** the server's tools, prompts and resources appear as they did before it slept, and the server is not woken.
2. **Given** a server is sleeping, **When** an agent calls one of its tools by any route (`call_tool_*`, direct mode, `code_execution`, REST tools/call and replay), **Then** MCPProxy starts the server, waits until its fresh tool list has been applied to the approvals and published, and then runs the call through the normal checks against the new connection. The agent gets the tool's normal result.
3. **Given** a server is sleeping, **When** an agent calls `prompts/get` for one of its prompts or `resources/read` for one of its resources, **Then** the server is woken the same way before the request is answered.
4. **Given** the agent's request carries a progress token, **When** the wake takes longer than 2 seconds, **Then** the agent receives a progress notification saying the server is starting.

### User Story 3 - A tool that changed while the server slept is still caught (Priority: P1)

A server updates itself (a new package version on `npx -y`) while it sleeps. When it wakes, the changed tool must get exactly the verdict it would get if the server had restarted. Where the trust mode holds changes, that means it is held for review.

**Why this priority**: sleep must not open a gap in rug-pull detection. Waking a server is also a moment when new code can arrive.

**Independent Test**: global quarantine on, trust mode `manual` or `scan`; fixture server with tool `t` approved; sleep it; change the fixture so that `t` gains a new required parameter (a change the Spec 120 structural gate holds in `scan` mode, and `manual` holds any change); call `t`. The call is refused as "changed, needs review", the tool appears as `changed` in the review list, and the upstream `t` never ran.

**Acceptance Scenarios**:

1. **Given** an approved tool that changed while its server slept, **When** a call to that tool wakes the server, **Then** the fresh tool list is applied to the approvals before the call is run again, and the tool gets exactly the verdict an ordinary reconnect would give under the server's trust mode. A change the trust mode holds gets the usual held-tool answer, with zero upstream calls for that tool. Under `auto`, or with global quarantine off, the wake approves or records it exactly as an ordinary reconnect would.
2. **Given** a tool that the server no longer lists after waking, **When** that call wakes the server, **Then** the call is refused as "not offered by the server", as it would be on a connected server.
3. **Given** a new tool appears on wake, **Then** it goes through the same pending or auto-approval path as any newly discovered tool.

### User Story 4 - Sleeping looks calm in every surface (Priority: P1)

In the Web UI, the macOS tray, `mcpproxy upstream list` and the REST API, a sleeping server shows "Sleeping" in a neutral color. It is not red, it is not counted as failing, and it gets no "Restart" call to action and no attention item.

**Independent Test**: sleep a server and check `GET /api/v1/servers`, `mcpproxy upstream list`, the Web UI Servers page and the tray menu.

**Acceptance Scenarios**:

1. **Given** a sleeping server, **When** any surface shows it, **Then** its health is `level: healthy`, `status: sleeping`, `usable: true`, summary "Sleeping — starts on the next call". Sleeping raises no `server_error` attention item, and tool or skill review items that already exist stay.
2. **Given** a sleeping server, **When** I press "Restart" (or run `mcpproxy upstream restart <name>`), **Then** it wakes now, and its idle clock restarts from the moment the wake is published, even if no call follows.
3. **Given** a sleeping server, **When** the Web UI counts online servers, **Then** the sleeping server counts as available, not failing.

### User Story 5 - I can see when servers slept and woke (Priority: P2)

The activity log shows a row when a server goes to sleep, when it wakes and why, and when a wake fails, so I can tell what happened.

**Acceptance Scenarios**:

1. **Given** a server sleeps, **Then** one `upstream_event` row with kind `server_slept` is written, carrying how long it had been idle.
2. **Given** a call wakes a server, **Then** one `upstream_event` row with kind `server_woke` is written, carrying the reason (`call`, `manual`, `config_change`) and how long the wake took. The tool-call row of the call that woke it carries `woke_server: true` and `wake_ms`.
3. **Given** a wake fails, **Then** a `server_wake_failed` row carries the same `MCPX_*` diagnostic code the connection failure would carry today.

### Edge Cases

- **Calls in flight when the timer fires**: a server never sleeps while any request is in flight on it. A long-running tool call (10 minutes) keeps it awake, and the idle clock starts when the call ends.
- **A call arrives while the server is going to sleep**: the call waits until the stop has finished, then wakes the server (one wake, shared). It does not fail, and it does not race the stop. A call that arrives after the woken server is up but before its fresh lists are published also waits.
- **Many calls arrive at once on a sleeping server**: one wake runs. All callers wait for it and then dispatch. A caller whose own deadline passes gets a timeout. The wake carries on for the others.
- **The wake fails** (command missing, crash on start, a missing secret): every waiting caller gets the same plain error. The server moves to the normal `error` state with today's backoff, and health shows the real error. The next call during the backoff window gets that error at once without another start attempt. When backoff allows a retry, the supervisor's existing scheduling decides when, but the retry itself runs through the wake and its barrier (FR-022), never through the ordinary connect.
- **The server crashes while awake**: nothing new. It is an ordinary failure with today's reconnect and backoff, not a sleep.
- **Config change on a sleeping server**: disable, removal and quarantine win. The server stays stopped and takes that state. Otherwise, a change that today would redial it (command, args, env, the per-server `isolation` block and so on) wakes it once, with the supervisor's `ActionReconnect` deciding when and the wake doing the dial (FR-021b), so that its lists are refreshed from the new command. It sleeps again after the timeout. Eligibility is decided on the launch that will actually run, whichever setting changed it: a per-server field, or a global one such as `docker_isolation.enabled` (`PATCH /config/docker-isolation`), which changes no server entry and so is not caught by the per-server redial comparison. Every commit that changes a global launch setting re-resolves each sleeping server's launch. A sleeper whose launch became ineligible gets an explicit replacement: a new client generation built from the changed effective launch (the old client captured the old isolation settings and is never reused), installed before the obligation closes. Superseding a wake in progress hands every process action on the old child to its stop flight: retirement itself never signals or reaps it. The stop flight writes its pending-stop record first. If that write fails, it installs an in-memory fence and then runs the confirmed stop anyway (FR-013's failed-wake branch); no replacement dials until the stop is confirmed. The check covers every open obligation, not only a server already `Sleeping`: a stop still running, a wake in progress (which is superseded before it can activate or release any waiter) and a failed wake. If the new configuration makes the server ineligible (for example Docker isolation turned on), the replacement is resolved before anything is dialed. It may be installed at once, but its first dial waits on the old client's stop flight and honours its outcome: a confirmed stop lets it proceed, an unconfirmed one leaves the fence in force. The sleep obligation then closes without a wake, whatever the old launch's stop result: requests waiting on the obligation get "<server> was reconfigured; retry" without dispatch. The replacement cannot dial until the predecessor's stop is confirmed and its fence cleared; then it connects through today's ordinary config-redial path, with its normal connect budget, cleanup and retry owner. Any other change leaves it sleeping.
- **Timeout changed while a server sleeps**: setting it to `0s` (never) wakes the server. Lowering or raising it takes effect at the next check.
- **Core restart**: every enabled server starts awake, as today. This gives a fresh baseline and a rug-pull check at every start. Idle clocks start at core start.
- **Server disabled while sleeping**: it becomes disabled as today, and its tools are purged as today.
- **Server quarantined while sleeping**: it stays stopped and reads as quarantined. Quarantine takes precedence over sleeping in every surface.
- **Quarantine inspection (exemption)**: a server under an active inspection exemption never sleeps.
- **Sign-in pending, logged out, or in `error`**: not awake, so not asleep either. Sleeping applies only to a server that is `Ready`.
- **Scan requested by a person** (`mcpproxy security scan <server>`, Web UI "Scan", and Web UI "Scan all"): wakes the server. A batch scan carries the person's wake authority into each queued job. Scheduled and automatic scans skip sleeping servers or use the cached tool contracts.
- **Server slow to publish at start**: a server whose first discovery after start is slow or fails cannot sleep. A server sleeps only after its lists for the current connection have been published (FR-011).
- **Upstream notifications** (log messages, `list_changed`, progress) do not keep a server awake. A chatty server would otherwise never sleep.
- **Server edition**: works the same for shared servers. Per-user upstream connections (Spec 129) are out of scope.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration**

- **FR-001**: A global field `idle_sleep_timeout` (duration string, for example `"15m"`) sets the idle time after which eligible servers sleep. Unset or `"0s"` means off. Default: off.
- **FR-002**: A per-server field `idle_sleep_timeout` overrides the global value for that server. Unset means "use the global value". `"0s"` means "never sleep", even when the global value is set. Any positive value turns sleep on for that server, even when the global value is off.
- **FR-003**: A positive value below `1m` is rejected at config validation with a clear message. Negative values are rejected.
- **FR-004**: Both fields hot-reload without a restart. They are available in the config file, the REST add/patch server body and global config, the `upstream_servers` built-in tool schema, the CLI (`mcpproxy upstream patch --idle-sleep-timeout`), the Web UI server settings, and the OpenAPI document.

**Eligibility**

- **FR-005**: Only stdio servers that MCPProxy runs directly as a local process can sleep: servers with a `command` and no `url`, without Docker isolation. Eligibility is decided on the resolved launch, not on the configured mode or the first argument:
  - A server that runs under MCPProxy's Docker isolation (global or per server) is not eligible in this spec. Confirming that a container stopped, and that a launch interrupted by a core crash cannot still create one, needs a container-identity design of its own (a stable name, the daemon's identity, a record written before Docker starts). That is a follow-up. For now, isolation and sleep do not combine, and `mcpproxy doctor` says so.
  - A server whose own command is a container CLI is not eligible, whatever its arguments. The list is kept in one place and starts with `docker`, `podman`, `nerdctl` and `finch` (basename, with or without `.exe`). That covers `docker run`, `docker container run`, `docker --context <ctx> run`, `podman run` and every other form. MCPProxy cannot prove it owns such a container, and killing the local CLI does not stop a remote one (`connection_docker.go:705-717`, `connection_stdio.go:176-219`).
  - MCPProxy cannot see a container started indirectly, by a shell or a script. The docs say such servers must not set the timeout. `mcpproxy doctor` warns when a sleep-enabled server's command or arguments mention one of those CLIs.

  - A host where the confirmed stop (FR-013) can never succeed is not eligible: a Unix platform with no process-group listing, or a Linux host whose `/proc` hides other processes. This is checked at startup.

  The setting is ignored for an ineligible server, and `mcpproxy doctor` says why. Plain HTTP, SSE and streamable-HTTP servers never sleep and ignore the setting. HTTP/SSE servers that MCPProxy launches itself (`url` plus `command`) are out of scope for this spec.
- **FR-006**: A server sleeps only from the `Ready` state. A server that is quarantined, disabled, logged out, waiting for sign-in, connecting, in `error`, or under an inspection exemption never sleeps.

**What counts as activity**

- **FR-007**: The server's idle clock advances only when a request that reached the upstream **ends**, whatever the outcome (an upstream error counts). Those requests are:
  - a tool call, by any route: `call_tool_*`, direct mode, each `code_execution` sub-call (MCP or `POST /api/v1/code/exec`), REST `POST /api/v1/tools/call` and replay;
  - `prompts/get`;
  - `resources/read`.

  A request refused before dispatch (bad arguments, policy, held tool) does not advance it. Today no client-facing skills request reaches the upstream (fact 7), so skills reads neither wake a server nor advance its clock. A future foreground upstream skills route would count.
- **FR-008**: Every such request takes an admission reservation at its front door, before the wake check. The reservation is released on every exit. While any reservation is held, the server does not sleep, so the sleep check cannot miss a request that is about to start.
- **FR-009**: These do **not** count as activity and do not keep a server awake: listing calls answered from the stored lists (`retrieve_tools`, `tools/list`, `prompts/list`, `resources/list`), MCPProxy's own background traffic (discovery sweeps, liveness pings, scans, catalog refreshes), and notifications the server sends. Background work never advances the idle clock. The one exception is FR-011: a discovery already in flight holds off the sleep reservation until it ends, without counting as activity.
- **FR-010**: An active upstream resource subscription (Spec 139 PR-3, when it lands) keeps the server awake until it ends. An MCP task in progress (Spec 138, when it is wired) keeps the server awake until the task ends. Neither feature is wired on `main` today. This spec only reserves the rule.

**Going to sleep**

- **FR-011**: A sleep check runs at least once a minute. An eligible server is put to sleep when three things are true:
  - its lists for the current connection have been published (an authoritative discovery applied, catalogs acknowledged, FR-019.1). For a server with sleep on, the discovery that follows every connect is authoritative: an empty tool list is a valid result, so a prompt-only or resource-only server can sleep;
  - no discovery or inventory application for it is in progress. Discovery takes a reservation that blocks sleep but does not advance the idle clock, and the sleep reservation is taken under the same approval lock as inventory application, so no discovery can write approvals or index entries after the reservation. Sleep has priority once it is due: no new background discovery starts for a server whose sleep is due, so `list_changed` notifications from a chatty server cannot keep it awake. The sleep happens as soon as the discovery in flight ends;
  - its idle time is at least its timeout;
  - it holds no reservation.

  When sleep is turned on by hot reload for a server that is already `Ready`, the runtime schedules one authoritative discovery for it, so that it meets the first condition without a reconnect.

  Idle time is measured from the latest of three moments: the core's start, the last counted request's end (FR-007), and the last wake's publication (any reason).
- **FR-012**: Sleep is reserved before anything is torn down:
  - Under the server's lifecycle lock, the check confirms again that no reservation is held. If one is, the sleep is abandoned for this round.
  - The state then moves from `Ready` to a new state, `Sleeping`, as a *requested* transition, before the process is stopped. It never passes through the retryable `Disconnected` state.
  - Neither the sleep edge nor the wake's `Connecting → Ready` edge produces a `connection_lost` / `connection_restored` row. They produce only the rows of FR-030.
  - Every automatic dial or client replacement checks the state again under the same lock, at the moment it would act. That covers a `ConnectAll` dial, a Docker-recovery replacement, a supervisor `ActionConnect`, and a scan's `EnsureConnected`, even one decided before the sleep. A step that finds `Sleeping` without wake authority (FR-015) stands down. A step that carries authority goes ahead: a person-started scan queued before the sleep does wake the server, and a scheduled one does not.
- **FR-013**: Sleep consumes a confirmed stop. Today's teardown does not report whether the process is gone (fact 10), so the sleep path needs one that does.
  - **Before teardown**: a pending-stop record is written to storage (write-ahead), so a core crash during the stop leaves a fence for the next boot to verify. The write comes before the first action that affects the process. That covers retirement too: removal and replacement retire a client synchronously, cancelling its launch context and signalling its children (`manager_generation.go:315-340`, `dialgate/gate.go:311-342`). While a sleep stop is open, a retirement still refuses new traffic at once, but its cancellation, signals and reaping are handed to the stop, which does them only after the record is written. Any other teardown of the same client while the stop runs (disable, removal, replacement, shutdown) joins this one stop rather than starting a second. Nobody waits for the stop while holding the manager's locks.
  - **Record write fails on a failed or superseded wake's cleanup**: the launch never returns to `Ready` and stays non-dispatchable. The cleanup still runs the confirmed stop, with an in-memory fence: no new launch for that server dials until the stop is confirmed. The abandon-and-return branch below applies only to a sleep.
  - **Record write fails**: the sleep is abandoned before anything is signalled, and the failure is logged with its storage error. If the same client is still current and eligible, the state goes back from `Sleeping` to `Ready` (a requested transition, with a new lifecycle revision), the waiters on the stop are re-run against it, and the next sleep check tries again. If a disable, removal or replacement has already retired that client, its teardown still uses the confirmed stop, with an in-memory fence: no replacement for that server dials until the stop is confirmed. If the core also crashes in that window, nothing durable records the old process. That is today's behaviour for every stdio server: a child's process group does not die with the core (`process_unix.go:21-38`). Sleep does not make it worse, and making children die with the core is a separate follow-up. Waiters are then re-run from the front door against whatever is current.
  - **Confirmed gone**: the process and its process group (Unix) or job object (Windows) are gone. The pending-stop record is cleared. The state stays `Sleeping` and the `server_slept` row is written.
  - **Unknown or failed** (for example a kill that failed, or a group that does not empty): the state becomes the ordinary `error` with the matching diagnostic code. The launch identity is kept with proof of ownership that stays valid through any later signal. For a local process on Unix, the in-process sequence follows the existing launcher (`launcher_unix.go`): the leader's exit is observed without reaping it, so the zombie leader keeps the process-group id pinned; while it is pinned, a SIGKILL to the group is sound and reaches every remaining member; the leader is reaped only after that signal was delivered. Delivering a signal is not confirmation, and neither is the launcher finishing its reap: its drain returns early on a scan error, is skipped where the exit cannot be observed without reaping, and a single `/proc` pass can miss a member. The confirmed-stop variant therefore returns its own result. A stop is **confirmed** only when, with the leader still pinned, a group SIGKILL was delivered and then two complete scans of the group, each after a further group SIGKILL and separated by the poll interval, both find no live member other than the zombie leader. A process cannot fork after it has received SIGKILL, so a member missed by one scan cannot survive both. A scan is **complete** only when it read every entry: on Linux, an entry that vanished during the scan (`ENOENT`/`ESRCH`) is skipped, but any other read error (for example `EACCES`) makes the scan incomplete, and so does a `/proc` that hides other users' processes (`hidepid`, `subset=pid`). A group signal that fails (`EPERM`) also leaves the stop unconfirmed. The launcher's existing scan, which skips every unreadable entry, is not used as proof. Every degraded path (a scan error, no member listing on the platform, an exit that could not be observed without reaping, the fallback reaper, the stop bound passing) returns **unconfirmed**, and the fence stays. Only then is the leader reaped. At boot the rule stays `ESRCH`. An unreaped leader therefore never blocks confirmation by itself. On Windows it keeps the job object handle. A restart of the core keeps the fence as the process-group id, with the leader's pid and start time, and boot verifies it before the first dial. A missing leader or a start-time mismatch is not proof that the group is gone, because descendants can outlive the leader. Only a group probe that reports no process in the group (`kill(-pgid, 0)` → `ESRCH`) clears the fence. A point-in-time scan of `/proc` is not proof, since a member can fork and exit between reads. Where only zombies are left (an orphan under a PID 1 that does not reap), the fence stays. `doctor` reports only what it observed (for example "zombie members seen, no live member observed, group still unconfirmed") and never suggests ending the group by its number; restarting the container or host whose PID 1 holds the zombies clears it. Any other result leaves it "not confirmed", and no real signal is ever sent to a group by number after a restart. On Windows the record clears at boot only if the job was set to kill its processes when the core's handle closed. An unconfirmed fence keeps the server in `error`. `mcpproxy doctor` shows the process-group number as a diagnostic only: after a restart the number is not proof of ownership, so doctor tells a person to identify the processes independently before ending any, and otherwise to restart the affected host or container. The fence re-probes on each manual restart and on the supervisor's retry clock. No new launch for that server, automatic or on demand (manual included), starts until the earlier launch is confirmed gone. An unresolved fence is persisted, so a core restart verifies it before the first dial. An ambiguous result or a probe error counts as "not confirmed", never as "gone", and nothing is signalled by a bare number.
- **FR-014**: Going to sleep keeps the server's last published tools, prompts and resources, and their approval records, exactly as they were. Clients see no change:
  - no `notifications/tools/list_changed` (or the prompts or resources equivalent);
  - no change in tool counts;
  - no change in which servers a caller is told it can reach (upstream-name advertising counts a sleeping server as reachable).

  Status lines that count connected servers ("Connected to N/M servers, retrying...") leave sleeping servers out of both numbers.
- **FR-015**: Nothing in the background starts a sleeping server. That covers the supervisor reconcile, `ConnectAll` (periodic and after reload), the managed health loop, the periodic discovery sweep, skills, prompts and resources refreshes, scheduled and informational scans, network recovery, Docker recovery, and the OAuth refresh fallback. `ShouldAutoReconnect` returns false for `Sleeping`.

  Wake authority is explicit. Only three things carry it: the foreground requests of FR-007, the person-driven actions of FR-023, and a **config wake**. A config wake is the supervisor's `ActionReconnect` for one committed config generation that needs a redial, or that changed the effective timeout to `0s` (FR-021b, plan decision L). Its authority is tied to that generation. It still respects the launch fence, and disable, removal and quarantine win over it. A scan started by a person, single or "Scan all", carries it from its entry point, through any queued job, to every connection attempt it makes. A scheduled scan carries none. Every wake rebuilds the core client with freshly resolved secrets before it dials. Secrets can change in the keyring without the core being told (`mcpproxy secrets set` / `del` write directly, `cmd/mcpproxy/secrets_cmd.go:123`, `:233`), so a rotated or deleted secret is never passed to the new child in its old form. A secret reference that no longer resolves in any field the launch uses (`command`, `args`, `env`, `working_dir`, isolation settings) fails the wake before anything is started, with `MCPX_CONFIG_MISSING_SECRET`. Today only HTTP wire fields fail that way; a stdio field keeps the literal reference (`unresolved_secrets.go:83-92`). The stricter rule applies only to a wake, so startup with the feature off is unchanged. A keyring change that the core *is* told about (`NotifySecretsChanged`) does not restart a sleeping server. The next wake picks the change up.

**Being asleep**

- **FR-016**: A sleeping server counts as live for every listing, count and advertising check that today asks "is this server connected?". Retained resources still pass the persistent skill-history check, which needs no connection: once a handshake has recorded the skills marker, or the marker write failed and is still pending, or the history lookup fails, the server's retained resources are not listed and a read of one is refused without a wake. It does not count as live for a check that needs a transport, such as the scanner's `IsConnected` before `EnsureConnected` (`scanner/service.go:1602-1605`); such a check goes through the wake rules of FR-015:
  - its tools stay in `retrieve_tools` results, in the direct-mode catalog and in counts;
  - its prompts and resources stay in the aggregated listings and stay addressable (exact resources and templates).

  All of these come from the last lists published before it slept, filtered by the **current** config: `expose_prompts: false`, `expose_resources: false`, tool deny lists and profile changes made while it sleeps take effect on the retained lists at once, without a wake. That includes the tool annotations that profile filtering reads and the published resource view with its stamp, which are kept for listings. Retained data is **only** for listing: it never certifies a dispatch (FR-020).
- **FR-017**: A tool on a sleeping server keeps its approval status. Review, approve and block actions work on it as they do on a connected server. An approval or block made while it sleeps updates visibility and the index from the retained definitions, locally. It never dials, and it does not certify a dispatch.

**Waking up**

- **FR-018**: A request from FR-007 that targets a sleeping server wakes it at the **front door**. That is after the request's caller is authenticated and its reach to the server is checked, and before any check that depends on the server's live tool list. The routes:
  - `call_tool_read|write|destructive` and REST `POST /api/v1/tools/call`;
  - direct mode, including `/mcp/s/<server>`;
  - REST replay;
  - `prompts/get` and `resources/read`;
  - `code_execution` sub-calls (single and batch). These wake through a hook in the sandbox's sub-call admission, after its budget and scope checks and before its tool-gate lookup. The hook takes the sub-call's context and can return the FR-022 error through the sandbox's normal error channel.

  Only a name the caller can see in the server's stored listing wakes the server. Any other name gets today's "not found" answer without a wake. The wake does not depend on `reconnect_on_use`. While a server has an open sleep or wake obligation, the manager's `reconnect_on_use` fallbacks never dial and never resume their original dispatch: they send the request back to the front door, which wakes the server and runs the request again (FR-020). An ordinary crash of an awake server keeps today's `reconnect_on_use` behaviour.
- **FR-019**: A wake keeps these invariants:
  1. **Publication barrier.** Waiters are released only after the new connection's results are published:
     - the connected edge is applied;
     - the tool inventory has been applied to the approvals (Spec 032/117/120) through the authoritative path, so an empty list removes the old tools;
     - the StateView is stamped for that client instance and epoch;
     - target-scoped rebuilds of the direct-mode catalog, the prompt registrations and the resource catalog have acknowledged that epoch. "Unchanged", "empty" and "not in use" count as acknowledgements.

     The wake drives these steps itself, under its deadline. It does not wait on `servers.changed` or on the best-effort connect event.
  2. **Ordering.** For a server with sleep on, every producer that publishes server state discards a result captured for an older observation than the one already published. Those producers are the connect-event handler, reconciliation, discovery, the prompt refresh, the resource refresh and the direct rebuild. A connect event for an epoch never clears a stamp already set for that epoch. Connect and disconnect events carry the client instance and lifecycle-state revision they were emitted for. Today an event carries only a name, a time and a `connected` bit, and the consumer applies that bit to whatever client is current (`actor_pool.go:70-82`, `supervisor.go:1545-1571`, `:1677-1683`). An event whose instance or revision is older than the published one is discarded, so a delayed disconnect cannot clear a fresh wake.
  3. **One capture.** The woken server's direct registrations and prompt and resource approvals are built from the same captures that were applied, not from a second listing. For a server with sleep on, any direct publisher, the fleet-wide rebuild included, publishes its tools only from its latest applied capture.
  4. **Revision at send.** The check below applies to tools, prompts and resources alike. A `prompts/get` or `resources/read` that was re-gated on one capture is refused at send if a later capture has moved on the same epoch. Publications are ordered by a per-server key: client instance, lifecycle-state revision (bumped on every state transition, so a sleep reservation and a wake are ordered even without a new epoch), and capture revision. On **every** tool route, the re-run gate records the capture revision it authorized against. The managed client's send admission refuses the call if the published revision has moved since; the request may then be run once more, but only for a typed revision mismatch found before its FR-021a cutoff; a refusal at the cutoff is terminal and takes precedence. That covers `call_tool_*`, direct mode, replay and sandbox sub-calls. What is compared is the applied capture's current contract and derived tier. A match to the *approved* contract is required only where the ordinary gate requires approval, so with global quarantine off a wake gives the same verdict as an ordinary reconnect.

     The capture revision moves before the capture changes anything: it is bumped under the server's publication lock before the first approval write of a new capture. The send check reads it under the same lock as the last step before the request is handed to the upstream transport (its admission as in flight), after the rate and concurrency admission and the core client's preparation. That admission is the linearization point: a request admitted before the revision moves counts as in flight even if the SDK has not yet written it, and one that reaches admission after the move is refused having sent nothing. The route's cutoff (FR-021a) is checked at the same admission: a request that reaches it after the cutoff is refused and nothing is sent. Admission, not the byte write, is the point after which a request is never withdrawn. An admitted request whose write is held up, for example by a child that has stopped reading stdin, may still reach the child after the cutoff. The caller then already has its timeout, the late result is discarded, and the activity row records the call as sent with an unknown outcome. This is the same exposure as any call in flight today. The lock covers only that check and the handoff, never upstream I/O. A request that entered the transport before the revision moved is in flight, like any call in flight during an ordinary rediscovery. A capture that is half applied has therefore already invalidated the authorizations not yet handed off, and no gate certifies against it until it is fully applied.

     A request refused at send for a typed revision mismatch, before its FR-021a cutoff, is run once more from the top, as a mandatory retry; a cutoff refusal is terminal and takes precedence. That retry keeps the rate unit its first attempt was already charged, runs the whole authorization chain again, and takes a concurrency slot again if it released one. If the revision moves a second time before send, the request gets a plain "<server> changed while this call was waiting; retry" error, and nothing is sent.

  Invariants 2–4 apply to a server that has sleep on **or** an open sleep or wake obligation, and to every request certified through a wake until that request finishes. Turning sleep off (`0s`) while a server sleeps therefore does not switch them off for the wake that the change triggers. Default-off behaviour is unchanged (SC-005). Extending the invariants to every server is a separate follow-up.

  Until the barrier is passed, the server reads as waking. Every request that targets it, including one that arrives after the transport is up, joins the wake and waits.
- **FR-020**: After the barrier, each waiting request is run again. This post-wake re-run happens exactly once. The only further run is the one retry of FR-019.4 when the revision moves before send:
  - It goes from the top, through the **current** registration for its name. That registration must name the same `(server, tool|prompt|resource)` the request named, or the answer is "not offered". It never goes through a handler or a gate captured before the wake.
  - The full authorization chain runs again against the new connection: identity, approval, permission tier and the token's permission check (`code_execution`'s `HasPermission` included), profile policy, and argument validation. Profile policy and server scope are resolved fresh for the re-run, never taken from a profile index or compiled policy captured before the wake (`/mcp/p/<slug>`, `code_execution`'s closed-over policy).
  - The dispatch is pinned to the epoch of the certified identity that this re-run used, on every route, REST included. A re-run never takes the unpinned fallbacks of fact 6: if no certified identity exists for the name, it is refused.
  - A tool, prompt or resource that the wake held, changed or removed is answered exactly as an ordinary reconnect would answer it under the server's trust mode, with zero upstream calls when the answer is a refusal.
- **FR-021**: Wakes are single-flight per server. All requests that arrive while a stop or a wake is running wait for the same wake. Each waiting request stops waiting at its own deadline. That includes a request that arrives during a stop: it waits on a cancellable completion signal published before teardown, never on a lock. A stop has five outcomes for it. Before acting on any of them, the waiter checks the current obligation: if a config change to an ineligible launch closed it (FR-021b, User Story edge case), the waiter gets "<server> was reconfigured; retry" whatever the stop's result. Otherwise: its deadline passes (timeout); the stop is confirmed and the request joins the shared wake; the stop is not confirmed, and it gets the `error` answer with the launch fence in place (FR-013); or the stop is abandoned because its record could not be written, and the request is re-run through the front door against whatever is current then (FR-013): the live client if it returned to `Ready`, or the disabled, removed or replaced state if a retirement won. A wake is bounded by the server's existing connect timeout plus a publication bound (plan decision K). A caller that leaves does not cancel the wake for the others. A re-run that finds the server not live (it slept or failed again in between) gets the plain not-connected answer. It does not wake the server a second time.
- **FR-021a**: Refusal at the cutoff is terminal: it is never followed by the FR-019.4 retry, even when the revision also moved. Only a typed revision-mismatch refusal before the cutoff is retried. A route whose response has a fixed deadline does not admit a request to the upstream transport (FR-019.4) once that deadline can no longer be met. Admission, not the byte write, is what must come before the cutoff. The rule applies only to requests under the FR-019 latch: a request that waited on a stop or a wake, or is certified through one. The request's latch wins over the current timeout: a request that waits on the wake triggered by a change to `0s` still gets the cutoff. Every unlatched request, including every request on a server that had sleep off all along, keeps today's deadline behaviour unchanged. When an admitted stdio write is blocked, the route still answers at its cutoff, which leaves the margin before the earliest socket or caller deadline so the response can be written: it stops waiting for the dispatch, answers "timed out", and the dispatch keeps its in-flight reservation and records an unknown outcome when it returns. The route turns its cutoff into a request-context deadline and carries it through the wake, the re-run gate and the managed client's admission queue, up to the transport admission of FR-019.4. If the cutoff passes before that admission, the caller gets "timed out waiting for <server> to start", and nothing is sent. A request admitted before the cutoff is in flight (FR-019.4).

  The cutoff is the earliest of the absolute deadlines actually in force for that request, after route overrides, minus one margin:
  - the route's own deadlines: for ordinary `/api/v1` routes, the request timeout (60 s default) and the socket write deadline (120 s default; `http_write_timeout: 0s` means none). `/api/v1/code/exec` replaces both with its own 630 s ceiling, even when `http_write_timeout` is `0s`, and then derives a handler deadline from the execution budget (`server.go:3373-3378`, `:3398-3436`, `httpapi/code_exec.go:132-146`). The rule uses the handler context's deadline as it stands, not the configured defaults;
  - the caller's own budget: a CLI command sends its remaining budget in a request header, and it can only shorten the cutoff. For `mcpproxy call` that is `--timeout` (30 s default); for `mcpproxy code exec` it is the execution budget plus 30 s (`cmd/mcpproxy/code_cmd.go:227-235`, `:264-276`);
  - for a sandbox sub-call, the sandbox's effective execution deadline: the `timeout_ms` given, or else the configured execution timeout (`mcp_code_execution.go:181-190`, `jsruntime/runtime.go:358-375`).

  The rule covers `POST /api/v1/tools/call` (a tool, or `code_execution`), `POST /api/v1/tool-calls/{id}/replay`, `POST /api/v1/code/exec`, and the CLI commands that call them. With the defaults, a REST tool call is cut off by the 60 s API timeout and a default `mcpproxy call` by its 30 s budget. A `/code/exec` sub-call is not cut off by the ordinary 120 s write deadline.
- **FR-021b**: Pending sleep and wake obligations survive client replacement and later commits. A redial-worthy config commit replaces the client of a `Sleeping` server. The obligation is keyed by the server and carried forward across later commits (a later metadata-only edit does not drop it), and the replacement is installed without dialing. Reconciliation plans the wake from the open obligation itself, not only from a config diff. The supervisor's `ActionReconnect` owns the **first** `config_change` wake for each redial-worthy commit, and that wake skips backoff, as `ActionReconnect` does today. Until it has run, the commit worker, `ConnectAll` and requests do not dial that generation; requests wait on the obligation. Once that wake has failed, the obligation is an ordinary failed wake: it waits for `ShouldAutoReconnect`, and the retry rule of FR-022 applies (any of the supervisor, `ConnectAll`, Docker recovery or a request may retry, always through `WakeServer`). A newer redial-worthy commit that arrives during that backoff gets its own first wake from `ActionReconnect`, again skipping backoff. Disable, removal and quarantine win over all of it.
- **FR-022**: If the wake fails at any step, the connection it opened (if any) is closed: only that flight's own epoch, checked against the client instance. A process the flight started is stopped with the same confirmed teardown and launch fence as a sleep (FR-013), keyed to the flight's own launch even when it never produced an epoch; its pending-stop and unresolved-fence records are persisted like a sleep's. The teardown does not count against the wake bound: the flight writes the fence (or installs the in-memory fence), makes the failed launch non-dispatchable, and releases its waiters with the failure; the confirmed teardown then continues, and no replacement dial starts until it is confirmed.
  - **Error text.** Every waiting request gets a tool error (or MCP error for prompts and resources): `Server '<name>' was asleep and could not be started: <reason>`. For a scoped caller, `<reason>` is the fixed catalog message of the `MCPX_*` code. An administrator may see the detail. A raw child stderr text is never shown to a scoped caller.
  - **State and backoff.** The server moves to the ordinary `error` state with today's retry policy and diagnostic code. The retry ladder is not reset until a wake passes the barrier.
  - **Listings stay.** While the server has an open wake obligation, whether `Sleeping` or in `error` after a failed wake, its retained lists stay published (FR-016). Callers then reach the front door and get the stored failure, instead of finding the names gone. This holds even when the wake fails part-way through publication, including during the final step. While the obligation is open, listing readers (`retrieve_tools`, the direct catalog, `prompts/list`, `resources/list`, `resources/templates/list`) answer for this server from the retained view, not from the live index and catalogs. The switch to the new lists is one atomic step, taken only when the whole barrier has succeeded. That holds for the protocol registrations too, not only the listings: the rebuilds of the direct catalog, the prompt registrations and the resource catalog are staged and acknowledged, but made active only at that switch. Until then the pre-wake registrations stay in place. The SDK cannot swap a registry and its catalog in one step, so for a server with an open obligation each of its names is registered with the SDK as a stable dispatcher that resolves the name against one active generation when called. Requests stay inside the SDK's own handling on every transport (`/mcp` mounts and stdio): the SDK decodes and validates the original request, session and protocol version, registers it as in flight and owns its cancellation, exactly as today; a waiter waits inside that handler. Activation adds the new names first, then switches the active generation in one step, then removes the names the new generation dropped. A wire name shared with another server (a direct-tool collision withholds both owners, and a prompt collision selects one) is resolved for the whole surface, not per server: the generation records each shared name's resolution across every owner, a staged addition never overwrites a peer's entry, and the switch publishes the new resolution for the affected peers in the same step. The dispatcher and the SDK filter for a shared name read that one resolution. A call between the switch and the removal reaches its dispatcher and is answered from the new generation (`not offered` for a dropped name), never "not found" for a name the generation it reads still holds. List reads pin the active generation when they start: the server's entries in the result are replaced from that one immutable generation (not filtered from the SDK's snapshot, and also when the SDK result is empty), so a list never mixes two generations. Staging is silent: no `list_changed` notification is sent while names are added or removed; one is sent after a successful switch, and none for a failed or unchanged activation. If a list reply pinned to an older generation is handed to the transport after that notification, one more `list_changed` follows it, so a client that refetches on the first notification and then receives the older reply is told again. The SDK's call-time filters (tool callability, reach) see a retained name of a server with an open obligation by its retained identity, for visibility only. The tool-level visibility rules stay as they are: a caller gets the stored wake error only if it could see that name in the retained listing under the current config, its token scope, its profile and the tool deny lists (FR-018). Any other caller gets today's answer for a name it cannot see, so a guessed name discloses nothing. The exception only covers the change that the failed capture itself made (a deleted or changed approval, or a dropped live registration). The dispatch is still authorized only by the re-run gate after publication. The rule covers every existing mount that exposes the method today (`/mcp`, `/mcp/all`, `/mcp/code`, `/mcp/call`, `/mcp/p/<slug>`, `/mcp/s/<server>`, stdio) and adds no capability to a mount that does not expose it. A call, `prompts/get` or `resources/read` for a retained name, on any mount that exposes the method, therefore reaches the front door even while the registrations underneath are being replaced, and list reads come from that same generation. Approval decisions from the fresh capture take effect at once and are not rolled back, so a retained name shows the approval status of the current records. Retained names are listing-only and never certify a dispatch (FR-020). One exception: retained resources of a server with skill history are withdrawn at once (FR-016).
  - **No retries during backoff.** Until `ShouldAutoReconnect` would allow a retry, no automatic or request-driven path starts the server again; only the manual doors of FR-023 and the first `config_change` wake of a newer commit (FR-021b) may: not a new request, not `reconnect_on_use`, not the prompts reconnect, and not a scan's `EnsureConnected`. They all go through the wake and get the stored failure at once.

  - **Retry still goes through the barrier.** A server whose wake failed keeps its wake obligation until a wake passes the barrier. When backoff allows a retry, the retry runs through `WakeServer` and its barrier, whoever triggers it (the supervisor, `ConnectAll`, Docker recovery, or a request). An ordinary connect that would publish `Ready` before discovery is never used for it.

  A failed wake is a real failure, and health shows it as one.
- **FR-023**: A person can wake a server on purpose. These doors carry **manual** wake authority:
  - restart: REST `POST /api/v1/servers/{id}/restart`, Web UI, tray, `mcpproxy upstream restart <name>`, and the `upstream_servers` tool's `restart` (single server);
  - bulk restart: `mcpproxy upstream restart --all` → REST `POST /api/v1/servers/restart_all`;
  - the operator's REST `POST /api/v1/servers/reconnect`;
  - tool refreshes: Web UI "Fetch definitions", REST `discover-tools` and `refresh`, and `upstream_servers refresh`;
  - a scan started by a person.

  A manual wake goes through `WakeServer` and its barrier. It ignores the backoff and terminal parking of a failed wake, so an operator who fixed the cause can start the server at once. It still respects the launch fence (FR-013). Background callers of the same helpers, such as the approval reindex fallback, carry no authority.
- **FR-024**: When the waking request carries a progress token and the wake takes more than 2 seconds, MCPProxy sends the client a progress notification saying "Starting <server>…". It repeats every 10 seconds while that request waits. The notifications belong to each waiter. They stop as soon as the waiter leaves the wait for any reason: dispatch, timeout, wake failure, or a refusal from the re-run gate. A joiner that timed out gets no further notifications while the shared wake goes on.

**How sleeping is shown**

- **FR-025**: Health for a sleeping server is `level: healthy`, `admin_state: enabled`, `status: sleeping`, `usable: true`, summary "Sleeping — starts on the next call", and no action. Quarantined and disabled take precedence over sleeping. Only the health `status` vocabulary gains `sleeping`; `level` stays `healthy`, with no new level, and the TypeScript and Swift mirrors are regenerated. Sleeping raises no `server_error` attention item. Existing `tool_review` and skill review items are not suppressed.
- **FR-026**: The REST server object gains a new object, `sleep`. A sleeping server reports `connected: false`, which is true. Every other server's `connected` value is unchanged.
  - When sleep is off for the server: `{ "enabled": false, "sleeping": false }`.
  - When sleep is on: `{ "enabled": true, "timeout": "15m", "sleeping": <bool>, "since": <time, when sleeping>, "last_activity_at": <time> }`.
- **FR-027**: A sleep or a wake emits the usual `servers.changed` event, with reason `server_slept` or `server_woke`, so that the Web UI and the tray update.
- **FR-028**: `mcpproxy upstream list` shows `sleeping` in the status column. `mcpproxy upstream list -o json` carries the `sleep` object.
- **FR-029**: The Web UI shows a neutral "Sleeping" pill with the idle time on the Servers list and on server detail, counts a sleeping server as available, and exposes the per-server timeout in the server settings. The macOS tray shows "Sleeping" in the status line, in a neutral color, with no warning badge.

**Records**

- **FR-030**: The activity log gets three new `upstream_event` kinds:
  - `server_slept`, with metadata `idle_for`.
  - `server_woke`, with metadata `reason` = `call` | `manual` | `config_change` | `retry` (an automatic retry after a failed wake, which also carries the original reason as `first_reason`), plus `wake_ms`.
  - `server_wake_failed`, with metadata `reason` and the `MCPX_*` code of the failure.

  They are not collapsed with each other. They count toward the existing per-server row cap.
- **FR-031**: Every activity row of a request that waited for a wake carries `woke_server: true` and `wake_ms`. That covers the request that started the wake and every joiner, and the existing `tool_call`, `prompt_get` and `resource_read` rows. A request whose wait failed or timed out records `wake_failed: true` on its row when one is written.
- **FR-032**: Telemetry schema 18 adds:
  - the feature flag `idle_sleep_enabled` (true when the global value or any server's value is positive);
  - `idle_sleep_server_count`, the number of eligible servers with sleep on;
  - counters `sleeps`, `wakes`, `wake_failures`;
  - a coarse wake-latency histogram with buckets `<1s`, `1-3s`, `3-10s`, `10-30s` and `>30s`.

  No server names are sent.

### Key Entities

- **Sleep setting**: the effective idle timeout of one server, resolved as per-server, then global, then off.
- **Idle clock**: per server, the time the last counted request ended, plus the count of counted requests in flight. Held in memory only.
- **`Sleeping` state**: a connection state that means "stopped on purpose, still enabled, will start on the next call".
- **Wake**: a single-flight operation per server: connect, discover, apply approvals, then release the waiting requests.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With sleep on and no calls, on a fixture with no discovery held open and a stop that succeeds, every eligible server is reserved for sleep (state `Sleeping`) within its timeout plus 1 minute, counted from the later of its last counted request and the moment its lists were published with no discovery running (FR-011), and its process is confirmed gone within a further 30 s. It stays gone for at least 1 hour (the test checks that no process for it starts in that hour). A discovery in flight delays the reservation (FR-011) and an unconfirmed stop ends in `error` (FR-013); each has its own test.
- **SC-002**: A call to a sleeping stdio fixture (a Go binary that starts in under 1 second and answers instantly) returns its result in under 3 seconds end to end, start-up included, on every dispatch route.
- **SC-003**: 50 concurrent calls to one sleeping server start exactly one process and all return results.
- **SC-004**: A tool changed while its server slept never gets a verdict on wake that differs from an ordinary reconnect, and a held change is never dispatched before it is reviewed: 0 upstream calls to it in the rug-pull test, under `manual`, `scan` and the default trust mode.
- **SC-005**: With no `idle_sleep_timeout` anywhere, every existing behavioural test passes unchanged. Golden REST payloads differ only by the new `sleep` field (from PR-2). The telemetry schema constant and its pinned fixtures move from 17 to 18 (FR-032); their default-off assertions stay.
- **SC-006**: In a 2-hour run with sleep on, there are no reconnect attempts to a sleeping server, no `server_error` attention items for it, and no red state or failure-driven "Restart" call to action for it in any surface. The ordinary Restart command stays available, since it is how a person wakes a server now.

## Out of scope

- **Smart timers.** The issue's second step adjusts timers on its own: busy servers wait longer, quiet ones sleep sooner, and servers used at the same time each day are kept warm. We leave it out because the basic timer has to prove itself first. We need real wake latencies and real sleep/wake counts (FR-030, FR-032) before any automatic rule can be tuned, and an automatic rule that is tuned blind will surprise people. That is the exact risk the reporter names. Automatic rules also make "why did this server sleep or not?" harder to answer, and the activity log and health surface are designed here only for one fixed timeout per server. Once the basic timer has shipped and we have data, a follow-up spec can add simple counters-and-rules on top of the same config fields, with a manual value always winning.
- Sleeping HTTP/SSE servers, including those MCPProxy launches itself. A remote server holds no local process. #1911 removed the dashboard's and tray's live `tools/list` polling; the discovery sweep and liveness probes still reach remotes, and this spec does not change remote probing.
- Starting servers asleep at core start ("lazy start"). This needs a tool list that survives a restart, plus a rule for when it is too old. Every server starts awake, as today.
- Explicit `sleep_server` / `wake_server` verbs, a "Sleep now" button, and memory budgets or LRU stopping.
- Fixing the existing `reconnect_on_use` gap (fact 5: a reconnected call does not wait for discovery). This spec does not use that path. It is listed as a follow-up.

## Assumptions

- A stdio server's tool list on a fresh start reflects its current code. A server whose tools depend on long-lived state it builds up while running loses that state when it sleeps, just as on a crash or a restart. Owners of such servers set `"0s"`.
- Clients tolerate a call that takes a few extra seconds. `npx`/`uvx` servers can take far longer on first start (image pull, package install). The progress notification (FR-024) and the documented guidance ("use `0s` for slow-starting servers") cover this.
- One sleep check per minute is precise enough. The timeout is a lower bound, not an exact time.

## PR Split

| PR | Delivers | FRs |
|----|----------|-----|
| **PR-1** | Config fields with validation, hot reload and the core wiring points. Neutral rendering of the new `sleeping` status in every surface: the Web UI maps (`healthTone.ts`, `ServerDetail.vue`), Swift `HealthStatus` and the tray status line, and the CLI status label "sleeping" with a neutral marker instead of the green check that `level: healthy` gives today (`upstream_cmd.go:818-825`, `:853-869`). `Sleeping` state, idle clock and sleep check. Background-waker exclusions. Stored lists for direct mode, prompts and resources. Single-flight wake with discover → approvals → re-gate on every dispatch route. Health `sleeping` status and its generated TS/Swift constants. `upstream_event` kinds and the wake fields (waker, joiner and failed-wait) on `tool_call`, `prompt_get` and `resource_read` rows. Docs page. | FR-001–FR-003, FR-004 (config file, REST body and hot reload), FR-005–FR-023, FR-025, FR-027, FR-028 (status label), FR-030, FR-031 |
| **PR-2** | Surfaces: REST `sleep` object and OpenAPI, CLI idle-time display and `--idle-sleep-timeout` flag, Web UI pill, counts and settings field, macOS tray and server views, `upstream_servers` tool schema. | FR-004 (CLI flag, Web UI, `upstream_servers` schema, OpenAPI), FR-026, FR-028 (JSON `sleep` object), FR-029 |
| **PR-3** | Progress notifications during a wake. Telemetry schema 18. | FR-024, FR-032 |

PR-1 can ship alone. The feature stays off by default, and with it on, every surface already reads "Sleeping" through the health field. The REST `sleep` object, the idle time display and the settings controls arrive in PR-2.

With the feature off, payloads change as follows. PR-1: none. PR-2: the REST server object gains the `sleep` field. PR-3: the telemetry payload moves to schema 18 with its new counters.

## Commit Message Conventions *(mandatory)*

- Spec: `docs(spec): 144 idle server sleep …`
- Code: `feat(upstream): …`, `fix(upstream): …`, `test(upstream): …`, `docs(upstream): …`
- Commits reference `Related #2098`. Only the PR that finishes the issue carries `closes #2098`.
