# Implementation Plan: Policy document (`mcpproxy.policy/v1`)

**Branch**: `149-policy-language` | **Date**: 2026-12-14 | **Spec**: [spec.md](spec.md)
**Input**: [spec.md](spec.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/](contracts/)

## Summary

Move profiles, tool rules and bindings into one versioned YAML document beside `mcp_config.json`, add rules that check call arguments (typed matchers and CEL), and give the document one write path with validation, diff, revisions, rollback and proposals, reachable over REST, CLI and MCP and edited in the Web UI.

The approach is to **wrap the Spec 108 decision, not rewrite it**: each document profile is projected to the existing `config.ProfileConfig` and compiled by the existing `profile.Compile`; the new package evaluates conditional rules around that decision at the dispatching doors only. Equivalence after upgrade then holds by construction, and the 108 test matrix keeps guarding it.

## Technical Context

**Language/Version**: Go 1.26 (backend), TypeScript 5.9 / Vue 3.5 (Web UI). No Swift change beyond the health state the tray already reads from `/status`.
**Primary Dependencies**: existing `gopkg.in/yaml.v3`, `mark3labs/mcp-go` v1.6.0, `santhosh-tekuri/jsonschema/v6`, BBolt, fsnotify. **One new**: `cel.dev/cel-go` v0.33.4 (slice 4; binary-size gate in research R11).
**Storage**: `policy.yaml` (source of truth); BBolt buckets `policy_revisions`, `policy_proposals` and three `meta` keys; generated mirror keys in `mcp_config.json`; pin mirror on `agent_tokens` records.
**Testing**: `go test -race ./internal/...`, the Spec 108 matrix tests unchanged, a new equivalence test, a shared matcher case table, an AST door-inventory test, fuzz for invalid files, `./scripts/test-api-e2e.sh`, vitest (`frontend/tests/unit/*.spec.ts`), the Playwright Web UI sweep, a downgrade test against the previous release binary, qapilot scenarios for the new block reasons.
**Target Platform**: macOS, Windows, Linux; personal and server editions from the same code.
**Project Type**: Go core + embedded Vue Web UI.
**Performance Goals**: FR-016, +1 ms median and +5 ms p99 per call at 200 rules; compile once per revision; CEL programs cached.
**Constraints**: fail closed everywhere (invalid file, unknown feature, unevaluable condition, older binary); no behaviour change in slices 1 and 2; every slice leaves `main` releasable.
**Scale/Scope**: 1 MiB document, 200 profiles, 2,000 rules, 50 kept revisions, 200 pending proposals.

## Constitution Check

| Principle | Status |
|---|---|
| I. Performance at Scale | ✔ Listing paths are unchanged (`CompiledPolicy.Decide` on a projection); the call path adds a bounded evaluation, benchmarked. |
| II. Actor-Based Concurrency | ✔ The compiled policy is an immutable snapshot swapped atomically, like the config snapshot. The write funnel reuses the existing binding-write lock; no new long-held mutex on a hot path. |
| III. Configuration-Driven Architecture | ⚠ **Deviation**, justified below: policy moves out of `mcp_config.json` into `policy.yaml`. Hot reload, "tray holds no state" and file-as-truth are kept. |
| IV. Security by Default | ✔ Fail closed; no gate is widened (FR-017); scoped callers cannot widen (FR-031–034); refusals and policy changes are logged. |
| V. Test-Driven Development | ✔ Each task starts with a failing test; the slice list names the tests. |
| VI. Documentation Hygiene | ✔ Docs, OpenAPI, generated types and `CLAUDE.md` are part of each slice. |

Re-checked after design: unchanged.

## Design decisions

