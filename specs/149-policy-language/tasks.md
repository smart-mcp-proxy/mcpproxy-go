# Tasks: Policy document (`mcpproxy.policy/v1`)

**Input**: [spec.md](spec.md), [plan.md](plan.md), [research.md](research.md), [data-model.md](data-model.md), [contracts/](contracts/)

**Organization**: by delivery slice. One slice = one PR (slice 7 = two PRs). Inside a slice, tests come first and must fail before the implementation task that follows them. `[P]` = can run in parallel with its neighbours (different files, no dependency). `[USn]` = the user story of spec.md the task serves.

**Rules for every slice** (not repeated as tasks):

- Before pushing: `./scripts/test-api-e2e.sh`, `go test -race ./internal/...`, both `golangci-lint` runs of `CLAUDE.md` (bare and `--build-tags server`), and the server-tag race run with the `-skip` regex.
- After a REST change: `make swagger`. After a contract type change: `go run ./cmd/generate-types`. After a new activity field: every read door (list, detail, export JSON Lines, CSV, CLI, SSE, Web UI).
- A new config field has five wiring points (struct, defaults, validation, hot-reload field list, docs).
- Cross-review each PR with codex `gpt-6.2-sol` per the review brief template; stop at no blocking finding.
- Commit messages: `Related #<issue>`, never `Fixes` / `Closes`.

| Slice | PR title | Stories | Tasks |
|---|---|---|---|
| 1 | `feat(policy): document model, validator and converter` | US1 | T001–T020 |
| 2 | `feat(policy): policy file as source of truth with migration` | US1, US6 | T021–T047 |
| 3 | `feat(policy): submit, update and proposals on REST, CLI and MCP` | US3, US4 | T048–T074 |
| 4 | `feat(policy): argument rules, CEL conditions and fixes from a refusal` | US2, US7 | T075–T111 |
| 5 | `feat(ui): policy rule editor, rule links and fix-from-refusal` | US5, US7 | T112–T128 |
| 6 | `feat(policy): limit effect` | US8 | T129–T136 |
| 7a | `test(policy): elicitation compatibility tool and results` | US9 | T137–T140 |
| 7b | `feat(policy): ask effect through elicitation` | US9 | T141–T153 |

---

## Phase 1: Setup

- [x] T001 Open one tracking issue "Spec 149: policy document" with the slice table above as a checklist, and note its number in the PR description of each slice
- [x] T002 Create the package skeleton `internal/policy/doc.go` with the package comment (no imports from `internal/server`, `internal/runtime`, `internal/httpapi`) and an import-guard test `internal/policy/imports_test.go` that fails when one is added

---

## Phase 2: Slice 1 — Document model, validator, schema, converter (US1, P1)

**Goal**: the document exists as types with one validator and a lossless converter. Nothing reads it at run time.

**Independent test**: `go test ./internal/policy/...` passes; `mcpproxy policy validate` and `mcpproxy policy migrate --dry-run` work without a running core.

### Tests first

- [x] T003 [P] [US1] Validator table test in `internal/policy/validate_test.go`: one case per error and per warning listed in data-model §1, each asserting `Issue.Path` and `Issue.Code`; includes `match` on any `allow` rule or on an unconditional `deny` (error) and `per_minute` > 10,000 (error)
- [x] T004 [P] [US1] Strict-parse test in `internal/policy/parse_test.go`: unknown field, unknown version, unknown and unlisted `requires` entry, the size limits (1 MiB, 200 profiles, 2,000 rules, 64 list values), YAML and JSON input give the same struct
- [x] T005 [P] [US1] Canonical-form test in `internal/policy/canonical_test.go`: hash is stable when rules, bindings and set-like lists are reordered; differs for any semantic change; canonical YAML round-trips; rule line ranges match the emitted YAML
- [x] T006 [P] [US1] Converter round-trip test in `internal/policy/convert_test.go`: for every profile fixture used by the Spec 108 and 057/105 tests (collect them in `internal/policy/testdata/equivalence/`), config → `Document` → projection is deep-equal to the input, including legacy profiles, `switchable_to: []` vs unset, `tool_response_limit: 0`, `allow_remote`, pins, client bindings and `anonymous_profile`; migration input includes browser-login bindings from the OAuth binding store (`runtime.LoadOAuthBindings`); legacy `tools: {}` vs absent `tools` maps to `rules: []` vs absent `rules` and back
- [x] T007 [US1] Equivalence test in `internal/policy/equivalence_test.go`: for every fixture and every tool of the fixture inventory, `profile.Compile(original).Decide` equals `Compiled.Profiles[name].Call.Decide` in admitted, reason and tier, and fingerprints of unchanged profiles are equal (FR-061; stays in the suite)
- [x] T008 [P] [US1] Schema test in `internal/policy/schema_test.go`: the embedded JSON Schema accepts every valid fixture, rejects every invalid one of T003 that is structural, and a reflection check fails when a struct field has no schema property; fails when a field's `json` and `yaml` tags differ
- [x] T009 [P] [US1] Diff test in `internal/policy/diff_test.go`: typed changes and `Summary` for add / change / remove of profiles, rules, bindings and each profile field
- [x] T010 [P] [US1] Field-set test in `internal/policy/document_test.go` pinning that `Profile` has no user, team or owner field (FR-065, the Spec 108 FR-009 rule)

### Implementation

