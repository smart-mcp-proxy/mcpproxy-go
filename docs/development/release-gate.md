---
title: "Release Qualification Gate"
sidebar_label: "Release Gate"
description: "Tag-blocking QA harness that produces one machine-readable pass/fail verdict before artifacts are published."
---

# Release Qualification Gate (Spec 081)

The release qualification gate is a tag-blocking QA harness: on a release tag it
runs the existing test suites plus a new server-type matrix and a set of
end-to-end invariants, then produces **one** machine-readable pass/fail verdict.
Artifact publication depends on that verdict, so a red gate means no release —
mechanically, with no human checklist in the loop.

- **Workflow**: [`.github/workflows/release-qa-gate.yml`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/.github/workflows/release-qa-gate.yml)
- **Driver**: [`cmd/release-gate`](https://github.com/smart-mcp-proxy/mcpproxy-go/tree/main/cmd/release-gate) (Go)
- **Report schema + merger**: [`internal/gatereport`](https://github.com/smart-mcp-proxy/mcpproxy-go/tree/main/internal/gatereport)
- **Fixtures**: [`cmd/mcpfixture`](https://github.com/smart-mcp-proxy/mcpproxy-go/tree/main/cmd/mcpfixture) (deterministic MCP server,
  reused as a Docker image via [`scripts/gate/build-fixture-image.sh`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/scripts/gate/build-fixture-image.sh))
  and [`tests/oauthserver`](https://github.com/smart-mcp-proxy/mcpproxy-go/tree/main/tests/oauthserver) (mock OAuth 2.1 + PKCE IdP).
- **Spec**: [`specs/081-release-qa-gate/spec.md`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/specs/081-release-qa-gate/spec.md)

## What the gate runs (T1)

The gate is a reusable workflow (`workflow_call`) whose jobs each write a JSON
**report fragment** into a shared directory; a final `verdict` job merges the
fragments against a hardcoded manifest and exits per the verdict.

| Job | Blocking entries | Timeout | Notes |
|-----|------------------|---------|-------|
| `build-candidate` | — | 15 min | Frontend build + embed + `go build` of the candidate `mcpproxy`, the fixtures, and the `release-gate` driver; uploaded as one artifact and reused everywhere. |
| `suite-api-e2e` | `suite/api-e2e`, `suite/api-e2e-cleanup-check` | 30 min | Runs `scripts/test-api-e2e.sh` **unmodified** (FR-003), then a second, real invocation of it under `scripts/test-api-e2e-cleanup-check.sh` proving the E2E cleanup trap holds (no blanket `pkill -f "mcpproxy.*serve"`). |
| `suite-race` | `suite/unit-race`, `suite/server-race` | 25 min | `go test -race ./internal/...` + `go test -tags server -race ./internal/serveredition/...`. |
| `suite-scan-eval` | `suite/scan-eval` | 10 min | `go run ./cmd/scan-eval --gate --min-recall 0.90 --max-fp 0.05` over the detect corpus — runs on **every** tag regardless of changed paths (FR-015). |
| `matrix-invariants` | `matrix/{stdio,http,sse,docker,oauth}`, `invariant/{activity-request-id,counters,quarantine-flow,upgrade-in-place}` | 20 min | Boots the candidate against five local fixture upstreams (connect → list → call → kill/reconnect) and asserts the US2 invariants against the live instance. |
| `surface-consistency` | `invariant/surface-consistency` (T4) | 20 min | Boots the same matrix, adds quarantined/disabled/unhealthy/live servers and asserts the CLI, MCP and rendered Web UI agree with the core on every server's state — see [Surface consistency](#surface-consistency-t4--blocking). |
| `web-ui-sweep` | — (advisory `advisory/web-ui-sweep`, T2, and `advisory/skills-tab-sweep`, spec 125) | 35 min | Playwright sweep over the Web UI **served by the candidate binary**, with a live stdio fixture upstream. `continue-on-error: true` — see [Web UI sweep](#web-ui-sweep-t2--advisory). |
| `verdict` | (merges all) | 10 min | `release-gate report` → `gate-report.json` + `$GITHUB_STEP_SUMMARY`; its exit code **is** the gate verdict. |

Every job uploads its fragment with `if: always()`, so a job that dies before
writing a fragment leaves a **missing blocking entry** — which the merger scores
as a FAIL (FR-004, fail-closed: no silent skips).

### Report fragment schema

Each check writes one `Fragment` (see `internal/gatereport/gatereport.go`):

```json
{ "name": "matrix/sse", "status": "pass|fail|flaky|skipped|not-run|advisory-fail",
  "reason": "...", "classification": "infrastructure|product",
  "duration_ms": 0, "retries": 0, "steps": [...], "details": {...} }
```

The merger produces `gate-report.json`: `{verdict, blocking_failures,
advisory_failures, counts, entries, manifest}`. A blocking entry passes only
with status `pass` or `flaky` (a `flaky` is a pass-on-retry, FR-010).

## How publication is gated (FR-002)

Both publisher workflows add a `qa-gate` job that `uses:` this reusable workflow
and list it in the publish job's `needs:`:

- **`release.yml`** — the `release` job (which creates the GitHub Release, and
  from which every public-facing job cascades) gains `qa-gate` in its `needs`.
  The `qa-gate` job is guarded to the same stable-only condition as `release`,
  so the expensive gate does not double-run on RC tags here.
- **`prerelease.yml`** — same, guarded to prerelease **tag** refs only (skipped
  on `next`-branch pushes, matching the `release` job's tag condition).

Because both the gate job and the publish job share the same trigger condition,
a **skipped** gate (non-qualifying ref) skips the publish job too — it can never
silently un-gate a release. The invariant is enforced by an audit test,
[`cmd/release-gate/workflow_audit_test.go`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/cmd/release-gate/workflow_audit_test.go),
which parses both publisher workflows and asserts every artifact-publishing
job's transitive `needs` closure includes the `qa-gate` job (FR-022 / SC-004).
Statically disabled jobs (`if: false…`, e.g. the server-edition `build-docker`)
are excluded — when such a job is enabled it must be re-parented under the gate,
or the audit will fail.

## Dry-running the gate before tagging (FR-001a)

Maintainers can qualify a candidate before cutting a tag:

- **GitHub UI**: Actions → **Release QA Gate** → *Run workflow* → optionally set
  the `ref` input to the branch/SHA to qualify.
- **CLI**: `gh workflow run release-qa-gate.yml -f ref=<branch-or-sha>`

A dry run publishes nothing and never counts as qualification for a later tag —
the stable/RC tag is always re-qualified on its own commit.

Locally you can run the driver directly (see `release-gate --help`):

```bash
go build -tags nogui -o mcpproxy ./cmd/mcpproxy
go build -o mcpfixture ./cmd/mcpfixture
go build -o oauthserver ./tests/oauthserver/cmd/server
go build -o release-gate ./cmd/release-gate
scripts/gate/build-fixture-image.sh
./release-gate matrix --binary ./mcpproxy --fixture ./mcpfixture \
  --oauth-server ./oauthserver --report-dir ./gate-report \
  --state-file ./gate-state.json --work-dir ./tmp-gate
./release-gate invariants --state-file ./gate-state.json --report-dir ./gate-report
./release-gate report --report-dir ./gate-report
```

## Web UI sweep (T2) — advisory

The `web-ui-sweep` job runs the Playwright sweep
([`e2e/web-ui-sweep`](https://github.com/smart-mcp-proxy/mcpproxy-go/tree/main/e2e/web-ui-sweep),
see [Web UI verification](web-ui-verification.md)) against the Web UI **served by
the candidate binary** — embedded frontend, never a dev server — with a live
`mcpfixture` stdio upstream so the servers/tools screens have real data. It
runs the spec files below (the launchers' `playwright test` lines are the list, and
`TestWebUISweepSpecListIsComplete` fails when they, `e2e/web-ui-sweep` and this
page disagree):

- `web-ui-sweep.spec.ts`: servers list, server detail (+ security tab), tools
  page and its search, activity log, and settings; fails on uncaught page
  exceptions.
- `connect-browser-login.spec.ts` (Spec 132, run by `scripts/run-connect-sweep.sh` against
  scratch-HOME cores with browser login on and off): the Connect dialog's
  browser-login choice, diff preview, connect and Undo.
- `instructions-review.spec.ts` (Spec 146, run by `scripts/run-instructions-sweep.sh`
  against a scratch core with two stdio fixtures whose instructions it rewrites):
  the server review binding the instructions hash, a held change in the
  Instructions tab, Review queue and Home, live SSE refresh, scan-mode
  auto-approval with its before-state, block/unblock, and Activity rows.
- `remote-signin.spec.ts` (Spec 145, run by `scripts/run-remote-signin-sweep.sh` against a
  scratch core with remote mode on): the profile editor's "Allow remote connection through
  the tunnel" checkbox and its payload, Clients -> Remote (status, add, blocked state, revoke,
  forget) and approval by typed code with client strings rendered as text.
- `tool-listing-fields.spec.ts` (Spec 137, run by `scripts/run-tool-listing-sweep.sh` against
  a scratch core with two stdio fixtures): tool titles, icons and badges in the tool lists,
  no request to an icon host before the click, and title approval on the review screen.
- `visual-a11y-sweep.spec.ts`: WCAG contrast, layouts, accessible names, themes.
- `navigation-consistency.spec.ts`: Spec 109 sidebar, header, command palette,
  `+ Add` menu, redirects and filtered deep links.
- `shell-pr1.spec.ts`: Spec 134 PR 1 shell: skip link, command palette keys,
  phone menu overlay and focus, footer disclosure, theme menu by keyboard, View as
  placement, carried scope chips, the 390 px header and no dead shell links.
- `settings-pr8.spec.ts`: Spec 134 PR 8: Settings opens on General, sections as a
  side list (a select at 390 px), full field help one activation away, Save and
  Discard in flow under the last field, `?tab=` and `?focus=` links, and the
  profile editor's action row after the tool rules.
- `profiles-clients.spec.ts`: Spec 108 Profiles and Clients screens, the goal
  flow, the binding-guard refusal, the Viewing chip, dialogs and layout.
- `profiles-scope.spec.ts`: Spec 108 profile scope on Tools, Activity, Sessions
  and Usage (audit acceptance check 6: the deep links `/tools?client=`,
  `/usage?profile=` and `/sessions?client=` load filtered, with a removable
  chip that survives navigation and Back).
- `profiles-unhide.spec.ts`: Spec 109-l un-hide of Spec 108 (Profiles in the

- `shell-pr1.spec.ts` (Spec 134 shell: skip link, palette, phone menu, footer, theme menu, 390px) and `tools-pr6.spec.ts` (Spec 134 Tools: grouped default, Details, filters, Flat list, batch across collapsed sections, 390px) run in the same advisory sweep.

  sidebar and `+ Add`, the Viewing chip across pages, Clients-row and
  agent-token-row links, `/servers?profile=`, a Spec 108 warning surfacing as a
  needs-attention item, layout and keyboard order).
- `policy-editor-5a.spec.ts`: Spec 149 slice 5a policy editor: the rule list,
  Save through the diff dialog (backup notice before the
  confirm button), the server's validation message shown as is, `args` and `when` rules kept as loaded on save, a revision
  conflict, a widening proposal approved from the Profiles page, rollback from
  the history, and Check one tool.
- `policy-migration-notice.spec.ts`: the one-time notice after the Spec 149
  migration on the Profiles page and the dashboard: its text, the backup path,
  "View policy file", the revision link and Dismiss (the core's answer is given
  the notice, since a throwaway instance migrates nothing).
- `call-policy-decision.spec.ts`: Spec 149 FR-045a / Spec 124 FR-062a: which policy rule let a call through or refused it, in the Activity drawer and in the session timeline, at 1440 px, 390 px and in the dark theme.
- `policy-activity-5b.spec.ts`: Spec 149 slice 5b: a call refused by a policy
  rule names the rule, its revision and source in Activity and links into the
  profile editor at that rule; after the rule changes the row says the current
  policy differs; Fix this saves a checked candidate through the diff dialog and
  the same call then passes; the `policy_change` row links to its revision
  diff; Try it with sample arguments names the deciding rule.
- `profile-all-servers.spec.ts`: issue #2315: the profile editor's All servers
  choice hides the server list, saves `servers: ["*"]` with `all_servers` in
  `requires` through the diff dialog, and the profile card shows the All
  servers badge; turning it off saves the named list again.
- `clients-tokens-usage-pr7.spec.ts`: Spec 134 PR 7: the Clients table (one row and
  one button per client), the Manage side panel opened by keyboard with its four
  groups, `?focus=` opening it, the agent-tokens table at 1280 px (no horizontal
  scroll, no clipped cell) and 390 px, and the four Usage charts with data.
- `shell-pr1.spec.ts`: the Spec 134 shell (skip link, palette never opens on Tab, phone menu, footer disclosure, header Add server, theme menu by keyboard, no sideways scroll at 390 px).
- `home-pr4.spec.ts`: Spec 134 Home (section order, attention list visible without scrolling at 1440 and 390, See all, shortcuts and the collapsed topology by keyboard, 44 px buttons at 390).
- `activity-pr5.spec.ts`: the Activity calls view (Spec 134 PR 5): five data columns, row detail, Sort control, filter popover over the results, chip overflow at 390 px, Group repeats default.
- `sessions-timeline.spec.ts`: the work-session list and failure timeline (Spec 124 PR-3): "Failed only" then the row reaches the first failure of a seeded run, the Tool-calls link by session, row kinds told apart, failure steps, bodies on request, the not-found state, 390 px layouts, the dark theme.
- `demo-ux-fixes.spec.ts`: the layout findings of the live Web UI demo, measured
  at 1440 and 900 px: the token Profile chip is one line inside its cell, and
  radio labels sit next to their radios in the create-profile, custom-client and
  bulk-move dialogs.
- `shell-pr1.spec.ts`: the Spec 134 shell: skip link and first Tab, the palette
  never opening on Tab, the phone menu overlay, the footer disclosure, "Add
  server" in the header, and "View as" in the page filter rows.
- `servers-pr2.spec.ts`: the Spec 134 Servers table: 14 rows in the first screen
  with a 34-server fleet and all unusable servers among them, a 300-server fleet
  (first row within 2 s, a scripted scroll sees exactly the fleet's ids), filter
  chips and legacy `?status=`, the keyboard path to a menu item, and the 390 px
  layout.
- `usertest-web-fixes.spec.ts`: the first-run user test findings, at 1440 and
  900 px: the header status pill names servers awaiting review, a secret-like
  Manual-add value is masked with a Show toggle, and profile Try it is readable
  and labels unsaved edits.
- `server-oauth-card.spec.ts`: the OAuth card of Server Detail → Configuration:
  a seeded HTTP server's `oauth` block is shown with the client secret masked,
  an edit is saved through PATCH, the stored secret survives the round trip, the
  secret field is a password input with a Show toggle, a foreign mask is
  refused, an emptied form keeps an empty block, Remove deletes the block only
  after its confirm dialog, and "Convert to secret" sends the literal client
  secret to `config-to-secret` (answered by the test: the sweep has no keyring).
  Needs no fixture upstream.
- `server-oauth-state.spec.ts`: the Sign-in section of the same card: what
  discovery found and the registered client are listed (the runtime state is
  added to the GET responses in the browser, since the sweep has no upstream
  that signs in), Forget registration asks first and then calls logout, and a
  server without OAuth shows no section.
- `tool-finding-details.spec.ts` (#2197): a tool card's finding chip opens
  the finding on the card (rule, severity, message, the input-schema field
  with the match marked, evidence), by mouse and keyboard, in light and dark
  at 1440 and 390 px; a credential is drawn as its mask and never reaches the
  DOM; Open in scan report highlights only that finding (`?location=`); and a
  `?tool=` link opens the details when the scan report arrives late. The
  server, tools and report are answered in the browser: no fixture upstream.
- `client-oauth-consent.spec.ts` (spec 132): the browser-login consent page.
  The sweep core runs with `MCPPROXY_MCP_OAUTH_ENABLED=true`; a scripted public
  client registers and authorizes, then the page is approved on the per-client
  and generic addresses (name suggestion, new client), denied, opened without
  an API key, shown a markup-shaped client name, and checked for frame headers.
- `tool-card-jump.spec.ts` (#2196): a scan finding's Location link lands its
  tool card at the top of Server Detail → Tools, below the header, and keeps it
  there while the delayed scan report mounts the flagged-tools panel above it;
  at 1440 and 390 px in both themes, opened by URL, and a wheel scroll right
  after the jump is not undone. Needs no fixture upstream (routes are fulfilled).
- `skills-tab.spec.ts` (spec 125): the Skills tab of Server Detail, run by its
  own launcher [`scripts/run-skills-tab-sweep.sh`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/scripts/run-skills-tab-sweep.sh)
  as a second step of the same job (it needs `enable_skills` and a
  skills-capable upstream, `cmd/skillsfixture`, which `build-candidate` builds
  into `gate-candidate`). It lists, views and pages skills, approves one, shows
  a change made while the skill is open as a stale review, then the diff, and
  blocks and unblocks. It writes `skills-sweep-results.json` (checked commit,
  fixture command line and port, each scenario's pass/fail, and the skill
  records read back after the approve, block and unblock steps) under
  `tmp/web-smoke-artifacts/skills-sweep/`, so it is uploaded with the
  `web-ui-sweep-playwright-report` artifact. It runs with `--self-test-first`,
  which first proves (no browser) that no ambient `MCPPROXY_*` variable
  (decoys for `MCPPROXY_DATA_DIR` / `MCPPROXY_DATA`, `MCPPROXY_AUDIT_LOG_PATH`,
  `MCPPROXY_TPA_BUNDLE_PATH`, `MCPPROXY_CERTS_DIR`) reaches the throwaway core,
  that the results writer redacts the API key and local paths, and that a
  `DEBUG=1` run never prints the key. The step runs even when the
  standing sweep failed, through `release-gate run-suite --name
  advisory/skills-tab-sweep --advisory`, so its outcome is its own
  non-blocking manifest entry: a red run is recorded as `advisory-fail` and
  listed in the verdict's `advisory_failures` (a run that died before writing
  its fragment is a missing advisory entry, listed there too), and
  `continue-on-error` keeps the job from blocking the tag. The Playwright
  config retries a failed test once in CI, but the skills spec is one stateful
  serial group and turns retries off for itself (a retry would replay against
  state the first attempt already changed); the results file records the first
  failed attempt's error. `TestEveryRunSuiteNameIsInTheManifest` fails when a
  `run-suite --name` in the workflow is not a manifest entry, or an advisory
  entry has no step.

Setup is not duplicated in YAML: the job calls
[`scripts/run-web-smoke.sh`](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/scripts/run-web-smoke.sh),
the same launcher used by hand (`./scripts/run-web-smoke.sh --show-report`),
passing `MCPPROXY_BINARY_PATH` / `MCPPROXY_FIXTURE_PATH` from the downloaded
`gate-candidate` artifact.

It is **advisory**, on purpose while the sweep earns its flake record:

- the job sets `continue-on-error: true`, so its failure never becomes the
  reusable workflow's conclusion — publishers whose `needs:` list the gate still
  publish;
- the driver runs with `--advisory`, so a red sweep is recorded as
  `advisory-fail` under the non-blocking manifest entry `advisory/web-ui-sweep`
  and listed in `advisory_failures` — reported, never silent;
- the Playwright HTML report + server log are uploaded as the
  `web-ui-sweep-playwright-report` artifact (14 days) for post-mortem.

> **Do not rename that artifact casually.** The gate is a *reusable* workflow, so
> its artifacts land in the publisher's own run, and `release.yml` /
> `prerelease.yml` build their release assets by globbing every `*.tar.gz` /
> `*.zip` out of *all* run artifacts. A Playwright report stores its traces as
> `playwright-report/data/<sha>.zip` (retained on failure — exactly what an
> advisory sweep tolerates), so both publishers exclude
> `*/web-ui-sweep-playwright-report/*` from that glob by name. Renaming the
> artifact without updating both publishers would publish unnamed trace zips as
> public release assets;
> `TestPublishersDoNotShipSweepArtifacts` guards this.

**Promotion to blocking** is a two-line change: set `Blocking: true` on the
`advisory/web-ui-sweep` (and/or `advisory/skills-tab-sweep`) manifest entry and drop `continue-on-error` from the job
(the FR-016 end state). Do it once the sweep has passed on three consecutive
release tags with no flaky or infrastructure failure — the same criterion T3
uses (FR-021).

## Surface consistency (T4) — blocking

`invariant/surface-consistency` (job `surface-consistency`, US5 / FR-018)
proves the surfaces do not lie to each other. The job boots the same
five-type server matrix (stdio/http/sse/docker/oauth), then
`release-gate consistency` adds four servers so every admin state is on
screen — `gate-cons-live` (healthy), `gate-cons-quarantined`,
`gate-cons-disabled` and `gate-cons-broken` (endpoint refuses → unhealthy) —
and compares every surface against the core's `GET /api/v1/servers`:

| Surface | Read path | Fields compared |
|---------|-----------|-----------------|
| CLI | `mcpproxy upstream list -o json --config <gate config>` (daemon client mode) | enabled, quarantined, connected, connection state, `health.level`, `health.admin_state`, `health.status`, `tool_count` |
| MCP | `/mcp` `upstream_servers` `operation=list` — storage + upstream manager + runtime health, an independent projection | enabled, quarantined, connection state, `health.level`, `health.admin_state`, `health.status` (the row carries no tool count) |
| Web UI | rendered server rows on `/ui/servers`, read by `e2e/web-ui-sweep/surface-snapshot.mjs` in one long-lived Chromium page | enabled (more menu Enable/Disable), quarantined (more menu Review), tool count, status chip tone and text — the expected chip is derived from the core row with `ServerRow.vue`'s rules (the status pill when `health.status` is present), because the Web UI never prints `health.level` as text |
| macOS tray | — | not compared; recorded as `not_compared` in the fragment (T3) |

Connection state is compared only for enabled, non-quarantined servers (a
disabled server is `idle` in the StateView and `disconnected` in the manager,
which no user sees). It runs three phases, each retried until the surfaces
agree or `--settle-timeout` (60s) runs out; an attempt counts only when the
core did not change while the surfaces were being read:

1. **settled** — the mixed state, Web UI freshly loaded;
2. **live** — `gate-cons-live` is disabled through REST while the page stays
   open, so the Web UI must follow through its SSE/poll update path;
3. **reload** — the same state after a page reload. Live failing while reload
   passes is reported as a stale live view.

A divergence that survives the retries fails the gate with one line per field:
`webui gate-cons-quarantined webui.chip_class: core=badge-secondary webui=badge-success`.
The fragment's `details` carry the last captured rows of every surface per
phase.

**Run it by hand** next to `scripts/test-api-e2e.sh` (needs `make build` for
an embedded Web UI, Node for the reader):

```bash
./scripts/test-surface-consistency.sh
```

**Prove it fails**: pass `--seed-mismatch surface:server:field=value` to the
script, or dispatch the gate with the `seed_consistency_mismatch` input (read
only on `workflow_dispatch`, never on a tag's `workflow_call`):

```bash
./scripts/test-surface-consistency.sh --seed-mismatch cli:gate-cons-live:health.level=degraded
```

## macOS tray smoke (T3) — advisory

`advisory/macos-smoke` (job `macos-smoke`, US4 / FR-019–FR-021) runs on a hosted
`macos-latest` runner (the toolchain `native-tests.yml` uses; `macos-15`'s
Swift 6.1 cannot compile the native test suite). It is **advisory**: `continue-on-error: true` on the job plus
`release-gate run-suite --advisory`, so a failure is listed under
`advisory_failures` and never blocks publication. A missing fragment (runner
never scheduled, job died before upload) is reported the same way.

The job and the by-hand command are the same script, `scripts/test-macos-smoke.sh`:

1. `swift build -c release` the tray (`native/macos/MCPProxy`).
2. `swift test` the whole native suite (`--skip-unit-tests` skips it locally).
3. Start a core with an isolated `--data-dir`/`--config`/socket under a short
   scratch root and scratch `HOME` (never `~/.mcpproxy`).
4. Assemble a minimal ad-hoc-signed `.app` (the bare SwiftPM binary crashes
   without a bundle: `UNUserNotificationCenter`), launch it with
   `MCPPROXY_TRAY_SKIP_CORE=1 MCPPROXY_HOME=… MCPPROXY_SOCKET_PATH=…`, and assert
   from the tray's own log that it reached the core over the Unix socket
   (`connectToCore: core is ready`) and read the core's exact version
   (`got version=<core /api/v1/info version>`).
5. `SIGTERM` the tray: it must exit 0 within 15 s and leave the external core
   running.

What it cannot do on a hosted runner: grant Accessibility / Screen Recording to
the job, so the `mcpproxy-ui-test` primitives (status-bar item, menu items,
screenshot) are **not** used and the tray is not compared in the T4 surface
check yet (still `not_compared`). No signing or notarization secrets are
involved. Logs (`core.log`, `tray.log`, swift build/test output) upload as the
`macos-smoke-logs` artifact.

**Promotion criterion (FR-021):** promote to blocking once the job has passed on
3 consecutive release tags with no flaky or infrastructure failure. Promotion is
`Blocking: true` on the `advisory/macos-smoke` manifest entry plus dropping
`continue-on-error` from the job. Adding the Accessibility-driven menu
assertions (TCC grant on the runner) is the follow-up that lets the tray join
the T4 comparison.

## Runtime budget (FR-005 / SC-007)

Every job has an explicit `timeout-minutes`. The blocking portion targets ≤ 30
minutes wall clock; the critical path is `build-candidate` → `matrix-invariants`
(the suite jobs run in parallel). If the full non-`-short` race suite empirically
blows its budget on standard runners, fall back to `-short` **in the
`suite-race` job only**, with a loud comment noting the FR-003 deviation — the
heavy property/timing tests still run unguarded in `e2e-tests.yml`'s
`stress-tests` job, so coverage is preserved.

## FR-011 correlation note

The activity-log invariant (`invariant/activity-request-id`) checks that the
`X-Request-Id` a REST tool call's response returned finds the tool-call activity
record (the gate sends an id of its own but correlates by the returned one,
which ingress may have replaced), and probes that the caller-supplied header it
sends on MCP calls is never recorded.
`internal/server/mcp.go` mints its own per-attempt request id for every tool
call (Spec 124 D2), and a REST call's row also stores the `X-Request-Id` as
`transport_request_id`, which `GET /api/v1/activity?request_id=` matches. So a
REST call must be found by the `X-Request-Id` its response returned, every row
that lookup returns must carry that id, and a call whose header lookup polling
cannot verify by the deadline fails the invariant (a miss in the first probe,
which may run before the row is stored, only names the correlation mode). The gate
also sends a probe header on MCP calls, but the `/mcp` chain does not record it:
the MCP call's own `tool_call` row (the one found by nonce) must have an empty
`transport_request_id`, and a header probe (run once before the gate polls for
the rows, and again once it has found both the call's `tool_call` row and its
`call_tool_*` wrapper, which is written by its own event and must carry no
`transport_request_id` either; both probes ask for the `call_tool_*` wrappers
the default list hides) fails the invariant when it
returns any row at all: the probe id is unique to the gate's MCP session,
which also sends it on `retrieve_tools`, and `/mcp` records no
`X-Request-Id`, so the echo call's rows, its wrapper, a discovery row or an
argument-free copy of any of them all fail it. The wrapper must also have its own record id and the call's
attempt id as its `request_id`, and the wrapper-inclusive answer must return
the call's `tool_call` row as listed (its nonce, attempt id and no
`transport_request_id`). Other companions, such as a
`policy_decision`, are not read field by field, but one that recorded the probe
id comes back from the probe and fails it.
The check locates each call's `tool_call` row (never a wrapper or companion of
another type) by a unique argument **nonce**, paging the `tool_call` rows
(each polling pass reads up to 20 live pages of 100 rows, stopping early once
every nonce is found; rows written during the scan shift the offsets, so a call
near the 2,000th row can fall outside it and is reported missing; every request,
the first header probe's included, shares the invariant's deadline, including
the pause between passes; a pass that ends
after the deadline is not accepted, even a passing one, and a deadline reached
mid-pass reports the last full pass, or nothing resolved when none
completed), and
proves the **core-recorded** request id resolves through `?request_id=` (the
lookup must return the same activity record that was found by nonce, not only a
companion row sharing the id, and that record must read the same there: a
`tool_call` with the nonce, its attempt id, and an empty `transport_request_id`
for MCP). A REST call's
`X-Request-Id` lookup must likewise return that same record. Each attempt id
names one call: two calls whose rows share one, any listed `tool_call` row of
an issued call (its retries included) that shares one with another listed
`tool_call` row, a row of an issued call that shares one with another
`tool_call` row seen in any answer of the same polling pass (the list or any
lookup), or another `tool_call` row
with the same `request_id` (in the listed rows or a lookup; a row that only
matches through `transport_request_id`, such as a later REST call that reused
the attempt id as its `X-Request-Id`, does not count), fail the check. A lookup
is reported incomplete, not resolved, when it still had matches after 20 pages
of 100 rows, when its answer is not an activity list with a total, when a page
with rows adds no new distinct matching record, a page ends short of the
reported total, the total shrinks or is below the distinct rows returned, or when it
returns a matching row (one that carries the queried id) without a record id,
or two matching copies of one record that differ in any field of the JSON the
API sent, including fields the gate does not read and numbers compared exactly
(both copies are kept for the checks); a `total` that is missing, `null`, not a
number or negative also makes it incomplete. A row that carries neither
queried id is not counted toward the answer and is not compared with other
copies; the callers refuse it separately, since every row a lookup returns must
carry the queried id. An MCP
header probe passes only on a complete, empty answer. The first REST header
probe also fails the check outright when it returns two distinct `tool_call`
rows with one `request_id`, even if a later lookup no longer shows them, and a
polling pass that sees a shared attempt id (in any lookup, an incomplete one
included) fails the check at the end of that pass. A list element that is
`null` makes a lookup incomplete. The rows of an incomplete answer (a bad
element, or a missing or invalid total) are still checked for shared attempt
ids; a row with one malformed field still contributes whichever of its record
id, type, both ids and arguments decode. The call's own `tool_call` row (in the ordinary list, where a row that
only mentions the nonce elsewhere neither selects the call nor ends the scan,
and in every filtered lookup) and its retries counted by the shared-attempt
checks must hold the nonce as the echo argument of the call's cell (`text`, or
`message` on the `oauth` cell; at the top level or under `args`), not merely
somewhere in its arguments. A probe failure returned after the deadline (a
recorded header, an incomplete answer or an HTTP error) reports the counts of
the last completed pass. Because MCP calls
are never found by their header, a passing run with any MCP call reports
correlation mode `recorded-id` and says so in `details.limitation` (how many
header lookups matched) rather than hiding it. A failing run may leave both
empty (for example when the first MCP header probe returns a row); its failure
reason carries the diagnosis.
