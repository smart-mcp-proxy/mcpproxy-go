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
2. **Two loops redial every enabled server that is not connected.** The supervisor reconcile runs every 30 s and plans `ActionConnect` for "enabled, not quarantined, not connected" unless backoff says no (`internal/runtime/supervisor/supervisor.go:352`, `:563-583`). `Runtime.backgroundConnections` runs `ConnectAll` every 60 s and on every config reload with the same gate (`internal/runtime/lifecycle.go:238-282`, `internal/upstream/manager.go:2015`). A server stopped by hand comes back within a minute, as the issue says.
3. **Other code also reconnects a disconnected server**: security scans through `EnsureConnected` (`internal/security/scanner/service.go:1602-1632`), Docker recovery through `ForceReconnectAll` (`manager.go:2668-2800`), and the OAuth refresh fallback `ForceReconnect` (`manager.go:3811-3818`, HTTP only).
4. **`reconnect_on_use` does not cover the default call path.** It lives only in `upstream.Manager.CallTool` (`manager.go:1735`) and `GetPrompt` (`manager_prompts.go:228`). `call_tool_read|write|destructive` and the legacy `call_tool` refuse a client that is not connected before they dispatch (`internal/server/mcp.go:3690`, `:4338`). `code_execution` dispatches through `managed.Client.CallToolOnEpoch`, which never reconnects (`internal/server/mcp_code_execution.go:1068`). Only direct mode (`server__tool`) reaches the reconnect branch (`internal/server/mcp_routing.go:833-835`).
5. **When `reconnect_on_use` does reconnect, the call does not wait for discovery.** `Manager.callTool` dispatches as soon as the client is connected (`manager.go:1744-1790`). The fresh `tools/list` and the quarantine comparison run asynchronously from the supervisor's connect callback (`lifecycle.go:716-737`). The wake path in this spec must not copy that.
6. **Tool identity is certified per connection.** A reconnect bumps the connection epoch (`internal/upstream/managed/client.go:793`, `:893`). A call is admitted only for a name listed by a completed discovery of the current epoch, and is pinned to that epoch (`mcp.go:8657`, `:8678`, `:8974`). Every connect re-lists tools and re-compares hashes, so a changed tool is held as `changed` (`internal/runtime/tool_quarantine.go:1630`, `:1911`).
7. **What a client sees for a disconnected, still-enabled server:**
   - `retrieve_tools` still finds its tools. The search index keeps them; only disable and remove purge them (`internal/runtime/commit.go:1168`), and the visibility filter never checks connection state (`internal/server/mcp_visibility.go:206-229`).
   - Direct mode drops its tools at the next catalog rebuild (`manager.go:1519-1525`).
   - Prompts and resources listings skip it (`manager_prompts.go:127`, `internal/upstream/manager_resources.go:210-221`).
   - Skills are served from the stored approved copy and never reconnect a server (`internal/upstream/manager_skills.go:13-45`).
8. **Health reads a disconnected server as broken**: level `unhealthy`, summary "Disconnected", action `restart`, status `error`, `usable: false` (`internal/health/calculator.go:442-466`). After a threshold that becomes a `server_error` attention item (`internal/runtime/attention.go:203-218`).
9. **A requested disconnect writes no activity row.** `transitionEvent` returns nothing for `Ready → *` with `Requested` (`internal/runtime/upstream_events.go:136-141`).
10. **Process cleanup exists.** `Disconnect` closes stdin, waits, then kills the process group. For Docker it kills the container, which was started with `--rm` (`internal/upstream/core/connection_lifecycle.go:355-540`, `internal/upstream/core/isolation.go:563`).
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

**Independent Test**: start the core with a stdio fixture server and a 1-minute timeout, make no calls, and check after about 1.5 minutes that the fixture's process is gone, the server is still `enabled`, and its health reads "Sleeping".

**Acceptance Scenarios**:

1. **Given** the global timeout is 15 minutes and a stdio server had its last call 15 minutes ago with nothing in flight, **When** the sleep check runs, **Then** the server's process (or container) is stopped, its state is `sleeping`, and it stays enabled.
2. **Given** a server is sleeping, **When** 30 s, 60 s or 10 minutes pass, **Then** neither the supervisor, nor `ConnectAll`, nor the health loop, nor a scheduled scan, nor Docker recovery starts it again.
3. **Given** no timeout is configured anywhere, **When** the core runs for hours, **Then** nothing changes from today: no server sleeps, and no new rows, fields or events appear. The one exception is the always-present `sleep` field in the REST answer (FR-026), which reads `{ "enabled": false, "sleeping": false }`.
4. **Given** the global timeout is 15 minutes and server `big` has `idle_sleep_timeout: "0s"`, **When** `big` is idle for hours, **Then** `big` never sleeps.
5. **Given** the global timeout is off and server `rare` has `idle_sleep_timeout: "5m"`, **When** `rare` is idle for 5 minutes, **Then** only `rare` sleeps.

