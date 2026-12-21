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
**Constraints**: no behaviour change for an install that sets no hold (SC-001); fail closed (FR-016 to FR-018); the feature is switched on in one PR together with its write protection; every PR leaves `main` releasable.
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
- **D3. Holds are checked where approval is automatic**, seven kinds, about 15 sites (R3), with an AST inventory test that fails when a new automatic-approval path has no check. Baseline passes count as automatic. A release by a person promotes pending tools as today. An item held by policy stays held until a person decides or its definition changes again. The checks ship with the activation, because the `strict` fallback needs them; a user-written `hold` is accepted one PR later.
- **D4. "No entry" is carried as an empty `trust_mode`** under a `scan` default, so today's unset behaviour (changes scan-approved, release by a person) needs no new code. An entry always has a `mode` (R1).
- **D5. Migration reads the loaded config** (R4): after the loader's own normalisation, the raw `trust_mode` is exactly what the previous release resolved. It writes the section only when it has content, and records "ran once" in the same transaction.
- **D6. The disk mirror may be stricter than the live overlay** (R5): a `scan` server under any hold is mirrored as `manual`; a top-level hold makes unset servers `manual`. The legacy flags are dropped from mirrored servers.
- **D7. One write entry point under one lock** (R7): `Runtime.MutateReview` takes the binding-write lock once, runs the door's preflight, records an intent, writes the policy revision, runs the door's own commit, and reverts the revision if that commit fails or, after a stop in between, at the next start. A proposal is created only after the door's commit succeeded. Every door that creates or renames a server goes through it, so name claims are serialised. It works on an install with no policy file. Whole-config doors show and compare the entry view, never the default. Add-time admission on every path, offline CLI included, comes from the mode in force. A commit that carries review fields differing from the overlay has them overwritten, so a missed door cannot change review.
- **D8. Labels compare levels, per server and kind** (R7), on four levels (`none`, `scan`, `person`, `held`), including the row for servers added later. The level of `manual` per kind is a table checked against the real decision functions. The review reasons are added to the Spec 149 classifier's widening reasons, `requires` is compared without `review`, and every revision, the file's included, records the review label and the changed cells.
- **D9. Three states of the review view** (R8), chosen from an owner key (`absent`, `default`, `document`) and the policy state: `legacy` (the old fields decide), `document`, and `strict` (a review revision was accepted once and none can be read now: on, `manual`, everything held). A rollback to a revision older than the feature keeps the current section.
- **D13. Projections read the entry, not the overlaid field** (R2), so a default mode never shows up as a server's own trust mode.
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
  validate.go        section rules (data-model §1); `review` joins implementedFeatures in PR 2
  compile.go         `review` joins decidableFeatures in PR 2 (compile.go:79)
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
  policy_review.go           NEW: MutateReview, AdmissionDefault, ReviewEntryMode, first-sighting adoption, rename move, proposal staleness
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

Five PRs, in order. The spec's slices 1 to 3 are regrouped: a library PR that changes nothing at run time, then one activation PR, because the section must not be accepted before the overlay, the fallback, the labels and the MCP proposal rule all exist.

### PR 1 — Library, nothing read at run time (FR-001 to FR-008 as data; the pure parts of FR-010, FR-012, FR-020)

- `internal/policy`: types, validation, canonical form, schema, `review.go` (levels, `Effective`, overlay and mirror functions), `ReviewChanges` and `ClassifyReview`, `ReviewFromConfig`, diff paths, the section removed from a scoped caller's view.
- `review` is a known feature but not an implemented one: a document that lists it is rejected ("not supported by this build"), as `users` is today. `mcpproxy policy validate` reports the section's own errors offline.
- Tests first: validator table; canonical form; migration table, 30 cases × the global switch, comparing `ReviewOverlay(ReviewFromConfig(cfg))` with `EffectiveTrustMode`, `AdmitsOnCleanScan` and `IsQuarantineEnabled` of the loaded config (SC-001, pure form); mirror property (the level the old resolver derives from the mirror is not below `Effective`, FR-012); label table for every (before, after) pair of mode, entry or none, default, hold and switch, per kind, with the "added later" row; `requires` compared without `review`.

### PR 2 — Activation: overlay, migration, fail closed, write path (FR-009 to FR-029 except user-written holds)

