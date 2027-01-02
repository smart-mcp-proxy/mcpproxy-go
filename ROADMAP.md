<!-- GENERATED FILE — do not edit by hand. -->
<!-- Source: roadmap.yaml  ·  Generator: scripts/gen-roadmap.py -->
<!-- Regenerate: python3 scripts/gen-roadmap.py  (or scripts/gen-roadmap) -->

# MCPProxy Roadmap

> **Generated — do not edit by hand.** This file is rendered from [`roadmap.yaml`](./roadmap.yaml) by [`scripts/gen-roadmap.py`](./scripts/gen-roadmap.py). Edit `roadmap.yaml` and re-run the generator.

The roadmap models cross-spec **epics → tasks** with a dependency DAG, execution `status`, `priority`, and links — the things a per-spec `tasks.md` checkbox list cannot express. Per-spec checkbox progress is recomputed live from each `specs/<NNN>/tasks.md`.

[`roadmap.yaml`](./roadmap.yaml) holds the **working set** (todo · in-progress · in-review · blocked · parked). Cold shipped epics are swept into [`roadmap.archive.yaml`](./roadmap.archive.yaml) and surface in the [Shipped](#shipped-archived) table below, so the working file stays small while provenance survives. A `depends_on:` edge into the archive is satisfied by definition.

## How to regenerate

```bash
python3 scripts/gen-roadmap.py     # writes ROADMAP.md
scripts/gen-roadmap                # convenience wrapper (same thing)
python3 scripts/gen-roadmap.py --check          # CI canary: fail if ROADMAP.md is stale
python3 scripts/gen-roadmap.py --check-github   # cross-check statuses vs live GitHub PR state,
                                                # spec links, depends_on ids, and status sanity
                                                # (add --strict to fail on warnings; needs gh)
python3 scripts/gen-roadmap.py --archive --dry-run   # preview the cold-done sweep
python3 scripts/gen-roadmap.py --archive             # sweep into roadmap.archive.yaml + regenerate
```

## roadmap.yaml schema (short form)

- **epics[]** — each has `id` (stable slug, DAG node), `title`, `status` (todo·in_progress·in_review·blocked·done), `priority` (P0–P3), `depends_on: [ids]` (DAG edges, prerequisite→dependent), optional `parked: true`, and links `spec:` / `pr:` / `mcp:` (external MCP-xxxx).
- **epics[].tasks[]** — child tasks with the same fields; their `depends_on` may reference sibling tasks or other epics.
- See the header comment in `roadmap.yaml` for the full field reference.

## Roadmap at a glance

The cross-epic dependency graph — **one node per epic**, edges point prerequisite → dependent. Task-level detail lives in the collapsible sections below, and dependency-free epics are listed under the graph rather than drawn as disconnected boxes, so this stays legible at default zoom. Node colour = status: 🟢 done · 🔵 in-progress · 🟡 in-review · 🔴 blocked · ⚪ todo · ⚫ parked.

```mermaid
graph LR
  sandbox_isolation["Non-Docker sandbox isolation (Landlock)"]
  scanner_v2["Spec 076 deterministic offline tool-sca…"]
  ux_audit["Web UI + macOS app UX audit"]
  action_log_transparency["Action log / transparency — info at a g…"]
  analytics_dashboard["Analytics dashboard as default page"]
  scanner_simplification["Scanner simplification (deterministic d…"]
  tpa_db["tpa-db: versioned TPA signature databas…"]
  remote_access_tunnel["Remote access tunnel (feature-flagged M…"]
  schema_deferred["Deferred-schema serialization for the d…"]
  agent_scope_hardening["Agent-token scope hardening: every MCP…"]
  auto_routing_mode["Auto routing mode: budget-fitted tool s…"]
  token_bench["Token-efficiency benchmark: measured sa…"]
  tool_graph["Tool co-occurrence graph (experimental,…"]
  telemetry_identity["Telemetry identity & data quality (mach…"]
  telemetry_v7_churn["Telemetry v7: honest funnel + churn ins…"]
  sso["Spec 107 server edition SSO front door…"]
  mcp_2026_upgrade["MCP protocol upgrade to 2026-07-28 revi…"]
  profiles_v3["Spec 108 profiles v3: scoped profiles,…"]
  ux_navigation_consistency["Spec 109 navigation, scope filters and…"]
  upstream_resilience["Spec 113 upstream resilience: OAuth ref…"]
  pending_call_outcome["Spec 114 typed pending-call outcome + c…"]
  mcp_credential_lifecycle["Spec 115 admin MCP credentials tool: cl…"]
  config_commit_consistency["Spec 116 config commit consistency: one…"]
  review_bound_approvals["Spec 117 review-bound approvals: durabl…"]
  quarantine_approval_pilot["Quarantine/approval testing pilot: inde…"]
  auto_rescan_on_change["Spec 118 automatic rescan after a tool-…"]
  pin_visibility_boundary["Spec 118 profile pin as the visibility…"]
  scan_default_trust["Spec 119 scan is the default trust mode…"]
  scan_structural_gate["Spec 120 structural change gate in fron…"]
  oauth_token_encryption["Spec 123 encrypt upstream OAuth tokens…"]
  skills_over_mcp["Spec 125 Skills over MCP: catalog, appr…"]
  profile_argument_rules["Spec 127 argument rules in profiles (de…"]
  server_list_outcomes["Spec 128 server outcomes on retrieve_to…"]
  per_user_upstream_credentials["Spec 129 per-user upstream credentials…"]
  skills_review_ux["Specs 130 + 131 Skills review UX: revie…"]
  client_oauth_login["Spec 132 browser login for MCP clients:…"]
  webui_simplify["Spec 134 Web UI simplification: problem…"]
  oauth_client_hardening["Spec 135 OAuth client hardening: issuer…"]
  tool_listing_fields["Spec 137 preserve the new tool listing…"]
  policy_language["Spec 149 policy document: policy.yaml w…"]
  policy_review_rules["Spec 151 review rules in the policy doc…"]
  policy_templates["Spec 150 policy templates for popular M…"]
  remote_browser_login["Spec 145 remote browser login through y…"]
  cimd_client_registration["Spec 147 client ID metadata documents (…"]
  instructions_approval["Spec 146 reviewed upstream server instr…"]
  upstream_resources["Spec 139 upstream resources on /mcp"]
  tasks_extension["Spec 138 long-running tool calls throug…"]
  config_as_code["Candidate: Spec 152 configuration as co…"]
  completion_proxying["Candidate: proxy argument completion (c…"]

  scanner_v2 --> sandbox_isolation
  ux_audit --> action_log_transparency
  ux_audit --> analytics_dashboard
  scanner_v2 --> scanner_simplification
  scanner_simplification --> tpa_db
  tpa_db --> remote_access_tunnel
  ux_audit --> remote_access_tunnel
  analytics_dashboard --> remote_access_tunnel
  schema_deferred --> agent_scope_hardening
  agent_scope_hardening --> auto_routing_mode
  schema_deferred --> auto_routing_mode
  token_bench --> auto_routing_mode
  schema_deferred --> token_bench
  analytics_dashboard --> tool_graph
  telemetry_identity --> telemetry_v7_churn
  upstream_resilience --> pending_call_outcome
  profiles_v3 --> mcp_credential_lifecycle
  config_commit_consistency --> review_bound_approvals
  review_bound_approvals --> quarantine_approval_pilot
  review_bound_approvals --> auto_rescan_on_change
  profiles_v3 --> pin_visibility_boundary
  auto_rescan_on_change --> scan_default_trust
  scan_default_trust --> scan_structural_gate
  scan_structural_gate --> skills_over_mcp
  profiles_v3 --> profile_argument_rules
  pin_visibility_boundary --> server_list_outcomes
  sso --> per_user_upstream_credentials
  skills_over_mcp --> skills_review_ux
  ux_navigation_consistency --> webui_simplify
  oauth_token_encryption --> oauth_client_hardening
  scan_structural_gate --> tool_listing_fields
  profiles_v3 --> policy_language
  policy_language --> policy_review_rules
  policy_language --> policy_templates
  client_oauth_login --> remote_browser_login
  client_oauth_login --> cimd_client_registration
  remote_browser_login --> cimd_client_registration
  scan_structural_gate --> instructions_approval
  skills_over_mcp --> upstream_resources
  tool_listing_fields --> tasks_extension
  mcp_2026_upgrade --> tasks_extension
  policy_language --> config_as_code
  upstream_resources --> completion_proxying

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef in_progress fill:#1f6feb,stroke:#0b3d91,color:#ffffff;
  classDef in_review fill:#9a6700,stroke:#5c3d00,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class sandbox_isolation,scanner_v2,analytics_dashboard,scanner_simplification,tpa_db,schema_deferred,agent_scope_hardening,auto_routing_mode,sso,upstream_resilience,mcp_credential_lifecycle,config_commit_consistency,review_bound_approvals,quarantine_approval_pilot,auto_rescan_on_change,pin_visibility_boundary,scan_default_trust,scan_structural_gate,oauth_token_encryption,skills_over_mcp,profile_argument_rules,server_list_outcomes,skills_review_ux,client_oauth_login,webui_simplify,policy_language,remote_browser_login,instructions_approval,upstream_resources done;
  class ux_audit,action_log_transparency,token_bench,telemetry_identity,telemetry_v7_churn,mcp_2026_upgrade,profiles_v3,ux_navigation_consistency,oauth_client_hardening,tool_listing_fields,tasks_extension in_progress;
  class pending_call_outcome,cimd_client_registration,config_as_code in_review;
  class remote_access_tunnel,tool_graph,per_user_upstream_credentials,policy_review_rules,policy_templates,completion_proxying todo;
```

**Independent epics** (29) — no cross-epic prerequisites; each stands alone:

- 🔵 **Release qualification gate (auto-QA matrix blocks the tag)** — In progress · P0
- 🔵 **Spec 133 admin_action audit events: who changed the rules, on the JSONL audit line** — In progress · P1
- 🔵 **Planning/docs truth automation** — In progress · P2
- 🔵 **Discovery-quality eval harness (Spec 065 second half)** — In progress · P3
- 🔵 **Spec 126 day-two activation (E3)** — In progress
- 🟡 **Spec 121 install surfaces: registry packages, winget/scoop, agent install prompt, install-channel telemetry (E7)** — In review · P2
- 🟡 **Spec 144 idle server sleep** — In review
- 🟡 **Spec 148 tool-authoring quality report, kept apart from security** — In review
- 🟡 **MCP Router importer (E4)** — In review
- ⚪ **Windows native tray app** — Todo · P2
- ⚫ **Server marketplace** — Todo · P3 · parked
- ⚫ **Audit SIEM integration** — Todo · P3 · parked
- ⚫ **Paid-tier MVP (billing / seats / license)** — Todo · P3 · parked
- ⚫ **SDK v1 migration** — Todo · P3 · parked
- ⚪ **Security gateway Tracks C/D (per-arg least-privilege + signature provenance)** — Todo · P3
- ⚪ **Spec 136 user-defined tool labels** — Todo
- ⚪ **Spec 140 delegated review of held tools and skills** — Todo
- ⚪ **Candidate: serve the Web UI under a path prefix and allow framing** — Todo
- ⚪ **Candidate: configurable DCR client_name per upstream** — Todo
- ⚪ **Candidate: better distribution for Linux** — Todo
- ⚪ **Candidate: tray icon for Linux** — Todo
- 🟢 **Upgrade awareness & guided update** — Done · P0
- 🟢 **Connect step trust: preview, visible backup, one-click undo** — Done · P0
- 🟢 **Registries — easier search + add-server** — Done · P1
- 🟢 **Spec 122 SkillSpector-informed checks for the built-in tool scanner** — Done · P1
- 🟢 **Spec 124 work sessions and the failure timeline** — Done · P1
- 🟢 **Tray↔core decoupling: socket/REST API only, no config-file reads** — Done · P2
- 🟢 **Spec 141 mcpproxy stdio bridge command** — Done
- 🟢 **Helper services that servers depend on, and catalog recipes that bring them** — Done

## Epic details

Each epic's child tasks, their internal dependency graph, and tracker/PR links — **collapsed by default**, expand the ones you care about. Full metadata (priority, spec progress) is in the [Epics](#epics) table below.

<details>
<summary>🔵 Web UI + macOS app UX audit — In progress · P0</summary>

> End-to-end UX pass across Web UI and the macOS tray app; the umbrella for the polish push. (No spec yet — 064 is the unrelated agent-fleet glass-cockpit spec.) 2026-08-29 truth-sync: both sweeps and every finding they raised SHIPPED in August (this file had them at todo). Audits: docs/qa/ux-audit-webui-2026-08.md (36 findings) and docs/qa/ux-audit-macos-tray-2026-08.md (16 findings); both carry a Resolution section mapping finding -> PR. What is left is regression-proofing, not findings.

```mermaid
graph LR
  ux_audit_webui_sweep["Web UI heuristic + Playwright UX sweep"]
  ux_audit_macos_sweep["macOS tray app UX sweep (settings parity, flo…"]
  ux_audit_webui_fixes["Close the 36 Web UI findings"]
  ux_audit_macos_fixes["Close the 16 macOS tray findings"]
  ux_audit_recheck_defects["Five new defects found while re-checking the…"]
  ux_audit_sweep_regressions["Fold the audit's regression assertions into t…"]
  ux_audit_sweep_found_defects["Three defects the completed sweep found on ma…"]
  ux_audit_tray_live_verify["Verify the 16 tray fixes on a running tray"]

  ux_audit_webui_sweep --> ux_audit_webui_fixes
  ux_audit_macos_sweep --> ux_audit_macos_fixes
  ux_audit_webui_fixes --> ux_audit_recheck_defects
  ux_audit_webui_fixes --> ux_audit_sweep_regressions
  ux_audit_sweep_regressions --> ux_audit_sweep_found_defects
  ux_audit_macos_fixes --> ux_audit_tray_live_verify

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class ux_audit_webui_sweep,ux_audit_macos_sweep,ux_audit_webui_fixes,ux_audit_macos_fixes,ux_audit_recheck_defects,ux_audit_sweep_regressions,ux_audit_sweep_found_defects done;
  class ux_audit_tray_live_verify todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Web UI heuristic + Playwright UX sweep | 🟢 Done | #1046 |
| macOS tray app UX sweep (settings parity, flows) | 🟢 Done | #1043 |
| Close the 36 Web UI findings | 🟢 Done | #1044 #1048 #1049 #1050 #1051 #1052 #1053 #1054 |
| Close the 16 macOS tray findings | 🟢 Done | #1055 #1056 |
| Five new defects found while re-checking the Web UI audit on v0.61.0 | 🟢 Done | #1062 #1072 #1077 |
| Fold the audit's regression assertions into the committed sweep (e2e/web-ui-sweep) | 🟢 Done | — |
| Three defects the completed sweep found on main | 🟢 Done | — |
| Verify the 16 tray fixes on a running tray | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Release qualification gate (auto-QA matrix blocks the tag) — In progress · P0</summary>

> Attacks the return cliff (48% of installs are one-and-done; day-1 return 31% — corrected 2026-07-10, identity-deduped; the earlier '17.7% day-2' figure was un-deduped anonymous_id churn) and the one conceded competitor advantage: stability. No release tag until the surface x server-type matrix (MCP/REST/CLI/Web UI x stdio/http/sse/docker/oauth) plus invariants (activity-log/token counters move, quarantine flow, reconnect survival, in-place upgrade) pass automatically; macOS app smoke is advisory until promoted (3 consecutive passes, spec 081 US4). Assembles existing assets: test-api-e2e.sh, Playwright sweep, scan-eval gate, mcpproxy-ui-test. 2026-12-29: all four tasks shipped (v0.48.0 to v0.72.0); the epic stays open for promoting the advisory macOS smoke and Web UI sweep to blocking.

Spec: [081-release-qa-gate](./specs/081-release-qa-gate/)

```mermaid
graph LR
  release_qa_gate_matrix["T1: tag-blocking release-gate workflow: serve…"]
  release_qa_gate_playwright["T2: wire the Playwright Web UI sweep into the…"]
  release_qa_gate_macos["T3: macOS app smoke on a macos runner, adviso…"]
  release_qa_gate_consistency["T4: surface-state consistency check (tray/Web…"]

  release_qa_gate_matrix --> release_qa_gate_playwright
  release_qa_gate_matrix --> release_qa_gate_macos
  release_qa_gate_matrix --> release_qa_gate_consistency

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class release_qa_gate_matrix,release_qa_gate_playwright,release_qa_gate_macos,release_qa_gate_consistency done;
```

| Task | Status | Refs |
| --- | --- | --- |
| T1: tag-blocking release-gate workflow: server-type matrix (stdio/http/sse/docker/oauth) + invariants (activity-log/request-id, token+telemetry counters, quarantine flow, reconnect, upgrade-in-place), publish jobs gated on the verdict, scan-eval unconditional on tags | 🟢 Done | #819 |
| T2: wire the Playwright Web UI sweep into the gate (currently manual-trigger only) | 🟢 Done | #1030 |
| T3: macOS app smoke on a macos runner, advisory until 3 consecutive passes (today zero CI automation for the tray app) | 🟢 Done | #1669 |
| T4: surface-state consistency check (tray/Web UI/CLI agree with core on server states) | 🟢 Done | #1655 |

</details>

<details>
<summary>🔵 Action log / transparency — info at a glance — In progress · P1</summary>

> Surface the most important activity/security/connection signals at a glance; reduce digging. Vision pillar 'feel control → transparency' — the activity log is a headline feature, polish it and bring it to the tray menu. Builds on the shipped activity-log backend + retention (spec 024, 95% shipped — this epic is the at-a-glance UX on top, not the backend, so 024 is not the progress driver).

```mermaid
graph LR
  sessions_web_ui["Sessions in the Web UI: meaningful session na…"]
  action_log_glance_view["At-a-glance action log view (top signals, hea…"]
  action_log_tray_menu["Activity in the tray menu (recent tool calls…"]
  tray_menu_open_telemetry["tray_menu_opened counter: Swift menuWillOpen…"]
  action_log_retention_tie_in["Tie activity retention/size into the glance v…"]
  activity_storage_bounds["Bound every activity-adjacent store: response…"]

  action_log_glance_view --> action_log_tray_menu
  action_log_glance_view --> action_log_retention_tie_in

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class sessions_web_ui,activity_storage_bounds done;
  class action_log_glance_view,action_log_tray_menu,tray_menu_open_telemetry,action_log_retention_tie_in todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Sessions in the Web UI: meaningful session names in the Activity Log filter + the existing /sessions page linked in the sidebar | 🟢 Done | — |
| At-a-glance action log view (top signals, health) | ⚪ Todo | — |
| Activity in the tray menu (recent tool calls + security events, jump to full log) | ⚪ Todo | — |
| tray_menu_opened counter: Swift menuWillOpen (MCPProxyApp.swift:192) -> lightweight POST /api/v1/telemetry/tray-menu-opened -> registry counter -> heartbeat tray_menu_opened_24h | ⚪ Todo | — |
| Tie activity retention/size into the glance view | ⚪ Todo | — |
| Bound every activity-adjacent store: response truncation on the write path (#1173/#1174), per-server tool_calls buckets (#1176), omitempty zero-erasure (#1175) | 🟢 Done | #1174 #1214 |

</details>

<details>
<summary>🔵 Token-efficiency benchmark: measured savings, published results — In progress · P1</summary>

> Measure the real token cost of every routing/savings mode combination — baseline, compact signatures (spec 085), deferred schemas (spec 102), optimistic calling via self-healing pre-dispatch validation, code_execution (spec 096) and stored scripts (spec 097) — on replayed real sessions and on public benchmarks, then publish the results on mcpproxy.app/blog. Every savings number we quote today is an estimate; this turns them into reproducible measurements. Sequenced after schema-deferred so the newest mode is in the matrix. Spec 103 landed 2026-08-31 (#1137 spec+plan, #1139 tasks) after 13 cross-model review rounds; three of its findings changed the design rather than the wording: a recording carries no prompt/conversation/completion oracle so replay CANNOT show agent behaviour (US1 deterministic cost vs US2 live loop are now separate stories); replay needs a FLEET INPUT because the export has no fleet snapshot; and bodies-off yields menu costs plus one cross-mode delta, never an absolute workload cost. The matrix is 5 distinct behaviours, not a 3x2x2 product.

Spec: [103-token-bench](./specs/103-token-bench/)

```mermaid
graph LR
  token_bench_harness["Replay harness: activity-log sessions re-run…"]
  token_bench_public["Run public suites locally (τ-bench / BFCL / M…"]
  token_bench_blog["Publish results + methodology on mcpproxy.app…"]
  token_bench_telemetry["Heartbeat v10: per-tool_response_mode token c…"]

  token_bench_harness --> token_bench_public
  token_bench_public --> token_bench_blog

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class token_bench_harness done;
  class token_bench_public,token_bench_blog,token_bench_telemetry todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Replay harness: activity-log sessions re-run under each mode combo; tokens per completed task + first-call success + retries | 🟢 Done | #1141 #1147 #1151 #1153 #1160 |
| Run public suites locally (τ-bench / BFCL / MCP-specific — final list verified by a research pass) and record reproducible results | ⚪ Todo | — |
| Publish results + methodology on mcpproxy.app/blog | ⚪ Todo | — |
| Heartbeat v10: per-tool_response_mode token counters for real-world cohort validation | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Telemetry identity &amp; data quality (machine_id + CI-filter hardening) — In progress · P1</summary>

> 2026-07-11 source audit: the CLIENT half is DONE and RELEASED — the old framing ('add a hashed machine_id (schema v6)') is stale. machine_id (HMAC-SHA256 of the OS machine id, internal/telemetry/machine_id.go) is emitted unconditionally in every heartbeat (telemetry.go:789; telemetry is opt-out) and shipped in v0.47.0; the client schema is already v7, a version past the v6 this note described; CI is filtered client-side by disabling telemetry outright (env_overrides.go). Worker verified live in prod 2026-07-07 (machine_id 100% populated). The audit also found that the 79%-unknown launch_source was a CLIENT bug misfiled to mcpproxy-dash — a dashboard cannot display a value the client is incapable of sending. That is now fixed (see telemetry-launchsource-tray). Remaining: dashboard consumption (mcpproxy-dash) + snapshot-cron alerting.

```mermaid
graph LR
  telemetry_machineid_client["Hashed machine_id in heartbeat (schema v6)"]
  telemetry_machineid_worker["Worker migration: machine_id column + extract…"]
  telemetry_launchsource_tray["Emit launch_source=tray — the 'tray' value wa…"]
  telemetry_machineid_dash["Dashboard identityExpr prefers machine_id; ex…"]
  telemetry_snapshot_alerting["Alerting on external-downloads snapshot cron…"]

  telemetry_machineid_client --> telemetry_machineid_worker
  telemetry_machineid_worker --> telemetry_machineid_dash
  telemetry_launchsource_tray --> telemetry_machineid_dash

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class telemetry_machineid_client,telemetry_machineid_worker,telemetry_launchsource_tray done;
  class telemetry_machineid_dash,telemetry_snapshot_alerting todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Hashed machine_id in heartbeat (schema v6) | 🟢 Done | https://github.com/smart-mcp-proxy/mcpproxy-go/pull/796 |
| Worker migration: machine_id column + extraction (repo mcpproxy-telemetry) | 🟢 Done | mcpproxy-telemetry#3 |
| Emit launch_source=tray — the 'tray' value was UNREACHABLE in the client, and that (not the dashboard) was the 79%-unknown root cause | 🟢 Done | — |
| Dashboard identityExpr prefers machine_id; exclude %-dev versions from human cohort (repo mcpproxy-dash) | ⚪ Todo | — |
| Alerting on external-downloads snapshot cron (34-day outage went unnoticed) | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Telemetry v7: honest funnel + churn instrumentation — In progress · P1</summary>

> 2026-07-06 recheck DEBUNKED the 72.4% connect-skip story: genuine never-connected skip = 0% (wizard dismiss stamped 'skipped' on users who connected via ConnectModal/CLI/manual config). 2026-07-10 recheck debunked the OTHER two spec-080 headline metrics as well: 'day-2 return 17.7%' was un-deduped anonymous_id churn (true, identity-deduped: one-and-done 48%, day-1 return 31%, day-7 16.6% — matches dashboard); '42% retrieve_tools -> 16% real call' was lifetime-flag vs windowed-counter asymmetry (true conversion ~90%; missing piece is a first_real_tool_call_ever activation flag). Real cliff = 48% one-and-done. 2026-07-11 source audit + fix: ALL of spec 080 is shipped and released in v0.47.0 (#813) — T1 wizard completed_external, T2 funnel fields, T3 pre-churn snapshot, US4 schema v7. The previous note claimed 'only cross-repo churn analytics (T4) remains'; that was WRONG — first_real_tool_call_ever had ZERO occurrences in Go code and was in-repo CLIENT work. It is now implemented, so the retrieve->call funnel is finally measurable lifetime-vs-lifetime. P0->P1: only cross-repo T4 now remains.

Spec: [080-telemetry-v7-churn](./specs/080-telemetry-v7-churn/)

```mermaid
graph LR
  telemetry_v7_wizard_fix["T1: wizard metric fix - on dismiss record con…"]
  telemetry_v7_funnel_fields["T2: funnel observability fields (wizard_shown…"]
  telemetry_v7_prechurn_snapshot["T3: pre-churn snapshot (previous_shutdown cle…"]
  telemetry_v7_realcall_flag["first_real_tool_call_ever activation flag (sy…"]
  telemetry_v7_churn_events["T4: cross-repo churn_events materialization +…"]

  telemetry_v7_wizard_fix --> telemetry_v7_churn_events
  telemetry_v7_funnel_fields --> telemetry_v7_churn_events
  telemetry_v7_prechurn_snapshot --> telemetry_v7_churn_events

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class telemetry_v7_wizard_fix,telemetry_v7_funnel_fields,telemetry_v7_prechurn_snapshot,telemetry_v7_realcall_flag done;
  class telemetry_v7_churn_events todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| T1: wizard metric fix - on dismiss record connect step as completed_external (not skipped) when the user already connected via another path | 🟢 Done | #813 |
| T2: funnel observability fields (wizard_shown, web_ui_opened counter, days_since_install, active_days_30d) | 🟢 Done | #813 |
| T3: pre-churn snapshot (previous_shutdown clean\|crash via BBolt flag, last_error_code) so the final heartbeat doubles as cause-of-death | 🟢 Done | #813 |
| first_real_tool_call_ever activation flag (symmetric to first_retrieve_tools_call_ever) so the retrieve->call funnel step is measurable lifetime-vs-lifetime | 🟢 Done | — |
| T4: cross-repo churn_events materialization + dash Churn page with H1-H4 hypothesis signatures (repos mcpproxy-telemetry / mcpproxy-dash; tracked here for DAG visibility, out of scope of spec 080) | ⚪ Todo | — |

</details>

<details>
<summary>🔵 MCP protocol upgrade to 2026-07-28 revision — In progress · P1</summary>

> 2026-12-29: go.mod pins mcp-go v1.6.0 (#2070). Both hops still speak the legacy versions; the remote endpoint answers server/discover so that modern clients fall back (#2175, v0.77.0). US1 is the next step. Earlier: STABLE GATE CLEARED 2026-09-02: mark3labs/mcp-go v1.0.0 (stable) released; go.mod still pins v0.57.0. Raised P3->P1 on the 2026-09-02 issue-prioritization pass — PLAN LANDED 2026-09-03 (research.md, plan.md, data-model.md, contracts/, quickstart.md) from a verified probe of mcp-go v1.0.0 STABLE. Production code compiles unchanged on both editions (only test symbol NewTestStreamableHTTPServer moved to server/servertest, 32 sites); the FULL internal/server suite under v1.0.0 fails on exactly the 2 known profile tests and nothing else. The bump ALONE flips the UPSTREAM-facing default to 2026-07-28 (connection_lifecycle.go:19 uses LATEST_PROTOCOL_VERSION), so the plan pins BOTH directions in the bump PR. Spec-057 conflict DECIDED: Option A (URL path = request-carried identity) plus 2 mandatory grafts (era-gate resolver tier 3, because stdio SessionID is the constant "stdio"; list-only resolver, which also fixes a PRE-EXISTING FR-012 violation on prompts/list). MRTR FR-015/016 cannot be met through the v1.0.0 public client API (CallTool hard-wires the round-trip loop; single-shot entries unexported) -> plan proposes detect-and-frame + a spec amendment, NEEDS MAINTAINER RATIFICATION before implementation. FR-018/SC-005 vacuous (no resource proxying). New security item R1: mcp-go inflightKey is ":<id>" for every modern request, so one client can cancel another's call; masked by the FR-028 pin. Spec-032 hash drift measured: real mechanism, 0 of 1096 real tools affected, fix is a NormalizeJSON ref canonicalisation + guard test. Next step is speckit.tasks after ratification (tracker #532). Earlier: UNBLOCKED 2026-08-12: the mcp-go gate cleared — v1.0.0-beta.1 (mark3labs/mcp-go#951) ships full 2026-07-28 support with per-request era detection (the pin was v0.55.x, topping out at 2025-11-25). Spec 058 revision MERGED as PR #1033 on 2026-08-27 (kept in this note, not in pr:, because pr: is implementation evidence and a docs(specs) merge is not that): final error-code renumbering (-32020/-32021/-32022), FR-001..006 / FR-014..016 recast as adopt-and-verify, FR-028 legacy-only transport pin as the safe merge state, plus Risks & Watch Items. The cross-spec conflict named there (FR-012 vs shipped Spec 057) is the one RESOLVED above as Option A. 028 agent-token scoping is already compatible (header-carried). Tracker: #532.

Spec: [058-mcp-2026-upgrade](./specs/058-mcp-2026-upgrade/)

```mermaid
graph LR
  mcp_2026_bump["Phase 1-2: adopt mcp-go v1.0.0 pinned inert o…"]
  mcp_2026_us3_stateless_lists["US3: stateless list surfaces — */list results…"]
  mcp_2026_us1_negotiation["US1: lift the client-facing and upstream-faci…"]
  mcp_2026_us2_headers["US2: Mcp-Method / Mcp-Name / MCP-Protocol-Ver…"]
  mcp_2026_us4_input_required["US4: detect-and-frame input_required results;…"]
  mcp_2026_us5_additive["US5: additive feature adoption — cache hints…"]

  mcp_2026_bump --> mcp_2026_us3_stateless_lists
  mcp_2026_us3_stateless_lists --> mcp_2026_us1_negotiation
  mcp_2026_us1_negotiation --> mcp_2026_us2_headers
  mcp_2026_us1_negotiation --> mcp_2026_us4_input_required
  mcp_2026_us2_headers --> mcp_2026_us5_additive

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class mcp_2026_bump,mcp_2026_us3_stateless_lists done;
  class mcp_2026_us1_negotiation,mcp_2026_us2_headers,mcp_2026_us4_input_required,mcp_2026_us5_additive todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Phase 1-2: adopt mcp-go v1.0.0 pinned inert on both protocol hops; era-testing harness (protocol_era_test.go) | 🟢 Done | #1204 |
| US3: stateless list surfaces — */list results no longer vary per connection; list-only resolver | 🟢 Done | #1691 |
| US1: lift the client-facing and upstream-facing 2025-11-25 pins; server/discover advertises both eras; -32022 on unsupported version (T037-T046) | ⚪ Todo | — |
| US2: Mcp-Method / Mcp-Name / MCP-Protocol-Version on every forwarded request; -32020 on header/body mismatch; x-mcp-header param mirroring (T047-T054) | ⚪ Todo | — |
| US4: detect-and-frame input_required results; reject inputResponses continuations pre-dispatch (T055-T062) — needs the MRTR spec amendment ratified first | ⚪ Todo | — |
| US5: additive feature adoption — cache hints landed in #1691; tool ordering, trace context remain (T063-T079) | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 108 profiles v3: scoped profiles, client binding, scope-aware observability — In progress · P1</summary>

> Shipped 2026-09-26..10-05 as PRs 108-a..l. Left open: T126 live run of the six audit acceptance checks on one isolated instance across all surfaces (task below), and issue #1449 (macOS review follow-ups).

Spec: [108-profiles-v3](./specs/108-profiles-v3/)

```mermaid
graph LR
  profiles_v3_impl["PRs 108-a..l: policy fields, enforcement, bin…"]
  profiles_v3_live_acceptance["Live run of the six Spec 108 audit acceptance…"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class profiles_v3_impl done;
  class profiles_v3_live_acceptance todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| PRs 108-a..l: policy fields, enforcement, bindings, CLI, MCP admin tool, Web UI, macOS, parity docs | 🟢 Done | #1380 #1411 #1430 #1436 #1441 #1442 #1443 #1444 #1448 #1456 #1500 |
| Live run of the six Spec 108 audit acceptance checks on one isolated instance (Web UI, macOS, CLI, MCP) — tasks.md T126 | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 109 navigation, scope filters and cross-surface UX consistency — In progress · P1</summary>

> Shipped 2026-09-26..10-02 as PRs 109-a..m. Left open: T150 live run of every user story's independent test across surfaces (task below).

Spec: [109-ux-navigation-consistency](./specs/109-ux-navigation-consistency/)

```mermaid
graph LR
  ux_navigation_impl["PRs 109-a..m: attention list, review queue, c…"]
  ux_navigation_live_acceptance["Live run of every Spec 109 user story's indep…"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class ux_navigation_impl done;
  class ux_navigation_live_acceptance todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| PRs 109-a..m: attention list, review queue, catalog-first Add, grouped navigation, parity docs | 🟢 Done | #1376 #1377 #1382 #1399 #1400 #1409 #1412 #1424 #1425 #1427 #1428 #1461 |
| Live run of every Spec 109 user story's independent test on one isolated instance — tasks.md T150 | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 133 admin_action audit events: who changed the rules, on the JSONL audit line — In progress · P1</summary>

> PR-1a (event kind and agent-token lines) released in v0.77.0. The other doors are pending in internal/audit/admindoors_pending.go. Issue #1698.

Spec: [133-admin-action-audit](./specs/133-admin-action-audit/)

```mermaid
graph LR
  admin_action_audit_spec["Agree on the specification"]
  admin_action_audit_pr1a["PR-1a: admin_action event kind and agent-toke…"]
  admin_action_audit_pr1b["PR-1b: client, login, Connect and keyring lin…"]
  admin_action_audit_approvals["PR-2: approvals on the audit stream"]
  admin_action_audit_config["PR-3 and PR-4: config, server and profile cha…"]
  admin_action_audit_strict["PR-5: strict registry, a pending door fails t…"]

  admin_action_audit_spec --> admin_action_audit_pr1a
  admin_action_audit_pr1a --> admin_action_audit_pr1b
  admin_action_audit_pr1b --> admin_action_audit_approvals
  admin_action_audit_approvals --> admin_action_audit_config
  admin_action_audit_config --> admin_action_audit_strict

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class admin_action_audit_spec,admin_action_audit_pr1a done;
  class admin_action_audit_pr1b,admin_action_audit_approvals,admin_action_audit_config,admin_action_audit_strict todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #2033 |
| PR-1a: admin_action event kind and agent-token lines | 🟢 Done | #2064 |
| PR-1b: client, login, Connect and keyring lines; commit delta | ⚪ Todo | — |
| PR-2: approvals on the audit stream | ⚪ Todo | — |
| PR-3 and PR-4: config, server and profile changes; server-edition doors | ⚪ Todo | — |
| PR-5: strict registry, a pending door fails the test | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 135 OAuth client hardening: issuer checks on upstream sign-in (mix-up defence) — In progress · P1</summary>

> Issue #2044. PR-1 and PR-2a (RFC 9207 iss check on sign-in responses) released in v0.76.0. Left: discovery issuer equality, issuer-bound rows and the opt-out (rest of PR-2), then PR-3.

Spec: [135-oauth-client-hardening](./specs/135-oauth-client-hardening/)

```mermaid
graph LR
  oauth_client_hardening_spec["Agree on the specification"]
  oauth_client_hardening_pr1["PR-1: mcp-go v1.6, strict callback parse and…"]
  oauth_client_hardening_iss["PR-2a: RFC 9207 iss check on authorization re…"]
  oauth_client_hardening_enforce["PR-2 (rest): discovery issuer equality, issue…"]
  oauth_client_hardening_surfaces["PR-3: broker iss, surfaces and goldens, edito…"]

  oauth_client_hardening_spec --> oauth_client_hardening_pr1
  oauth_client_hardening_pr1 --> oauth_client_hardening_iss
  oauth_client_hardening_iss --> oauth_client_hardening_enforce
  oauth_client_hardening_enforce --> oauth_client_hardening_surfaces

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class oauth_client_hardening_spec,oauth_client_hardening_pr1,oauth_client_hardening_iss done;
  class oauth_client_hardening_enforce,oauth_client_hardening_surfaces todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #2050 |
| PR-1: mcp-go v1.6, strict callback parse and DCR application_type | 🟢 Done | #2070 |
| PR-2a: RFC 9207 iss check on authorization responses | 🟢 Done | #2090 |
| PR-2 (rest): discovery issuer equality, issuer-bound rows, per-server opt-out | ⚪ Todo | — |
| PR-3: broker iss, surfaces and goldens, editor fields, docs, e2e | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Planning/docs truth automation — In progress · P2</summary>

> Automate the consistency checks this very audit had to do by hand: roadmap vs GitHub PR state, tasks.md updates on implementation PRs, volatile CLAUDE.md/README facts, and quickstart contract tests.

```mermaid
graph LR
  hygiene_roadmap_github_check["gen-roadmap --check-github: cross-check roadm…"]
  hygiene_tasks_reconcile["CI rule: PR touching specs/<id> implementatio…"]
  hygiene_spec_evidence_check["scripts/check-spec-evidence.py: deterministic…"]
  hygiene_spec_gardener["Weekly cloud routine: LLM judges only the res…"]
  hygiene_docs_facts["Generate volatile CLAUDE.md/README facts (Go…"]
  hygiene_quickstart_contract["Run top quickstart.md scenario per spec as co…"]

  hygiene_spec_evidence_check --> hygiene_spec_gardener

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class hygiene_roadmap_github_check,hygiene_spec_evidence_check,hygiene_spec_gardener done;
  class hygiene_tasks_reconcile,hygiene_docs_facts,hygiene_quickstart_contract todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| gen-roadmap --check-github: cross-check roadmap.yaml statuses vs gh PR state + dangling spec links | 🟢 Done | #800 |
| CI rule: PR touching specs/<id> implementation paths must update tasks.md | ⚪ Todo | — |
| scripts/check-spec-evidence.py: deterministic check that every TICKED task cites code that exists | 🟢 Done | — |
| Weekly cloud routine: LLM judges only the residue the evidence-check cannot decide, opens/updates one propose-only PR | 🟢 Done | #824 #870 #999 #842 |
| Generate volatile CLAUDE.md/README facts (Go version, built-in tool list, sample config) from code with --check | ⚪ Todo | — |
| Run top quickstart.md scenario per spec as contract test in test-api-e2e.sh | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 137 preserve the new tool listing fields (titles, icons, output schema) with review and withholding — In progress · P2</summary>

> Issue #2042. Capture (PR-1) released in v0.76.0, title review (PR-2a) in v0.77.0. The new fields are not sent to agents yet.

Spec: [137-tool-listing-fields](./specs/137-tool-listing-fields/)

```mermaid
graph LR
  tool_listing_fields_spec["Agree on the specification"]
  tool_listing_fields_capture["PR-1: capture and store the listing fields"]
  tool_listing_fields_titles["PR-2a: review tool titles before agents see t…"]
  tool_listing_fields_titles_rest["PR-2b to 2e: stored copies, scanner input, sc…"]
  tool_listing_fields_emit["PR-3: send the reviewed fields to agents"]
  tool_listing_fields_webui["PR-4: icons and fields in the Web UI"]

  tool_listing_fields_spec --> tool_listing_fields_capture
  tool_listing_fields_capture --> tool_listing_fields_titles
  tool_listing_fields_titles --> tool_listing_fields_titles_rest
  tool_listing_fields_titles_rest --> tool_listing_fields_emit
  tool_listing_fields_emit --> tool_listing_fields_webui

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class tool_listing_fields_spec,tool_listing_fields_capture,tool_listing_fields_titles done;
  class tool_listing_fields_titles_rest,tool_listing_fields_emit,tool_listing_fields_webui todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #2062 |
| PR-1: capture and store the listing fields | 🟢 Done | #2096 |
| PR-2a: review tool titles before agents see them | 🟢 Done | #2138 |
| PR-2b to 2e: stored copies, scanner input, scan-job hardening, list_changed follow-up | ⚪ Todo | — |
| PR-3: send the reviewed fields to agents | ⚪ Todo | — |
| PR-4: icons and fields in the Web UI | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Discovery-quality eval harness (Spec 065 second half) — In progress · P3</summary>

> IN PROGRESS — 2026-08-31 audit, corrected on cross-model review: both halves of the HARNESS shipped INDEPENDENTLY (not via token-bench-harness), but spec 065 is NOT fully met, so this is not done. FR-009 and SC-005 require CI to FAIL on a discovery regression beyond tolerance; the retrieval-D1 job is continue-on-error on pull requests, so on the PR path it does not fail — eval.yml itself records the promotion to PR-blocking as still open (MCP-742). A second, weaker tension to adjudicate rather than assume: CN-002 asks that scoring never run against a live drifting corpus, and D1 does boot a live mcpproxy serving 7 reference servers — but #931 pinned all seven upstreams to freeze-era versions and the job gates on the exact corpus ID set, so the corpus is reproducible in practice. Decide whether that satisfies CN-002 or whether a committed snapshot is required. Remaining work is therefore the gating promotion, not the harness. The earlier 'superseded / folded into token-bench-harness' framing was wrong on its own terms: token-bench-harness is still unbuilt, so nothing could have been folded into it. Security recall/FP half: cmd/scan-eval, backing the Spec 076/077 gate in eval.yml. Discovery-quality half: the eval.yml retrieval-d1 job boots mcpproxy and scores retrieval_golden_v1.json against a committed baseline at --tolerance 0.05 via the pinned external mcp-eval repo — note continue-on-error is scoped to github.event_name == 'pull_request', so the job is REPORT-ONLY on PRs (npx/uvx fetch flake) and BLOCKING on both the nightly schedule and manual workflow_dispatch runs. Promoting it to PR-blocking after a green soak is still open (MCP-742). NB the workflow's own inline comment says 'blocking on the nightly schedule' and omits workflow_dispatch. A second in-repo implementation lives in bench/: metrics.go defines RecallAtK/NDCGAtK, and the SC-003 recall@5 = 0.68 +/- 0.05 parity gate through the production Bleve index is asserted in bench/armindex_test.go (armindex.go supplies the production index wiring, not the assertion). Kept as a stable depends_on target; do not build a standalone harness.

Spec: [065-evaluation-foundation](./specs/065-evaluation-foundation/)

```mermaid
graph LR
  discovery_eval_pr_blocking["Promote retrieval-D1 from report-only to PR-b…<br/>MCP-742"]


  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class discovery_eval_pr_blocking todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Promote retrieval-D1 from report-only to PR-blocking (spec 065 FR-009/SC-005), and adjudicate the CN-002 frozen-corpus question | ⚪ Todo | `MCP-742` |

</details>

<details>
<summary>🔵 Spec 138 long-running tool calls through MCP tasks — In progress</summary>

> Only the protocol model has shipped (v0.76.0); nothing calls it yet.

Spec: [138-tasks-extension](./specs/138-tasks-extension/)

```mermaid
graph LR
  tasks_extension_model["PR-1: task model of both protocol eras (inter…"]
  tasks_extension_proxy_run["PR-2: proxy-run tasks for clients"]
  tasks_extension_upstream["PR-3: upstream tasks"]
  tasks_extension_input["PR-4: input during a task"]
  tasks_extension_2026["PR-5a and 5b: the 2026 protocol era on each l…"]

  tasks_extension_model --> tasks_extension_proxy_run
  tasks_extension_proxy_run --> tasks_extension_upstream
  tasks_extension_upstream --> tasks_extension_input
  tasks_extension_proxy_run --> tasks_extension_2026

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class tasks_extension_model done;
  class tasks_extension_proxy_run,tasks_extension_upstream,tasks_extension_input,tasks_extension_2026 todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| PR-1: task model of both protocol eras (internal/mcptasks) | 🟢 Done | #2099 |
| PR-2: proxy-run tasks for clients | ⚪ Todo | — |
| PR-3: upstream tasks | ⚪ Todo | — |
| PR-4: input during a task | ⚪ Todo | — |
| PR-5a and 5b: the 2026 protocol era on each leg | ⚪ Todo | — |

</details>

<details>
<summary>🔵 Spec 126 day-two activation (E3) — In progress</summary>

> Measurement released in v0.75.0. The spec folder exists only on draft PR #1712; the onboarding PRs are held (#1939).

PR: #1712

```mermaid
graph LR
  day_two_activation_measure["PR-A: telemetry schema 17 instrumentation"]
  day_two_activation_onboarding["Onboarding starter and activity digest"]

  day_two_activation_measure --> day_two_activation_onboarding

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class day_two_activation_measure done;
  class day_two_activation_onboarding todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| PR-A: telemetry schema 17 instrumentation | 🟢 Done | #1940 |
| Onboarding starter and activity digest | ⚪ Todo | — |

</details>

<details>
<summary>🟡 Spec 114 typed pending-call outcome + call correlation for long-running stdio tool calls — In review · P2</summary>

> Spec-only PR #1536 open; implementation follows the spec review. Tracks issue #1321 (follow-up to #1317).

PR: #1536

</details>

<details>
<summary>🟡 Spec 121 install surfaces: registry packages, winget/scoop, agent install prompt, install-channel telemetry (E7) — In review · P2</summary>

> PR #1711 open since 2026-10-25; its specs/121-install-surfaces folder lives on the PR branch only (no spec: link until it merges). 2026-12-29: still open. The personal container image shipped separately (#2335, v0.78.0).

PR: #1711

</details>

<details>
<summary>🟡 Spec 147 client ID metadata documents (CIMD) for browser sign-in — In review</summary>

> Draft spec PR only, with open questions for the maintainer.

PR: #2173

</details>

<details>
<summary>🟡 Spec 144 idle server sleep — In review</summary>

> Issue #2098. Draft spec PR #2137. #2191 is an independent contributor implementation that does not follow the spec yet.

PR: #2137

</details>

<details>
<summary>🟡 Spec 148 tool-authoring quality report, kept apart from security — In review</summary>

> Issue #2208. Draft spec PR only.

PR: #2223

</details>

<details>
<summary>🟡 MCP Router importer (E4) — In review</summary>

> Draft spec PR only. It calls itself Spec 120, a number already taken on main, so it needs a new one.

PR: #1710

</details>

<details>
<summary>🟡 Candidate: Spec 152 configuration as code — In review</summary>

> Candidate. Issue #1894. Spec PR open; several decisions wait for the maintainer.

PR: #2411

</details>

<details>
<summary>⚪ Spec 129 per-user upstream credentials (server edition): user slots, RFC 8693 / Entra OBO, injected oauth_connect — Todo · P1</summary>

> Spec-only PR. Idea 5 of the 2026-11-19 LiteLLM MCP Gateway comparison; the Spec 107 FR-034 Phase 2 trigger (Gcore central-proxy request). Builds on the Spec 112 per-request header seam.

Spec: [129-per-user-upstream-credentials](./specs/129-per-user-upstream-credentials/)

```mermaid
graph LR
  per_user_upstream_credentials_spec["Agree on the specification"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class per_user_upstream_credentials_spec done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #1945 |

</details>

<details>
<summary>⚪ Windows native tray app — Todo · P2 · MCP-43</summary>

> No spec: link — this epic is the native TRAY app; specs/002-windows-installer is the unrelated INSTALLER spec (35/60) and its badge said nothing about tray progress (wrong link removed 2026-07-10). Option C: WebView2 window reusing shipped Web UI. Most exit criteria already ship; gaps = native window, toasts, profile submenu, Win11 smoke. Telemetry: Windows = ~23% of GitHub downloads but only ~4% of active installs (downloads→actives ~12:1 vs macOS ~4:1) — gate WebView2 work on finding the funnel break first. 2026-08-31 audit: reset from in_review to todo. Scoped precisely: Windows tray support DID ship in 2025 via the cross-platform Go/systray build (#74, merged 2025-10-23, cmd/mcpproxy-tray/ + internal/tray under GOOS=windows) — what this epic tracks is the NATIVE WebView2 replacement, and for that no PR is open or merged and native/windows/ holds only a README placeholder with no WebView2 code anywhere in the tree. So 'in review' had no PR to point at.

```mermaid
graph LR
  windows_tray_funnel_qa["Windows first-run QA pass (downloads→actives…"]
  windows_tray_window["WebView2 native window + profile submenu<br/>MCP-43"]

  windows_tray_funnel_qa --> windows_tray_window

  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class windows_tray_funnel_qa,windows_tray_window todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Windows first-run QA pass (downloads→actives 12:1 vs macOS 4:1 — find the funnel break before WebView2 work) | ⚪ Todo | — |
| WebView2 native window + profile submenu | ⚪ Todo | `MCP-43` |

</details>

<details>
<summary>⚪ Remote access tunnel (feature-flagged MVP, spec 089) — Todo · P2</summary>

> 2026-12-29: the first slice, bring your own tunnel, shipped as Spec 145 (epic remote-browser-login, v0.77.0) and covers the OAuth gate below. Left here: managed tunnels (start, supervise, URL) and their UI. Spec 145 uses a per-profile allow_remote switch, so re-check the per-server allowlist task before starting it. One-button Web UI exposure of /mcp via external tunnel binary (cloudflared quick tunnel first) so Claude custom connectors (all tiers incl. Free, syncs to iOS/Android) can reach local MCP servers (e.g. Obsidian) — behind a feature flag, off by default, mandatory OAuth 2.1+PKCE+DCR gate, per-server exposure allowlist, remote-origin activity logging. Research: docs/research/remote-access-tunnel-research-2026-07-29.html (25/25 claims verified; niche unoccupied — Docker MCP Gateway lacks it). Sequenced after tpa-db (+ shipped scanner work 086-088), macOS tray redesign (ux-audit) and analytics-dashboard per owner decision 2026-07-29. No hosted relay/payments in MVP.

Spec: [089-remote-access-tunnel](./specs/089-remote-access-tunnel/)

```mermaid
graph LR
  tunnel_oauth_gate["OAuth 2.1 authorization-server gate for tunne…"]
  tunnel_orchestration["cloudflared quick-tunnel orchestration (detec…"]
  tunnel_exposure_allowlist["Per-server exposure allowlist (default none;…"]
  tunnel_webui_tray["Web UI open/close button + URL/QR/instruction…"]

  tunnel_oauth_gate --> tunnel_exposure_allowlist
  tunnel_orchestration --> tunnel_webui_tray
  tunnel_exposure_allowlist --> tunnel_webui_tray

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class tunnel_oauth_gate done;
  class tunnel_orchestration,tunnel_exposure_allowlist,tunnel_webui_tray todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| OAuth 2.1 authorization-server gate for tunnel-origin traffic (PKCE, DCR, Anthropic callback allowlist, token lifecycle/revocation) | 🟢 Done | #2165 #2171 |
| cloudflared quick-tunnel orchestration (detect/launch/supervise/parse URL) + feature flag + never-auto-start | ⚪ Todo | — |
| Per-server exposure allowlist (default none; quarantined non-exposable; hot-reload) | ⚪ Todo | — |
| Web UI open/close button + URL/QR/instructions + warning banner; tray active-state indicator; remote-origin activity marker | ⚪ Todo | — |

</details>

<details>
<summary>⚪ Tool co-occurrence graph (experimental, feature-flagged) — Todo · P2</summary>

> Local-only co-occurrence graph mined from the activity log: suggests likely-next tools to agents and surfaces usage-chain analytics. Everything sits behind experimental.tool_graph, off by default — nothing leaves the machine.

```mermaid
graph LR
  tool_graph_core["Co-occurrence graph from the activity log + r…"]
  tool_graph_ranking["Session-aware rank boost in retrieve_tools"]
  tool_graph_mining["Workflow mining: frequent chains → suggested…"]
  tool_graph_analytics["Usage-chain analytics on the dashboard/stats…"]

  tool_graph_core --> tool_graph_ranking
  tool_graph_core --> tool_graph_mining
  tool_graph_core --> tool_graph_analytics

  classDef todo fill:#6e7781,stroke:#3d4248,color:#ffffff;
  class tool_graph_core,tool_graph_ranking,tool_graph_mining,tool_graph_analytics todo;
```

| Task | Status | Refs |
| --- | --- | --- |
| Co-occurrence graph from the activity log + related_tools hint in call_tool responses (flag-gated) | ⚪ Todo | — |
| Session-aware rank boost in retrieve_tools | ⚪ Todo | — |
| Workflow mining: frequent chains → suggested stored scripts (spec 097 synergy) | ⚪ Todo | — |
| Usage-chain analytics on the dashboard/stats page | ⚪ Todo | — |

</details>

<details>
<summary>⚪ Security gateway Tracks C/D (per-arg least-privilege + signature provenance) — Todo · P3</summary>

> 2026-12-29: Track C is largely covered by Spec 149 argument rules (v0.78.0); Track D is still unbuilt. Track A→Spec 056, Track B→Spec 059 (both shipped). UNBUILT: Track C per-ARGUMENT allow-listing (per-tool scope exists in mcp_direct_scope.go); Track D provenance + human-readable signature diff (SHA-256 pinning exists via Spec 032). Build ON 032/028, don't re-implement; honor the rug-pull re-quarantine interaction rule vs 032 auto-approve.

Spec: [054-mcp-security-gateway](./specs/054-mcp-security-gateway/)

</details>

<details>
<summary>⚪ Spec 151 review rules in the policy document — Todo</summary>

> Spec #2320 and plan #2376 are merged; five PRs planned, none started.

Spec: [151-policy-review-rules](./specs/151-policy-review-rules/)

</details>

<details>
<summary>⚪ Spec 150 policy templates for popular MCP servers — Todo</summary>

> Spec merged as #2318; not implemented.

Spec: [150-policy-templates](./specs/150-policy-templates/)

</details>

<details>
<summary>⚪ Spec 136 user-defined tool labels — Todo</summary>

> Issue #2045. Spec merged as #2055; not implemented.

Spec: [136-tool-labels](./specs/136-tool-labels/)

</details>

<details>
<summary>⚪ Spec 140 delegated review of held tools and skills — Todo</summary>

> Spec merged as #2100; not implemented.

Spec: [140-delegated-review](./specs/140-delegated-review/)

</details>

<details>
<summary>⚪ Candidate: serve the Web UI under a path prefix and allow framing — Todo</summary>

> Candidate. Issue #2254. Spec merged (#2262, #2290) under the number 149, shared with policy-language; not implemented.

Spec: [149-webui-base-path-framing](./specs/149-webui-base-path-framing/)

</details>

<details>
<summary>⚪ Candidate: proxy argument completion (completion/complete) — Todo</summary>

> Candidate. Issue #1970. No spec.

</details>

<details>
<summary>⚪ Candidate: configurable DCR client_name per upstream — Todo</summary>

> Candidate. Issue #2403. Needs a decision on presenting another product name to authorization servers, and on re-registration.

</details>

<details>
<summary>⚪ Candidate: better distribution for Linux — Todo</summary>

> Candidate. Issue #2398. The format is undecided.

</details>

<details>
<summary>⚪ Candidate: tray icon for Linux — Todo</summary>

> Candidate. Issue #2397. Scope and timing are undecided.

</details>

<details>
<summary>⚫ Server marketplace — Todo · parked · P3 · MCP-37</summary>

> PARKED. ~60% already ships (browse/search/one-click add). No spec yet; gaps tracked as MCP-3246..3250 (tray entries, metadata, telemetry). (070 is the registries-search-add spec, not a marketplace spec.)

</details>

<details>
<summary>⚫ Audit SIEM integration — Todo · parked · P3 · MCP-39</summary>

> PARKED. Splunk HEC / Elastic _bulk / syslog shippers reusing JSONL export pipeline.

</details>

<details>
<summary>⚫ Paid-tier MVP (billing / seats / license) — Todo · parked · P3 · MCP-40</summary>

> PARKED. Server-edition revenue motion: Ed25519 license tokens, seats, Stripe checkout. Behind //go:build server.

</details>

<details>
<summary>⚫ SDK v1 migration — Todo · parked · P3</summary>

> PARKED. Migrate to the v1 MCP Go SDK surface. 2026-12-29: mcp-go has been on v1 since #1204 (v0.65.0) and is pinned at v1.6.0 (#2070). If this entry meant mcp-go, it is done; if it meant the official Go SDK, it stays parked. Maintainer to decide.

</details>

<details>
<summary>🟢 Upgrade awareness &amp; guided update — Done · P0</summary>

> Corrected CI-filtered telemetry (2026-07-02): ~60% of last-14d active installs run pre-v0.40; latest stable v0.46.0 only 18.7%. Turn the existing internal/updatecheck background poll into a universal, non-intrusive, channel-aware upgrade nudge across every surface. Never blocks/modals; silent offline/CI. 2026-08-29 truth-sync: this epic was marked done, but FR-002's release/age delta was never built — the four shipped tasks are US-slices and the FR belonged to none of them. Spec 079 has only spec.md (no plan.md/tasks.md), so no checkbox surface could catch it; the deferral survived only as TODO(spec-079/FR-002) code comments, which is how an outside contributor found it (#1081). RESOLVED 2026-08-29 in #1085; all five tasks are now done and the epic is complete. Released in v0.47.0 to v0.63.0.

Spec: [079-upgrade-nudge](./specs/079-upgrade-nudge/)

```mermaid
graph LR
  upgrade_nudge_status_log["US1 slice: update availability in mcpproxy st…"]
  upgrade_nudge_surfacing["US1 remainder: dismissible Web UI banner + up…"]
  upgrade_nudge_channel["US2: channel-aware guided update command (bre…"]
  upgrade_nudge_quiet["US3: operator control + CI/offline quiet + no…"]
  upgrade_nudge_delta["FR-002 remainder: human-readable 'N releases…"]

  upgrade_nudge_status_log --> upgrade_nudge_surfacing
  upgrade_nudge_surfacing --> upgrade_nudge_channel
  upgrade_nudge_surfacing --> upgrade_nudge_quiet
  upgrade_nudge_channel --> upgrade_nudge_delta

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class upgrade_nudge_status_log,upgrade_nudge_surfacing,upgrade_nudge_channel,upgrade_nudge_quiet,upgrade_nudge_delta done;
```

| Task | Status | Refs |
| --- | --- | --- |
| US1 slice: update availability in mcpproxy status + deduped startup log | 🟢 Done | #798 |
| US1 remainder: dismissible Web UI banner + update_check config block | 🟢 Done | #805 |
| US2: channel-aware guided update command (brew/dmg/deb/rpm/docker/go-install detection, build-time channel marker) | 🟢 Done | #818 |
| US3: operator control + CI/offline quiet + no prerelease downgrade nudges | 🟢 Done | #911 |
| FR-002 remainder: human-readable "N releases / M weeks behind" delta on status, doctor, startup log, Web UI and the tray | 🟢 Done | #1085 |

</details>

<details>
<summary>🟢 Connect step trust: preview, visible backup, one-click undo — Done · P0</summary>

> Legacy wizard telemetry APPEARED to show 72.4% of engaged users skipping the connect step - debunked 2026-07-06: an instrumentation artifact, genuine never-connected skip = 0% (the wizard stamped skipped on users who connected via ConnectModal/CLI/manual config); real cliff is one-and-done installs ~48% (day-1 return 31%, identity-deduped 2026-07-10), see specs/080. Completers retain ~50% at two weeks vs 6% for non-engaged (correlation with engagement, not causation by the connect step). Backups already exist (internal/connect/backup.go) but are invisible in the Web UI. Close the trust gap: preview the exact config diff, surface the backup, offer one-click undo, explain the macOS TCC prompt. Released in v0.47.0 to v0.53.0.

Spec: [078-connect-trust-preview](./specs/078-connect-trust-preview/)

```mermaid
graph LR
  connect_trust_preview["US1: preview API + wizard diff UI (exact entr…"]
  connect_trust_backup_visibility["US1: surface backup_path in Web UI + retentio…"]
  connect_trust_undo["US2: one-click undo/disconnect in wizard"]
  connect_trust_tcc_copy["US2: pre-emptive macOS TCC explanation in wiz…"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class connect_trust_preview,connect_trust_backup_visibility,connect_trust_undo,connect_trust_tcc_copy done;
```

| Task | Status | Refs |
| --- | --- | --- |
| US1: preview API + wizard diff UI (exact entry, API-key masking) | 🟢 Done | #802 |
| US1: surface backup_path in Web UI + retention policy | 🟢 Done | #799 |
| US2: one-click undo/disconnect in wizard | 🟢 Done | #804 |
| US2: pre-emptive macOS TCC explanation in wizard | 🟢 Done | #910 |

</details>

<details>
<summary>🟢 Spec 116 config commit consistency: one commit section, atomic removal, upstream retirement — Done · P0</summary>

> Shipped 2026-10-12..10-14. Unticked tasks.md boxes are stale (the work merged); spec-gardener #1594 syncs them. Released in v0.71.0.

Spec: [116-config-commit-consistency](./specs/116-config-commit-consistency/) · PR: #1590 #1600 #1608 #1612 #1621

</details>

<details>
<summary>🟢 Spec 117 review-bound approvals: durable baselines, hash-bound approvals, ordered tool inventories — Done · P0</summary>

> Shipped 2026-10-12..10-13 (PR-1..3). Released in v0.71.0.

Spec: [117-review-bound-approvals](./specs/117-review-bound-approvals/) · PR: #1604 #1605 #1609

</details>

<details>
<summary>🟢 Spec 118 profile pin as the visibility boundary for agent tokens on every REST/SSE read door — Done · P0</summary>

> Shipped 2026-10-19..11-03: #1684 GET /servers held to the pin, #1688 spec, #1821 pin intersected into the shared enumeration predicate (AuthContext.BoundToPinReach). Shares number 118 with auto-rescan-on-change. Released in v0.72.0 to v0.73.0.

Spec: [118-pin-visibility-boundary](./specs/118-pin-visibility-boundary/) · PR: #1684 #1688 #1821

</details>

<details>
<summary>🟢 Spec 119 scan is the default trust mode; a clean-scanned contract change auto-approves — Done · P0</summary>

> Shipped 2026-10-25. Manual trust mode still holds every change. Released in v0.72.0.

Spec: [119-scan-default-trust](./specs/119-scan-default-trust/) · PR: #1740

</details>

<details>
<summary>🟢 Spec 120 structural change gate in front of the scan-mode approval — Done · P0</summary>

> Shipped 2026-10-26. Hint changes, schema widening, output-schema changes and hash-equal dispatch-tier moves hold whatever the verdict. Released in v0.72.0.

Spec: [120-scan-structural-gate](./specs/120-scan-structural-gate/) · PR: #1781

</details>

<details>
<summary>🟢 Non-Docker sandbox isolation (Landlock) — Done · P1 · MCP-34</summary>

> Landlock LSM + setrlimit native sandbox for stdio upstreams; no userns (Ubuntu 24.04 safe). Originated from roadmap item #11 (no dedicated spec — 054 is the unrelated security-gateway spec). Code in internal/sandbox/; PRs #754/#759/#768/#781/#782. Released in v0.46.0 to v0.47.0.

```mermaid
graph LR
  sandbox_spike["Landlock sandbox spike (MCP-34.1)<br/>MCP-3232"]
  sandbox_mode_config["isolation.mode enum + resolver (MCP-34.2)<br/>MCP-3233"]
  sandbox_launcher["Native sandbox launcher Landlock+rlimits (MCP…<br/>MCP-3234"]
  sandbox_scanner_parity["Scanner-flow parity under sandbox (MCP-34.4)<br/>MCP-3235"]
  sandbox_snap_docker_it["snap-docker integration tests + CI (MCP-34.5)<br/>MCP-3236"]

  sandbox_spike --> sandbox_mode_config
  sandbox_mode_config --> sandbox_launcher
  sandbox_launcher --> sandbox_scanner_parity
  sandbox_scanner_parity --> sandbox_snap_docker_it

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class sandbox_spike,sandbox_mode_config,sandbox_launcher,sandbox_scanner_parity,sandbox_snap_docker_it done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Landlock sandbox spike (MCP-34.1) | 🟢 Done | `MCP-3232` #754 |
| isolation.mode enum + resolver (MCP-34.2) | 🟢 Done | `MCP-3233` #759 |
| Native sandbox launcher Landlock+rlimits (MCP-34.3) | 🟢 Done | `MCP-3234` #768 |
| Scanner-flow parity under sandbox (MCP-34.4) | 🟢 Done | `MCP-3235` #781 |
| snap-docker integration tests + CI (MCP-34.5) | 🟢 Done | `MCP-3236` #782 |

</details>

<details>
<summary>🟢 Spec 076 deterministic offline tool-scanner — Done · P1 · MCP-3574</summary>

> Deterministic offline signal pipeline replaces ~10%-recall scanner; scan-eval --gate (recall>=0.90 / FP<=5%) in CI. Released in v0.47.0.

Spec: [076-deterministic-tool-scanner](./specs/076-deterministic-tool-scanner/)

```mermaid
graph LR
  scanner_v2_foundation["detect-engine foundation (T1)<br/>MCP-3575"]
  scanner_v2_hard_checks["3 hard checks + scanner wiring (US1 MVP)<br/>MCP-3576"]
  scanner_v2_soft_checks["3 soft checks + patterns confidence (US2)<br/>MCP-3577"]
  scanner_v2_consensus["Consensus risk-score + report transparency (U…<br/>MCP-3578"]
  scanner_v2_eval_gate["Eval corpus + CI recall/FP gate (US3)<br/>MCP-3579"]
  scanner_v2_docs["Tool-scanner detect-engine docs (T22)<br/>MCP-3683"]

  scanner_v2_foundation --> scanner_v2_hard_checks
  scanner_v2_foundation --> scanner_v2_soft_checks
  scanner_v2_hard_checks --> scanner_v2_consensus
  scanner_v2_soft_checks --> scanner_v2_consensus
  scanner_v2_hard_checks --> scanner_v2_eval_gate
  scanner_v2_eval_gate --> scanner_v2_docs

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class scanner_v2_foundation,scanner_v2_hard_checks,scanner_v2_soft_checks,scanner_v2_consensus,scanner_v2_eval_gate,scanner_v2_docs done;
```

| Task | Status | Refs |
| --- | --- | --- |
| detect-engine foundation (T1) | 🟢 Done | `MCP-3575` #769 |
| 3 hard checks + scanner wiring (US1 MVP) | 🟢 Done | `MCP-3576` #770 |
| 3 soft checks + patterns confidence (US2) | 🟢 Done | `MCP-3577` #775 |
| Consensus risk-score + report transparency (US4) | 🟢 Done | `MCP-3578` #776 |
| Eval corpus + CI recall/FP gate (US3) | 🟢 Done | `MCP-3579` #777 |
| Tool-scanner detect-engine docs (T22) | 🟢 Done | `MCP-3683` #780 |

</details>

<details>
<summary>🟢 Analytics dashboard as default page — Done · P1</summary>

> Per-server / per-tool token-drain graphs; make the dashboard the default landing page. 2026-07-10 truth-sync: spec 069 is SHIPPED (25/26 — the only open task is a Playwright verification sweep), so the graphs half is done. 2026-08-31 audit: the default-landing half shipped too - frontend/src/router/index.ts routes path '/' to the Dashboard component, guarded by frontend/tests/unit/dashboard-default-landing.spec.ts. Spec 069's one remaining task (T023) is a local Playwright verification sweep that leaves no committed artifact: a human can run it and tick the box, but no code evidence can ever confirm it, so it cannot gate the epic. The epic is complete. Released in v0.61.0.

Spec: [069-observability-usage-graphs](./specs/069-observability-usage-graphs/)

```mermaid
graph LR
  analytics_token_drain_graphs["Per-server / per-tool token-drain graphs"]
  analytics_default_landing["Make dashboard the default landing page"]

  analytics_token_drain_graphs --> analytics_default_landing

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class analytics_token_drain_graphs,analytics_default_landing done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Per-server / per-tool token-drain graphs | 🟢 Done | — |
| Make dashboard the default landing page | 🟢 Done | #1044 |

</details>

<details>
<summary>🟢 Registries — easier search + add-server — Done · P1</summary>

> Lower the friction of finding a server in a registry and adding it; lean on the official registry protocol work. 2026-07-10 truth-sync: both children shipped — spec 070 is 21/24 (the 3 open tasks are pre-PR chores: worktree baseline, run gates, apply gate decisions) and 071 is 12/12. depends_on [ux-audit] dropped: a done epic cannot depend on a todo one.

Spec: [070-registry-easy-upstream-add](./specs/070-registry-easy-upstream-add/)

```mermaid
graph LR
  registries_search_ux["Improved registry search UX"]
  registries_official_protocol["Official registry protocol integration"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class registries_search_ux,registries_official_protocol done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Improved registry search UX | 🟢 Done | — |
| Official registry protocol integration | 🟢 Done | — |

</details>

<details>
<summary>🟢 Scanner simplification (deterministic default, opt-in deep scan) — Done · P1</summary>

> Make the Spec 076 detect engine the always-on offline default; demote Docker scanners + source extraction to opt-in deep scan that never blocks/degrades the baseline; single unified report. COMPLETE: US1 #786, US2 #792, US4 #794, US3 + deep-scan trust fixes + docs truth sweep (T037-T039) #793 — all merged; shipped in v0.47.0-rc.2. Remaining 4 unchecked tasks in tasks.md are documented scope-outs. First of the 5 personal-edition polish verticals.

Spec: [077-scanner-simplification](./specs/077-scanner-simplification/)

```mermaid
graph LR
  scanner_simpl_baseline["US1: deterministic offline baseline default +…"]
  scanner_simpl_unified_report["US2: single merged report + cross-scanner con…"]
  scanner_simpl_deep_optin["US3: opt-in deep scan (off by default), never…"]
  scanner_simpl_notifications["US4: collapse scan-notification storm into on…"]
  scanner_simpl_deepscan_fixes["Deep-scan trust fixes: nil-Security gating bu…"]

  scanner_simpl_baseline --> scanner_simpl_unified_report
  scanner_simpl_baseline --> scanner_simpl_deep_optin
  scanner_simpl_unified_report --> scanner_simpl_deep_optin
  scanner_simpl_unified_report --> scanner_simpl_notifications
  scanner_simpl_deep_optin --> scanner_simpl_deepscan_fixes

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class scanner_simpl_baseline,scanner_simpl_unified_report,scanner_simpl_deep_optin,scanner_simpl_notifications,scanner_simpl_deepscan_fixes done;
```

| Task | Status | Refs |
| --- | --- | --- |
| US1: deterministic offline baseline default + curated hard phrase_injection check (delete duplicate legacy rules) | 🟢 Done | #786 |
| US2: single merged report + cross-scanner consensus confidence | 🟢 Done | #792 |
| US3: opt-in deep scan (off by default), never blocks/degrades baseline; config migration | 🟢 Done | #793 |
| US4: collapse scan-notification storm into one debounced settled event (MCP-2207) | 🟢 Done | #794 |
| Deep-scan trust fixes: nil-Security gating bug (source fetch runs with deep scan off on default configs), FR-014 verdict inversion (Dangerous deep finding < Warning), surface silently-skipped Docker scanners (non-nil deep_scan descriptor + CLI hint on security enable) | 🟢 Done | #793 |

</details>

<details>
<summary>🟢 tpa-db: versioned TPA signature database for the offline scanner — Done · P1</summary>

> Vision pillar 'feel protected': the deterministic detect engine (Spec 076/077) ships with built-in checks but no updatable knowledge of in-the-wild Tool Poisoning Attacks. Build a versioned, offline-first signature/pattern database (known TPA campaigns, malicious phrase corpora, IoC hashes) that the engine consumes — bundled with the binary, refreshable out-of-band, community-contributable, and guarded by the existing scan-eval recall/FP CI gate. SPEC STAGE: specs/101-tpa-db MERGED as PR #1028 on 2026-08-27 (kept in this note, not in pr:, because pr: is implementation evidence and a docs(specs) merge is not that); 2026-10-20: US1 (tpa-db-format: signed four-key Ed25519 sidecar, verify-before-parse loader, per-authority anti-downgrade state, full-digest rollback, coverage degrade) shipped as #1701; US2 corpus in a sibling session (#1702, open); 2026-10-22: US3 (tpa-db-refresh, implements Spec 087 US1+US2: daily file+optional signed fetch refresh, activation self-check, freshness surfaces, cached re-protection sweep) shipped as #1720. Epic stays in_progress until the corpus (US2) lands. All three slices are in: US2 corpus merged as #1702. Released in v0.72.0 to v0.74.0. The publisher key set still ships empty.

Spec: [101-tpa-db](./specs/101-tpa-db/)

```mermaid
graph LR
  tpa_db_format["Signature DB format + loader (versioned, sign…"]
  tpa_db_corpus["Seed corpus: catalog known public TPA campaig…"]
  tpa_db_refresh["Out-of-band refresh (offline-friendly: manual…"]

  tpa_db_format --> tpa_db_corpus
  tpa_db_format --> tpa_db_refresh

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class tpa_db_format,tpa_db_corpus,tpa_db_refresh done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Signature DB format + loader (versioned, signed, bundled default) | 🟢 Done | #1701 |
| Seed corpus: catalog known public TPA campaigns/patterns into the DB | 🟢 Done | #1702 |
| Out-of-band refresh (offline-friendly: manual file drop + optional fetch), eval-gated | 🟢 Done | #1720 |

</details>

<details>
<summary>🟢 Deferred-schema serialization for the direct tools/list surface (spec 102) — Done · P1</summary>

> Direct mode enumerates every upstream tool but always ships full inputSchema (~30K tokens for a 100-tool fleet; Spec 083 profiling put ~77% of the payload in schemas agents rarely read). Deferred serialization keeps every tool name, description and annotation and appends the Spec 085 compact signature instead of the schema, with describe_tool on the direct surface to recover it and the shipped pre-dispatch validation turning a wrong guess into one self-healing retry. Not a new routing_mode — a serialization mode of the direct surface, on the same tool_response_mode axis that already governs retrieve_tools. Spec merged in #1035 (issue #971, maintainer-accepted direction). COMPLETE: all 89 tasks shipped in #1063; the settings UI for both serialization axes followed in #1082; #1083/#1084 fixed in #1086. MEASURED SAVINGS FELL WELL SHORT OF THE ~88% ORIGINALLY PROJECTED: 29.7% on the frozen 45-tool reference corpus and 34.8% on a 527-tool snapshot, with 38.9% the arithmetic ceiling even if both the schema and the signature were deleted. The projection assumed schemas dominate the payload; names, descriptions and annotations turn out to carry most of it. SC-001 was RESTATED per corpus shape (maintainer decision 2026-08-29): now >=25% on the 45-tool corpus and >=30% at fleet scale, both asserted in internal/server/mcp_routing_deferred_tokens_test.go, with the original 70% kept as an upper tripwire. Unblocks token-bench — and that measured shortfall is the first thing token-bench has to explain. Released in v0.63.0.

Spec: [102-schema-deferred](./specs/102-schema-deferred/) · PR: #1063

</details>

<details>
<summary>🟢 Agent-token scope hardening: every MCP request authorized by its own scope (spec 105) — Done · P1</summary>

> The Spec 104 cross-model review verified 'an agent token sees and uses only its granted servers, profile and tiers' against the code one surface at a time and found eight places where a legitimately narrow token could learn about or act on servers outside its grant: cached responses, set_profile and profile-URL responses, retrieve_tools metadata, direct-publication filtering, target-tier execution, aggregated prompts, per-server management ops, and refusal shapes. Spec 105 is the acceptance contract (19 astra rounds, ready-for-plan 2026-09-07). Five fix sessions ran in parallel from the review and MERGED 2026-09-08 (#1223 target tier, #1224 tail_log, #1225 set_profile, #1226 read_cache provenance, #1227 prompt owner + deleted-pin enumeration), each live-verified against a baseline binary and astra-reviewed to CLEAN. Each of those PR bodies carries a 'Follow-ups / Spec 105 gaps' checklist — the todo tasks below are those lists grouped by FR. Prerequisite for auto-routing-mode: Spec 104 FR-016 states the invariant these corrections make true. Released in v0.66.0 to v0.68.0.

Spec: [105-agent-scope-hardening](./specs/105-agent-scope-hardening/)

```mermaid
graph LR
  scope_fix_target_tier["FR-009 (dispatch half): call_tool_* requires…"]
  scope_fix_tail_log["FR-007 (name half): upstream_servers tail_log…"]
  scope_fix_set_profile["FR-003: set_profile reports token ∩ profile,…"]
  scope_fix_read_cache["FR-001: cached responses carry the producer's…"]
  scope_fix_prompts_profile_url["FR-006 + FR-004 (deleted pin): aggregated pro…"]
  scope_retrieve_tools["FR-005: retrieve_tools filters by scope BEFOR…"]
  scope_direct_publication["FR-008: direct-surface definitions take owner…"]
  scope_refusal_shapes["FR-010: scope-first refusal precedence; dispa…"]
  scope_selectable_profile_predicate["FR-003/FR-004 remainder: selectable-profile p…"]
  scope_cache_legacy_invalidation["FR-002 + FR-001 remainder: legacy/unstamped a…"]
  scope_log_attribution["FR-007 remainder: per-record canonical log ow…"]
  scope_target_identity_producers["FR-009 remainder: producer-side exact-name id…"]
  scope_fix_stored_script_admin["FR-012: stored-script enumeration is administ…"]
  scope_regression_suite["FR-011/FR-013/FR-014: two-fixture differentia…"]

  scope_retrieve_tools --> scope_refusal_shapes
  scope_fix_set_profile --> scope_selectable_profile_predicate
  scope_fix_prompts_profile_url --> scope_selectable_profile_predicate
  scope_fix_read_cache --> scope_cache_legacy_invalidation
  scope_fix_tail_log --> scope_log_attribution
  scope_fix_target_tier --> scope_target_identity_producers
  scope_retrieve_tools --> scope_regression_suite
  scope_direct_publication --> scope_regression_suite
  scope_refusal_shapes --> scope_regression_suite

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class scope_fix_target_tier,scope_fix_tail_log,scope_fix_set_profile,scope_fix_read_cache,scope_fix_prompts_profile_url,scope_retrieve_tools,scope_direct_publication,scope_refusal_shapes,scope_selectable_profile_predicate,scope_cache_legacy_invalidation,scope_log_attribution,scope_target_identity_producers,scope_fix_stored_script_admin,scope_regression_suite done;
```

| Task | Status | Refs |
| --- | --- | --- |
| FR-009 (dispatch half): call_tool_* requires the TARGET tool's tier, fail closed on unresolved tiers; approval records keep exact ns:name identity | 🟢 Done | #1223 |
| FR-007 (name half): upstream_servers tail_log authorizes the server against effective scope before lookup, non-disclosing | 🟢 Done | #1224 |
| FR-003: set_profile reports token ∩ profile, selectable-profile predicate, non-selectable == nonexistent | 🟢 Done | #1225 |
| FR-001: cached responses carry the producer's authorization snapshot; read_cache and the REST cache branch refuse narrower readers | 🟢 Done | #1226 |
| FR-006 + FR-004 (deleted pin): aggregated prompts authorized by canonical registration owner; profile URL / set_profile stop enumerating on a deleted pin | 🟢 Done | #1227 |
| FR-005: retrieve_tools filters by scope BEFORE limiting; indexed counts, usage ranking, debug output and session risk computed over the authorized population only | 🟢 Done | #1325 |
| FR-008: direct-surface definitions take owner and tier from their own registration identity at every publication seam, both skew directions, full and deferred | 🟢 Done | #1326 |
| FR-010: scope-first refusal precedence; dispatch denials and 'available servers' never name hidden servers; describe_tool not-found and alias resolution computed over the authorized corpus | 🟢 Done | #1328 |
| FR-003/FR-004 remainder: selectable-profile predicate for UNPINNED tokens on /mcp/p/<slug>, /mcp/p, /mcp/p/ and set_profile; identical status+body across missing / deleted / not-selectable / pin-mismatch / no-profiles (#1225 + #1227 follow-up lists) | 🟢 Done | #1283 |
| FR-002 + FR-001 remainder: legacy/unstamped and internal (registry, guesser) cache entries refused for every caller and durably invalidated; monotone recursive provenance; existence-non-disclosing refusal on MCP and REST (#1226 follow-up list) | 🟢 Done | #1282 |
| FR-007 remainder: per-record canonical log ownership (a/b vs a_b share one file), filter-before-limit + authorized lines_returned, subject-bound OAuth-callback logging, canonical container ownership in Docker cleanup (#1224 follow-up list) | 🟢 Done | #1284 |
| FR-009 remainder: producer-side exact-name identity (checkToolApprovals / differential index collapse ns:erase to erase), direct-name dispatch + preflight share lookupToolApproval, unresolved/stale identity refuses scoped callers, full 54-cell acceptance tables (#1223 follow-up list) | 🟢 Done | #1279 |
| FR-012: stored-script enumeration is administrator-only (PR H0) | 🟢 Done | #1285 |
| FR-011/FR-013/FR-014: two-fixture differential oracle with sentinels across the applicability matrix, credential-authenticated HTTP matrix over every /mcp surface, admin p95 perf gate on the frozen 527-tool snapshot | 🟢 Done | #1332 |

</details>

<details>
<summary>🟢 Auto routing mode: budget-fitted tool surface per session (spec 104) — Done · P1</summary>

> routing_mode: auto measures, per session and on the catalog that session will actually see, the three candidate surfaces (direct full, direct deferred, retrieve compact — the Spec 103 bench cell names) with the real tokenizer and serves the richest rung under a 12,000-token budget, so the small-fleet developer gets the whole menu with schemas and the 1,000-tool fleet stays on search — the current default is strictly worse than no proxy for the first population. Decision record (rung, three measurements, budget, counts, scope label, reason, time) surfaces in the routing API, doctor, tray, Web UI and telemetry; hysteresis so a 1% catalog change never flips a live session. Spec: 14 astra rounds, ready-for-plan 2026-09-07; its fixed-surface corrections were split out as Spec 105 (FR-016 states the invariant 105 makes true), hence the hard dependency. P1 = US1-4 (rung selection, session stability, scoped measurement, routing API + doctor); P2 = US5-6 (hysteresis reporting, tray/Web UI rendering, telemetry). Released in v0.79.0 as an opt-in mode; the default routing mode is unchanged and changing it is a separate decision. Review follow-ups: issue #2494.

Spec: [104-auto-routing-mode](./specs/104-auto-routing-mode/)

```mermaid
graph LR
  auto_routing_p1["P1 (US1-4): per-session measurement of the th…"]
  auto_routing_p2["P2 (US5-6): hysteresis reporting on catalog c…"]

  auto_routing_p1 --> auto_routing_p2

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class auto_routing_p1,auto_routing_p2 done;
```

| Task | Status | Refs |
| --- | --- | --- |
| P1 (US1-4): per-session measurement of the three candidates on the scoped catalog, rung selection under the budget, stable sessions, decision record in routing API + doctor | 🟢 Done | #2408 #2417 #2418 #2421 |
| P2 (US5-6): hysteresis reporting on catalog change, tray + Web UI rendering of the decision, telemetry counters | 🟢 Done | #2436 #2438 |

</details>

<details>
<summary>🟢 Spec 113 upstream resilience: OAuth refresh, discovery, call-error taxonomy, session re-init — Done · P1</summary>

> Shipped 2026-10-06..10-17 (113-a..f, plus #1650 serializing session re-init with in-flight requests). tasks.md checkboxes were never ticked (0/100); spec-gardener #1594 syncs them. Released in v0.71.0.

Spec: [113-upstream-resilience](./specs/113-upstream-resilience/) · PR: #1495 #1498 #1499 #1501 #1502 #1504 #1510 #1650

</details>

<details>
<summary>🟢 Spec 115 admin MCP credentials tool: client credentials + agent token lifecycle — Done · P1</summary>

> Shipped 2026-10-10. #1579 (activity table fold + orphan seed honouring the Spec 115 guard) is an open follow-up fix. Released in v0.71.0.

Spec: [115-mcp-credential-lifecycle](./specs/115-mcp-credential-lifecycle/) · PR: #1557

</details>

<details>
<summary>🟢 Quarantine/approval testing pilot: independent policy model, scenario inventory, mutation gate — Done · P1</summary>

> Shipped 2026-10-13..10-16: internal/qapilot model, S01-S26 scenarios, check ledger + mutation set run by quarantine-pilot.yml; #1634 fixed an approval-hash collision the pilot found. Docs: docs/development/quarantine-approval-pilot.md. Released in v0.71.0.

PR: #1619 #1631 #1634

</details>

<details>
<summary>🟢 Spec 118 automatic rescan after a tool-definition change (clean verdict recorded as hold evidence) — Done · P1</summary>

> Shipped 2026-10-20. Switch security.auto_rescan_on_change (default on) AND auto_baseline_scan. No tasks.md (spec-only folder). Released in v0.72.0.

Spec: [118-auto-rescan-on-change](./specs/118-auto-rescan-on-change/) · PR: #1689

</details>

<details>
<summary>🟢 Spec 122 SkillSpector-informed checks for the built-in tool scanner — Done · P1</summary>

> Shipped 2026-11-02: refusal.directive, padding.hidden, exfil.composite, payload.reconstructed, direct-prohibition cap. Review-gate corpus detect_review_corpus_v1.json. Released in v0.73.0.

Spec: [122-scanner-skillspector-checks](./specs/122-scanner-skillspector-checks/) · PR: #1818

</details>

<details>
<summary>🟢 Spec 123 encrypt upstream OAuth tokens at rest (opt-in key, doctor section, auth tokens commands) — Done · P1</summary>

> Shipped 2026-11-12 (spec, storage-location doc fix, PR-2 sealing, PR-3 operator surfaces). tasks.md boxes (0/56) are unticked but the work merged; a spec-gardener pass should sync them. Released in v0.74.0.

Spec: [123-oauth-token-encryption](./specs/123-oauth-token-encryption/) · PR: #1886 #1887 #1888 #1891

</details>

<details>
<summary>🟢 Spec 124 work sessions and the failure timeline — Done · P1</summary>

> Released in v0.74.0 (PR-1) and v0.76.0 (CLI and Web UI).

Spec: [124-session-failure-timeline](./specs/124-session-failure-timeline/)

```mermaid
graph LR
  session_failure_timeline_record["PR-1: record and keep (work sessions, attempt…"]
  session_failure_timeline_cli["PR-2: CLI commands for work sessions and the…"]
  session_failure_timeline_web["PR-3: Web UI session panel and timeline (unit…"]

  session_failure_timeline_cli --> session_failure_timeline_web

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class session_failure_timeline_record,session_failure_timeline_cli,session_failure_timeline_web done;
```

| Task | Status | Refs |
| --- | --- | --- |
| PR-1: record and keep (work sessions, attempt roles, upstream_event rows, session-aware retention, REST doors) | 🟢 Done | #1918 |
| PR-2: CLI commands for work sessions and the timeline (cliclient methods, docs/cli/activity-commands.md) | 🟢 Done | #2074 |
| PR-3: Web UI session panel and timeline (unit tests, Playwright sweep, docs/web-ui/) | 🟢 Done | #2073 |

</details>

<details>
<summary>🟢 Spec 125 Skills over MCP: catalog, approval gate, read-only agent tools — Done · P1</summary>

> Shipped 2026-11: catalog, approval gate, agent tools, native discovery on single-server endpoints, Web Skills tab and held-skill review. Follow-up UX passes are the skills-review-ux epic (Specs 130, 131). Released in v0.74.0 to v0.75.0.

Spec: [125-skills-over-mcp](./specs/125-skills-over-mcp/)

```mermaid
graph LR
  skills_over_mcp_spec["Spec 125 Skills over MCP"]
  skills_over_mcp_catalog["PR-1: administrator-only skills catalog (skil…"]
  skills_over_mcp_gate["PR-2: hold, scan, approve and block upstream…"]
  skills_over_mcp_agent_tools["PR-3: retrieve_skills / load_skill / read_ski…"]
  skills_over_mcp_web["Web Skills tab for reviewing and browsing ski…"]
  skills_over_mcp_native["Native Skills discovery and reads on single-s…"]
  skills_over_mcp_review_queue["Review held skills from Home, the review queu…"]

  skills_over_mcp_spec --> skills_over_mcp_catalog
  skills_over_mcp_catalog --> skills_over_mcp_gate
  skills_over_mcp_gate --> skills_over_mcp_agent_tools
  skills_over_mcp_agent_tools --> skills_over_mcp_web
  skills_over_mcp_agent_tools --> skills_over_mcp_native
  skills_over_mcp_web --> skills_over_mcp_review_queue

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class skills_over_mcp_spec,skills_over_mcp_catalog,skills_over_mcp_gate,skills_over_mcp_agent_tools,skills_over_mcp_web,skills_over_mcp_native,skills_over_mcp_review_queue done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Spec 125 Skills over MCP | 🟢 Done | #1919 |
| PR-1: administrator-only skills catalog (skills/list, skills/get, bbolt buckets, REST + CLI) | 🟢 Done | #1921 |
| PR-2: hold, scan, approve and block upstream skills | 🟢 Done | #1923 |
| PR-3: retrieve_skills / load_skill / read_skill_file for agents | 🟢 Done | #1928 |
| Web Skills tab for reviewing and browsing skills | 🟢 Done | #1950 |
| Native Skills discovery and reads on single-server endpoints | 🟢 Done | #1949 |
| Review held skills from Home, the review queue and the macOS tray | 🟢 Done | #1951 |

</details>

<details>
<summary>🟢 Spec 127 argument rules in profiles (deny a value, narrow values, path prefix, forbid) — Done · P1</summary>

> Superseded by Spec 149 (epic policy-language): never implemented on its own. Its argument rules shipped as policy matchers in #2277, released in v0.78.0.

Spec: [127-profile-argument-rules](./specs/127-profile-argument-rules/)

```mermaid
graph LR
  profile_argument_rules_spec["Agree on the specification"]


  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class profile_argument_rules_spec done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #1943 |

</details>

<details>
<summary>🟢 Spec 128 server outcomes on retrieve_tools and tools/list (unavailable servers in reach, fixed vocabulary) — Done · P1</summary>

> All three slices merged after v0.79.2; on by default, off with agent_server_outcomes: false. Agent trial recorded in quickstart.md (#2593). Idea 3 of the 2026-11-19 LiteLLM MCP Gateway comparison.

Spec: [128-server-list-outcomes](./specs/128-server-list-outcomes/)

```mermaid
graph LR
  server_list_outcomes_spec["Agree on the specification"]
  server_list_outcomes_retrieve["Slice 1: retrieve_tools names unavailable ser…"]
  server_list_outcomes_list["Slice 2: tools/list names unavailable servers"]
  server_list_outcomes_describe["Slice 3: describe_tool says why a server is u…"]

  server_list_outcomes_spec --> server_list_outcomes_retrieve
  server_list_outcomes_retrieve --> server_list_outcomes_list
  server_list_outcomes_retrieve --> server_list_outcomes_describe

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class server_list_outcomes_spec,server_list_outcomes_retrieve,server_list_outcomes_list,server_list_outcomes_describe done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification | 🟢 Done | #1944 |
| Slice 1: retrieve_tools names unavailable servers | 🟢 Done | #2540 |
| Slice 2: tools/list names unavailable servers | 🟢 Done | #2570 |
| Slice 3: describe_tool says why a server is unavailable | 🟢 Done | #2586 |

</details>

<details>
<summary>🟢 Spec 132 browser login for MCP clients: MCPProxy as an OAuth 2.1 authorization server — Done · P1</summary>

> Opt-in (mcp_oauth_enabled), personal edition only. Backend, consent, management surfaces and the Connect choice have shipped; only claude-code is a verified browser-login client (verification/real-clients.md). Released in v0.76.0. Client metadata documents are epic cimd-client-registration. Issue #1971 is still open.

Spec: [132-client-oauth-login](./specs/132-client-oauth-login/)

```mermaid
graph LR
  client_oauth_login_spec["Agree on the specification (spec, consent con…"]
  client_oauth_login_backend["PR-1a..1f: opt-in switch, protocol logic, sto…"]
  client_oauth_login_consent["PR-2a..2c: consent page with client name sugg…"]
  client_oauth_login_connect["PR-3: browser-login choice in Connect, sweep…"]

  client_oauth_login_spec --> client_oauth_login_backend
  client_oauth_login_backend --> client_oauth_login_consent
  client_oauth_login_consent --> client_oauth_login_connect

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class client_oauth_login_spec,client_oauth_login_backend,client_oauth_login_consent,client_oauth_login_connect done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification (spec, consent contract after review) | 🟢 Done | #1996 #2011 |
| PR-1a..1f: opt-in switch, protocol logic, storage, runtime service, HTTP endpoints, e2e script and docs | 🟢 Done | #1997 #2010 #2012 #2013 #2017 #2019 |
| PR-2a..2c: consent page with client name suggestion, logins in Clients hub / CLI / MCP, sign-in requests in the macOS tray | 🟢 Done | #2020 #2021 #2022 |
| PR-3: browser-login choice in Connect, sweep and real-client record | 🟢 Done | #2025 #2039 |

</details>

<details>
<summary>🟢 Spec 134 Web UI simplification: problems first, no function lost — Done · P1</summary>

> PR 1-8 merged 2026-11 (tokens and shell, Servers table, server detail/review/skills, Home, Activity calls view, Tools, Clients/tokens/usage, settings/profile editor/wizard). No tasks.md; completeness is tracked against specs/134-webui-simplify/function-inventory.md. Released in v0.76.0.

Spec: [134-webui-simplify](./specs/134-webui-simplify/)

```mermaid
graph LR
  webui_simplify_spec["Agree on the specification and function inven…"]
  webui_simplify_impl["PR 1-8: redesigned shell, Servers, server det…"]

  webui_simplify_spec --> webui_simplify_impl

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class webui_simplify_spec,webui_simplify_impl done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Agree on the specification and function inventory | 🟢 Done | #2046 |
| PR 1-8: redesigned shell, Servers, server detail, Home, Activity, Tools, Clients, Settings | 🟢 Done | #2049 #2052 #2051 #2053 #2054 #2056 #2057 #2058 |

</details>

<details>
<summary>🟢 Tray↔core decoupling: socket/REST API only, no config-file reads — Done · P2</summary>

> Architecture rule (CLAUDE.md): the tray holds no state and talks to the core only via socket/REST + SSE. 2026-07-11 source-of-truth re-audit + fix: Swift tray was already clean (MCPProxyApp.swift opens the config in an external editor, never parses it); the Go tray's update-check gate was already reworked to core-API gating (#805). The last violation — config.LoadFromFile in the Go tray's OAuth login path, live since ff03db92 (2026-05-18, #477) — turned out to be FUNCTIONALLY DEAD: the loaded config fed only two debug log lines, while the actual trigger was already the core-API TriggerOAuthLogin. Deleted rather than ported to REST. Bootstrap reads (socket path, config PATH without parsing, CA cert) are allowed and remain. Now enforced by a test so the rule cannot silently rot.

```mermaid
graph LR
  tray_oauth_config_read["Delete the dead config read in the Go tray OA…"]
  tray_config_import_guard["Test guard (internal/tray/config_import_guard…"]

  tray_oauth_config_read --> tray_config_import_guard

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class tray_oauth_config_read,tray_config_import_guard done;
```

| Task | Status | Refs |
| --- | --- | --- |
| Delete the dead config read in the Go tray OAuth path (config.LoadFromFile) + drop the now-unused internal/config import. GetConfigPath stays on the interface — openConfigDir still needs the path to reveal the dir in the file manager. | 🟢 Done | — |
| Test guard (internal/tray/config_import_guard_test.go) failing any tray-side call to config.LoadFromFile/Load/SaveConfig/... Parses source on disk, so a violation cannot hide behind an inactive build tag. Bans config FILE I/O, not the config package — cmd/mcpproxy-tray legitimately references the config.LogConfig type for its own logger. | 🟢 Done | — |

</details>

<details>
<summary>🟢 Spec 107 server edition SSO front door hardened for real IdPs — Done · P2</summary>

> Generic OIDC, IdP-group -> server allowlist, attributable JSONL audit line; freeze the latent multiuser/credential-injection code. Research: docs/research/server-edition-2026-09-14 (#1281). Released in v0.68.0.

Spec: [107-server-edition-sso-hardening](./specs/107-server-edition-sso-hardening/)

```mermaid
graph LR
  sso_pr_a_freeze_cut["PR-A freeze/cut latent code + config normalis…"]
  sso_pr_b_oidc_front_door["PR-B generic OIDC provider + front door behin…"]
  sso_pr_c_group_allowlist["PR-C one entitlement predicate, group grants,…"]
  sso_pr_d_audit_line["PR-D attributable JSONL audit line + auth_eve…"]

  sso_pr_a_freeze_cut --> sso_pr_b_oidc_front_door
  sso_pr_b_oidc_front_door --> sso_pr_c_group_allowlist
  sso_pr_c_group_allowlist --> sso_pr_d_audit_line

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class sso_pr_a_freeze_cut,sso_pr_b_oidc_front_door,sso_pr_c_group_allowlist,sso_pr_d_audit_line done;
```

| Task | Status | Refs |
| --- | --- | --- |
| PR-A freeze/cut latent code + config normaliser + per-owner token cap (US5, US6) | 🟢 Done | #1287 |
| PR-B generic OIDC provider + front door behind ingress + telemetry v13 (US2, US7) | 🟢 Done | #1292 |
| PR-C one entitlement predicate, group grants, tenant Web UI session principal (US1, US4) | 🟢 Done | #1293 |
| PR-D attributable JSONL audit line + auth_event + config/doctor/metrics (US3) | 🟢 Done | #1296 |

</details>

<details>
<summary>🟢 Specs 130 + 131 Skills review UX: review navigation and a simpler review card — Done · P2</summary>

> Spec 130 (review navigation) shipped as #1987, Spec 131 (specs/131-skills-card-ux, review card) as #1988; each PR carried its own spec folder. Released in v0.76.0.

Spec: [130-skills-review-ux](./specs/130-skills-review-ux/) · PR: #1987 #1988

</details>

<details>
<summary>🟢 Spec 149 policy document: policy.yaml with argument rules, CEL conditions, limits, ask and proposals — Done</summary>

> Released in v0.78.0; the rule shown on allowed and refused calls followed in v0.79.0 (#2407). Tracker #2264 stays open for T155 (docs check by an uninvolved person) and T156 (blog post).

Spec: [149-policy-language](./specs/149-policy-language/) · PR: #2265 #2266 #2269 #2270 #2272 #2273 #2274 #2277 #2279 #2289 #2295 #2319 #2377 #2407

</details>

<details>
<summary>🟢 Spec 145 remote browser login through your own tunnel — Done</summary>

> Released in v0.77.0 (issue #2139); logging of refused remote requests in v0.78.0, client addresses in v0.79.0. Follow-ups: #2489.

Spec: [145-remote-oauth-tunnel](./specs/145-remote-oauth-tunnel/) · PR: #2165 #2171 #2172 #2175 #2176 #2178 #2250 #2409

</details>

<details>
<summary>🟢 Spec 146 reviewed upstream server instructions — Done</summary>

> Released in v0.77.0: approval gate, Web UI review, delivery to agents on /mcp. Follow-ups: #2492.

Spec: [146-instructions-approval](./specs/146-instructions-approval/) · PR: #2161 #2163 #2154

</details>

<details>
<summary>🟢 Spec 139 upstream resources on /mcp — Done</summary>

> Issue #1969. PR-1 released in v0.76.0, PR-2 in v0.77.0; PR-3 and the small leftovers T032-T034 merged after v0.79.2. Subscriptions for 2026-07-28 clients are part of #532.

Spec: [139-upstream-resources](./specs/139-upstream-resources/)

```mermaid
graph LR
  upstream_resources_read["PR-1: list and read upstream resources"]
  upstream_resources_list_changed["PR-2: list_changed forwarding and /mcp/s reso…"]
  upstream_resources_subscribe["PR-3: resources/subscribe and resources/updat…"]

  upstream_resources_read --> upstream_resources_list_changed
  upstream_resources_list_changed --> upstream_resources_subscribe

  classDef done fill:#1f7a1f,stroke:#0d3d0d,color:#ffffff;
  class upstream_resources_read,upstream_resources_list_changed,upstream_resources_subscribe done;
```

| Task | Status | Refs |
| --- | --- | --- |
| PR-1: list and read upstream resources | 🟢 Done | #2104 |
| PR-2: list_changed forwarding and /mcp/s resources | 🟢 Done | #2124 |
| PR-3: resources/subscribe and resources/updated | 🟢 Done | #2542 #2557 |

</details>

<details>
<summary>🟢 Spec 141 mcpproxy stdio bridge command — Done</summary>

> Released in v0.77.0; idle-session fixes in v0.79.1 (#2465) and v0.79.2 (#2468). tasks.md boxes (0/56) are unticked although the command shipped.

Spec: [141-stdio-command](./specs/141-stdio-command/) · PR: #2129 #2465 #2468

</details>

<details>
<summary>🟢 Helper services that servers depend on, and catalog recipes that bring them — Done</summary>

> No spec folder. Released in v0.78.0. Docs: docs/features/services.md. Follow-ups: #2494.

PR: #2128 #2135 #2141

</details>

## Epics

| Epic | Status | Priority | Progress | Spec | PR |
| --- | --- | --- | --- | --- | --- |
| Web UI + macOS app UX audit | In progress | P0 | — |  |  |
| Release qualification gate (auto-QA matrix blocks the tag) | In progress | P0 | 4/4 (100%) | [081-release-qa-gate](./specs/081-release-qa-gate/) |  |
| Action log / transparency — info at a glance | In progress | P1 | — |  |  |
| Token-efficiency benchmark: measured savings, published results | In progress | P1 | 62/64 (97%) | [103-token-bench](./specs/103-token-bench/) |  |
| Telemetry identity & data quality (machine_id + CI-filter hardening) | In progress | P1 | — |  |  |
| Telemetry v7: honest funnel + churn instrumentation | In progress | P1 | — | [080-telemetry-v7-churn](./specs/080-telemetry-v7-churn/) |  |
| MCP protocol upgrade to 2026-07-28 revision | In progress | P1 | 44/81 (54%) | [058-mcp-2026-upgrade](./specs/058-mcp-2026-upgrade/) |  |
| Spec 108 profiles v3: scoped profiles, client binding, scope-aware observability | In progress | P1 | 194/195 (99%) | [108-profiles-v3](./specs/108-profiles-v3/) |  |
| Spec 109 navigation, scope filters and cross-surface UX consistency | In progress | P1 | 257/258 (100%) | [109-ux-navigation-consistency](./specs/109-ux-navigation-consistency/) |  |
| Spec 133 admin_action audit events: who changed the rules, on the JSONL audit line | In progress | P1 | 33/67 (49%) | [133-admin-action-audit](./specs/133-admin-action-audit/) |  |
| Spec 135 OAuth client hardening: issuer checks on upstream sign-in (mix-up defence) | In progress | P1 | 26/39 (67%) | [135-oauth-client-hardening](./specs/135-oauth-client-hardening/) |  |
| Planning/docs truth automation | In progress | P2 | — |  |  |
| Spec 137 preserve the new tool listing fields (titles, icons, output schema) with review and withholding | In progress | P2 | — | [137-tool-listing-fields](./specs/137-tool-listing-fields/) |  |
| Discovery-quality eval harness (Spec 065 second half) | In progress | P3 | — | [065-evaluation-foundation](./specs/065-evaluation-foundation/) |  |
| Spec 138 long-running tool calls through MCP tasks | In progress |  | 9/32 (28%) | [138-tasks-extension](./specs/138-tasks-extension/) |  |
| Spec 126 day-two activation (E3) | In progress |  | — |  | #1712 |
| Spec 114 typed pending-call outcome + call correlation for long-running stdio tool calls | In review | P2 | — |  | #1536 |
| Spec 121 install surfaces: registry packages, winget/scoop, agent install prompt, install-channel telemetry (E7) | In review | P2 | — |  | #1711 |
| Spec 147 client ID metadata documents (CIMD) for browser sign-in | In review |  | — |  | #2173 |
| Spec 144 idle server sleep | In review |  | — |  | #2137 |
| Spec 148 tool-authoring quality report, kept apart from security | In review |  | — |  | #2223 |
| MCP Router importer (E4) | In review |  | — |  | #1710 |
| Candidate: Spec 152 configuration as code | In review |  | — |  | #2411 |
| Spec 129 per-user upstream credentials (server edition): user slots, RFC 8693 / Entra OBO, injected oauth_connect | Todo | P1 | — | [129-per-user-upstream-credentials](./specs/129-per-user-upstream-credentials/) |  |
| Windows native tray app `MCP-43` | Todo | P2 | — |  |  |
| Remote access tunnel (feature-flagged MVP, spec 089) | Todo | P2 | — | [089-remote-access-tunnel](./specs/089-remote-access-tunnel/) |  |
| Tool co-occurrence graph (experimental, feature-flagged) | Todo | P2 | — |  |  |
| Security gateway Tracks C/D (per-arg least-privilege + signature provenance) | Todo | P3 | — | [054-mcp-security-gateway](./specs/054-mcp-security-gateway/) |  |
| Spec 151 review rules in the policy document | Todo |  | — | [151-policy-review-rules](./specs/151-policy-review-rules/) |  |
| Spec 150 policy templates for popular MCP servers | Todo |  | — | [150-policy-templates](./specs/150-policy-templates/) |  |
| Spec 136 user-defined tool labels | Todo |  | — | [136-tool-labels](./specs/136-tool-labels/) |  |
| Spec 140 delegated review of held tools and skills | Todo |  | — | [140-delegated-review](./specs/140-delegated-review/) |  |
| Candidate: serve the Web UI under a path prefix and allow framing | Todo |  | — | [149-webui-base-path-framing](./specs/149-webui-base-path-framing/) |  |
| Candidate: proxy argument completion (completion/complete) | Todo |  | — |  |  |
| Candidate: configurable DCR client_name per upstream | Todo |  | — |  |  |
| Candidate: better distribution for Linux | Todo |  | — |  |  |
| Candidate: tray icon for Linux | Todo |  | — |  |  |
| Server marketplace `MCP-37` | Todo (parked) | P3 | — |  |  |
| Audit SIEM integration `MCP-39` | Todo (parked) | P3 | — |  |  |
| Paid-tier MVP (billing / seats / license) `MCP-40` | Todo (parked) | P3 | — |  |  |
| SDK v1 migration | Todo (parked) | P3 | — |  |  |
| Upgrade awareness & guided update | Done | P0 | — | [079-upgrade-nudge](./specs/079-upgrade-nudge/) |  |
| Connect step trust: preview, visible backup, one-click undo | Done | P0 | — | [078-connect-trust-preview](./specs/078-connect-trust-preview/) |  |
| Spec 116 config commit consistency: one commit section, atomic removal, upstream retirement | Done | P0 | 120/124 (97%) | [116-config-commit-consistency](./specs/116-config-commit-consistency/) | #1590 #1600 #1608 #1612 #1621 |
| Spec 117 review-bound approvals: durable baselines, hash-bound approvals, ordered tool inventories | Done | P0 | 46/50 (92%) | [117-review-bound-approvals](./specs/117-review-bound-approvals/) | #1604 #1605 #1609 |
| Spec 118 profile pin as the visibility boundary for agent tokens on every REST/SSE read door | Done | P0 | — | [118-pin-visibility-boundary](./specs/118-pin-visibility-boundary/) | #1684 #1688 #1821 |
| Spec 119 scan is the default trust mode; a clean-scanned contract change auto-approves | Done | P0 | — | [119-scan-default-trust](./specs/119-scan-default-trust/) | #1740 |
| Spec 120 structural change gate in front of the scan-mode approval | Done | P0 | — | [120-scan-structural-gate](./specs/120-scan-structural-gate/) | #1781 |
| Non-Docker sandbox isolation (Landlock) `MCP-34` | Done | P1 | — |  |  |
| Spec 076 deterministic offline tool-scanner `MCP-3574` | Done | P1 | 22/24 (92%) | [076-deterministic-tool-scanner](./specs/076-deterministic-tool-scanner/) |  |
| Analytics dashboard as default page | Done | P1 | 25/26 (96%) | [069-observability-usage-graphs](./specs/069-observability-usage-graphs/) |  |
| Registries — easier search + add-server | Done | P1 | 21/24 (88%) | [070-registry-easy-upstream-add](./specs/070-registry-easy-upstream-add/) |  |
| Scanner simplification (deterministic default, opt-in deep scan) | Done | P1 | 38/42 (90%) | [077-scanner-simplification](./specs/077-scanner-simplification/) |  |
| tpa-db: versioned TPA signature database for the offline scanner | Done | P1 | 117/117 (100%) | [101-tpa-db](./specs/101-tpa-db/) |  |
| Deferred-schema serialization for the direct tools/list surface (spec 102) | Done | P1 | 89/89 (100%) | [102-schema-deferred](./specs/102-schema-deferred/) | #1063 |
| Agent-token scope hardening: every MCP request authorized by its own scope (spec 105) | Done | P1 | 112/113 (99%) | [105-agent-scope-hardening](./specs/105-agent-scope-hardening/) |  |
| Auto routing mode: budget-fitted tool surface per session (spec 104) | Done | P1 | 34/34 (100%) | [104-auto-routing-mode](./specs/104-auto-routing-mode/) |  |
| Spec 113 upstream resilience: OAuth refresh, discovery, call-error taxonomy, session re-init | Done | P1 | 78/100 (78%) | [113-upstream-resilience](./specs/113-upstream-resilience/) | #1495 #1498 #1499 #1501 #1502 #1504 #1510 #1650 |
| Spec 115 admin MCP credentials tool: client credentials + agent token lifecycle | Done | P1 | 86/87 (99%) | [115-mcp-credential-lifecycle](./specs/115-mcp-credential-lifecycle/) | #1557 |
| Quarantine/approval testing pilot: independent policy model, scenario inventory, mutation gate | Done | P1 | — |  | #1619 #1631 #1634 |
| Spec 118 automatic rescan after a tool-definition change (clean verdict recorded as hold evidence) | Done | P1 | — | [118-auto-rescan-on-change](./specs/118-auto-rescan-on-change/) | #1689 |
| Spec 122 SkillSpector-informed checks for the built-in tool scanner | Done | P1 | 31/31 (100%) | [122-scanner-skillspector-checks](./specs/122-scanner-skillspector-checks/) | #1818 |
| Spec 123 encrypt upstream OAuth tokens at rest (opt-in key, doctor section, auth tokens commands) | Done | P1 | 51/56 (91%) | [123-oauth-token-encryption](./specs/123-oauth-token-encryption/) | #1886 #1887 #1888 #1891 |
| Spec 124 work sessions and the failure timeline | Done | P1 | 66/74 (89%) | [124-session-failure-timeline](./specs/124-session-failure-timeline/) |  |
| Spec 125 Skills over MCP: catalog, approval gate, read-only agent tools | Done | P1 | 51/51 (100%) | [125-skills-over-mcp](./specs/125-skills-over-mcp/) |  |
| Spec 127 argument rules in profiles (deny a value, narrow values, path prefix, forbid) | Done | P1 | — | [127-profile-argument-rules](./specs/127-profile-argument-rules/) |  |
| Spec 128 server outcomes on retrieve_tools and tools/list (unavailable servers in reach, fixed vocabulary) | Done | P1 | 28/28 (100%) | [128-server-list-outcomes](./specs/128-server-list-outcomes/) |  |
| Spec 132 browser login for MCP clients: MCPProxy as an OAuth 2.1 authorization server | Done | P1 | 65/72 (90%) | [132-client-oauth-login](./specs/132-client-oauth-login/) |  |
| Spec 134 Web UI simplification: problems first, no function lost | Done | P1 | — | [134-webui-simplify](./specs/134-webui-simplify/) |  |
| Tray↔core decoupling: socket/REST API only, no config-file reads | Done | P2 | — |  |  |
| Spec 107 server edition SSO front door hardened for real IdPs | Done | P2 | 126/126 (100%) | [107-server-edition-sso-hardening](./specs/107-server-edition-sso-hardening/) |  |
| Specs 130 + 131 Skills review UX: review navigation and a simpler review card | Done | P2 | 9/9 (100%) | [130-skills-review-ux](./specs/130-skills-review-ux/) | #1987 #1988 |
| Spec 149 policy document: policy.yaml with argument rules, CEL conditions, limits, ask and proposals | Done |  | 155/157 (99%) | [149-policy-language](./specs/149-policy-language/) | #2265 #2266 #2269 #2270 #2272 #2273 #2274 #2277 #2279 #2289 #2295 #2319 #2377 #2407 |
| Spec 145 remote browser login through your own tunnel | Done |  | — | [145-remote-oauth-tunnel](./specs/145-remote-oauth-tunnel/) | #2165 #2171 #2172 #2175 #2176 #2178 #2250 #2409 |
| Spec 146 reviewed upstream server instructions | Done |  | — | [146-instructions-approval](./specs/146-instructions-approval/) | #2161 #2163 #2154 |
| Spec 139 upstream resources on /mcp | Done |  | 34/34 (100%) | [139-upstream-resources](./specs/139-upstream-resources/) |  |
| Spec 141 mcpproxy stdio bridge command | Done |  | 4/56 (7%) | [141-stdio-command](./specs/141-stdio-command/) | #2129 #2465 #2468 |
| Helper services that servers depend on, and catalog recipes that bring them | Done |  | — |  | #2128 #2135 #2141 |

## Shipped (archived)

Swept out of the working set by `--archive` once done, merged and cooled off. Full entries — notes, child tasks, PR refs — live in [`roadmap.archive.yaml`](./roadmap.archive.yaml).

| Epic | Shipped | Archived | PRs |
| --- | --- | --- | --- |
| Profiles v2 (per-profile tool views) `MCP-33` | 2026-06-24 | 2026-07-10 | #756 #761 #766 #767 |
| TypeScript code-execution GA + cookbook `MCP-38` | 2026-06-24 | 2026-07-10 | #753 |

## Per-spec progress (recomputed from `specs/<NNN>/tasks.md`)

Legend: `shipped` ≥95% checked · `in-flight` 1–94% · `drafted` 0% · `—` no `tasks.md`. This aggregate is regenerated here rather than overwriting the hand-maintained [`specs/README.md`](./specs/README.md), which keeps its curated prose, runbooks and design-doc links.

| # | Status | Progress |
| --- | --- | --- |
| [001-code-execution](./specs/001-code-execution/) | `in-flight` | 84/127 (66%) |
| [001-fix-skipped-auth-tests](./specs/001-fix-skipped-auth-tests/) | — | — |
| [001-oas-endpoint-documentation](./specs/001-oas-endpoint-documentation/) | `in-flight` | 36/69 (52%) |
| [001-oauth-scope-discovery](./specs/001-oauth-scope-discovery/) | — | — |
| [001-update-version-display](./specs/001-update-version-display/) | `in-flight` | 41/58 (71%) |
| [002-windows-installer](./specs/002-windows-installer/) | `in-flight` | 35/60 (58%) |
| [003-tool-annotations-webui](./specs/003-tool-annotations-webui/) | `in-flight` | 39/64 (61%) |
| [004-management-health-refactor](./specs/004-management-health-refactor/) | `in-flight` | 76/101 (75%) |
| [005-rest-management-integration](./specs/005-rest-management-integration/) | `shipped` | 45/45 (100%) |
| [006-oauth-extra-params](./specs/006-oauth-extra-params/) | `in-flight` | 44/65 (68%) |
| [007-oauth-e2e-testing](./specs/007-oauth-e2e-testing/) | `in-flight` | 96/103 (93%) |
| [008-oauth-token-refresh](./specs/008-oauth-token-refresh/) | `in-flight` | 57/64 (89%) |
| [009-proactive-oauth-refresh](./specs/009-proactive-oauth-refresh/) | `in-flight` | 49/87 (56%) |
| [010-release-notes-generator](./specs/010-release-notes-generator/) | `in-flight` | 25/36 (69%) |
| [011-resource-auto-detect](./specs/011-resource-auto-detect/) | `shipped` | 38/39 (97%) |
| [012-docusaurus-docs-site](./specs/012-docusaurus-docs-site/) | `in-flight` | 74/89 (83%) |
| [012-unified-health-status](./specs/012-unified-health-status/) | `shipped` | 44/44 (100%) |
| [013-structured-server-state](./specs/013-structured-server-state/) | `shipped` | 46/46 (100%) |
| [013-tool-change-notifications](./specs/013-tool-change-notifications/) | `in-flight` | 27/45 (60%) |
| [014-cli-output-formatting](./specs/014-cli-output-formatting/) | `shipped` | 63/66 (95%) |
| [015-server-management-cli](./specs/015-server-management-cli/) | `shipped` | 50/50 (100%) |
| [016-activity-log-backend](./specs/016-activity-log-backend/) | `in-flight` | 45/50 (90%) |
| [017-activity-cli-commands](./specs/017-activity-cli-commands/) | `in-flight` | 53/60 (88%) |
| [018-intent-declaration](./specs/018-intent-declaration/) | `shipped` | 69/69 (100%) |
| [019-activity-webui](./specs/019-activity-webui/) | `shipped` | 72/73 (99%) |
| [020-oauth-login-feedback](./specs/020-oauth-login-feedback/) | — | — |
| [021-request-id-logging](./specs/021-request-id-logging/) | `in-flight` | 37/42 (88%) |
| [022-oauth-redirect-uri-persistence](./specs/022-oauth-redirect-uri-persistence/) | `shipped` | 24/25 (96%) |
| [023-oauth-state-persistence](./specs/023-oauth-state-persistence/) | `shipped` | 38/39 (97%) |
| [023-smart-config-patch](./specs/023-smart-config-patch/) | `shipped` | 52/53 (98%) |
| [024-expand-activity-log](./specs/024-expand-activity-log/) | `shipped` | 63/66 (95%) |
| [026-pii-detection](./specs/026-pii-detection/) | `shipped` | 127/130 (98%) |
| [027-status-command](./specs/027-status-command/) | `shipped` | 25/25 (100%) |
| [028-agent-tokens](./specs/028-agent-tokens/) | `in-flight` | 36/43 (84%) |
| [029-mcpproxy-teams](./specs/029-mcpproxy-teams/) | `shipped` | 28/29 (97%) |
| [033-typescript-code-execution](./specs/033-typescript-code-execution/) | `shipped` | 19/19 (100%) |
| [034-expand-secret-refs](./specs/034-expand-secret-refs/) | `shipped` | 17/17 (100%) |
| [035-enhanced-annotations](./specs/035-enhanced-annotations/) | — | — |
| [037-macos-swift-tray](./specs/037-macos-swift-tray/) | — | — |
| [038-mcp-accessibility-server](./specs/038-mcp-accessibility-server/) | — | — |
| [039-connect-and-dashboard](./specs/039-connect-and-dashboard/) | — | — |
| [039-scanner-qa-audit](./specs/039-scanner-qa-audit/) | — | — |
| [039-security-scanner-plugins](./specs/039-security-scanner-plugins/) | — | — |
| [040-server-ux](./specs/040-server-ux/) | `in-flight` | 28/35 (80%) |
| [041-quarantine-invariants](./specs/041-quarantine-invariants/) | — | — |
| [042-telemetry-tier2](./specs/042-telemetry-tier2/) | `in-flight` | 72/91 (79%) |
| [043-linux-package-repos](./specs/043-linux-package-repos/) | `shipped` | 41/41 (100%) |
| [044-diagnostics-taxonomy](./specs/044-diagnostics-taxonomy/) | `in-flight` | 61/106 (58%) |
| [044-retention-telemetry-v3](./specs/044-retention-telemetry-v3/) | `in-flight` | 55/70 (79%) |
| [045-paperclip-cockpit](./specs/045-paperclip-cockpit/) | `in-flight` | 40/47 (85%) |
| [046-local-first-onboarding](./specs/046-local-first-onboarding/) | — | — |
| [046-local-launcher-for-http-sse](./specs/046-local-launcher-for-http-sse/) | — | — |
| [047-cpu-hotpath-fix](./specs/047-cpu-hotpath-fix/) | `in-flight` | 26/46 (57%) |
| [048-tray-refetch-elimination](./specs/048-tray-refetch-elimination/) | `in-flight` | 19/31 (61%) |
| [049-agent-discoverable-disabled-tools](./specs/049-agent-discoverable-disabled-tools/) | `shipped` | 18/18 (100%) |
| [050-global-tools-page](./specs/050-global-tools-page/) | `in-flight` | 24/26 (92%) |
| [051-readme-hero-demo](./specs/051-readme-hero-demo/) | — | — |
| [053-oss-repo-improvements](./specs/053-oss-repo-improvements/) | — | — |
| [054-mcp-security-gateway](./specs/054-mcp-security-gateway/) | — | — |
| [055-docs-diataxis](./specs/055-docs-diataxis/) | — | — |
| [055-frontend-major-upgrades](./specs/055-frontend-major-upgrades/) | `shipped` | 23/24 (96%) |
| [056-output-schema-validation](./specs/056-output-schema-validation/) | `in-flight` | 22/24 (92%) |
| [057-in-proxy-profiles](./specs/057-in-proxy-profiles/) | `in-flight` | 20/25 (80%) |
| [058-mcp-2026-upgrade](./specs/058-mcp-2026-upgrade/) | `in-flight` | 44/81 (54%) |
| [059-output-sanitisation](./specs/059-output-sanitisation/) | `shipped` | 24/25 (96%) |
| [060-settings-page](./specs/060-settings-page/) | `shipped` | 16/16 (100%) |
| [064-glass-cockpit](./specs/064-glass-cockpit/) | — | — |
| [065-evaluation-foundation](./specs/065-evaluation-foundation/) | — | — |
| [069-observability-usage-graphs](./specs/069-observability-usage-graphs/) | `shipped` | 25/26 (96%) |
| [070-registry-easy-upstream-add](./specs/070-registry-easy-upstream-add/) | `in-flight` | 21/24 (88%) |
| [071-official-registry-protocol](./specs/071-official-registry-protocol/) | `shipped` | 12/12 (100%) |
| [073-activity-size-retention](./specs/073-activity-size-retention/) | `shipped` | 14/14 (100%) |
| [074-discovery-intervals](./specs/074-discovery-intervals/) | `in-flight` | 17/19 (89%) |
| [075-macos-tcc-connect](./specs/075-macos-tcc-connect/) | `shipped` | 30/30 (100%) |
| [076-deterministic-tool-scanner](./specs/076-deterministic-tool-scanner/) | `in-flight` | 22/24 (92%) |
| [077-scanner-simplification](./specs/077-scanner-simplification/) | `in-flight` | 38/42 (90%) |
| [078-connect-trust-preview](./specs/078-connect-trust-preview/) | — | — |
| [079-upgrade-nudge](./specs/079-upgrade-nudge/) | — | — |
| [080-telemetry-v7-churn](./specs/080-telemetry-v7-churn/) | — | — |
| [081-release-qa-gate](./specs/081-release-qa-gate/) | `shipped` | 4/4 (100%) |
| [082-work-sessions](./specs/082-work-sessions/) | — | — |
| [083-discovery-profiler](./specs/083-discovery-profiler/) | `shipped` | 39/41 (95%) |
| [084-toon-output](./specs/084-toon-output/) | `in-flight` | 40/43 (93%) |
| [085-compact-router](./specs/085-compact-router/) | `shipped` | 44/46 (96%) |
| [086-tpa-scanner-approval](./specs/086-tpa-scanner-approval/) | — | — |
| [087-tpa-daily-refresh](./specs/087-tpa-daily-refresh/) | — | — |
| [088-scanner-trust-ui](./specs/088-scanner-trust-ui/) | `shipped` | 29/29 (100%) |
| [089-remote-access-tunnel](./specs/089-remote-access-tunnel/) | — | — |
| [090-tray-glance-v2](./specs/090-tray-glance-v2/) | `shipped` | 35/35 (100%) |
| [091-connect-client-form](./specs/091-connect-client-form/) | `shipped` | 26/26 (100%) |
| [092-auto-updater](./specs/092-auto-updater/) | — | — |
| [093-concurrency-limits](./specs/093-concurrency-limits/) | — | — |
| [094-filter-diagnostics](./specs/094-filter-diagnostics/) | `shipped` | 14/14 (100%) |
| [095-update-failure-ux](./specs/095-update-failure-ux/) | `shipped` | 28/28 (100%) |
| [096-batched-call-tools](./specs/096-batched-call-tools/) | `in-flight` | 15/16 (94%) |
| [097-stored-scripts](./specs/097-stored-scripts/) | `in-flight` | 13/14 (93%) |
| [098-tools-preflight](./specs/098-tools-preflight/) | `in-flight` | 30/33 (91%) |
| [099-describe-check-mode](./specs/099-describe-check-mode/) | `in-flight` | 9/10 (90%) |
| [100-prompt-rugpull-baseline](./specs/100-prompt-rugpull-baseline/) | — | — |
| [101-tpa-db](./specs/101-tpa-db/) | `shipped` | 117/117 (100%) |
| [102-schema-deferred](./specs/102-schema-deferred/) | `shipped` | 89/89 (100%) |
| [103-token-bench](./specs/103-token-bench/) | `shipped` | 62/64 (97%) |
| [104-auto-routing-mode](./specs/104-auto-routing-mode/) | `shipped` | 34/34 (100%) |
| [105-agent-scope-hardening](./specs/105-agent-scope-hardening/) | `shipped` | 112/113 (99%) |
| [106-security-residual-fixes](./specs/106-security-residual-fixes/) | `shipped` | 18/19 (95%) |
| [107-server-edition-sso-hardening](./specs/107-server-edition-sso-hardening/) | `shipped` | 126/126 (100%) |
| [108-profiles-v3](./specs/108-profiles-v3/) | `shipped` | 194/195 (99%) |
| [109-ux-navigation-consistency](./specs/109-ux-navigation-consistency/) | `shipped` | 257/258 (100%) |
| [110-catalog-popularity](./specs/110-catalog-popularity/) | `in-flight` | 20/23 (87%) |
| [111-personal-docker-image](./specs/111-personal-docker-image/) | — | — |
| [112-client-header-forwarding](./specs/112-client-header-forwarding/) | `shipped` | 38/40 (95%) |
| [113-upstream-resilience](./specs/113-upstream-resilience/) | `in-flight` | 78/100 (78%) |
| [115-mcp-credential-lifecycle](./specs/115-mcp-credential-lifecycle/) | `shipped` | 86/87 (99%) |
| [116-config-commit-consistency](./specs/116-config-commit-consistency/) | `shipped` | 120/124 (97%) |
| [117-review-bound-approvals](./specs/117-review-bound-approvals/) | `in-flight` | 46/50 (92%) |
| [118-auto-rescan-on-change](./specs/118-auto-rescan-on-change/) | — | — |
| [118-pin-visibility-boundary](./specs/118-pin-visibility-boundary/) | — | — |
| [119-scan-default-trust](./specs/119-scan-default-trust/) | — | — |
| [120-scan-structural-gate](./specs/120-scan-structural-gate/) | — | — |
| [122-scanner-skillspector-checks](./specs/122-scanner-skillspector-checks/) | `shipped` | 31/31 (100%) |
| [123-oauth-token-encryption](./specs/123-oauth-token-encryption/) | `in-flight` | 51/56 (91%) |
| [124-session-failure-timeline](./specs/124-session-failure-timeline/) | `in-flight` | 66/74 (89%) |
| [125-skills-over-mcp](./specs/125-skills-over-mcp/) | `shipped` | 51/51 (100%) |
| [126-day-two-activation](./specs/126-day-two-activation/) | `drafted` | 0/85 (0%) |
| [127-profile-argument-rules](./specs/127-profile-argument-rules/) | — | — |
| [128-server-list-outcomes](./specs/128-server-list-outcomes/) | `shipped` | 28/28 (100%) |
| [129-per-user-upstream-credentials](./specs/129-per-user-upstream-credentials/) | — | — |
| [130-skills-review-ux](./specs/130-skills-review-ux/) | `shipped` | 9/9 (100%) |
| [131-skills-card-ux](./specs/131-skills-card-ux/) | `shipped` | 7/7 (100%) |
| [132-client-oauth-login](./specs/132-client-oauth-login/) | `in-flight` | 65/72 (90%) |
| [133-admin-action-audit](./specs/133-admin-action-audit/) | `in-flight` | 33/67 (49%) |
| [134-webui-simplify](./specs/134-webui-simplify/) | — | — |
| [135-oauth-client-hardening](./specs/135-oauth-client-hardening/) | `in-flight` | 26/39 (67%) |
| [136-tool-labels](./specs/136-tool-labels/) | — | — |
| [137-tool-listing-fields](./specs/137-tool-listing-fields/) | — | — |
| [138-tasks-extension](./specs/138-tasks-extension/) | `in-flight` | 9/32 (28%) |
| [139-upstream-resources](./specs/139-upstream-resources/) | `shipped` | 34/34 (100%) |
| [140-delegated-review](./specs/140-delegated-review/) | — | — |
| [141-stdio-command](./specs/141-stdio-command/) | `in-flight` | 4/56 (7%) |
| [145-remote-oauth-tunnel](./specs/145-remote-oauth-tunnel/) | — | — |
| [146-instructions-approval](./specs/146-instructions-approval/) | — | — |
| [149-policy-language](./specs/149-policy-language/) | `shipped` | 155/157 (99%) |
| [149-webui-base-path-framing](./specs/149-webui-base-path-framing/) | — | — |
| [150-policy-templates](./specs/150-policy-templates/) | — | — |
| [151-policy-review-rules](./specs/151-policy-review-rules/) | — | — |