### User Story 2 - An agent still sees a sleeping server's tools and its first call wakes it (Priority: P1)

My agent searches for a tool on a sleeping server, finds it, and calls it. The call takes a few seconds longer and then returns the normal result. The agent does not need to know the server was asleep.

**Why this priority**: without this, sleeping is just "disabled with extra steps", which the issue explicitly rejects.

**Independent Test**: put a fixture server to sleep, call one of its tools through `call_tool_read`, through direct mode (`server__tool`) and through `code_execution`, and check that each call returns the tool's result and that the server is awake afterwards.

**Acceptance Scenarios**:

1. **Given** a server is sleeping, **When** an agent calls `retrieve_tools`, `tools/list` (direct mode), `prompts/list` or `resources/list`, **Then** the server's tools, prompts and resources appear as they did before it slept, and the server is not woken.
2. **Given** a server is sleeping, **When** an agent calls one of its tools by any route (`call_tool_*`, legacy `call_tool`, direct mode, `code_execution`), **Then** MCPProxy starts the server, waits until its fresh tool list has been applied to the approvals and published, and then runs the call through the normal checks against the new connection. The agent gets the tool's normal result.
3. **Given** a server is sleeping, **When** an agent calls `prompts/get` for one of its prompts or `resources/read` for one of its resources, **Then** the server is woken the same way before the request is answered.
4. **Given** the agent's request carries a progress token, **When** the wake takes longer than 2 seconds, **Then** the agent receives a progress notification saying the server is starting.

### User Story 3 - A tool that changed while the server slept is still caught (Priority: P1)

A server updates itself (a new package version on `npx -y`) while it sleeps. When it wakes, the changed tool must be held for review exactly as if the server had restarted.

**Why this priority**: sleep must not open a gap in rug-pull detection. Waking a server is also a moment when new code can arrive.

**Independent Test**: fixture server with tool `t` approved; sleep it; change the fixture so that `t` gains a new required parameter (a change the structural gate always holds, Spec 120); call `t`. The call is refused as "changed, needs review", the tool appears as `changed` in the review list, and the upstream `t` never ran.

**Acceptance Scenarios**:

1. **Given** an approved tool that changed while its server slept, **When** a call to that tool wakes the server, **Then** the fresh tool list is applied to the approvals before the call is run again, and the tool gets exactly the verdict an ordinary reconnect would give under the server's trust mode. A change the trust mode holds (always the case for a structural change under Spec 120) gets the usual held-tool answer, with zero upstream calls for that tool.
2. **Given** a tool that the server no longer lists after waking, **When** that call wakes the server, **Then** the call is refused as "not offered by the server", as it would be on a connected server.
3. **Given** a new tool appears on wake, **Then** it goes through the same pending or auto-approval path as any newly discovered tool.

### User Story 4 - Sleeping looks calm in every surface (Priority: P1)

In the Web UI, the macOS tray, `mcpproxy upstream list` and the REST API, a sleeping server shows "Sleeping" in a neutral color. It is not red, it is not counted as failing, and it gets no "Restart" call to action and no attention item.

**Independent Test**: sleep a server and check `GET /api/v1/servers`, `mcpproxy upstream list`, the Web UI Servers page and the tray menu.

**Acceptance Scenarios**:

1. **Given** a sleeping server, **When** any surface shows it, **Then** its health is `level: healthy`, `status: sleeping`, `usable: true`, summary "Sleeping — starts on the next call", and no attention item is raised.
2. **Given** a sleeping server, **When** I press "Restart" (or run `mcpproxy upstream restart <name>`), **Then** it wakes now, and its idle timer starts again.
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
- **The wake fails** (command missing, crash on start, Docker down): every waiting caller gets the same plain error. The server moves to the normal `error` state with today's backoff, and health shows the real error. The next call during the backoff window gets that error at once without another start attempt. When backoff allows a retry, the supervisor retries as it does today.
- **The server crashes while awake**: nothing new. It is an ordinary failure with today's reconnect and backoff, not a sleep.
- **Config change on a sleeping server**: disable, removal and quarantine win. The server stays stopped and takes that state. Otherwise, a change that today would redial it (command, args, env, `docker_isolation` and so on) wakes it once through the supervisor's normal reconnect, so that its lists are refreshed from the new command. It sleeps again after the timeout. Any other change leaves it sleeping.
- **Timeout changed while a server sleeps**: setting it to `0s` (never) wakes the server. Lowering or raising it takes effect at the next check.
- **Core restart**: every enabled server starts awake, as today. This gives a fresh baseline and a rug-pull check at every start. Idle clocks start at core start.
- **Server disabled while sleeping**: it becomes disabled as today, and its tools are purged as today.
- **Server quarantined while sleeping**: it stays stopped and reads as quarantined. Quarantine takes precedence over sleeping in every surface.
- **Quarantine inspection (exemption)**: a server under an active inspection exemption never sleeps.
- **Sign-in pending, logged out, or in `error`**: not awake, so not asleep either. Sleeping applies only to a server that is `Ready`.
- **Scan requested by a person** (`mcpproxy security scan <server>`, Web UI "Scan"): wakes the server. Scheduled and automatic scans skip sleeping servers or use the cached tool contracts.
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

- **FR-005**: Only process-backed stdio servers can sleep: servers with a `command` and no `url`, with or without Docker isolation. Plain HTTP, SSE and streamable-HTTP servers never sleep and ignore the setting. HTTP/SSE servers that MCPProxy launches itself (`url` plus `command`) are out of scope for this spec.
- **FR-006**: A server sleeps only from the `Ready` state. A server that is quarantined, disabled, logged out, waiting for sign-in, connecting, in `error`, or under an inspection exemption never sleeps.

**What counts as activity**

- **FR-007**: The server's idle clock resets when one of these requests **ends** on the server, whatever the outcome: a tool call (from any route, including each `code_execution` sub-call), `prompts/get`, `resources/read`, and a native skills read that reaches the upstream.
- **FR-008**: While any such request is in flight on the server, it does not sleep. The in-flight count is taken before the request is admitted, so the sleep check cannot miss a request that is about to start.
- **FR-009**: These do **not** count as activity and do not keep a server awake: listing calls answered from the stored lists (`retrieve_tools`, `tools/list`, `prompts/list`, `resources/list`), MCPProxy's own background traffic (discovery sweeps, liveness pings, scans, catalog refreshes), and notifications the server sends.
- **FR-010**: An active upstream resource subscription (Spec 139 PR-3, when it lands) keeps the server awake until it ends. An MCP task in progress (Spec 138, when it is wired) keeps the server awake until the task ends. Neither feature is wired on `main` today. This spec only reserves the rule.

**Going to sleep**

- **FR-011**: A sleep check runs at least once a minute. An eligible server whose idle time is at least its timeout and that has nothing in flight is put to sleep.
- **FR-012**: Sleep is reserved before anything is torn down:
  - Under the server's lifecycle lock, the check confirms again that nothing is in flight and nothing was admitted since the decision. If something was, the sleep is abandoned for this round.
  - The server's state then moves straight from `Ready` to a new state, `Sleeping`, before the process is stopped. It never passes through the retryable `Disconnected` state.
  - Every automatic dial or client replacement checks the state again under the same lock, at the moment it would act. This covers a `ConnectAll` dial, a Docker-recovery replacement, or a supervisor `ActionConnect` that was decided before the sleep. Such a step finds `Sleeping` and stands down.
- **FR-013**: Sleep consumes a confirmed stop. The process (or container) must be confirmed gone. If the stop cannot be confirmed, the server does not stay `Sleeping`: it moves to the ordinary `error` state with the diagnostic code today's teardown would report (for example a Docker daemon failure while the container is alive), and the recovery code keeps owning it. Examples are a Docker daemon that is down, or a kill that failed.
- **FR-014**: Going to sleep keeps the server's last published tools, prompts and resources, and their approval records, exactly as they were. Clients see no change: no `notifications/tools/list_changed` (or the prompts or resources equivalent), no change in tool counts, and no change in which servers a caller is told it can reach (upstream-name advertising counts a sleeping server as reachable).
- **FR-015**: Nothing in the background starts a sleeping server. That covers the supervisor reconcile, `ConnectAll`, the managed health loop, the periodic discovery sweep, skills, prompts and resources refreshes, scheduled and informational scans, network recovery, Docker recovery, and the OAuth refresh fallback. `ShouldAutoReconnect` returns false for `Sleeping`.

**Being asleep**

- **FR-016**: A sleeping server counts as live for every listing and eligibility check that today asks "is this server connected?". Its tools stay in `retrieve_tools` results, in the direct-mode catalog, and in counts. Its prompts and resources stay in the aggregated listings and stay addressable. All of these come from the last lists published before it slept.
- **FR-017**: A tool on a sleeping server keeps its approval status. Review, approve and block actions work on it as they do on a connected server.

