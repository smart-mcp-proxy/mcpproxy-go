# Research: Review rules in the policy document

Decisions for the plan. Each answers one unknown of the spec or of the code. File and line references are to `main` at `9c746a419`.

## R1. Field names, feature name, kind names (open question 1)

**Decision.**

- Feature in `requires`: `review`.
- Section: `review: {enabled, default_mode, hold, servers}`; a server entry is `{mode, hold}`. Names as in the spec's illustration.
- Modes: `auto`, `scan`, `manual` (the existing `config.TrustMode` values).
- Kinds: `new_servers`, `new_tools`, `changed_tools`, `prompts`, `skills`, `tool_titles`, `server_instructions`.
- `enabled` and `default_mode` are optional; absent means `true` and `scan`.
- An entry needs a `mode`. `{hold: [...]}` without a mode is a validation error: an entry is always explicit, so "no entry" and "entry" never blur (spec, "No entry is not the same as an entry with `scan`").

**Rationale.** The kind names follow the words the docs and the review screen already use. A mandatory `mode` keeps the unset-versus-explicit rule checkable by reading one line.

**Rejected.** `trust:` as the section name (the spec and the UI say "review"); a per-kind mode map (`changed_tools: manual`), which is more expressive than D6 allows and makes the mirror harder.

## R2. How the readers get the settings (FR-009, FR-029)

**Finding.** The four old fields are read for a decision at about 30 call sites through three channels:

1. the config snapshot (`cfg.Servers`, `cfg.QuarantineEnabled`): skills, prompts, the listing and dispatch gates, add-time admission;
2. the stored server row and the `quarantine_enabled` meta key in BBolt, authoritative once a commit ran (`resolveToolQuarantineGate` `internal/runtime/tool_quarantine.go:827`, `instructionsPolicyHeld` `instructions_capture.go:243`);
3. the legacy upstream bucket (`findServerConfig` `internal/server/server.go:1406`, `tool_gate.go:191`, `mcp_direct_callability.go:375`).

All three are filled by one step: `Runtime.Commit` writes `tx.next` to the snapshot and to storage (`commit.go:789`, `938`).

**Decision. Overlay, do not rewrite** (the same choice as Spec 149 D1). At the commit choke point, the four fields of `tx.next` are set from the policy in force, exactly as `policyOverlayCommit` sets `profiles` today (`policy_reconcile.go:174`). Every existing reader keeps its code and reads document-derived values through the channel it already uses. Equivalence after migration holds by construction: the overlay of a migrated document reproduces the values the previous release resolved.

The live overlay for a server:

| Document | `TrustMode` in memory and storage | `AutoApproveToolChanges`, `SkipQuarantine` |
|---|---|---|
| entry with mode *m* | *m* | cleared |
| no entry, default `scan` | empty | cleared |
| no entry, default `manual` | `manual` | cleared |
| no entry, default `auto` | `auto` | cleared |

and `QuarantineEnabled = review.enabled`. The empty value under a `scan` default keeps today's "unset" behaviour: changes are scan-approved, the server's release waits for a person (`AdmitsOnCleanScan` reads the raw field, `config.go:2406`).

Clearing the two legacy flags is exact: `EffectiveTrustMode` (`config.go:2422`) consults them only when `trust_mode` is empty, and the overlay leaves it empty only where the document says "no entry under a `scan` default", where the flags must not apply.

**What the overlay cannot carry**: kind holds, the source of a mode, and the strict fallback of FR-017. Those come from a small resolver (R3), used only where a hold changes a decision and where a setting is explained.

**Rejected.** Replacing every reader with a resolver call: about 30 edits across three channels, each one a chance to change today's behaviour, for no gain where no hold applies. An AST test would still be needed to prove none was missed.

## R3. The resolver and where kind holds act (FR-005, FR-005a, FR-031)

