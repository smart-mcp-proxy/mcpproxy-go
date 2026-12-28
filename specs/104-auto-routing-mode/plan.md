# Implementation Plan: Auto Routing Mode

**Branch**: `104-auto-routing-mode` | **Date**: 2026-12-23 | **Spec**: [spec.md](spec.md)
**Input**: [spec.md](spec.md) (ready for plan 2026-09-07), re-read against `main` at `12071f4c7`

## Summary

`routing_mode: "auto"` measures the three candidate listings a session would
receive on `/mcp`, picks the first that fits `context_budget_tokens`, and
records the arithmetic. It ships in five slices so that each PR can be
reviewed on its own:

| Slice | Content | What an operator can see |
|---|---|---|
| **1 (preview)** | config values, measurement, decision with hysteresis, settlement, decision record, administrator projection on `GET /api/v1/routing` | the verdict for each scope; `/mcp` still serves `retrieve_tools` and the payload says `applied: false` |
| **2 (serving)** | per-session serving of the chosen rung, session bindings, idle expiry, per-recipient notifications, instructions | the feature itself |
| **3 (reporting)** | agent-token projection, `/status`, `doctor` / `status` CLI, historical record | US6 on the CLI and API |
| **4 (UI)** | Web UI switcher and settings, macOS tray | US6 in the UIs |
| **5 (telemetry)** | served mode, aggregate record, schema bump, scanner rule | FR-025..FR-027 |

Slice 1 is a **preview**. The spec says `auto` is not offered to users before
every FR has landed, so the value is accepted but not listed in
`available_modes`, not offered by any UI, and logs a warning at startup.
From slice 2 on the mode is served; it is still not listed in `available_modes`
or offered by any UI until slice 4.

## State of the prerequisites (checked 2026-12-23)

- **Spec 102 (deferred serialization)**: done. `renderDirectTools` renders either form from one catalog.
- **Spec 105 (scope hardening)**: done; every task of the epic is merged. FR-016 may be relied on.
- **Spec 103 (token bench)**: in progress, **does not block**. `auto` needs the cell
  names (`direct_full`, `direct_deferred`, `retrieve_compact`), the frozen corpora and
  the tokenizer, all of which shipped with the harness. What remains (public suites,
  the blog post, heartbeat counters) is publication work. It informs the later decision
  to change the default, which is out of scope here.

## What changed on `main` since the spec was written

See [research.md](research.md) R1. In short: five passages of the spec describe
code that has since moved, and three new surfaces (skills, upstream resources,
the remote ingress) did not exist. None changes a decision; R1 gives the reading
this plan uses.

## Technical Context

**Language/Version**: Go 1.26
**Primary Dependencies**: mcp-go v1.6.0, tiktoken-go, zap (all present; **no new dependency**)
**Storage**: none; decisions and history are in memory and end with the process
**Testing**: `go test -race`; frozen corpora in `specs/083-discovery-profiler/datasets`
**Target Platform**: personal and server editions
**Performance Goals**: SC-004: cached verdict within 50 ms p95, fresh verdict within 500 ms p95 on 527 tools
**Constraints**: a failure to measure must never fail an initialize; counting is about 1.4M tokens/s on an M-series laptop, so it is cached by payload hash

## Constitution Check

| Principle | Status |
|---|---|
| I. Performance at scale | PASS: counts are cached by content; 527 tools take about 200 ms fresh and 35 ms repeated |
| II. Actor-based concurrency | PASS with note: one small mutex guards the decision state, the shape the surface publishers already use; no lock is held while tools are rendered or filtered |
| III. Configuration-driven | PASS: one new key, hot-reloadable |
| IV. Security by default | PASS: candidates run through the production filter chain; records carry counts and one profile slug, never tool or server names; administrators only in slice 1 |
| V. TDD | PASS: each task starts with its failing test |
| VI. Documentation | PASS: `docs/features/routing-modes.md`, `docs/configuration.md`, `docs/api/rest-api.md` |

## Design

```text
internal/autoroute/              pure leaf package (stdlib only)
├── decide.go        rungs, reasons, FR-007 eligibility, Decide
├── tracker.go       per-scope verdict reuse, history expiry, recent list, Snapshot
├── settle.go        15 s admission windows
└── *_test.go
internal/server/
├── auto_routing.go          measurement on the caller's catalog, initialize hook, admission feed
└── auto_routing_test.go
internal/config/             RoutingModeAuto, ContextBudgetTokens, env, validation
internal/runtime/config_hotreload.go    change detection for the budget
internal/httpapi/server.go   `auto_routing` on GET /api/v1/routing (administrators)
```

1. **Trigger.** The `/mcp` handler marks the request context when `auto` is
   served. An after-initialize hook reads the mark, so `/mcp/all`, `/mcp/call`,
   `/mcp/code`, `/mcp/p/<slug>` and `/mcp/s/<server>` never decide.
2. **Measured object.** Each candidate is listed by an internal `MCPServer`
   that carries the same filters as the surface it stands for, through
   `tools/list` itself, so sorting, cache hints and per-tool `_meta` are the
   served ones. The direct candidates are rendered from the published direct
   catalog in both serializations.
3. **Counting.** The result bytes are hashed; a known hash reuses its count.
   The revision is the budget plus the hash of the three payload hashes, the
   encoding and the scope key. There is no invalidation to get wrong.
4. **Decision and history** per FR-007 and FR-008 in `internal/autoroute`.
5. **Settlement** per scope, from the state view and an admission clock fed by
   the existing `servers.changed` / `config.reloaded` listener.

### Narrowings in slice 1, each owned by a later task

| Spec | Slice 1 | Task |
|---|---|---|
| FR-005, FR-009 | verdict recorded, not served | T030 |
| FR-008 history expires 24 h after the last session **ends** | 24 h after the scope's last **initialize** (bindings do not exist yet) | T033 |
| FR-017 session bindings, FR-008 historical record | absent | T033, T041 |
| FR-021 agent-token projection | withheld: scoped callers get no `auto_routing` key | T040 |
| FR-002 `overridden_by_environment` in the API | environment wins and is never persisted; no API marker | T042 |

## Complexity Tracking

None.
