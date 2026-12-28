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

**What the overlay cannot carry**: kind holds, the source of a mode, whether a value came from an entry or from the default, and the strict fallback of FR-017. Those come from a small resolver (R3).

**Order inside a commit.** The overlay runs before the config-load admission gate (commit step 2), so the gate and every later step see document values. It is applied to `tx.next` and to `tx.desired`, as the profile overlay is, so `GET /config` keeps returning the desired config and a raw-editor round trip does not revert a pending restart-gated change.

**A policy revision must reach the readers.** Today a revision triggers a config commit only when the profile mirror differs (`policy_funnel.go:413`). `policyMirrorKeysDiffer` and `policyDiskMirrorDiffers` are extended to compare the review overlay and the review mirror, so a revision that changes review always commits: the stored rows and the meta key are rewritten and the existing change triggers (for example `onSkillsConfigChanged`) fire. A test edits `policy.yaml` from `auto` to `manual` and asserts the stored row before the next discovery pass.

**Projections do not read the overlaid field** (FR-025, FR-033). Because the overlay writes the default into `TrustMode` for servers without an entry, every place that *shows* a trust mode takes it from the document instead: `Runtime.ReviewEntryMode(server) (mode, ok)`. Sites: the server list projections (`runtime.go:3427`, `3466`, `3796`, `3828`), MCP `upstream_servers list` (`mcp.go:5559`), the contracts converters, `review.go:374` and telemetry. `review.go:374` returns the entry's mode, or `scan` when there is none (today's answer for an unset server), to every caller; administrators get the real effective mode in the new `settings` block. A projection-inventory test lists the functions that copy `TrustMode` into an output type and fails for one that does not use the helper.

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
- A held item records the reason `policy_hold` with the kind, next to any other reason (US5 scenario 3), and a persisted flag `held_for_person`. Automatic re-evaluation (the per-pass re-check of a changed tool at `tool_quarantine.go:1615`, and its equivalents for the other kinds) skips a record with the flag. The flag is cleared by a person's approval or rejection, or when the definition changes again, in which case the new definition is decided under the settings then in force. So removing a hold does not release what it held (US5 scenario 5).
- The changed-instructions scan approval at `instructions_quarantine.go:147` is a third instructions site, beside the two first-seen branches.
- In the `strict` state (R8) `Held` is true for every kind on every server. The checks are therefore added in the PR that activates the feature, not in the kind-holds PR.

An AST inventory test lists every function that writes an approval with an automatic approver (`scan-auto`, `scan`, `baseline`, `auto`, `system:server-approval-baseline`) and fails when one is added without a hold check.

## R4. Migration (FR-010, FR-011)

**Finding.** `normalizeServerQuarantineFlags` (`config.go:1497`) already folds the legacy flags into `trust_mode` on every load when it is empty: `skip_quarantine` sets `auto_approve_tool_changes: true`, which sets `auto`; `false` sets `manual`. It never produces `scan`. So after load, the raw `trust_mode` alone states what the previous release resolved, and an empty one means "unset".

**Decision.** The migration runs on the loaded config:

- `review.enabled = cfg.IsQuarantineEnabled()`; omitted when true.
- A server with an empty `trust_mode` after load: no entry. Any other server: an entry with that mode. An invalid value was already rewritten to `manual` by `NormalizeTrustModes`.
- `default_mode` is not written (it is `scan`).
- The section is written only when it has content (review off, or at least one entry). Otherwise the document is unchanged and does not list `review` in `requires`. See R9 for why.
- It runs through the Spec 149 funnel as one revision with source `migration`, after the profile migration when both run on the same start. The config backup of Spec 149 is taken once per start that migrates anything.
- "Ran once" is the `meta` key `policy_review_owner` (R8), set in the same BBolt transaction as the revision. An install whose settings are all default sets it to `default` and writes no revision.
- A document that already has a `review` section at that moment: the key is set to `document`, nothing is taken from the old fields, and each server whose loaded `trust_mode` differs from the document's effective setting is named once in the log, in `doctor` and in the `policy_change` row of that start.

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

**Recommendation to the maintainer, not a plan decision:** ship the activation PR in the same release as Spec 149. Then no released build has the policy file without this feature, and the second case exists only for release candidates.

## R7. Writes (FR-019 to FR-027)