- **D1. Wrap, do not rewrite** (R1). `internal/policy` owns the document, validation, canonical form, classifier, matchers, CEL and `DecideCall`. `internal/profile` is unchanged except new block-reason constants. Every `allow` rule and every unconditional `deny` is glob-only, so listing projects exactly; `DecideCall` keeps every rule with its id and evaluates the deny step itself.
- **D2. Two projections per profile** (R2, data-model §2). `Call` (conditional allows excluded) and `Listing` (conditional allows admitted). Listing doors keep their code and read `Listing`.
- **D3. Two hooks at each dispatching door** (R2): `decideCallPolicy` where the bare `Decide` is today, and `askBeforeDispatch` after every existing gate, right before the upstream call. Nested `code_execution` calls are decided in `ToolGateFunc`, which gains the call's arguments. An AST door-inventory test enforces both hooks.
- **D4. One write funnel with a staged commit** `Runtime.MutatePolicy` (R8): stage in BBolt (pending revision, sentinel pins) → closed config mirror → file exchange that never overwrites → commit in BBolt (with the audit row) → publish one snapshot → final mirror. The funnel changes policy only: mint, rotation and revoke keep their existing code and are sequenced around a policy write (binding first on mint, credential first on revoke). A crash at any point leaves either the old or the new policy in force, never an error for a write that later appears, and never a wider view for an older binary. `ProfilesService` and `ClientsService` move onto it through a legacy adapter that patches Spec 108 fields and keeps document-only rules.
- **D5. Revisions and proposals in BBolt** (R3); canonical JSON for the hash, canonical YAML for the file and for rule line numbers (R4).
- **D6. Bindings are read from the compiled document through one injection point**: after authentication the `AuthContext` pin and mode are overwritten from one `PolicySnapshot` captured for the request (so pin and profile reach always come from the same revision), and the binding guard builds its state from the document. Stored pins (token records **and** the browser-login OAuth binding store) are a close-first mirror; an AST inventory test pins the remaining readers (R7).
- **D7. Config mirror** with `policy_file` and `policy_mirror` marker keys, regenerated and compared at load (R6).
- **D8. Activity**: new type `policy_change`; first-class `PolicyRule` on decision rows; rule-refusal rows and `policy_change` rows are written synchronously so a decision id always resolves; one visibility function applied in the filter stage, detail, export, CSV and SSE (R10).
- **D9. CEL** environment and limits as R11 (`profile` is a string; `tool.annotations` carries the reviewed hints); **rate limits** as a sliding-window counter that survives a limit change (R12).
- **D10. `ask`** uses a form with a required `approve` boolean, only on sessions authenticated with a supported client's credential, after the compatibility test (R13). `SessionInfo` learns the elicitation capability.
- **D11. No token-level propose permission in v1** (R5).
- **D12. Suggestions** are computed from the deciding rule plus every other refusing rule of the same call, verified with the whole access evaluation on the candidate policy, and submitted against the base they were verified on (R16).
- **D13. Scoped proposers** submit only per-rule ops on their own effective profile and see only the effect of those ops; ownership is by credential id (R17).
- **D14. Guard state is compared as a value** before and after a change; the existing delta function is not enough for classification (R14).

## Project Structure

### Documentation (this feature)

```text
specs/149-policy-language/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   ├── rest-api.md
│   └── cli-and-mcp.md
├── checklists/requirements.md
├── elicitation-compat.md      # slice 7: the recorded client test (FR-051)
└── tasks.md                   # /speckit.tasks
```

### Source code

