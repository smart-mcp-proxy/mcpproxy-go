# Implementation Plan: Reviewed Upstream Server Instructions

**Branch**: `claude/spec-instruction-approval-3fbffb` | **Date**: 2026-12-05 | **Spec**: [spec.md](spec.md)

## Summary

Give upstream `initialize` instructions the same review life as a tool: captured at connect, hashed, stored in one per-server record, decided by one function per trust mode (held on change in `manual`; auto-approved on a clean, complete scan in `scan`, with the before-state recorded, as tools are), operator-approved only against a hash, and shown in every review surface. Agents receive only the approved copy, through one accessor. Two PRs: the backend gate (PR-1), then the operator UI (PR-2). PR #2154 rebases on PR-1 and swaps its live read + scan cache for the accessor.

## Technical Context

**Language/Version**: Go 1.26 (backend), TypeScript 5.9 / Vue 3.5 (Web UI), Swift 5.9 (tray, count + link only)
**Storage**: BBolt, new bucket `upstream_instructions`
**Testing**: `go test -race`, `./scripts/test-api-e2e.sh`, vitest, Playwright Web UI sweep, qapilot
**Constraints**: no new dependencies; personal and server editions identical; 8 KiB text cap kept
**Scale**: one record per server (≤ ~10 KiB each)

## Constitution / project rules check

- Security quarantine first: every agent-visible byte is approved text (FR-007). ✔
- Review-bound writes and incarnation binding (Specs 116/117) reused, not re-implemented. ✔
- Administrator-only operator data (activity, REST, SSE) as Spec 125. ✔
- No new dependencies. ✔

## Design decisions