- [x] T011 [US1] Types of data-model §1 in `internal/policy/document.go` (`Document`, `Profile`, `Capabilities`, `Rule`, `Match`, `Limit`, `Matcher`, `Binding`, `Subject`, `Issue`), with `MarshalJSON` / `UnmarshalYAML` only where a pointer-to-slice must round-trip as `[]`
- [x] T012 [US1] Strict decode and size limits in `internal/policy/parse.go` (`Parse(data []byte) (*Document, []Issue)`), using `yaml.v3` with `KnownFields(true)`
- [x] T013 [US1] `Validate(doc, env) (errs, warns []Issue)` in `internal/policy/validate.go`, reusing the slug, tier, unannotated and glob rules of `internal/config/profiles.go` through exported helpers (export what is needed there, do not copy); feature detection `RequiredFeatures(doc)`; in this slice the implemented feature set is empty, so any `requires` entry is rejected (FR-004)
- [x] T014 [P] [US1] JSON Schema file `internal/policy/policy-v1.schema.json` and `internal/policy/schema.go` (embed, `Schema() []byte`)
- [x] T015 [US1] Canonical JSON, hash `pr1-…`, canonical YAML and `RuleLines(yaml, profile, id)` in `internal/policy/canonical.go` (research R4)
- [x] T016 [US1] `FromConfig(profiles, anonymous, tokens) *Document` and `Project(doc) Projection` in `internal/policy/convert.go`; generated rule ids for migrated `tools.allow` / `tools.deny` entries are `allow-<n>` / `deny-<n>` in file order and stable across runs; reads bindings from token records and from the OAuth binding store
- [x] T017 [US1] `Diff(a, b) []Change` and `Summarize` in `internal/policy/diff.go`
- [x] T018 [US1] `Compile(doc, rev, hash) (*Compiled, error)` in `internal/policy/compile.go`, building `Call` and `Listing` with `profile.Compile` (unconditional rules only in this slice; both projections are identical)
- [x] T019 [US1] `cmd/mcpproxy/policy_cmd.go`: `policy validate <file|->` (offline, exit 4 when invalid) and `policy migrate --dry-run` (reads the config file, the token records and the browser-login OAuth binding store read-only when no core runs; asks the running core over REST when the database is locked; prints the document); `--help-json` and `-o json|yaml`
- [x] T020 [P] [US1] Docs stub `docs/features/policy.md` (format, example, "not yet active" note), `docs/schemas/policy-v1.schema.json` copied by a `go generate` line with a test that the two files are identical, entry in `website/sidebars.js`

**Checkpoint**: PR 1. No runtime behaviour changed.

---

## Phase 3: Slice 2 — File as source of truth, migration, mirror, revisions, reload (US1 P1, US6 P2)

**Goal**: the core reads profiles and bindings from `policy.yaml`. Existing doors still work and write through one funnel. No decision changes.

**Independent test**: upgrade a data directory that has Spec 108 profiles: file and backup appear, every matrix test passes with the store in the loop, a broken file never widens access, the previous release still starts and is not wider.

### Tests first

- [x] T021 [P] [US1] Storage tests in `internal/storage/policy_revisions_test.go`: put / get / list newest-first, ids only grow and are never reused after prune, prune keeps 50, `policy_head`, `policy_next_id`, `policy_migrated` meta keys
- [x] T022 [US1] Migration test in `internal/runtime/policy_migrate_test.go`: first start writes `policy.yaml`, `mcp_config.json.pre-policy.<time>.bak` and revision 1 (source `migration`); restart converts nothing and writes no backup; a config with no profiles, pins, bindings or `anonymous_profile` writes no file; a failure half-way leaves the old state in force and only policy writes blocked (FR-060)
- [x] T023 [US6] Load and reload test in `internal/runtime/policy_store_test.go`: valid hand edit → new revision with source `file` and a tool-list change notification; invalid hand edit → previous revision in force, health `invalid_file`; start with invalid file and stored revision → stored revision; start with invalid file and no revision → scoped callers refused, administrator connects (FR-026, FR-027)
- [x] T024 [P] [US6] Fuzz corpus test in `internal/runtime/policy_invalid_file_test.go` with at least 200 broken files under `internal/policy/testdata/invalid/` (truncated, wrong types, unknown version, unknown feature, duplicate ids, binary junk): every scoped decision equals the decision under the last accepted revision or is a refusal (SC-005)
- [x] T025 [US6] Hand-edit race test in `internal/runtime/policy_watch_test.go`: an unloaded valid edit is loaded before an API write and the write then conflicts; an unloaded invalid edit fails the write; a byte-only edit (reordered rules, same canonical hash) still makes a new revision id; an editor-style save (write temp, rename over `policy.yaml`) landing between the re-read and the funnel's replace is caught by the atomic exchange, saved as `policy.yaml.conflict-<time>`, and health is `conflict_file`; the same test runs against the fallback (move aside, exclusive create, retry) including a save landing between its two steps and the retry-exhaustion path (the editor's file stays in place, the API write fails with a conflict), and loses nothing
- [x] T026 [P] [US1] Mirror property test in `internal/policy/mirror_test.go`: for generated documents (unconditional rules only in this slice) the mirror projection decides the same as the document for every tool; with a hand-built "inexpressible" rule stub the mirror is never wider; when the guard denies anonymous the mirror's `anonymous_profile` is the generated closed profile (FR-063); a narrowing rule selected by tier lowers the mirror's `max_tier` below that tier (or closes the profile for `read`), so a destructive tool that appears after the downgrade is still refused, and every `tools.allow` entry is removed from that mirror profile; when the anonymous binding or its target changes the closed mirror points `anonymous_profile` at the generated closed profile
- [x] T027 [P] [US1] Mirror load test in `internal/config/policy_mirror_test.go`: `policy_file` and `policy_mirror` round-trip; a hand edit of mirrored `profiles` is detected, reported and rewritten
- [x] T028 [US1] Binding read-path tests in `internal/server/profile_resolver_policy_test.go`: after authentication the `AuthContext` pin and mode come from the document for API-key clients, agent tokens and browser-login clients; a stored pin that disagrees is ignored by `ResolveProfileV3`, URL admission, `set_profile` (`pinAllowsSelection`) and the binding guard alike; a binding to a missing profile resolves deny-all; plus the AST inventory test `internal/server/stored_pin_readers_test.go` listing every read of a stored `.ProfilePin` / `.ProfileMode` and of `LoadOAuthBindings`, allowed only in the mirror reconciler, the migration and display views; an AST test that every `AuthContext` construction site for a credential calls `ApplyPolicyBinding`; a REST request and an SSE stream with a token whose stored pin is stale are scoped by the document; an expired client binding does not keep anonymous access closed
- [x] T029 [US1] Staged-commit test in `internal/runtime/policy_funnel_test.go`: every existing write (profile create / update / rename / delete, `client set-profile`, lock / unlock, token mint with a profile, connect with a profile, rotation, forget, anonymous-profile config patch) makes exactly one revision; mint or connect with a profile writes the binding before the credential exists and removes it when the mint fails; reconnect with a different profile, without deadlock on the binding-write lock, in the three directions of research R8 (narrower or equal: bind first, then rotate; wider: rotate and finalize, then bind; mixed: reconnect hold `{target_profile}` plus sentinel stored pin on the credential record, rotate, bind, remove the hold; a stop after staging leaves a previous release at deny-all; a target binding applied through the policy API between `Issue` and `Commit` does not let the old secret use the target profile; a stop between the binding commit and the hold cleanup leaves the client working under the new profile after restart; still exactly one revision, and not refused by the binding guard when the anonymous profile shares a read tool with the client), with a failure injected at every step asserting that neither secret ever authenticates under a profile wider than both the old and the requested one, including a staged secret used before finalization; forget revokes first, then removes the binding; the `policy_change` row is written in the commit transaction (a crash right after the commit still has the row); crash injection after each step of research R8 (stage, closed mirror, file exchange, commit, final mirror) recovers at startup to exactly the old or the new policy, rolling forward when the file equals the pending bytes; a write that returned an error never appears after restart; a failed mint leaves no credential; at every crash point the stored pins are the sentinel or final and changed mirror profiles are closed or final; a legacy `PUT /profiles/{name}` that changes only the title keeps a document-only `require` rule
- [x] T030 [P] [US1] Guard test in `internal/runtime/config_funnel_test.go`: `MutateConfig` rejects a change to `profiles` or `anonymous_profile` once the policy store is active; the existing `anonymous_profile` config patch still succeeds because it is routed to the funnel in the same change
- [x] T031 [P] [US1] Fingerprint test in `internal/server/policy_fingerprint_test.go`: the cache stamp keeps profile and pin and now changes with the revision id; an entry cached under `/mcp/p/full` is refused under `/mcp/p/restricted` at the same revision (FR-028a)
- [x] T032 [US1] Downgrade test `internal/server/policy_downgrade_e2e_test.go` (build tag `e2e`, skipped without the binary): fetch the last release before this slice, run it against migrated data directories (plain; binding guard active; anonymous profile present) with `DOCKER_HOST` pointed at a dead socket, and assert no cell of the matrix is wider (FR-064, SC-006); also asserts the old binary ignores `policy_file` and `policy_mirror`
- [x] T033 [P] [US6] Health test in `internal/httpapi/status_policy_test.go`: `/status` carries `policy: {state, revision, error, path}` for `ok`, `invalid_file`, `conflict_file`, `mirror_edited`, `no_policy`

