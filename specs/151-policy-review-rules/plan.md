# Implementation Plan: Review rules in the policy document

**Branch**: `151-policy-review-rules` | **Date**: 2026-12-20 | **Spec**: [spec.md](spec.md)
**Input**: [spec.md](spec.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/](contracts/)

## Summary

Move the review (quarantine) settings, `quarantine_enabled` and the per-server trust mode with its two legacy flags, into a top-level `review` section of `mcpproxy.policy/v1`, so that they get the revisions, diff, rollback, activity rows and proposal rule of Spec 149. Add per-kind holds. Approval records stay where they are.

The approach is to **overlay, not rewrite**: at the one point where every config commit passes, the old fields of the running config are set from the policy in force. The roughly 30 places that read those fields keep their code. Only two things need new reads: kind holds, at the paths that approve without a person, and explanations.

## Technical Context

**Language/Version**: Go 1.26 (backend), TypeScript 5.9 / Vue 3.5 (Web UI). No Swift change.
**Primary Dependencies**: existing only: `gopkg.in/yaml.v3`, `mark3labs/mcp-go`, BBolt, zap. **No new dependency.**
**Storage**: `policy.yaml` (the section); two `meta` keys; optional fields on existing review records and activity rows; `quarantine_enabled` and `trust_mode` in `mcp_config.json` become a generated mirror.
**Testing**: `go test -race`, a 30-case migration table against the previous release's resolver, a level-monotonicity property test, an automatic-approval inventory test (AST), a door-inventory test, the invalid-file fuzz corpus of Spec 149 extended, a downgrade test against release binaries, `./scripts/test-api-e2e.sh`, vitest, the Playwright Web UI sweep, qapilot scenarios for the new hold reason.
**Target Platform**: macOS, Windows, Linux; personal and server editions.
**Project Type**: Go core + embedded Vue Web UI.
**Performance Goals**: no measurable change: one map lookup per automatic-approval decision, one pass over the servers per config commit.
**Constraints**: no behaviour change for an install that sets no hold (SC-001); fail closed (FR-016 to FR-018); slices 1 and 2 merge as one PR; every PR leaves `main` releasable.
**Scale/Scope**: up to 2,000 server entries; seven kinds.

## Constitution Check

| Principle | Status |
|---|---|
| I. Performance at Scale | ✔ No new work on listing or dispatch paths. |
| II. Actor-Based Concurrency | ✔ The review view is part of the immutable policy snapshot. Writes take the binding-write lock, then the commit lock, the existing order. |
| III. Configuration-Driven Architecture | ⚠ **Deviation**, the same one Spec 149 took and for the same reason: the settings move from `mcp_config.json` to `policy.yaml`. Hot reload and file-as-truth are kept. |
| IV. Security by Default | ✔ This closes a gap: an MCP client can no longer loosen review. Nothing is admitted that is held today (FR-005, FR-018). |
| V. Test-Driven Development | ✔ Each slice lists its first failing tests. |
| VI. Documentation Hygiene | ✔ Docs, OpenAPI, the config schema and generated types are part of the slices. |

Re-checked after design: unchanged.

## Design decisions

- **D1. Overlay at the commit choke point** (R2). `reviewOverlayCommit` sets `QuarantineEnabled` and each server's `TrustMode` in `tx.next` from the policy in force and clears the two legacy flags. Snapshot, stored rows and the legacy bucket all follow, because one commit step writes them.
- **D2. A pure resolver for what the overlay cannot carry** (R3): `policy.Effective` gives, per server and kind, the level (`none`, `scan`, `person`), the mode and the sources. Used for kind holds, labels, explanations and the strict fallback.
- **D3. Kind holds are checked where approval is automatic**, seven kinds, about 14 sites (R3), with an AST inventory test that fails when a new automatic-approval path has no check. Baseline passes count as automatic. A release by a person promotes pending tools as today.
- **D4. "No entry" is carried as an empty `trust_mode`** under a `scan` default, so today's unset behaviour (changes scan-approved, release by a person) needs no new code. An entry always has a `mode` (R1).
- **D5. Migration reads the loaded config** (R4): after the loader's own normalisation, the raw `trust_mode` is exactly what the previous release resolved. It writes the section only when it has content, and records "ran once" in the same transaction.
- **D6. The disk mirror may be stricter than the live overlay** (R5): a `scan` server under any hold is mirrored as `manual`; a top-level hold makes unset servers `manual`. The legacy flags are dropped from mirrored servers.
- **D7. One write entry point, policy first** (R7): `Runtime.MutateReview` goes through the Spec 149 submit path; a door writes the policy, then commits its own change. A commit that carries review fields differing from the overlay has them overwritten, so a missed door cannot change review.
- **D8. Labels compare levels, per server and kind** (R7), including the row for servers added later. The review reasons are added to the Spec 149 classifier's widening reasons, so a mixed change is one change and the MCP proposal rule needs no new branch.
- **D9. Three states of the review view** (R8): `document`, `legacy` (until the migration is recorded, the old fields decide), `strict` (recorded, but no revision can be read: on, `manual`, everything held).
- **D10. A separate explain surface** (R10): `mcpproxy review explain` and `GET /servers/{id}/review/settings`. `policy explain` stays about access.
- **D11. Non-administrators get no new field** (R10). Existing fields keep today's meaning.
- **D12. A one-time notice when settings were moved** (R13).