- Runtime: snapshot fields; `reviewOverlayCommit` before the admission gate, on `tx.next` and `tx.desired`; the funnel's commit trigger extended to review; mirror on save; migration with the owner key; the three states; rollback rule; first-sighting adoption; hand-edit report; health and `doctor`.
- `Held(kind)` checks at every automatic-approval site (R3), with the AST inventory test. They are reachable only through the `strict` state in this PR.
- `MutateReview` and every door of R7 on it; `AdmissionDefault` at the eight add-time sites; whole-config doors by difference; projections on `ReviewEntryMode`; MCP add, patch and rename behaviour; proposal staleness; the commit guard; `null` to remove an entry; `upstream patch --trust-mode`; `review settings` CLI; REST settings routes.
- `review` joins `implementedFeatures` and `decidableFeatures` at the end of this PR. A section with any `hold` is still refused ("kind holds are not supported by this build") until PR 3.
- Tests first:
  - decision equivalence: the existing quarantine, prompt, skill, title and instructions suites pass unchanged with the store in the loop, on migrated fixtures;
  - a default install gets no section and no revision, restarts into `document` with the defaults (never `strict`), and its first Settings change creates revision 1; a document with only a `review` section changes no access decision of unbound or anonymous callers;
  - an existing section wins and differences are reported once; restart does not migrate again;
  - a hand edit of `policy.yaml` from `auto` to `manual` reaches the stored row and the meta key before the next discovery pass (the three read channels);
  - hand edit of a mirrored field is ignored, reported and rewritten; first sighting adopts once;
  - fuzzed invalid files (≥ 200): no level drops below the last accepted revision (SC-002); each row of the state table; in `strict`, first-seen instructions, tools and prompts are held; rollback to a pre-feature revision keeps the section;
  - behaviour test of the level table per kind (first-seen and changed content under each setting), which fixes `manualLevel` and proves the order;
  - MCP with an administrator credential: every looser change through `upstream_servers` (`add`, `update`, `patch`), through `policy` (document and rule operations), and nested in `code_execution` ends as a proposal and changes nothing; stricter applies, including the first entry ever (which adds the feature); `scan` + hold → `manual` cannot be tested yet (PR 3); a mixed document is one proposal; a scoped token is refused with one `policy_change` row and no proposal (SC-003);
  - add: duplicate name refused with the policy untouched; add over MCP asking for `auto` is quarantined from the mode in force and its proposal exists only after the add succeeded and is not stale; a failed add leaves no proposal; registry add onto a name with an `auto` entry is admitted; two concurrent adds of one name: one wins, the loser changes nothing; a failed server commit reverts the revision; offline `upstream add` under `default_mode: auto` is not quarantined, and is quarantined when the policy file is invalid;
  - crash injection at each step between the revision and the end of the server commit, for add, patch and rename: after restart the entry is under the name the server runs with (add not on disk → section restored; rename on disk → kept; patch → kept), and the intent is gone; a config-file reload that adds the same name at any point after the door took the lock is deferred; a reload paused just before it publishes, with a door add of the same name arriving then: exactly one of them gets the name and the loser changes nothing; a stop right after a rename's reservation onto an occupied name: restart clears the intent and replays nothing; a stop after the config file has the new name and before the storage step: approvals and credentials are moved at restart, none purged; offline `upstream add --trust-mode manual` for a name with an `auto` entry is not quarantined and reports that the entry wins;
  - MCP add asking for a looser mode with the proposal queue full is refused before the server is created; offline `upstream add --trust-mode auto` is not quarantined; `PATCH /config` of an unrelated key under `default_mode: manual` merges onto the entry view and creates no entry;
  - rename: entry moved; occupied name or different entry refused with nothing written;
  - turning review off over MCP is a proposal also when every server is `auto`; removing an explicit `scan` + `hold: [new_servers]` entry under a `scan` default is not looser (PR 3 for the hold form);
  - `GET /config` under `default_mode: manual` shows no `trust_mode` for a server without an entry; a proposal that loosens the default lists the servers that inherit it;
  - `PATCH /config` of an unrelated key under `default_mode: manual` creates no entries; a raw-editor round trip keeps a pending restart-gated change;
  - a proposal goes stale when its server is removed;
  - a scoped caller's `upstream_servers list` and `GET /servers` under `default_mode: auto` show no `trust_mode` for a server without an entry; projection inventory test;
  - one `policy_change` row per attempt on every door, with the changed cells and the review label, for a file edit of `default_mode` too (SC-004);
  - door inventory test; existing trust-mode tests of REST, MCP and CLI pass unchanged (SC-007);
  - downgrade: v0.77.0 (and a Spec 149-only release if one exists) on migrated directories, same or stricter for every server and kind, Docker at a dead socket, no decision taken from a row this build wrote (SC-005).