**Waking up**

- **FR-018**: A request from FR-007 that targets a sleeping server wakes it at the **front door**. That is after the request's caller is authenticated and its reach to the server is checked, but before any check that depends on the server's live tool list. Every route does this: `call_tool_read|write|destructive`, legacy `call_tool`, direct mode (including `/mcp/s/<server>`), `code_execution` sub-calls, `prompts/get` and `resources/read`. Only a name the caller can see in the server's stored listing wakes the server. Any other name gets today's "not found" answer without a wake. The wake does not depend on `reconnect_on_use`.
- **FR-019**: A wake is complete only when everything a connect publishes for that server has been published for the new connection:
  1. The tool inventory has been applied to the approvals, through the quarantine check (Spec 032/117/120). The inventory is authoritative, so an empty list from the woken server removes the old tools.
  2. The direct-mode catalog (when direct mode is in use), the prompt registrations, and the resource catalog (when resources are on) are rebuilt for that connection.

  Until then the server reads as waking. Every request that targets it, including one that arrives after the transport is up but before step 2, joins the wake and waits.
- **FR-020**: After the wake completes, each waiting request is run again from the top through the **current** registration for its name. It is never run through a handler or a gate captured before the wake. So identity, approval, permission tier, profile policy and argument checks all run against the new connection. The dispatch is pinned to the new connection on every route, legacy `call_tool` included. A tool, prompt or resource that the wake held, changed or removed is answered exactly as on a connected server, with zero upstream calls for it. For `code_execution`, this means the sandbox's per-call gate is evaluated again for that sub-call.
- **FR-021**: Wakes are single-flight per server. All requests that arrive while a stop or a wake is running wait for the same wake. Each waiting request stops waiting at its own deadline. A wake is bounded by the server's existing connect timeout plus a discovery bound (plan decision K). A caller that leaves does not cancel the wake for the others. A request run again after a wake that finds the server not live (it slept or failed again in between) gets the plain not-connected answer. It does not wake the server a second time.
- **FR-022**: If the wake fails at any step, the connection it opened (if any) is closed. Every waiting request gets a tool error (or MCP error for prompts and resources) that reads: `Server '<name>' was asleep and could not be started: <reason>`. The server moves to the ordinary `error` state with today's backoff, retry and diagnostic code. While that backoff runs, no on-demand path starts the server again: not a new request, not `reconnect_on_use`, and not the prompts reconnect. They all go through the wake and get the stored failure at once. A failed wake is a real failure, and health shows it as one.
- **FR-023**: A person can wake a server on purpose. Restart (REST `POST /api/v1/servers/{id}/restart`, Web UI, tray, `mcpproxy upstream restart`) and a scan started by a person both wake it.
- **FR-024**: When the waking request carries a progress token and the wake takes more than 2 seconds, MCPProxy sends the client a progress notification saying "Starting <server>…". It repeats every 10 seconds until the request is dispatched.

**How sleeping is shown**

- **FR-025**: Health for a sleeping server is `level: healthy`, `admin_state: enabled`, `status: sleeping`, `usable: true`, summary "Sleeping — starts on the next call", and no action. Quarantined and disabled take precedence over sleeping. Sleeping raises no attention item.
- **FR-026**: The REST server object carries `connected: false` and a new object, `sleep`:
  - When sleep is off for the server: `{ "enabled": false, "sleeping": false }`.
  - When sleep is on: `{ "enabled": true, "timeout": "15m", "sleeping": <bool>, "since": <time, when sleeping>, "last_activity_at": <time> }`.
  - `status`/`level` vocabularies gain `sleeping`, and the TypeScript and Swift mirrors are regenerated.
- **FR-027**: A sleep or a wake emits the usual `servers.changed` event, with reason `server_slept` or `server_woke`, so that the Web UI and the tray update.
- **FR-028**: `mcpproxy upstream list` shows `sleeping` in the status column. `mcpproxy upstream list -o json` carries the `sleep` object.
- **FR-029**: The Web UI shows a neutral "Sleeping" pill with the idle time on the Servers list and on server detail, counts a sleeping server as available, and exposes the per-server timeout in the server settings. The macOS tray shows "Sleeping" in the status line, in a neutral color, with no warning badge.

**Records**