**Decision.** `internal/policy/review.go` (pure): `Effective(doc, server) EffectiveSetting` with, per kind, the level `person`, `scan` or `none`, the mode, the source of the mode (`entry` or `default`) and the source of each hold (`entry`, `top`, none). `PolicySnapshot` carries the compiled review view; `Runtime.ReviewSetting(server)` returns it.

A hold is checked at every path that approves without a person. The inventory:

| Kind | Path | Site |
|---|---|---|
| `new_servers` | automatic release after a clean scan | `internal/server/server.go:1214`, `1342`; re-check under the commit lock `internal/runtime/tool_approval_review.go:286` |
| `new_tools` | scan approval of a new tool; baseline pass; never-baselined records; promotion of pending tools when a server is released **by `scan-auto`** | `tool_quarantine.go:1169`, `1311`, `1435`, `2425`; `tool_approval_review.go:395` |
| `changed_tools` | scan approval of a changed tool | `tool_quarantine.go:1615`, `1900`; `tool_quarantine_scan_approve.go:35` |
| `prompts` | baseline pass and scan approval | `internal/server/prompt_quarantine.go:259`, `277` |
| `skills` | scan approval of a new skill | `internal/runtime/skills_quarantine.go:61` |
| `tool_titles` | adoption of a clean title | `internal/runtime/tool_title_review.go:408` |
| `server_instructions` | first-seen baseline and scan approval | `internal/runtime/instructions_quarantine.go:135`, `140` |

Rules:

- A hold only acts when review is on and the server's mode is `scan` (FR-006).
- A hold stops baseline passes too (first tools, first prompts, first instructions of a trusted server): they are "paths that approve automatically" (FR-005). Records already approved are not touched (FR-027).
- When a person releases a server, its pending tools are promoted as today. Only the `scan-auto` release respects a `new_tools` hold (US5 scenario 6).
- A held item records the reason `policy_hold` with the kind, next to any other reason (US5 scenario 3).

An AST inventory test lists every function that writes an approval with an automatic approver (`scan-auto`, `scan`, `baseline`, `auto`, `system:server-approval-baseline`) and fails when one is added without a hold check.

## R4. Migration (FR-010, FR-011)

**Finding.** `normalizeServerQuarantineFlags` (`config.go:1497`) already folds the legacy flags into `trust_mode` on every load when it is empty: `skip_quarantine` sets `auto_approve_tool_changes: true`, which sets `auto`; `false` sets `manual`. It never produces `scan`. So after load, the raw `trust_mode` alone states what the previous release resolved, and an empty one means "unset".

**Decision.** The migration runs on the loaded config:

- `review.enabled = cfg.IsQuarantineEnabled()`; omitted when true.
- A server with an empty `trust_mode` after load: no entry. Any other server: an entry with that mode. An invalid value was already rewritten to `manual` by `NormalizeTrustModes`.
- `default_mode` is not written (it is `scan`).
- The section is written only when it has content (review off, or at least one entry). Otherwise the document is unchanged and does not list `review` in `requires`. See R9 for why.
- It runs through the Spec 149 funnel as one revision with source `migration`, after the profile migration when both run on the same start. The config backup of Spec 149 is taken once per start that migrates anything.
- "Ran once" is the `meta` key `policy_review_migrated`, set in the same BBolt transaction as the revision. An install whose settings are all default sets the key and writes no revision.
- A document that already has a `review` section at that moment: the key is set, nothing is taken from the old fields, and each server whose loaded `trust_mode` differs from the document's effective setting is named once in the log, in `doctor` and in the `policy_change` row of that start.

SC-001's table: `trust_mode` (unset, auto, scan, manual, invalid) × `auto_approve_tool_changes` (unset, true, false) × `skip_quarantine` (false, true) = 30 cases, × `quarantine_enabled` (unset, true, false) for the global rows.

## R5. The disk mirror (FR-012, FR-013, FR-015, FR-015a)

**Decision.** The config file on disk gets the *mirror*, which may be stricter than the live overlay:

| Document | `trust_mode` on disk |
|---|---|
| entry `auto` | `auto` |
| entry `manual` | `manual` |
| entry `scan`, no hold applies to the server | `scan` |
| entry `scan`, any hold applies (its own or the top-level list) | `manual` |
| no entry, default `scan`, no top-level hold | absent |
| no entry, default `scan`, a top-level hold | `manual` |
| no entry, default `manual` | `manual` |
| no entry, default `auto` | `auto` |

`quarantine_enabled` mirrors `review.enabled`. `auto_approve_tool_changes` and `skip_quarantine` are removed from mirrored servers: an older build reads them only when `trust_mode` is empty, and the mirror leaves it empty only where they must not apply. This is the one place the spec's "four fields are kept as a mirror" is narrowed: two are kept, two are dropped because keeping them could only loosen.

`PolicyMirror` (the marker block, `config.go:294`) gains nothing: the existing revision and hash already cover the section.

**Hand edits** (FR-013). On a config reload or boot, the review fields of every server already in storage are compared with the mirror. A difference is ignored, logged, reported as health `mirror_edited` and rewritten, the same path as a hand-edited profile. `quarantine_enabled` likewise.

**First sighting** (FR-014). A server that is in the file and not in storage, with a `trust_mode` and no entry in the document, gets an entry with that mode in one revision by actor `file`. This is the one case where the file adds to the document. The hand-edit admission gate (`config_load_admission_gate.go:146`) then runs on the overlaid value as today.

**Storage rows.** The stored rows hold the live overlay, not the mirror. An older build re-commits the file at boot (`gateInitialConfig`), which rewrites the rows from the file. The downgrade test asserts that no decision of the older build is taken from a row written by the newer one.

**FR-015a list** (kind-hold cases where the older build is looser than the document even with the mirror at `manual`), to be pinned by the downgrade test:

1. First server instructions of an admitted server are taken as the baseline under `manual` (`instructions_quarantine.go:135`).
2. First tools of a trusted server with no baseline are approved as the baseline.
3. First prompts of a server without a baseline: none, the older build holds them under `manual` (`baselinePass = mode != manual`).
4. Pending tools are promoted when a person releases the server (same in both builds; listed so the test states it).

## R6. Downgrade targets (open question 2, FR-015)

**Finding.** Two kinds of older build exist:

- **Before the policy file** (v0.77.0 and earlier): ignores `policy.yaml`, reads the config mirror. Safe by R5.
- **With the policy file but without this feature** (a release cut from `main` between Spec 149 and this spec): it cannot parse a stored revision that has a `review` key (`headRevision` uses the strict `policy.Parse`, `policy_store.go:344`), so it publishes `Refuse`: scoped callers are denied everything until the file is fixed (`adoptHeadOrRefuse`, `policy_migrate.go:150`). Review itself stays correct (config mirror), and administrators keep access.

**Decision.** The supported downgrade target is the release before this feature ships, whichever of the two it is; the downgrade test runs against both v0.77.0 and, if one exists by then, the latest release that has Spec 149 without Spec 151. For the second kind the outcome "scoped callers refused" is fail closed and satisfies FR-015; R4 limits it to installs that actually have non-default review settings, and the docs describe the way out (remove the `review` section and `review` from `requires`, or restore the config backup).

**Recommendation to the maintainer, not a plan decision:** ship slices 1 and 2 in the same release as Spec 149. Then no released build has the policy file without this feature, and the second case exists only for release candidates.

## R7. Writes (FR-019 to FR-027)