- `make swagger`, `go run ./cmd/generate-types`. Docs: the section in `policy.md`; the four fields marked as generated; the downgrade note.

### PR 3 — Kind holds (FR-005, FR-005a, FR-006, FR-031)

- Validation accepts `hold`; hold reason `policy_hold` and the `held_for_person` flag; the mirror rows for holds become reachable; `doctor` names servers with holds (FR-015a).
- Tests first:
  - per kind: held with a hold, admitted without, on a `scan` server; error under `auto`; no effect under `manual`;
  - baseline passes are held; records approved before the hold stay approved, also after rediscovery;
  - a hold removed does not release what it held, also on identical rediscovery; a further definition change is decided under the settings then in force;
  - `scan-auto` release with `new_tools` held leaves tools pending; a person's release promotes them;
  - two reasons recorded when a finding and a hold both apply;
  - `scan` + `hold: [new_tools]` → `manual` over MCP is a proposal;
  - the FR-015a list pinned in the downgrade test.
- qapilot: the new reason in the model, one scenario per kind and its mutation.

### PR 4 — Explanation and activity (FR-030, FR-032, FR-033)

- `decided_by` and `policy_revision` on the records of every kind and on the server admission record, and on review activity rows through every read door (list, detail, export, CSV, SSE, CLI maps, TUI); `review explain`; `GET /servers/{id}/review/settings`.
- Tests first: explanation for a held and an admitted item of each kind and for a server admitted by `scan-auto` under an earlier revision, on CLI and REST; old records say that no revision was recorded; an admission under `auto` says that no scan decided and a prompt baseline says `baseline`; a scoped caller's payloads are byte-equal to before this feature for the same data.

### PR 5 — Web UI, notice, documentation (FR-034, FR-035)

- `webui-inventory.md` first: every function of the server page's trust card, the review screen and Settings; checked item by item at the end.
- Kind holds on the server page; source and revision link; reset to default; default mode and top-level holds in Settings; diff with label before a looser save; a note that the first change makes older builds refuse the policy file (R9); proposals panel cells; the migration notice (R13) with its dismiss route; tray notification text.
- Tests: vitest for the selector, holds, labels and the notice; the Playwright sweep with its report (`docs/development/web-ui-verification.md`); the new sweep spec listed in `docs/development/release-gate.md` and `web-ui-verification.md`.
- Docs: `security-quarantine.md`, `tool-quarantine.md`, `configuration.md`, REST and CLI references, a "moving from trust_mode" section, the downgrade notes.

## Risks

| Risk | Mitigation |
|---|---|
| The overlay changes a decision for an existing install | Equivalence by construction (D4, D5), the 30-case table, and every existing review suite run with the store in the loop. |
| A reader takes the settings from somewhere the commit does not write | The three-channel test in PR 2; the reader inventory in research R2 is the checklist. |
| An older build decides from a stored row written by this build | The downgrade test asserts rows are rewritten from the file at boot; if not, PR 2 writes the mirror values to the rows on shutdown. |
| A Spec 149-only build refuses a document with the section, locking out scoped callers after a downgrade | The section is written only when it has content (R9); documented; recommendation to ship PR 2 in the same release as Spec 149 (R6). |
| A new automatic-approval path ignores holds | The AST inventory test (D3). |
| The level ordering is wrong for some kind (a "stricter" mode admits more) | The behaviour test of the level table over the real decision functions, per kind, in PR 2. |
| A door writes review fields without the policy | The commit guard overwrites them and the door-inventory test fails. |
| The policy write succeeds and the door's own commit fails | Preflight under the lock removes the common cases (duplicate add, occupied rename target); a compensating revision restores the section otherwise (R7). |
| A document with only a `review` section changes access for unbound callers | Tested first in PR 2; if it does, PR 2 stops and the maintainer decides. |
| PR 2 is large | It is the smallest set that is safe to switch on; PR 1 takes out everything that is pure. |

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
- `CLAUDE.md` "Recent Changes": the agent-context script is not run because it truncates the file; PR 2 adds one line by hand.