**Finding.** Review fields are written through: REST `POST /servers`, `PATCH /servers/{id}`, `POST /config/apply`, `PATCH /config`; MCP `upstream_servers` `add`, `update`, `patch`; REST `POST /tools/call` dispatching `upstream_servers` (the Web UI's manual add uses this); CLI `upstream add --trust-mode` (daemon and offline), `upstream add-json`; the Web UI server page and Settings; the macOS tray Settings toggle; and the config file. No door accepts `skip_quarantine`; only REST accepts `auto_approve_tool_changes`. Scoped agent tokens are already refused every write op of `upstream_servers` (`internal/auth/server_ops.go:65`). Add-time `quarantined` is computed by `QuarantineDefaultForServer` at eight call sites (`mcp.go:6486`, `httpapi/server.go:2712`, `upstream_cmd.go:1855`, `add_from_registry.go:151`, `config_load_admission_gate.go:188`, `210`, `373`).

**Decision.**

- **One entry point, one lock.** `Runtime.MutateReview(ctx, actor, door, change, commit func() error)` takes the binding-write lock and calls `mutateReviewLocked`, which does the work. A caller that already holds the lock (`MutateConfig`, `config_funnel.go:72`, and its policy path) calls `mutateReviewLocked` directly; nothing takes the lock twice. Under the lock:
  0. writes the intent record (`meta` key `policy_review_pending`: the door, the kind, the server names, the revision in force) before anything else, in every branch, the proposal branch included. The record has a phase, `reserved` here. Steps 0 and 1 run inside one hold of the config commit lock (taken after the binding-write lock, the existing order): the intent is written and the preflight is evaluated against the config as it is under that lock. A config-file reload checks for intents under the same commit lock at the point where it publishes, not earlier. So a reload either published first, and the preflight sees its server and refuses, or it sees the intent and leaves those names alone (below). Every exit path clears the intent;
  1. runs the door's preflight (for an add: the name is free; for a rename: the old name exists and the new one is free of a server and of a different entry; for a change that will be a proposal: the pending-proposal cap of `policy_proposals.go:54` has room). A failed preflight writes nothing but the intent, which it clears. The lock is held until the end, so the room cannot be taken in between;
  2. builds the candidate document and classifies it;
  3. if the change must be a proposal (R7 "Labels"): runs `commit` first with the mode in force, and creates the proposal only after `commit` succeeded. A failed add therefore leaves no proposal, and the proposal records the server as configured;
  4. otherwise sets the intent's phase to `applied` in the same storage transaction that stores the revision, writes the revision with the locked form of the Spec 149 apply (`applyCandidateLocked`, `policy_submit.go:375`), and runs `commit`. The intent is cleared in the same storage transaction that writes the server rows (the commit's storage step, `storage.ServerCommitBatch`), so an intent that survives a restart means that step did not complete;
  5. if `commit` fails after a revision was written, writes a compensating revision that restores the previous section (source `rollback`, with a `policy_change` row that says the server write failed), clears the intent and returns the commit's error;
  6. at startup, a surviving intent in phase `reserved` is cleared and nothing else is done: no revision was written and no server write started (a rename that never passed its preflight is never replayed). One in phase `applied` is resolved from the config file as loaded, which is what the core is about to run, before any server is connected and beside `recoverPolicyPending`:
     - add: the server is in the loaded config → keep the revision; otherwise write the compensating revision;
     - rename: the new name is in the loaded config and the old one is not → keep the revision and run the storage step of the rename again (`storage.ServerCommitBatch` with the same rename, which is idempotent: it moves what is still under the old name) before the startup cleanup of unknown server names runs, so approvals and credentials are moved, never purged; otherwise compensate;
     - patch or settings change: keep the revision. The review part of the request was accepted and is complete in the policy; only the other fields of the same PATCH may be missing, which is logged.

     Either way the entry ends up under the name the server runs with, and the intent is cleared.

  While an intent names a server, a config-file reload does not add, remove or rename a server of that name: that part of the reload is deferred and the reload runs again when the intent is cleared. Because the intent is written before the preflight, a door's add cannot lose its name to a reload at any point of the sequence, and recovery never mistakes a file-created server for the door's.

  `SubmitPolicy` is not called from inside: it takes the same lock (`policy_submit.go:301`), which is not re-entrant. `SubmitPolicy` and `MutateReview` share the locked helpers. The lock order (binding-write, then commit) is the one `mutateConfigViaPolicyLocked` already uses.