### Implementation

- [x] T034 [P] [US1] Buckets and models in `internal/storage/policy_revisions.go` and `internal/storage/policy_proposals.go` (the proposals bucket is created here and used in slice 3), `Manager` wrappers
- [x] T035 [US1] Config fields `PolicyFile` and `PolicyMirror` in `internal/config/config.go` (five wiring points), flag `--policy-file` in `cmd/mcpproxy/main.go`, path resolution relative to the config file directory
- [x] T036 [US1] `internal/policy/mirror.go`: `Mirror(doc, guardState) (profiles []config.ProfileConfig, anonymous string)` with the generated closed anonymous profile; tier-selected rule projection (data-model §2)
- [x] T037 [US1] `internal/runtime/policy_store.go`: load at startup, head revision, immutable `*policy.Compiled` snapshot behind an atomic pointer, health state, `Snapshot()` accessor
- [x] T038 [US1] `internal/runtime/policy_migrate.go`: first-start migration with backup, idempotence marker, failure handling
- [x] T039 [US6] `internal/runtime/policy_watch.go`: watch the policy file from `startConfigFileWatcher` with the same self-write suppression; `reconcileFile()` (raw-byte hash against the head) used by the watcher and by the funnel; `internal/runtime/policy_fileswap_{linux,darwin,windows,other}.go` with the atomic exchange, the never-overwrite fallback (move aside, exclusive create, bounded retry) and the conflict file (research R9)
- [x] T040 [US1] `internal/runtime/policy_funnel.go`: `MutatePolicy(ctx, actor, door, baseRev, mutate)` (acquires the binding-write lock) and `mutatePolicyLocked` (for callers that hold it) with the staged commit of research R8 (stage: `policy_pending` holding the document, file hash and the `policy_change` row, plus sentinel pins in both binding stores; closed config mirror incl. the anonymous target; file exchange; commit: revision, head, final pins, `policy_change` row; publish one `PolicySnapshot`; final mirror; session notification); the funnel carries no credential operations, rollback on error, recovery at startup, the existing `CheckBindingGuard`; base check optional in this slice
- [x] T041 [US1] Move `internal/runtime/profiles_service.go` and `internal/runtime/clients_service.go` (including `setOAuthBindingLocked` in `clients_service_oauth.go`, mint, rotation, forget) from `MutateConfig` to `MutatePolicy`, sequencing credential work around the policy write as research R8 says (binding first on mint and connect, with removal on a failed mint; credential first on forget; reconnect with a different profile ordered by direction as research R8 says, with the reconnect hold `{target_profile}` on the credential record (`internal/storage/client_credentials.go`; in effect in `ApplyPolicyBinding` while the record has a pending secret or the document binding differs from the target; stale holds removed in `internal/runtime/clients_service_reconcile.go`) for the mixed direction, using `mutatePolicyLocked`, because the connect `Commit` path already holds the non-reentrant binding-write lock); add the legacy adapter `policy.PatchFromProfileConfig` in `internal/policy/ops.go` (Spec 108 fields replaced, unconditional glob rules replaced with ids kept where the pattern is unchanged, all other rules and `capabilities.policy` kept); keep return shapes and add the revision id
- [x] T042 [US1] `internal/runtime/config_funnel.go`: reject `profiles` / `anonymous_profile` changes when the store is active; route the anonymous-profile config patch to the funnel
- [x] T043 [US1] `internal/server/profile_tool.go` `profileIndexFor`: build the index from the store's projection instead of `cfg.Profiles`; key the cache by revision id; one immutable `PolicySnapshot{Revision, Compiled, Profiles, AnonymousProfile}` behind one atomic pointer, captured once per request by `ApplyPolicyBinding` and used by the resolver and by REST / SSE pin scoping (`internal/httpapi/pin_boundary.go`); inventory test of `cfg.Profiles` / `cfg.AnonymousProfile` readers on request paths; test: a revision that moves a token from profile A to B while widening A never yields a request with pin A and the new reach of A
- [x] T044 [US1] Binding injection: `runtime.ApplyPolicyBinding(authCtx)` overwrites `ProfilePin` / `ProfileMode` from `Compiled.Bindings` by caller identity and is called at every place an `AuthContext` is built for a credential: the MCP authentication paths in `internal/server`, the REST middleware (`internal/httpapi/server.go:862`) and the SSE scope rebuild (`internal/httpapi/sse_scope.go:53`); the binding guard (`bindingGuardActive`, `runtime.GuardState`) takes profile and mode from the document and keeps reading credential records for liveness only (revoked, expired, `GuardBound`, `internal/runtime/binding_guard.go:119–137`) (FR-029)
- [x] T045 [US1] Fingerprint: add the revision id to the stamp inputs where `CompiledPolicy.Fingerprint` is consumed (cache authorization and Spec 108 FR-027 sites in `internal/server`)
- [x] T046 [P] [US6] `/status` policy block in `internal/httpapi/server.go`, `cmd/mcpproxy/doctor_profiles.go` report, tray reads the existing health summary (no Swift change)
- [x] T047 [P] [US1] Docs: `docs/features/policy.md` (file location, migration, backup, hand editing, invalid file behaviour, downgrade), `docs/configuration/config-file.md` (`policy_file`, the generated mirror), `docs/features/profiles.md` pointer; add one line to `CLAUDE.md` "Recent Changes" by hand