## Answers to the spec's open questions

| # | Answer |
|---|---|
| 1 | Names in R1. |
| 2 | The release before this feature; tested against v0.77.0 and, if it exists, the latest release with Spec 149 only (R6). |
| 3 | Readers: research R2 and R3. MCP tools that can set a mode: `upstream_servers` (`add`, `update`, `patch`) and the `policy` tool; `code_execution` reaches them with the same gates (R7). |
| 4 | In the existing proposals panel, as a list of changed cells (R11). |
| 5 | A new `review explain` command (R10). |

## Project Structure

### Documentation (this feature)

```text
specs/151-policy-review-rules/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   ├── rest-api.md
│   └── cli-and-mcp.md
├── checklists/requirements.md
├── webui-inventory.md         # slice 5: functions of the pages touched (FR-035)
└── tasks.md                   # /speckit.tasks
```

### Source code

```text
internal/policy/
  document.go        Review, ReviewServer, FeatureReview
  validate.go        section rules (data-model §1); `review` in implementedFeatures from slice 1+2
  canonical.go       canonical form of the section
  schema.go, policy-v1.schema.json
  review.go          NEW: kinds, Level, Effective, EffectiveForNewServer, ReviewOverlay, ReviewMirror
  review_classify.go NEW: ClassifyReview; called from Classify
  diff.go            /review/... changes, Summary.review
  convert.go         ReviewFromConfig (migration)
  visible.go         the section is removed from a scoped caller's view
  testdata/          migration table, invalid review sections, level tables

internal/config/
  policy_mirror.go   ReviewMirrorEdited
  config.go          field docs; no new key

internal/storage/
  policy meta keys; optional fields on review records and activity rows

internal/runtime/
  policy_store.go            Review and ReviewState on the snapshot; ReviewSetting
  policy_review.go           NEW: MutateReview, first-sighting adoption, rename move
  policy_review_overlay.go   NEW: reviewOverlayCommit (called beside policyOverlayCommit), mirror on save
  policy_review_migrate.go   NEW: migration, the "ran once" key, differences report, notice
  policy_legacy.go           patchDocFromConfig learns the review part
  tool_quarantine.go, tool_quarantine_scan_approve.go, tool_approval_review.go,
  tool_title_review.go, skills_quarantine.go, instructions_quarantine.go   hold checks (slice 4)
  review.go                  settings block and decided_by for administrators
  config_load_admission_gate.go   reads the overlaid values; first sighting hook

internal/server/
  server.go                  release gates ask the resolver (new_servers hold)
  prompt_quarantine.go       hold check
  mcp.go                     upstream_servers add / update / patch / rename through MutateReview
  mcp_policy_tool.go         section hidden from scoped callers

internal/httpapi/
  server.go                  add, patch, rename through MutateReview; error mapping
  review_settings.go         NEW routes
  policy.go                  notices

cmd/mcpproxy/
  review_cmd.go              `review settings`, `review explain`
  upstream_cmd.go            `upstream patch --trust-mode`
  doctor_*.go                findings

frontend/src/
  components/TrustModeSelector.vue, components/review/KindHolds.vue (NEW),
  components/policy/PolicyDiffDialog.vue, ProposalsPanel.vue,
  components/policy/MigrationNotice.vue (NEW)
  views/ServerDetail.vue, ReviewScreen.vue, Settings.vue, views/settings/fields.ts
  services/api.ts, types/ (regenerated), utils/trustMode.ts
frontend/tests/unit/review-settings-*.spec.ts

docs/features/policy.md, security-quarantine.md, tool-quarantine.md, docs/configuration.md,
docs/configuration/upstream-servers.md, docs/cli/review-commands.md, docs/cli/policy-commands.md,
docs/api/rest-api.md, docs/features/settings-page.md, docs/schemas/policy-v1.schema.json,
schema/mcp_config.schema.json, oas/ (make swagger)
```