```text
internal/policy/                     # NEW package, no dependency on server/runtime
  document.go        types (data-model §1)
  parse.go           strict YAML/JSON decode, size limits
  validate.go        Validate + Issue; feature detection for `requires`
  schema.go          embedded JSON Schema (policy-v1.schema.json), schema-vs-struct test
  canonical.go       canonical JSON, hash, canonical YAML, rule line ranges
  convert.go         config profiles + bindings -> Document (migration); Document -> projection
  mirror.go          Document -> legacy mirror (FR-063), incl. the generated closed anonymous profile
  diff.go            structural diff, Summary
  classify.go        narrowing / widening (FR-031)
  compile.go         Compiled, CompiledProfile (Call + Listing projections)
  matcher.go         argument matchers, path resolution, path dialect (from Spec 127), budget
  cel.go             environment, compile, cost limit                      (slice 4)
  decide.go          DecideCall, steps 2-6, reported-rule ordering
  guard.go           rule-aware "wider" comparison (FR-018)
  budget.go          sliding-window rate-limit budgets                      (slice 6)
  ops.go             per-rule operations, legacy ProfileConfig patch adapter
  suggest.go         candidates from a refusal                             (slice 4)
  testdata/          argument_matcher_cases.json, invalid-file corpus, equivalence fixtures

internal/storage/
  policy_revisions.go, policy_proposals.go     buckets, get/put/list/prune
  activity_models.go                           ActivityTypePolicyChange, PolicyRuleRef, PolicyChangeRef
internal/contracts/activity.go, terminology    mirror of the new type, block reasons, goldens

internal/config/
  config.go          PolicyFile, PolicyMirror, PolicyAskClients (5 wiring points each)
  loader.go          mirror compare at load

internal/runtime/
  policy_store.go    load, head revision, compiled snapshot, health state
  policy_funnel.go   MutatePolicy with the staged commit (R8), proposals, close-first mirrors
  policy_fileswap_{linux,darwin,windows,other}.go   atomic exchange of the policy file (R9)
  policy_migrate.go  first-start migration, backup, idempotence
  policy_watch.go    file watch + hand-edit reconcile + conflict file (R9)
  profiles_service.go, clients_service.go      switch from MutateConfig to MutatePolicy
  event_bus.go, activity_service.go            policy_change emit; decision id from the emitter
  binding_guard.go                              guard uses policy.guard

internal/server/
  policy_decide.go          decideCallPolicy and askBeforeDispatch (R2)
  auth context injection    pin and mode from the document after authentication (R7)
  policy_refusals.go        refusal shape and texts
  mcp_policy_tool.go        MCP `policy` tool
  mcp_profiles_tool.go      widening mutations -> proposal
  policy_ask.go             elicitation prompt, re-check after acceptance      (slice 7)
  profile_resolver_v3.go    bindings from the compiled document
  profile_tool.go           profileIndexFor fed from the policy snapshot
  profile_binding_guard.go  rule-aware comparison
  mcp.go, mcp_routing.go (direct + single-server), server.go, mcp_code_execution.go   doors call the two hooks
  session_store.go          elicitation capability                             (slice 7)
internal/jsruntime/              ToolGateFunc gains the call's arguments; the bridge calls askBeforeDispatch

internal/httpapi/
  policy.go                 routes of contracts/rest-api.md
  activity.go               filters, projection and scoped masking, export + CSV columns
  server.go                 route registration, status health block

cmd/mcpproxy/
  policy_cmd.go             `mcpproxy policy …`
  activity_cmd.go           --type policy_change, --rule, --policy-revision
  doctor_profiles.go        policy health

frontend/src/
  services/api.ts                              policy functions
  types/                                       regenerated (go run ./cmd/generate-types)
  views/ProfileEditor.vue, Profiles.vue, Activity.vue
  components/policy/RuleList.vue, RuleForm.vue, MatcherEditor.vue, PolicySource.vue,
                    PolicyDiffDialog.vue, RevisionHistory.vue, ProposalsPanel.vue,
                    RuleReference.vue, FixFromRefusalDialog.vue
frontend/tests/unit/policy-*.spec.ts

docs/features/policy.md, docs/cli/policy-commands.md, docs/features/profiles.md,
docs/api/rest-api.md, docs/configuration/config-file.md, docs/features/activity-log.md,
docs/schemas/policy-v1.schema.json, website/sidebars.js, oas/ (make swagger)
```

**Structure Decision**: one new leaf package (`internal/policy`) with no imports from `server`, `runtime` or `httpapi`, so the document logic is unit-testable alone and usable by the CLI for offline `validate`. Everything stateful (file, revisions, funnel) sits in `internal/runtime`; doors stay in `internal/server` and `internal/httpapi`.

## Slices

Seven PRs, in order. Each lists its first failing tests. Slices 1 and 2 change no decision.

### Slice 1 — Document model, validator, schema, converter (FR-001–006, FR-061, FR-062)

- `internal/policy`: `document`, `parse`, `validate`, `schema`, `canonical`, `convert`, `diff`, `compile` (unconditional rules only).
- Tests first: validator table (every error and warning of data-model §1); round trip config → document → projection is deep-equal to the input for every Spec 108 and 057/105 fixture; **equivalence test**: for every fixture and every tool, `profile.Compile(original).Decide` equals `Compiled.Call.Decide` in decision, reason and tier; canonical hash is stable under reordering; schema accepts every valid fixture and rejects every invalid one.
- `mcpproxy policy validate <file>` and `policy migrate --dry-run` work offline.
- Nothing reads the document at run time yet.