- **A door never writes a review field into `tx.next` itself.** The overlay carries the value. A commit that is not a file reload and whose review fields differ from the overlay has them overwritten, with a warning; a door-inventory test fails for a handler that accepts a review field without calling `MutateReview`.
- **Works without a policy in force.** A default install has no policy file. `MutateReview` on it creates the first revision: a document with the `review` section and no profiles. `MutateConfig` takes the policy path when the mutation changes a review field even if no policy is active (today it does so only when `PolicyStoreActive()`, `config_funnel.go:74`). A test asserts that a document with only a `review` section leaves every access decision of unbound and anonymous callers exactly as with no policy; if that does not hold on this code base, the first PR stops and reports it.
- **Whole-config doors** (`/config/apply`, `PATCH /config`, `GET /config`). `GET /config` and every config export show, for each server, the *entry view*: `trust_mode` is the entry's mode and is absent without an entry, never the default (FR-025); `quarantine_enabled` is `review.enabled`. The handler projects this from the desired config; the overlaid values stay internal. A write starts from the same entry view: `PATCH /config` merges the patch onto the entry-view projection of the desired config, not onto the internal one (today's handler merges onto the desired config, `handlePatchConfig`), and `/config/apply` takes the body as it is. The result is compared with the entry view: a server whose submitted `trust_mode` equals its entry view is untouched, so one that inherits the default keeps inheriting it; a differing non-empty value sets an entry; an empty value where an entry exists removes it. `auto_approve_tool_changes` in the body is read only when the same server's `trust_mode` is empty and there is no entry, mapped as the loader maps it.
- **Door identity** comes from the actor's surface, as today (`policySourceForActor`). `POST /tools/call` with the API key is a REST door, not MCP. The `/mcp` endpoint and nested `code_execution` calls are MCP.
- **Every door that creates or renames a server does so inside `MutateReview`**, with an empty change when the request carries no review field: REST add, MCP add, registry add (REST and MCP), import, CLI with a running core. Name claims are then serialised by the binding-write lock, so no other creation can take a name between a preflight and its commit.
- **Add-time admission** on every path uses `Runtime.AdmissionDefault(name)`, called inside `commit`: `quarantined` is derived from the mode in force for that name (its entry, else the default) at that moment. It replaces all eight `QuarantineDefaultForServer` call sites, including the registry add, which passes no mode and today always quarantines. An explicit `quarantined` in the request still wins, as today.
- **CLI offline mode** (`upstream add` and `upstream import` without a running core). The CLI reads `policy.yaml` (`policy.Load`). If the name already has an entry there, the entry decides: `quarantined` comes from it, a differing `--trust-mode` is not written, and the CLI says that the existing entry wins and how to change it. Without an entry, `quarantined` comes from `--trust-mode` when given (the CLI is an administrator door, and first sighting adopts that mode at the next start, R5), else from the default mode. When the file cannot be read or is invalid it writes `quarantined: true`.
- **Scoped-token refusals** of `upstream_servers` writes that carry a review field write one `policy_change` row with outcome `refused` before the early exit (today only a tool-call row is written).

**Labels** (FR-020). `policy.ClassifyReview(before, after, names)` compares, for every name in the config, in either section, and for the pseudo-server "added later", the level of each kind. Levels, lowest first: `none`, `scan`, `person`, `held`.

| Setting | Level |
|---|---|
| review off, or mode `auto` | `none` for every kind |
| mode `scan` | `scan`; `held` for a kind under a hold; `new_servers` is `held` without an entry (a person releases it, exactly as under a hold or `manual`) |
| mode `manual` | per kind, from a fixed table: `held` where `manual` has no automatic path, `person` where the first-seen content of an admitted server is still taken as a baseline |
| `strict` state | `held` for every kind |

The `manual` row is a table in `review.go`, one value per kind, filled from the code: `server_instructions` and `new_tools` are `person` (baseline passes exist under `manual`, `instructions_quarantine.go:135`, `tool_quarantine.go:1160`); `prompts` is `held` (`baselinePass = mode != manual`); `changed_tools` is `held`; `new_servers` is `held`; `skills` and `tool_titles` are set by the test below. A behaviour test runs the real decision function of each kind with first-seen and changed content under each setting and asserts the table and the order (a lower level never holds more). So replacing `scan` plus `hold: [new_tools]` by `manual` is looser for `new_tools`, and is a proposal over MCP.

Any cell that goes down makes the change looser. Turning review off is always a looser reason of its own (`review turned off`), also when every cell was already `none`; turning it on is never looser. `policy.Classify` adds those cells to its widening reasons, and compares `requires` **without** the `review` entry, so that adding the first entry (which adds the feature) is not widening by itself. A mixed change is one change (US3 scenario 7).