**Structure Decision**: the section, its resolver and its classifier live in `internal/policy`, the leaf package, so they are testable alone and usable by `policy validate` offline. Everything stateful is in `internal/runtime`, beside the Spec 149 files it extends.

## Slices

Five PRs, in order. Slices 1 and 2 of the spec are one PR here, because neither is safe alone.

### PR 1 — Section, resolver, overlay, migration, mirror, fail closed (FR-001 to FR-004, FR-006 to FR-018, FR-028, FR-029; holds are parsed and validated but not yet acted on)

- `internal/policy`: types, validation, canonical form, schema, `review.go`, `ReviewFromConfig`, diff paths.
- Runtime: snapshot fields, `reviewOverlayCommit`, mirror on save, migration with its key, the three states, first-sighting adoption, hand-edit report, health and `doctor`.
- `review` is accepted in `requires` only at the end of this PR, when the overlay and the fallback are in place. Until PR 3 a section with any `hold` is refused by validation with "kind holds are not supported by this build", so no document can state a hold that is not enforced.
- Tests first:
  - migration table, 30 cases × the global switch: for each, the overlaid `EffectiveTrustMode`, `AdmitsOnCleanScan` and `IsQuarantineEnabled` equal those of the loaded config (SC-001);
  - decision equivalence: the existing quarantine, prompt, skill, title and instructions suites pass unchanged with the store in the loop;
  - an install with default settings gets no section and no revision; restart does not migrate again; an existing section wins and differences are reported once;
  - mirror property: for generated sections, the level derived from the mirror by the old resolver is not below `Effective` (FR-012);
  - hand edit of a mirrored field is ignored, reported and rewritten; first sighting adopts once;
  - fuzzed invalid files (≥ 200): no server's level drops below the last accepted revision (SC-002); `strict` state when the key is set and no revision loads; `legacy` state when it is not;
  - stored rows and the meta key carry the overlay after a commit (the three read channels);
  - downgrade: v0.77.0 (and a Spec 149-only release if one exists) on migrated directories, same or stricter for every server and kind, Docker at a dead socket (SC-005).
- Docs: the section in `policy.md`; the four fields marked as generated.

### PR 2 — Write path (FR-019 to FR-027)

- `ClassifyReview` in the classifier; `MutateReview`; every door of research R7 through it; `patchDocFromConfig` review part; MCP add and patch behaviour; rename; the commit guard; `null` to remove an entry; `upstream patch --trust-mode`; `review settings` CLI; REST settings routes.
- Tests first:
  - label table: every (before, after) pair of mode, entry or none, default and review switch, per kind; "added later" row; whole-document replace that drops the section; rename is not labelled;
  - monotonicity property: lowering a mode never raises a level;
  - MCP: with an administrator credential, every looser change through `upstream_servers` (`add`, `update`, `patch`), through `policy`, and nested in `code_execution` ends as a proposal and changes nothing; stricter applies; a mixed document is one proposal; a scoped token is refused with no proposal (SC-003);
  - add over MCP asking for `auto`: quarantined from the mode in force, existing entry honoured;
  - one `policy_change` row per attempt on every door, naming the changed cells (SC-004);
  - door inventory: every handler that accepts `trust_mode`, `auto_approve_tool_changes` or `quarantine_enabled` calls `MutateReview`; a commit carrying a differing review field is overwritten;
  - existing trust-mode tests of REST, MCP, CLI pass unchanged (SC-007); rename collision refused.
- `make swagger`, `go run ./cmd/generate-types`.

### PR 3 — Kind holds (FR-005, FR-005a, FR-031)