**Finding.** Review fields are written through: REST `POST /servers`, `PATCH /servers/{id}`, `POST /config/apply`, `PATCH /config`; MCP `upstream_servers` `add`, `update`, `patch`; REST `POST /tools/call` dispatching `upstream_servers` (the Web UI's manual add uses this); CLI `upstream add --trust-mode` (daemon and offline), `upstream add-json`; the Web UI server page and Settings; the macOS tray Settings toggle; and the config file. No door accepts `skip_quarantine`; only REST accepts `auto_approve_tool_changes`. Scoped agent tokens are already refused every write op of `upstream_servers` (`internal/auth/server_ops.go:65`).

**Decision.**

- **One entry point**: `Runtime.MutateReview(ctx, actor, door, change)` builds the candidate document and calls the Spec 149 submit path (`SubmitPolicy`, `policy_submit.go:289`), so revision check, validation, diff, history and the `policy_change` row are shared. A review change is submitted as a whole document, so a proposal for it is a normal Spec 149 proposal (assumption 2 of the spec holds: `createProposalLocked` stores a document candidate and needs no profile).
- **Order at a door**: the policy write first, then the door's own config commit. The commit's overlay (R2) then carries the new value into the snapshot and storage. A door never writes a review field into `tx.next` itself.
- **Guard at the choke point**: a commit that is not a file reload and whose `tx.next` review fields differ from the overlay has them overwritten by the overlay, with a warning. A door that forgot `MutateReview` therefore cannot change review; a door-inventory test fails for it.
- **Whole-config doors** (`/config/apply`, `PATCH /config`) already pass through `mutateConfigViaPolicyLocked` (`policy_legacy.go:41`), which builds the candidate document before anything is committed. Its `patchDocFromConfig` learns the review part: `quarantine_enabled` and each server's `trust_mode` (and `auto_approve_tool_changes`, mapped as the loader does) become section changes.
- **Door identity** comes from the actor's surface, as today (`policySourceForActor`). `POST /tools/call` with the API key is a REST door, not MCP: it is the Web UI's path and needs the key. The `/mcp` endpoint and nested `code_execution` calls are MCP.
- **`auto_approve_tool_changes` on REST** keeps working: `true` is a request for `auto`, `false` for `manual`, only when the same request carries no `trust_mode`.
- **CLI offline mode** (`upstream add` without a running core) writes the config file as today; the value is adopted by first sighting (R5) at the next start.

**Labels** (FR-020). `policy.ClassifyReview(before, after, names)` compares, for every server name in the config, in either document, and for the pseudo-server "added later", the level of each of the seven kinds: `none` < `scan` < `person`. Review off is `none` everywhere. `manual` is `person` everywhere. `auto` is `none`. `scan` is `scan`, or `person` where a hold applies; `new_servers` under `scan` is `person` when the server has no entry. Any cell that goes down makes the change looser. `policy.Classify` reports those cells as widening reasons, so a mixed change is one change (US3 scenario 7) with no new code in the submit path.

**MCP add asking for a looser mode** (FR-024): the door computes the mode in force for that name from the document, adds the server with it, derives `quarantined` from it (replacing the synthetic `ServerConfig{TrustMode: requested}` passed to `QuarantineDefaultForServer` at `internal/server/mcp.go:6486`), submits the looser mode (which becomes a proposal) and says so in the result.

**Rename** (FR-026): `CommitTx.RenameServer` (`server_rename.go:68`) is preceded by a `MutateReview` that moves the entry, marked as a rename so the classifier skips it. A different entry under the new name refuses the rename before anything is written.

**Not changed, reported to the maintainer.** MCP `upstream_servers add` accepts an explicit `quarantined: false` (`mcp.go:6489`) and so admits a server with no review, with any credential that may add servers. The spec puts a server's admitted state out of scope, so this plan leaves it; it is the same class of gap as the one this spec closes and should get its own issue.

## R8. Fail closed (FR-016 to FR-018)

**Decision.** The review view of a `PolicySnapshot` has three states:

| State | When | Behaviour |
|---|---|---|
| `document` | a revision in force was written at or after the review migration | overlay and resolver from the document |
| `legacy` | `policy_review_migrated` is not set (migration failed or has not run, first policy file invalid) | no overlay: the fields as loaded decide, as in the previous release |
| `strict` | the key is set and no revision can be loaded | review on, every server `manual`, every kind held including baseline passes |

"A revision that predates this feature" cannot be in force once the key is set, because the migration writes the settings as a revision (or records that they are all default, in which case a document without the section is correct). `strict` sets the overlay to `manual` for every server and the resolver to "hold everything".

SC-002's fuzz corpus reuses the Spec 149 invalid-file corpus with review sections added, and asserts per server that the level of every kind is not below the last accepted revision's.

## R9. Why the section is written only when it has content

Listing `review` in `requires` makes every Spec 149-only build refuse the document (R6). An install with default settings has nothing to protect by that, so it gets no section and stays loadable. The first time the user changes a review setting, the section and the feature are added; the Web UI and CLI say that older builds will then refuse the policy file.

## R10. Explaining (FR-030 to FR-033, open question 5)

**Decision.**

- A new CLI command `mcpproxy review explain <server> [--tool|--prompt|--skill <name>]` and REST `GET /api/v1/servers/{id}/review/settings` (administrators only) return the effective setting per kind, each with its source and the policy revision. `policy explain` stays about access: its inputs (subject, tool, arguments) do not fit.
- Item-level: approval and hold records and their activity rows gain `policy_revision` and `decided_by` (`mode`, `mode_source`, `hold_source`, `verdict`). Records written before this feature have none, and the answer says so.
- Non-administrators: no new field is added to any payload they receive. `upstream_servers list` and `GET /servers` keep `trust_mode` with today's meaning: the entry's mode, absent without an entry. `GET /servers/{id}/review` keeps its resolved `trust_mode` for the callers that see it today; the new `settings` block is filled for administrators only.

## R11. Web UI (FR-034, FR-035, open question 4)

**Decision.**

- Server page: the trust card keeps `TrustModeSelector`; it gains the kind holds (seven checkboxes, enabled under `scan`), the source ("from the default" or "set for this server"), the policy revision link, and "Reset to default" (removes the entry). Saving a looser change opens the Spec 149 diff dialog with its label first.
- Settings: the `quarantine_enabled` toggle stays where it is and writes the policy; the default mode and the top-level holds are added beside it.
- Proposals panel: a proposal that changes review shows the changed cells ("github: changed tools — person → scan") from the same summary the diff uses. No new panel.
- The function inventory of the server page, the review screen and Settings is written first and checked at the end, as for Spec 149 slice 5 and Spec 134.
- macOS tray: the Settings toggle already calls `PATCH /config` and keeps working. Two existing defects are left alone and reported: the "Skip Quarantine" toggle in `ServerDetailView.swift` writes nothing, and the tray reads `quarantine_enabled` from a diagnostics response that does not carry it.

## R12. Performance and concurrency

The resolver is a map lookup on an immutable snapshot. The overlay adds one pass over the servers per commit. `MutateReview` takes the binding-write lock, then the door's commit takes the commit lock: the same order as every Spec 149 write, so no new lock order.

## R13. Telling the user about the migration

**Finding.** The Spec 149 migration is automatic and leaves two log lines and a "migration" revision; no screen says that settings moved. A user finds out when a hand edit of the config file is reverted.

**Decision.** The migration stays automatic (a manual step would leave two sources of truth while it waits). When this feature's migration wrote a revision, a one-time notice is shown until dismissed:

- Web UI: an info block on the server list and on Settings: what moved, that behaviour is unchanged, the backup path, "View policy file", "See the revision", "Dismiss".
- `mcpproxy doctor`: the same text as an informational finding until dismissed or 30 days old.
- macOS tray: one notification on the first start after the migration.
- Nothing is shown to an install whose settings were all default (nothing moved).

State: `meta` key `policy_review_notice` with the revision id and a dismissed flag; exposed in `GET /api/v1/policy` `health` for administrators and cleared by `POST /api/v1/policy/notices/review_migration/dismiss`.

The same notice for the profile migration of Spec 149 is not part of this plan; it is proposed as its own change.