- **D1 — Template is the skills gate.** `decideInstructions` is shaped like `decideSkill`; `ApproveInstructionsReviewedAt` / `SetInstructionsBlockedAt` like `ApproveSkillsReviewedAt` / `SetSkillsBlockedAt` (capture incarnation → scan outside the lock → `WithServerApprovalLockAt` → re-read record → compare expected hash → write record + emit after unlock). New file pair `internal/runtime/instructions_quarantine.go` (rule + invariant) and `internal/runtime/instructions_approval.go` (operator writes); storage in `internal/storage/instructions.go`.
- **D2 — Capture point and phases.** Not tool discovery: `discoverAndIndexToolsForServerOnce` returns early for quarantined and tool-less servers, and an HTTP re-initialize with an unchanged tool list schedules no discovery. Instead, the upstream core client gets an `OnInitialized(result, connGen)` callback, fired after every successful `initialize` (`internal/upstream/core/connection*.go`), and the managed layer forwards it to the runtime as `captureInstructions(server, text, clientIdentity)`, where `clientIdentity` is the managed client instance generation plus the incarnation stamped on that client at creation; a callback from a client that is no longer current, or whose incarnation is not live, is dropped. Ordering uses `capture_epoch` = (boot id, per-process sequence), so a core restart cannot discard a fresh handshake. Phase 1 (under L1): record the text, hash, `connGen` and sequence; decide with scan `unknown`. Phase 2: scan outside L1, then re-decide under L1 only if the record's `capture_epoch` is still the one the scan started from (FR-012). Phase 1 approves nothing new in any mode. An approval therefore always compares against the newest handshake text.
- **D3 — Hash.** `in1-` + SHA-256 over `"mcpproxy/upstream-instructions/v1\x00" + text`. Exact bytes; a trailing newline is a change. `hash_schema_version: 1`.
- **D4 — Approved copy, not live text, is served.** `Runtime.ApprovedInstructions(server)` is the only read for agent surfaces. `upstreamInstructions` / `screenUpstreamInstructions` in `internal/server/mcp_single_server.go` are deleted; `instructionsForCaller` calls the accessor. An AST test fails if any `internal/server` file other than the accessor's caller reads `GetServerInfo().Instructions`.
- **D5 — Served-copy check only for automatic approvals** (FR-011). Stored in `served_check` (never in `scan`), keyed `(approved hash, bundle digest, own-inventory digest, peer-inventory digest)`, and written by every automatic approval from the scan that approved it. It is recomputed by the Spec 087 activation observer and by the own- and peer-inventory change hook (the same one that re-feeds tool scans) for records with `approved_by ∈ {baseline, scan, auto}`. A non-clean or incomplete result withholds the copy, emits `withheld` + `instructions.changed`, raises `instructions_review`, and never changes status. This keeps today's behaviour (a newer bundle withholds a now-flagged text) without revoking an approval. `ScanToolMetadataVerdict` gains a variant that returns the bundle digest of the snapshot it used.
- **D6 — Scan context.** The scanned set is the server's own current tools plus the synthetic instructions entry, so a reference to an own tool is not read as cross-server. Peers are `collectPeerToolMetadata(server)`, the same cross-server context tool scans get. Only findings on the synthetic entry count for the instructions verdict.
- **D7 — Server approval binding.** `securityApproveRequest` gains `expected_instructions_hash`. `ApproveServerReviewedAt` (and the bound `ApproveServerAt`) take it; inside the Spec 117 critical section the instructions record is checked and approved with the tools; mismatch adds `instructions: "changed"` to the 409 `stale` object. No hash → instructions untouched (`operator_review_required` stays set, so a later clean scan in `scan` mode cannot release them), `instructions_pending` in the response. The non-review `unquarantine` paths never approve instructions.
- **D11 — Shared doors stay administrator-only for instructions.** The attention list, `attention.changed`, the review queue and server counts filter `instructions_review` and instruction fields out for scoped callers, alongside the existing skill-review filter. A door-enumeration test covers them (FR-015).
- **D12 — Rename.** The `server_rename.go` move rewrites the record's `incarnation` to the destination's. Operator actions bind to the live server incarnation from the REST payload.
- **D8 — Flood control.** One record per server (latest text wins); attention is per server; `held_changed` rows collapse per server per hour via the existing activity collapse helper used by `upstream_event` (Spec 124). `upstream_instructions: off` per server is the operator's out (Q3).
- **D9 — Default-endpoint cost bound (for PR #2154; decided Q2).** A per-MCP-session set of `(server, approved hash)` already delivered in `retrieve_tools`; `describe_tool` always includes its server's text. Session-less callers (stateless HTTP without `Mcp-Session-Id`) get it every time. (Q2)
- **D10 — Activity.** `ActivityTypeInstructionsChange = "instructions_change"`, added to `IsAdminOnlyActivityType`; text never stored in the row (hashes only).

## Project Structure

```text
internal/storage/instructions.go            # record, bucket, get/put/update, purge+rename hooks
internal/storage/purge.go, server_rename.go # add bucket
internal/runtime/instructions_quarantine.go # decideInstructions, invariant, captureInstructions
internal/runtime/instructions_approval.go   # approve/block/unblock (review-bound)
internal/runtime/instructions_serve.go      # ApprovedInstructions accessor + bundle verdict cache
internal/runtime/attention_contract.go      # AttentionKindInstructionsReview
internal/runtime/events.go                  # EventTypeInstructionsChanged
internal/runtime/lifecycle.go               # capture call (D2)
internal/runtime/<security approve>         # D7 binding
internal/server/mcp_single_server.go        # use accessor, delete live read
internal/httpapi/instructions.go            # REST doors
internal/httpapi/security_scanner.go        # expected_instructions_hash
internal/contracts/terminology.go           # statuses + attention kind
cmd/mcpproxy/upstream_instructions_cmd.go   # CLI
cmd/mcpproxy/review_cmd.go                  # --approve-instructions
internal/qapilot/                           # entity + scenarios
frontend/src/components/server/InstructionsPanel.vue, views/ServerDetail.vue, views/Review.vue, stores/attention.ts, utils/reviewQueue.ts
native/macos/MCPProxy/.../HomeAttentionAction.swift # instructions_review → Web UI path
docs/features/security-quarantine.md ("Server instructions are reviewed"), docs/features/single-server-endpoints.md, docs/api/rest-api.md, docs/cli-management-commands.md, oas/
```

## PR split

### PR-1 — backend gate (closes the security gap on `/mcp/s/<server>`)

1. Storage record + bucket + purge/rename (tests: purge removes, rename moves, exact-name keys).
2. `decideInstructions` table test covering every FR-005 row × trust mode × quarantine flag, plus invariant guard.
3. Capture at connect (D2) with incarnation + instance-generation binding; race test with two captures.
4. Scan with peers (D6); cross-server steering fixture held.
5. `ApprovedInstructions` accessor + bundle verdict cache (D5); `/mcp/s` uses it; AST guard (D4).
6. Operator writes (approve/block/unblock) with 409/422 semantics; server-approval binding (D7).
7. REST doors + `instructions_status` on server payloads + OAS; CLI commands; activity type + SSE + attention kind; terminology contract; qapilot entity + scenarios.
8. Upgrade baseline test (SC-002) and the PR #2154 repro as an e2e (SC-001) on `/mcp/s`.
9. Docs.

Gate: unit + race (both editions), `test-api-e2e.sh`, both golangci-lint runs.

### PR-2 — Web UI + tray

Server Detail Instructions panel with diff (reuse the tool-change diff component), security approval dialog sends `expected_instructions_hash`, Review queue kind, Home attention, tray attention routing; Playwright sweep (`docs/development/web-ui-verification.md`).

Until PR-2 lands, held instructions are reviewable from the CLI and REST; the Web UI shows the attention item linking to the server (generic fallback).

### PR #2154 on top (author: felipecrs)

After PR-1 merges, #2154 rebases: its `server_instructions` map is filled from `ApprovedInstructions` (drop its live read and its per-server scan verdict cache, which FR-011 replaces), and applies the D9 once-per-session bound (decided, Q2). We do not push to #2154; the author is told the accessor name and the bound in the PR thread.

## Risks

- **Clean-scanning steering in `scan` mode is delivered** (decided, Q1): the change is auto-approved like a changed tool. Mitigated by the peer scan (cross-server steering is held), the recorded before-state and diff, and `manual` for servers that need a human in the loop. Docs must say this plainly.
- **Review flood for varying text** in `manual` (D8). Mitigated by approved-copy serving + one item per server + `off`.
- **Old tray / scripts** approving servers without the new field: instructions stay pending (not an error), visible in the response and attention list.
- **Silent loss of guidance** for a server whose first text scans dirty: intended; attention item explains.

## Complexity Tracking

None beyond the skills template; no new lock, no new identity model.