**Checkpoint**: PR 2. Run the full Spec 108 matrix; no decision differs.

---

## Phase 4: Slice 3 — Submit, update, proposals, policy-change activity (US3 P1, US4 P2)

**Goal**: one document to submit and update on REST, CLI and MCP, with conflicts, history, rollback and proposals; every change is in the activity log.

**Independent test**: drive add / edit / remove / rollback through the three doors on a scratch core and compare content hashes; a scoped proposer cannot widen.

### Tests first

- [x] T048 [US4] Classifier table test in `internal/policy/classify_test.go`: every narrowing kind of FR-031(a); at least 30 widening cases including any `bindings` change, any `classify` change, any `unannotated` change, `max_tier` lowered with `unannotated` unset, edit of an existing rule; guard-state cases in both directions (an edit that makes a binding bypassable; a rule added to the anonymous profile that lifts the deny-all hold) are widening. Door test in `internal/runtime/policy_funnel_classify_test.go`: each widening case from an administrator credential through MCP → proposal; a scoped proposer's widening rule operation on its own profile → proposal; a scoped proposer's binding, `classify`, server, other-profile or whole-document change → refused (SC-004)
- [x] T049 [US3] Funnel base-check test in `internal/runtime/policy_funnel_base_test.go`: stale base → conflict naming the head; rollback to equal content still makes a new id and invalidates an older base (FR-030)
- [x] T050 [US4] Proposal test in `internal/runtime/policy_proposals_test.go`: widening from a proposer → stored, nothing in force; approve with current base → applied revision; approve after any later revision → `proposal_stale`; rebase of a per-rule proposal; whole-document proposal cannot rebase; 200-pending cap; prune 90 days after close; ownership by `CredentialID` (the authenticating credential: token record id, or OAuth grant id for a browser-login session even when the client also has a token record): a re-created token with the same name, or a later login of the same browser client, does not own the old proposal, which shows "proposer revoked"
- [x] T051 [P] [US3] REST contract tests in `internal/httpapi/policy_test.go` for every route of `contracts/rest-api.md`: `428` without `If-Match`, `409`, `422` with issue paths, `202` for a proposal, `403` under `read_only_mode` and `disable_management`, JSON and YAML bodies
- [x] T052 [P] [US4] REST authorization tests in `internal/httpapi/policy_scope_test.go` and a row for every new route in `internal/httpapi/scope_route_table_guard_test.go`: admin; proposer (per-rule ops on its own effective profile only: ops on another profile, a `bindings` change, `PUT /policy` and a document in `validate` / `diff` are refused; responses contain only the effect of its ops, never another profile's rule ids); scoped without the capability (reads only `view=effective`); other scoped callers
- [x] T053 [P] [US3] Same-hash test in `internal/server/policy_doors_e2e_test.go`: the same change through REST, the CLI binary and the MCP `policy` tool yields the same content hash (SC-003)
- [x] T054 [P] [US4] MCP tool tests in `internal/server/mcp_policy_tool_test.go`: visibility by capability, every operation of `contracts/cli-and-mcp.md`, a widening `submit` from an admin credential becomes a proposal, global gates block mutations (FR-032, FR-037)
- [x] T055 [P] [US4] `profiles` tool test in `internal/server/mcp_profiles_tool_proposal_test.go`: widening `create` / `update` / `assign` return a proposal and change nothing; narrowing ones apply (FR-032)
- [x] T056 [P] [US3] Activity test in `internal/runtime/policy_change_activity_test.go`: one `policy_change` row per attempt for applied write, hand edit, migration, rollback, proposal created / approved / rejected / stale, rejected write, invalid file; fields of `PolicyChangeRef` (SC-012)
- [x] T057 [P] [US3] Activity read-door tests: `policy_change` in list filter, detail, export JSON Lines, CSV, CLI `--type policy_change`, SSE; scoped callers never receive it (extend `internal/httpapi/activity_test.go` and the admin-only type test)
- [x] T058 [P] [US3] Existing-door contract tests stay green and gain an assertion on `policy_revision`; optional `If-Match` is honoured (`internal/httpapi/profiles_*_test.go`)
- [x] T059 (slice 3: live and candidate document, no side effects, scoped caller limited to itself — `TestPolicyExplain_CandidateDocument`; "omitted arguments vs {}" waits for argument rules in slice 4) [P] [US3] Explain test in `internal/httpapi/policy_explain_test.go`: live and candidate document, no side effects (no activity row, no budget), omitted arguments vs `{}`, scoped caller limited to itself and visible tools (FR-023)
- [x] T060 [P] [US3] CLI tests in `cmd/mcpproxy/policy_cmd_test.go`: flags, `--help-json`, output formats, exit codes; `show` prints `# revision: N`, `apply` / `diff` take the base from that line, refuse a file without it unless `--base N|head` is given

### Implementation

- [x] T061 [US4] `internal/policy/classify.go`: `Classify(changes, guardBefore, guardAfter) Label` and `GuardState(compiled, cfg)` returning per-binding bypassability and the anonymous hold as a comparable value (research R14)
- [x] T062 [US3] Funnel: mandatory base check for the new doors, classification against the caller and the door, `Outcome{Revision | Proposal}` in `internal/runtime/policy_funnel.go`
- [x] T063 [US4] `internal/runtime/policy_proposals.go`: create, list, get, approve, reject, rebase, lazy `stale`, caps and pruning; `Actor.CredentialID` stored and compared
- [x] T064 [US3] Per-rule patch `ApplyOps(doc, ops)` in `internal/policy/ops.go` (add / replace / remove, atomic, validated as a whole)
- [x] T065 [US3] Rollback and history in `internal/runtime/policy_store.go`
- [x] T066 [US3] Activity: `ActivityTypePolicyChange` and `PolicyChangeRef` in `internal/storage/activity_models.go`, mirror in `internal/contracts/activity.go`, admin-only list, emit in `internal/runtime/event_bus.go`, persist in `internal/runtime/activity_service.go`, every read door, terminology goldens
- [x] T067 [US3] REST handlers in `internal/httpapi/policy.go` and registration in `internal/httpapi/server.go`; capability check helper for proposers; swagger annotations
- [x] T068 (slice 3: `runtime.CandidateView` + `MCPProxyServer.ExplainCandidate`, same access chain over the candidate's projected profiles and bindings) [US3] Explain on a candidate document: extend `ProfilesService.Explain` / `AccessEvaluator.Evaluate` (`internal/server/access_chain.go`) to take a `*policy.Compiled`
- [x] T069 [US3] CLI in `cmd/mcpproxy/policy_cmd.go`: `show`, `diff`, `apply`, `rule add|set|rm|show`, `explain`, `history`, `rollback`, `proposals …`, `migrate`; `cmd/mcpproxy/activity_cmd.go` `--type policy_change`
- [x] T070 [US4] MCP tool in `internal/server/mcp_policy_tool.go` with the visibility filter (re-run at `tools/call`) and the description text that explains proposals
- [x] T071 [US4] `internal/server/mcp_profiles_tool.go`: route mutations through the classified funnel; note in `specs/108-profiles-v3/contracts/mcp-tools.md`
- [x] T072 [US4] `capabilities.policy` in validation, projection and `ProfileResolution`; default off
- [x] T073 [P] [US3] `make swagger`, `go run ./cmd/generate-types`, SSE events `policy.changed` and `policy.proposal`
- [x] T074 [P] [US3] Docs: `docs/cli/policy-commands.md`, `docs/api/rest-api.md` (policy section), `docs/features/policy.md` (submit, update, proposals, history), `docs/features/activity-log.md` (`policy_change`), sidebar

**Checkpoint**: PR 3.

---

## Phase 5: Slice 4 — Argument rules, CEL, refusals, rule references, fixes (US2 P1, US7 P2)

**Goal**: keep a tool and refuse the dangerous call on every door; every refusal names its rule and revision; a fix can be suggested from a refusal.

**Independent test**: the matcher case table through every dispatching door against a counting fixture server; `policy explain` and the refusal name the same rule; `policy suggest --from` makes the call pass.

### Tests first

- [x] T075 [US2] Door-inventory AST test `internal/server/policy_door_inventory_test.go`: every `.Decide(` call in `internal/server`, `internal/httpapi`, `internal/jsruntime` is in a table marked `listing` or `call`; every `call` site uses `decideCallPolicy` and its dispatch path calls `askBeforeDispatch` after the approval, quarantine, enabled / disabled-tool and token gates (the single-server surface shares `makeDirectModeHandler`; the table says so and the door test exercises both routes)
- [x] T076 [P] [US2] Shared case table `internal/policy/testdata/argument_matcher_cases.json` and `internal/policy/matcher_test.go`: every matcher kind × holds / fails / unevaluable; absent argument with and without `optional`; path through array or scalar; whole-value vs scalar kinds; the Spec 127 path table (≥ 14 path values incl. `..`, `~`, lookalike prefix, `//`, backslash, NUL, 4 KiB + 1); regex full match; evaluation budget
- [x] T077 [P] [US2] CEL tests in `internal/policy/cel_test.go`: type check at validation, non-boolean rejected, cost limit → unevaluable, missing field → unevaluable, `has()` works, variables `args` / `tool` / `subject` / `profile` only, no clock; `profile == "ops"` type-checks (string); `tool.annotations.destructive_hint` is available
- [x] T078 [US2] Decision tests in `internal/policy/decide_test.go`: the seven steps; deny beats allow; a call matching unconditional deny `z` and conditional deny `a` reports `a` (first by id across both kinds) and an unconditional deny always carries its rule id; `allow_conditions_failed`; unevaluable per effect (FR-013); order independence under 100 shuffles (same decision and reported rule, FR-012); listing projection ignores conditional deny / require and admits on conditional allow
- [x] T079 [P] [US2] Rule-aware guard tests in `internal/policy/guard_test.go` and `internal/server/profile_binding_guard_rules_test.go`: (i) bound profile's conditional rule missing on the anonymous side, (ii) conditional allow only on the anonymous side for a tool neither admits, (iii) rule reading `subject` or `profile`, tier-selected rule with different classifications, and migrated unconditional configurations keep their Spec 108 guard state (FR-018) (4a: library part done: `internal/policy/guard_test.go`)
- [x] T080 [US2] Door test `internal/server/policy_argument_doors_test.go`: the case table through `call_tool_*`, the direct surface, `/mcp/s/<server>`, a nested `code_execution` call and REST replay against a counting fixture server; refused calls reach the upstream 0 times; dispatched arguments equal checked arguments (SC-002, FR-014)
- [x] T081 [P] [US2] Gate pairing test `internal/server/policy_never_wider_test.go`: an `allow` rule paired with a token permission, a quarantined tool, an unapproved tool, a disabled server, `disabled_tools`, `enabled_tools` and each global gate is still refused (FR-017)
- [x] T082 [P] [US2] Refusal contract test `internal/server/policy_refusals_test.go` with a golden file: shape of `contracts/rest-api.md`, every reason, rule id, revision id, decision id resolves to the activity row, no profile name, no argument value (FR-020, SC-008)
- [x] T083 [P] [US7] Activity rule-reference tests: `PolicyRule` on the row, arguments stored as on a tool-call row (masking applied), filters `rule_id` and `policy_revision`, export and CSV columns, CLI flags, scoped masking to `blocked_by_policy` with no rule, step or effect (extend `internal/httpapi/activity_test.go`, `cmd/mcpproxy/activity_cmd_test.go`) and the SSE stream; a scoped reader filtering by a foreign rule id gets zero rows and a zero count
- [x] T084 [P] [US7] Rule-reference route test in `internal/httpapi/policy_rule_ref_test.go`: source text and line range for the head and for a kept revision, `current: false` when changed, `revision_not_kept`, scoped visibility (FR-021a)
- [x] T085 [P] [US2] `describe_tool` and effective-tools tests: applicable rules listed for visible tools only (`internal/server/mcp_describe_policy_test.go`, `internal/httpapi/profile_effective_tools_test.go`)
- [x] T086 [US7] Suggestion tests in `internal/policy/suggest_test.go` and `internal/httpapi/policy_suggest_test.go`: list-extension, bound-raise, conditional allow and rule-removal candidates; two rules refusing one call → multi-op candidates; every candidate verified with `EvaluateCall` (a call that a disabled tool, quarantine, token permission or argument-schema validation would still refuse returns no candidate and names the gate); a 600-byte string argument is stored whole and yields a verified candidate; `args_complete: false` (a masked secret, or arguments over the 16 KiB cap) → empty list with the note; a candidate after which a matching `ask` rule would still apply is never returned: the answer names the `ask` rule in a note and offers the operation on that rule as a widening candidate; non-policy refusal and foreign refusal → uniform not-found; labels; the candidate's base is the revision it was verified on and a rule edit in between makes `--apply` conflict; submit by a proposer → proposal (FR-037a) (4a: library part done: `internal/policy/suggest_test.go`, verify callback stands in for `EvaluateCall`)
- [x] T087 [P] [US2] Benchmark `internal/policy/decide_bench_test.go` for 200 rules and a CI-independent assertion script documented in quickstart (FR-016) (4a: library part done: benchmark and the opt-in `MCPPROXY_POLICY_BUDGET=1` percentile check, recorded in research R11; quickstart line left for 4b)
- [x] T088 [P] [US2] qapilot: new block reasons in the model and one scenario per reason in `internal/qapilot/`
- [x] T089 [P] [US2] Mirror test extended to conditional rules: narrowing rule → its tools denied in the mirror; conditional allow → grant dropped; guard cases keep the old binary closed (FR-063); downgrade e2e gains a data directory with argument rules on bound and anonymous profiles

### Implementation

- [x] T090 [US2] Measure the `mcpproxy` binary before and after adding `cel.dev/cel-go` v0.33.4; record it in `research.md` R11; stop and ask the maintainer above 8 MB
- [x] T091 [US2] `internal/policy/matcher.go`: path resolution, the three-valued result, every kind, path dialect and cleaning (port the Spec 127 definitions), per-call budget (4a: in `internal/policy/matcher_eval.go`)
- [x] T092 [US2] `internal/policy/cel.go`: environment, compile, cost limit, program cache on `CompiledRule`
- [x] T093 [US2] Validation and feature set: open `args` and `cel` in `internal/policy/validate.go`; `require` rules; warnings for conditional allow under the cap and disjoint requires (4a: library part done: matchers, CEL type check and warnings validated, `Compile` accepts `args`/`cel`; the FR-004 gate in `Validate` stays closed until 4b wires every door)
- [x] T094 [US2] `internal/policy/compile.go`: keep **every** rule with its id per effect (unconditional glob allow / deny as well, so `DecideCall` can name them); `Listing` projection with conditional allow globs added; selectors by glob and, for `require` / `ask` / `limit` / conditional `deny`, by profile tier
- [x] T095 [US2] `internal/policy/decide.go`: `DecideCall` steps 2–5 (limit and ask are no-ops until slices 6 and 7), reported-rule ordering
- [x] T096 [US2] `internal/policy/guard.go` and the call from `bindingBypassable` in `internal/server/profile_binding_guard.go` (4a: library part done: `internal/policy/guard.go`)
- [x] T097 [US2] `internal/policy/mirror.go`: projection rules for conditional constructs
- [x] T098 [US2] Block-reason constants in `internal/profile/contract.go` and `internal/contracts/activity.go`, terminology and enum goldens, `go run ./cmd/generate-types`
- [x] T099 [US2] `internal/server/policy_refusals.go` (shape and texts) and `internal/server/policy_decide.go` (`decideCallPolicy`: decision, activity emission with an emitter-generated id, refusal)
- [x] T100 [US2] Durable rows: write rule-refusal `policy_decision` rows synchronously with `storage.SaveActivity` from `decideCallPolicy`, with the id generated there (`policy_change` rows for applied writes are already in the funnel's commit transaction; proposal, rejected-write and file-state rows are written synchronously), and emit the bus event afterwards for SSE and the usage aggregate only (`internal/server/policy_decide.go`, `internal/runtime/event_bus.go`, `internal/runtime/activity_service.go`); burst test: 5,000 refusals with a blocked subscriber, every returned decision id resolves; refusal-path benchmark
- [x] T101 [US2] Doors: call `decideCallPolicy` from `handleCallToolVariant` (`internal/server/mcp.go`), `makeDirectModeHandler` (`internal/server/mcp_routing.go`), the single-server call path, `ReplayToolCall` (`internal/server/server.go`); place `askBeforeDispatch` after the tool-approval gate (near `mcp.go:3698`) and the other existing gates on each path
- [x] T102 [US2] Nested calls: extend `jsruntime.ToolGateFunc` to `func(server, tool string, args map[string]any) (string, ToolGate)` and pass the call's arguments from the bridge (`internal/jsruntime`); decide in `options.ToolGateFunc` (`internal/server/mcp_code_execution.go`) with `decideCallPolicy`; call `askBeforeDispatch` in the bridge before `CallToolWithGate` dispatches; update `internal/jsruntime/gate_test.go`
- [x] T103 [US7] `PolicyRuleRef` on `ActivityRecord` with the upstream arguments (after `args_json` unwrapping, masked like a tool-call row, 16 KiB cap, `args_complete`); one function `policyRuleVisible(viewer, record)` applied in the storage filter stage (so `rule_id` / `policy_revision` filters and counts never match rows the viewer may not see the rule of), detail, export, CSV and the SSE projection; for other rows drop the rule reference, step and effect and rewrite `block_reason` and the reason metadata to `blocked_by_policy` (`internal/storage/activity_models.go`, `internal/httpapi/activity.go`, SSE projection); CLI flags
- [x] T104 [US7] `GET /policy/rules/{profile}/{id}` in `internal/httpapi/policy.go` and `policy rule show` in the CLI
- [x] T105 [US2] `describe_tool` (`internal/server/mcp_describe_direct.go` and the describe handler) and effective-tools (`ProfilesService.EffectiveTools`) list applicable rules
- [x] T106 [US2] `EvaluateCall(candidatePolicy, caller{kind, client id, credential}, server, tool, args, door)` in `internal/server/access_chain.go`: the existing evaluator's gates, Spec 085 argument-schema validation, then `DecideCall`, no side effects; used by explain with sample arguments (`ProfilesService.Try` / `Explain`) and by suggestions; body-only arguments kept out of request logs
- [x] T107 [US7] `internal/policy/suggest.go` and `POST /policy/suggest`, `policy suggest --from [--apply N]`, MCP `suggest` operation with ownership and visibility checks (4a: library part done: `internal/policy/suggest.go`)
- [x] T108 [P] [US2] `make swagger`, generated types
- [x] T109 [P] [US2] Docs: `docs/features/policy.md` (rules, matchers, CEL, evaluation order, what regex is not for, examples for force-push / workspace / refund), `docs/features/activity-log.md` (rule reference), `docs/cli/policy-commands.md` (`explain`, `suggest`, `rule show`), `docs/features/profiles.md`
- [x] T110 [P] [US2] Mark `specs/127-profile-argument-rules/spec.md` definitions as ported (one line pointing to `internal/policy/matcher.go`)
- [x] T111 [US2] Run quickstart "Slice 4" by hand on a scratch core and attach the output to the PR

**Checkpoint**: PR 4.

---

## Phase 6: Slice 5 — Web UI (US5 P2, US7 P2)

**Goal**: the Profiles page edits rules; blocked rows link to the rule and offer a fix.

**Independent test**: Playwright sweep per `docs/development/web-ui-verification.md`; result compared with `mcpproxy policy show`.

- [x] T112 [US5] Function inventory of `frontend/src/views/Profiles.vue`, `ProfileEditor.vue` and `frontend/src/components/profiles/*` written to `specs/149-policy-language/webui-inventory.md` (every action, field, link and state), to be ticked at T127 (FR-044)
- [x] T113 [P] [US5] Vitest `frontend/tests/unit/policy-rule-form.spec.ts`: rule ↔ form mapping for every effect and matcher kind; unknown constructs are kept unchanged on save
- [x] T114 [P] [US5] Vitest `frontend/tests/unit/policy-save-flow.spec.ts`: diff shown before send, base revision sent, conflict → reload offer, `202` proposal message
- [x] T115 [P] [US7] Vitest `frontend/tests/unit/policy-activity-rule.spec.ts`: rule reference rendering, "differs from current policy", "no longer stored", "Fix this" with zero and several candidates
- [x] T116 [US5] API functions in `frontend/src/services/api.ts` for every policy route; regenerated types in `frontend/src/types/`
- [x] T117 [P] [US5] `frontend/src/components/policy/RuleList.vue` and `RuleForm.vue`
- [x] T118 [P] [US5] `frontend/src/components/policy/MatcherEditor.vue` (one row per argument path, kind picker, `optional`) and the `when` field with live validation through `POST /policy/validate`
- [x] T119 [P] [US5] `frontend/src/components/policy/PolicySource.vue` (read-only source with line highlight; read-only blocks for constructs the form does not know)
- [x] T120 [US5] `frontend/src/components/policy/PolicyDiffDialog.vue` with the backup notice; wire Save in `ProfileEditor.vue` (FR-041)
- [x] T121 [P] [US5] `frontend/src/components/policy/RevisionHistory.vue` (list, diff, rollback) and `ProposalsPanel.vue` (diff, proposer, Approve / Reject / Rebase) on `Profiles.vue`
- [x] T122 [US5] "Try it" with sample arguments in `frontend/src/components/profiles/ProfileTryPanel.vue`
- [x] T123 [US7] `frontend/src/components/policy/RuleReference.vue` on blocked rows in `frontend/src/views/Activity.vue`; deep link `/profiles/:name?rule=<id>&revision=<n>` in `frontend/src/router/index.ts` and `ProfileEditor.vue`
- [x] T124 [US7] `frontend/src/components/policy/FixFromRefusalDialog.vue` and `policy_change` rows with diff / proposal links in `Activity.vue`
- [x] T125 [P] [US5] Policy health banner (invalid file, conflict file, mirror edited) on `Profiles.vue`
- [x] T126 [US5] Playwright sweep and HTML report per `docs/development/web-ui-verification.md`; screenshots of the Chrome window for the PR
- [x] T127 [US5] Tick every line of `webui-inventory.md`; fix anything lost
- [x] T128 [P] [US5] Docs: `docs/web-ui/` page for the rule editor, `docs/web-ui/activity-log.md` (rule link, Fix this)

**Checkpoint**: PR 5.

---

## Phase 7: Slice 6 — `limit` (US8 P3)

- [x] T129 [P] [US8] Budget tests in `internal/policy/budget_test.go`: sliding window (five calls under `per_minute: 5`, a sixth 12 seconds later is refused, the sixth passes once the first leaves the window), `per_hour`, reserve / release, concurrent reservations with one unit left dispatch exactly one, lowering a spent rule to `per_minute: 2` grants no fresh units, 5 → 2 → 5 within the window admits no extra call, changing `per_minute: 1` to `per_hour: 5` starts the budget spent for one hour, budgets of removed rules dropped
- [x] T130 [US8] Door tests in `internal/server/policy_limit_test.go`: sixth call refused with `rate_limited`, rule id and `retry_after_seconds`; separate budgets for a bound token and a URL-selected token; restart resets; a call refused later gives its unit back
- [x] T131 [US8] `internal/policy/budget.go`: sliding-window counter keyed by (caller identity, profile, rule id), timestamps kept across a same-unit limit change, spent-for-one-window on a unit change
- [x] T132 [US8] Step 6 in `internal/policy/decide.go` and release handling in `internal/server/policy_decide.go`; open the `limit` feature in validation (6a: library part; 6b: one store per core in `internal/server/policy_limit.go`, synced on every publish, released on every non-dispatch path, previews for explain and suggestions)
- [x] T133 [P] [US8] Mirror rule (a `limit` rule denies its tools in the mirror), guard comparison of limits, classifier "lowering a limit" case with tests (6a: guard comparison; mirror (`mirror.go`, `TestMirror_InexpressibleRulesNeverWider`) and classifier (`ruleNarrowed`, "lower a limit" case) arrived with slices 2 and 3)
- [x] T134 [P] [US8] Rule form: `limit` block in `frontend/src/components/policy/RuleForm.vue` with a vitest case (came with 5a: `policy-rule-form.spec.ts`; enforced since 6b)
- [x] T135 [P] [US8] Suggestion "raise the limit" candidate and its test
- [x] T136 [P] [US8] Docs section in `docs/features/policy.md` (6a: written as "defined, not enforced yet"; 6b: enforced wording, doors, refusal shape, release, previews)

**Checkpoint**: PR 6.

---

## Phase 8: Slice 7 — `ask` (US9 P3, gated)

### Part A — compatibility test (its own PR)

- [X] T137 [US9] Test tool `cmd/elicitation-compat/main.go`: a stand-alone MCP server with one tool that sends (1) a plain confirm with an empty schema and (2) the form with the required `approve` boolean, and logs capability, protocol generation, action, content and timing
- [X] T138 [US9] Run it against Claude Code, Claude Desktop, Cursor, VS Code with Copilot, Codex CLI, Windsurf and Gemini CLI; for each record in `specs/149-policy-language/elicitation-compat.md`: client version, capability declared, prompt shown to a person, whether the model can answer without a person, behaviour on decline / cancel / timeout, modern-protocol or not. *Done 2026-12-17 for Claude Code 2.1.318, Codex CLI 0.178.0 and Cursor CLI 2026.12.15 (plus opencode and Gemini CLI handshakes). Not run: Claude Desktop, VS Code with Copilot, Cursor / Grok Build app (need a person in a GUI), Windsurf (not installed); Gemini CLI never reached a model. The maintainer decided 2026-12-17 to proceed; untested clients are unsupported.*
- [X] T139 [US9] Derive the supported-client list from the table (a client where the model can answer is unsupported)
- [X] T140 [US9] **Stop point**: report the table to the maintainer and wait for the decision to proceed with part B (decided 2026-12-17: proceed with Claude Code and Codex CLI)

### Part B — `ask`

- [X] T141 [P] [US9] Tests in `internal/server/policy_ask_test.go` with fixture clients: supported client accepts with `approve: true` → dispatched once; accept with `approve: false`, decline, cancel, 120 s timeout → `approval_denied`; no elicitation capability, unsupported client, regular agent token reporting a supported name, anonymous, admin key, REST replay → `approval_unavailable` and nothing sent
- [X] T142 [P] [US9] Re-check tests: token revoked, `deny` rule added, or limit spent while the prompt is open → the accepted call is refused; the limit unit is charged at dispatch time (FR-050)
- [X] T143 [P] [US9] Tests: rendered arguments over 4 KiB → `approval_unavailable`; nested `code_execution` call prompts on the originating session; one prompt per session with a queue of 4
- [X] T144 [P] [US9] Validation test: `ask` rejected unless the gate is open; activity rows for request and answer carry no argument values
- [X] T145 [US9] `SessionInfo` elicitation capability and protocol generation in `internal/server/session_store.go` and the initialize capture in `internal/server/mcp.go`
- [X] T146 [US9] Config `policy_ask_clients` (five wiring points) with the default list from T139
- [X] T147 [US9] `internal/server/policy_ask.go`: supported-session check by client credential, prompt (form of `contracts/cli-and-mcp.md`), wait, per-session queue
- [X] T148 [US9] Step 7 in `internal/server/policy_decide.go`: release the limit unit while waiting, re-run the credential check and steps 1–6 after acceptance
- [X] T149 [US9] Open the `ask` feature in `internal/policy/validate.go`; mirror rule (an `ask` rule denies its tools in the mirror); guard and classifier cases
- [X] T150 [P] [US9] Rule form for `ask` and the approval rows in `Activity.vue`, with vitest
- [X] T151 [P] [US9] qapilot scenarios for `approval_denied` and `approval_unavailable`
- [X] T152 [P] [US9] Docs: `docs/features/policy.md` "Ask a person" including what it does not protect against (FR-053) and the supported-client table
- [X] T153 [US9] End-to-end run with one real supported client; attach a recording to the PR. *Done 2026-12-17: isolated core (scratch data dir, port 18393) with fixture clients over HTTP (approve, decline, approve false, cancel, unsupported client, no elicitation, `/mcp/s/<server>`, `code_execution`, upstream elicitation relay), and Claude Code 2.1.318 interactive in a private tmux server (one approval, one decline; terminal captures in the PR). The client-facing surfaces serve only 2025-06-18 / 2025-11-25 (Spec 058 FR-028), so the 2026-07-28 form is covered by in-process tests only. Codex CLI was not driven.*

**Checkpoint**: PR 7b.

---

## Phase 9: Polish

- [x] T154 [P] Success-criteria sweep: one line per SC-001…SC-013 in the tracking issue with the test or measurement that proves it. *Done 2026-12-17 (comment on #2264); added `TestPolicyChangeActivity_EveryDoorOneRow` (SC-012) and `TestPolicyArgumentRules_RefusalAndExplainNameTheSameRule` (SC-008).*
- [ ] T155 [P] SC-007 check: a person not involved in the work writes the force-push and workspace rules from `docs/features/policy.md` alone in under five minutes
- [ ] T156 Blog post and docs link from `mcpproxy.app` (after PR 4 is released), using published `docs.mcpproxy.app` URLs
- [x] T157 Close out: update `specs/149-policy-language/spec.md` status to Implemented, and Spec 108's contracts with pointers to the policy contracts

---

## Dependencies

```text
Setup → Slice 1 → Slice 2 → Slice 3 → Slice 4 → Slice 5
                                        ├──────→ Slice 6
                                        └──────→ Slice 7a → (maintainer decision) → Slice 7b
```

- Slice 5 needs the routes of slices 3 and 4. Slices 6 and 7 need `DecideCall` (slice 4) and are independent of each other and of slice 5, except T134 and T150, which need the rule form of slice 5 (do them in a follow-up commit when slice 5 has not merged yet).
- Slice 7a has no dependency and can start any time; doing it early de-risks slice 7b.
- Story completion: US1 after slice 2; US6 after slice 2; US3 and US4 after slice 3; US2 after slice 4; US7 after slice 5 (backend part after slice 4); US5 after slice 5; US8 after slice 6; US9 after slice 7b.

## Parallel work inside a slice

- Slice 1: T003–T006 and T008–T010 are independent test files; T014 and T020 are independent of the Go types once T011 exists.
- Slice 2: T021, T024, T026, T027, T030, T031, T033 in parallel; T034 and T046–T047 in parallel with the store work.
- Slice 3: T051–T060 are separate files; implement in the order T061 → T062 → T063/T064 → T067 → T069/T070.
- Slice 4: T076, T077, T079, T081–T085, T087–T089 in parallel; T091 and T092 in parallel; doors (T101, T102) after T099.
- Keep at most two PRs in review at once; merge each slice before stacking the next.

## Implementation strategy

- **MVP** = slices 1 to 4: existing behaviour preserved, one document to submit, argument rules enforced, every refusal traceable to a rule. The Web UI (slice 5) follows at once because argument rules would otherwise be CLI-only.
- Slices 1 and 2 must be released together or with slice 2 behind the existing `PolicyEnforcementReady`-style gate off until the downgrade test passes.
- `limit` and `ask` are optional for the first release; `ask` may not ship at all, depending on T140.