Every revision gets the review label and the changed cells in its summary, whatever its source: `commitPolicyDocLocked` computes `ReviewChanges(before, after, names)` with the configured server names, so a hand edit of `default_mode` names every configured server it affects (FR-019). The file path, which stores no overall label today, stores the review label.

**Proposals** are Spec 149 whole-document proposals with three additions. The proposal records the server names its review part changes and whether each was configured when it was created (for an add, after the add). It is stale when one of those names is no longer in that state. Its summary carries the review label and the changed cells, computed with the configured server names when it is created (`createProposalLocked`) and again when it is read, so a proposal that loosens the default lists every server that inherits it. Removing a server marks the pending proposals that name it stale at once (spec edge case). The base-revision rule of Spec 149 still applies.

**MCP add asking for a looser mode** (FR-024): steps 1 to 3 of `MutateReview`: the server is added under the mode in force, `quarantined` comes from `AdmissionDefault`, and once the add succeeded the looser mode becomes a proposal; the result says so. If the add fails, nothing is written and no proposal exists.

**Rename** (FR-026): `MutateReview` with a move change and `CommitTx.RenameServer` (`server_rename.go:68`) as `commit`. The preflight refuses an occupied name or a different entry before anything is written; a failed commit is compensated (step 5) and a stop between the two writes is recovered at startup (step 6), so a server never runs under the default while its entry sits under the other name. The move is flagged so the classifier skips it.

**Not changed, reported to the maintainer.** MCP `upstream_servers add` accepts an explicit `quarantined: false` (`mcp.go:6489`) and so admits a server with no review, with any credential that may add servers. The spec puts a server's admitted state out of scope, so this plan leaves it; it is the same class of gap as the one this spec closes and should get its own issue.

## R8. Fail closed (FR-016 to FR-018)

**Decision.** One `meta` key, `policy_review_owner`, says who owns the settings:

| Value | Set when |
|---|---|
| absent | the migration has not completed |
| `default` | the migration ran and every old field was at its default (nothing written) |
| `document` | a revision with a `review` section was accepted (by the migration or later). Never goes back. |

The review view of the snapshot then is:

| Owner | Policy state | View |
|---|---|---|
| absent | any | `legacy`: no overlay; the fields as loaded decide, as in the previous release |
| `default` or `document` | a revision is in force | `document`: its section, or the defaults of FR-003 when it has none |
| `default` | no policy file and no revision (the normal state of a default install) | `document` with the defaults |
| `default` | a policy file or revision exists but none can be loaded | `legacy` (no review revision was ever accepted, FR-017 first sentence) |
| `document` | none can be loaded, or none exists any more | `strict`: review on, every server `manual`, every kind held including first-seen content |

**Rollback.** Rolling back to a revision written before the owner key was set would drop the section. Such a rollback carries the current `review` section and feature into the restored document, and the diff shown before it says so. A rollback to a later revision restores that revision's section and is labelled like any change.

`strict` sets the overlay to `manual` for every server and makes `Held` true for every kind (R3).

SC-002's fuzz corpus reuses the Spec 149 invalid-file corpus with review sections added, and asserts per server that the level of every kind is not below the last accepted revision's.

## R9. Why the section is written only when it has content

Listing `review` in `requires` makes every Spec 149-only build refuse the document (R6). An install with default settings has nothing to protect by that, so it gets no section and stays loadable. The first time the user changes a review setting, the section and the feature are added; the Web UI and CLI say that older builds will then refuse the policy file.

## R10. Explaining (FR-030 to FR-033, open question 5)

**Decision.**

- A new CLI command `mcpproxy review explain <server> [--tool|--title|--prompt|--skill <name>] [--instructions]` (no selector: the server's own admission) and REST `GET /api/v1/servers/{id}/review/settings` (administrators only) return the effective setting per kind, each with its source and the policy revision. `policy explain` stays about access: its inputs (subject, tool, arguments) do not fit.
- Item-level: approval and hold records of every kind, **including the server's own admission record** (add-time admission and the `scan-auto` release), and their activity rows gain `policy_revision` and `decided_by` (`kind`, `mode`, `mode_source`, `hold_source`, `verdict`). So "why was this server admitted last week" is answered from the record, not from today's settings. `verdict` is `clean`, a finding summary, `none` for an admission under `auto`, or `baseline` for a first-seen pass that ran no scan (prompts). Records written before this feature have none, and the answer says so.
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