### Slice 2 — File as source of truth, migration, mirror, revisions, reload (FR-025–029, FR-028a, FR-060, FR-063–065)

- `policy_store`, `policy_migrate`, `policy_watch`, storage buckets, config keys, the write funnel `MutatePolicy` in its minimal form (base check optional, no classifier, no proposals) with `ProfilesService` and `ClientsService` moved onto it so the existing doors keep working and the file has one writer, `MutateConfig` rejecting changes to `profiles` and `anonymous_profile`, resolver reads bindings from the snapshot, `profileIndexFor` fed from the projection, mirror writer and load-time compare, record-pin reconcile, health state in `/status` and `doctor`.
- Tests first: first-start migration (file, backup, revision 1, idempotent restart, no profiles → no file); invalid-file fuzz corpus (≥ 200 files): decisions equal the last revision or refuse (SC-005); hand-edit reload; hand-edit vs API-write race with the conflict file; mirror never wider (property test over generated documents); mirror hand edit detected; staged-commit crash injection at every step (old or new policy in force, never a mix; a failed write leaves no credential behind; an older binary's view at each point is closed or final); migration of browser-login OAuth bindings; the stored-pin reader inventory test; the atomic exchange catches an editor's rename-save; every existing profile, token, client and connect write test passes through the funnel and makes one revision; fingerprint includes the revision id; all Spec 108 matrix tests still pass with the store in the loop; **downgrade test** running the previous release binary against a migrated data directory, with Docker pointed at a dead socket so the old binary cannot touch real containers.
- Verify that an older binary ignores `policy_file` and `policy_mirror`.

### Slice 3 — Write path on every door, proposals, policy-change activity (FR-024, FR-030–038)

- The funnel gains the mandatory base check for the new doors, `classify` and proposals; REST routes, CLI, MCP `policy` tool, `profiles` tool change, `policy_change` activity type through every read door.
- Tests first: same change through REST, CLI and MCP gives the same content hash (SC-003); base-revision conflict, including rollback to equal content; classifier table with ≥ 30 widening cases (SC-004), including binding, `classify`, `unannotated` and `max_tier`-with-unset-`unannotated` changes and guard-lifting edits; each submitted by an administrator credential through MCP → proposal; from a scoped proposer, rule operations on its own profile that widen → proposal, and anything else (bindings, `classify`, servers, another profile, whole document) → refused; MCP submit by an admin credential → proposal; global gates block `policy` writes; one `policy_change` row per attempt on every door (SC-012); scoped readers never receive `policy_change` rows; existing `/profiles` contract tests unchanged.
- `make swagger`, `go run ./cmd/generate-types`.

### Slice 4 — Argument matchers, CEL, `require`, refusals, rule references, suggestions (FR-010–023, FR-037a)

- First task: the door-inventory AST test (the single-server surface shares `makeDirectModeHandler` with the direct surface; both routes are exercised).
- `matcher`, `cel`, `decide`, `guard`, `suggest`; the two hooks at the dispatching doors, with `ToolGateFunc` extended for nested calls; refusal shape; `PolicyRule` on decision rows with filters, export and CSV; `describe_tool` and effective-tools list rules; explain with sample arguments; `GET /policy/rules/{profile}/{id}`.
- Tests first: `argument_matcher_cases.json` run through every door against a counting fixture server (SC-002); unevaluable → refuse; order independence (shuffle rules, same decision and reported rule); dispatched arguments equal checked arguments; FR-017 pairing test (an `allow` rule against each existing gate); FR-018 guard cases (subject-reading CEL, conditional allow only on the anonymous side, tier-selected rules with different classifications); scoped masking of rule fields; suggestion cases (one rule, two rules, masked value, non-policy refusal); benchmark for FR-016; binary-size measurement for cel-go.
- qapilot: add the new block reasons and a scenario per reason.

### Slice 5 — Web UI (FR-040–046)

- Function inventory of `Profiles.vue` and `ProfileEditor.vue` first, checked item by item at the end (FR-044).
- Rule list and form, matcher editor, source view, diff-then-save with base revision, conflict reload, proposals panel, revision history, rule reference and "Fix this" on Activity rows.
- Tests: vitest for form ↔ rule mapping and preservation of unknown constructs; Playwright sweep with report.

### Slice 6 — `limit` (FR-055)

- `budget`, step 6 in `decide`, `retry_after_seconds`.
- Tests first: sixth call refused; per-caller budgets for bound and URL-selected tokens; concurrent calls with one unit left dispatch exactly one; unit returned when the call is not dispatched.

### Slice 7 — Elicitation compatibility test, then `ask` (FR-050–053)

- Part A (its own PR): the compatibility tool and `elicitation-compat.md` for the seven clients. **Stop here and report to the maintainer** before part B: the result decides the supported list and may show that no client qualifies.
- Part B: `policy_ask`, session capability, supported-client check by client credential, re-run of steps 1–6 after acceptance, activity rows, validation opens the `ask` feature.
- Tests first: fixture client with and without elicitation; a regular token reporting a supported client's name is refused; revoke or deny while the prompt is open; arguments too long to show → `approval_unavailable`; nested call from `code_execution`; one prompt per session with a queue of 4.
- Decided 2026-12-17 (maintainer): proceed with the clients whose test passed (Claude Code 2.1.318, Codex CLI 0.178.0, interactive, both forms); every other client is unsupported by default and can be added with `policy_ask_clients`.
- Delivery per protocol generation: a 2025-06-18 / 2025-11-25 session gets `elicitation/create` while the call waits; a 2026-07-28 session gets a tool result with `resultType: input_required` and retries with `inputResponses`. `WithLegacyServerInitiatedRequests()` is not used: Codex answers a server-initiated request on 2026-07-28 with an instant `cancel`. The retry is matched to a pending prompt the proxy issued (credential, door, tool, argument hash, rule, revision; single use; 120 s); `requestState` is only the lookup key. A nested `code_execution` call on a 2026-07-28 session is refused with `approval_unavailable` (no safe resume of a paused script).

## Risks

| Risk | Mitigation |
|---|---|
| A dispatching door is missed and skips argument rules | AST door-inventory test (D3); the case table runs through every door. |
| Migration changes someone's access | Equivalence by construction (D1) plus the equivalence test and the 108 matrix in the loop; `policy migrate --dry-run`; config backup. |
| Stored-pin mirror and document diverge | Close-first two-phase mirror writes inside the staged commit; this build never reads the mirror for a decision; inventory test of stored-pin readers. |
| cel-go adds too much to the binary | Measured before merge in slice 4; above 8 MB the decision returns to the maintainer (fallback: matchers only, `cel` feature rejected). |
| Elicitation is unusable in the main clients | Slice 7 part A is a stop point; `ask` stays rejected by validation and nothing else depends on it. |
| A decision id that never resolves because the event bus dropped the row | Rule-refusal and `policy_change` rows are written synchronously (R10); a burst test asserts every returned id resolves. |
| A crash between the file write and the database | Staged commit with recovery at startup (R8); crash-injection test at every step. |
| An editor's save lost under an API write | Atomic exchange of the file and a conflict file (R9); the fallback's small window is documented. |
| Two writers of profiles during rollout (old doors, new doors) | From slice 2 the funnel is the only writer; `MutateConfig` rejects changes to `profiles` and `anonymous_profile`. |

## Complexity Tracking

| Violation | Why Needed | Simpler Alternative Rejected Because |
|-----------|------------|-------------------------------------|
| Constitution III: policy in `policy.yaml`, not `mcp_config.json` | Maintainer decision D2. The document needs its own version and `requires` gate, whole-file submit and rollback, and a hash that does not change when an unrelated server setting does. | A `policy` key inside `mcp_config.json`: every server edit would make a policy revision, an older binary would have nothing to fail closed on, and agents would submit a file that also holds API keys. |
| One new dependency (`cel.dev/cel-go`) | Maintainer decision D1; cross-argument and identity conditions. | Extending matchers until they are a language: that is the path Spec 127 warned against. |

## Not done by this plan

- `tasks.md` (`/speckit.tasks`).
- `CLAUDE.md` "Recent Changes": the agent-context script was not run because it truncates the file; slice 1 adds one line by hand.