- Hold checks at the sites of research R3; hold reason `policy_hold`; validation stops refusing `hold`; the mirror rows for holds become reachable; `doctor` names servers with holds (FR-015a).
- Tests first:
  - the automatic-approval inventory test (AST);
  - per kind: held with a hold, admitted without, on a `scan` server; no effect under `auto` (validation) and `manual`;
  - baseline passes are held; records approved before the hold stay approved, also after rediscovery; a hold removed does not release held items;
  - `scan-auto` release with `new_tools` held leaves tools pending; a person's release promotes them;
  - two reasons recorded when a finding and a hold both apply;
  - the FR-015a list pinned in the downgrade test.
- qapilot: the new reason in the model, one scenario per kind and its mutation.

### PR 4 — Explanation and activity (FR-030, FR-032, FR-033)

- `decided_by` and `policy_revision` on records and review activity rows through every read door (list, detail, export, CSV, SSE, CLI maps, TUI); `review explain`; `GET /servers/{id}/review/settings`.
- Tests first: explanation for a held and an admitted item on CLI and REST; old records say that no revision was recorded; an admission under `auto` says that no scan decided; a scoped caller's payloads are byte-equal to before this feature for the same data.

### PR 5 — Web UI, notice, documentation (FR-034, FR-035)

- `webui-inventory.md` first: every function of the server page's trust card, the review screen and Settings; checked item by item at the end.
- Kind holds on the server page; source and revision link; reset to default; default mode and top-level holds in Settings; diff with label before a looser save; proposals panel cells; the migration notice (R13) with its dismiss route; tray notification text.
- Tests: vitest for the selector, holds, labels and the notice; the Playwright sweep with its report (`docs/development/web-ui-verification.md`); the new sweep spec listed in `docs/development/release-gate.md` and `web-ui-verification.md`.
- Docs: `security-quarantine.md`, `tool-quarantine.md`, `configuration.md`, REST and CLI references, a "moving from trust_mode" section, the downgrade notes.

## Risks

| Risk | Mitigation |
|---|---|
| The overlay changes a decision for an existing install | Equivalence by construction (D4, D5), the 30-case table, and every existing review suite run with the store in the loop. |
| A reader takes the settings from somewhere the commit does not write | The three-channel test in PR 1; the reader inventory in research R2 is the checklist. |
| An older build decides from a stored row written by this build | The downgrade test asserts rows are rewritten from the file at boot; if not, PR 1 writes the mirror values to the rows on shutdown. |
| A Spec 149-only build refuses a document with the section, locking out scoped callers after a downgrade | The section is written only when it has content (R9); documented; recommendation to ship PR 1 in the same release as Spec 149 (R6). |
| A new automatic-approval path ignores holds | The AST inventory test (D3). |
| The level ordering is wrong for some kind (a "stricter" mode admits more) | The monotonicity property test over the real decision functions, per kind, before the classifier is trusted. |
| A door writes review fields without the policy | The commit guard overwrites them and the door-inventory test fails. |
| The policy write succeeds and the door's own commit fails | The document is the truth; the next commit's overlay applies it. For an add, the entry stays for an unconfigured server and is reported as a warning. |

## Complexity Tracking

| Violation | Why Needed | Simpler Alternative Rejected Because |
|-----------|------------|-------------------------------------|
| Constitution III: review settings in `policy.yaml` | The purpose of the spec (D1): one versioned file with history, rollback and the proposal rule. | Keeping the fields in `mcp_config.json` and adding history there: a second versioning system for the same kind of rule, and no fail-closed gate for older builds. |
| Two representations of the same settings (live overlay, disk mirror) | The mirror must be stricter where the old format cannot say "hold"; the running core must use the real mode. | One representation: either the core runs `manual` where the user asked for `scan` with a hold, or an older build runs looser than the document. |

## Found while planning, not done by this plan

- MCP `upstream_servers add` accepts `quarantined: false` and admits a server with no review (`internal/server/mcp.go:6489`). Out of the spec's scope (a server's admitted state); needs its own issue.
- The Spec 149 migration shows no notice in any UI (R13); proposed as its own change.
- macOS tray: the "Skip Quarantine" toggle in the server detail view writes nothing, and the tray reads `quarantine_enabled` from a diagnostics response that does not carry it.
- `tasks.md` (`/speckit.tasks`).
- `CLAUDE.md` "Recent Changes": the agent-context script is not run because it truncates the file; PR 1 adds one line by hand.