- **FR-030**: The activity log gets three new `upstream_event` kinds:
  - `server_slept`, with metadata `idle_for`.
  - `server_woke`, with metadata `reason` = `call` | `manual` | `config_change`, plus `wake_ms`.
  - `server_wake_failed`, with metadata `reason` and the `MCPX_*` code of the failure.

  They are not collapsed with each other. They count toward the existing per-server row cap.
- **FR-031**: The activity row of a request that waited for a wake carries `woke_server: true` and `wake_ms`.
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

- **SC-001**: With sleep on and no calls, every eligible server's process is gone within its timeout plus 1 minute, and stays gone for at least 1 hour (the test checks that no process for it starts in that hour).
- **SC-002**: A call to a sleeping stdio fixture (a Go binary that starts in under 1 second) returns its result in under 3 seconds plus the fixture's own call time, on every dispatch route.
- **SC-003**: 50 concurrent calls to one sleeping server start exactly one process and all return results.
- **SC-004**: A tool changed while its server slept never gets a verdict on wake that differs from an ordinary reconnect, and a held change is never dispatched before it is reviewed: 0 upstream calls to it in the rug-pull test, under `manual`, `scan` and the default trust mode.
- **SC-005**: With no `idle_sleep_timeout` anywhere, every existing test passes unchanged. Golden REST payloads differ only by the new `sleep` field.
- **SC-006**: In a 2-hour run with sleep on, there are no reconnect attempts to a sleeping server, no `server_error` attention items for it, and no red or "Restart" state for it in any surface.

## Out of scope

- **Smart timers.** The issue's second step adjusts timers on its own: busy servers wait longer, quiet ones sleep sooner, and servers used at the same time each day are kept warm. We leave it out because the basic timer has to prove itself first. We need real wake latencies and real sleep/wake counts (FR-030, FR-032) before any automatic rule can be tuned, and an automatic rule that is tuned blind will surprise people. That is the exact risk the reporter names. Automatic rules also make "why did this server sleep or not?" harder to answer, and the activity log and health surface are designed here only for one fixed timeout per server. Once the basic timer has shipped and we have data, a follow-up spec can add simple counters-and-rules on top of the same config fields, with a manual value always winning.
- Sleeping HTTP/SSE servers, including those MCPProxy launches itself. A remote server holds no local process, and #1911 already took MCPProxy's polling off scale-to-zero remotes.
- Starting servers asleep at core start ("lazy start"). This needs a tool list that survives a restart, plus a rule for when it is too old. Every server starts awake, as today.
- Explicit `sleep_server` / `wake_server` verbs, a "Sleep now" button, and memory budgets or LRU stopping.
- Fixing the existing `reconnect_on_use` gap (fact 5: a reconnected call does not wait for discovery). This spec does not use that path. It is listed as a follow-up.

## Assumptions

- A stdio server's tool list on a fresh start reflects its current code. A server whose tools depend on long-lived state it builds up while running loses that state when it sleeps, just as on a crash or a restart. Owners of such servers set `"0s"`.
- Clients tolerate a call that takes a few extra seconds. Docker-isolated servers and `npx`/`uvx` servers can take far longer on first start (image pull, package install). The progress notification (FR-024) and the documented guidance ("use `0s` for slow-starting servers") cover this.
- One sleep check per minute is precise enough. The timeout is a lower bound, not an exact time.

## PR Split

| PR | Delivers | FRs |
|----|----------|-----|
| **PR-1** | Config fields with validation, hot reload and the core wiring points. `Sleeping` state, idle clock and sleep check. Background-waker exclusions. Stored lists for direct mode, prompts and resources. Single-flight wake with discover → approvals → re-gate on every dispatch route. Health `sleeping` status and generated TS/Swift constants. `upstream_event` kinds and tool-call row fields. Docs page. | FR-001–FR-023, FR-025, FR-027, FR-030, FR-031 |
| **PR-2** | Surfaces: REST `sleep` object and OpenAPI, CLI status and `--idle-sleep-timeout` flag, Web UI pill, counts and settings field, macOS tray and server views, `upstream_servers` tool schema. | FR-004 (UI/CLI parts), FR-026, FR-028, FR-029 |
| **PR-3** | Progress notifications during a wake. Telemetry schema 18. | FR-024, FR-032 |

PR-1 can ship alone. The feature stays off by default, and with it on, every surface already reads "Sleeping" through the health field.

## Commit Message Conventions *(mandatory)*

- Spec: `docs(spec): 144 idle server sleep …`
- Code: `feat(upstream): …`, `fix(upstream): …`, `test(upstream): …`, `docs(upstream): …`
- Commits reference `Related #2098`. Only the PR that finishes the issue carries `closes #2098`.
