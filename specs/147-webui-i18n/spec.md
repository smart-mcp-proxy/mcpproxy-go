# Feature Specification: Web UI localization (i18n), Russian as the first locale

**Feature Branch**: `feat/i18n-ru-localization`
**Created**: 2026-12-10
**Status**: Planned (amended after harsh-critic v2 review)
**Input**: Operator request: prepare an ideal, author-grade localization plan and implement the initial Russian translation of the Web UI, verified in the browser, without degrading the English experience.

## Background

Reconnaissance on this checkout (worktree `~/.local/share/opencode/worktree/664897/i18n-ru`, HEAD `eb58c6dfb`):

- The Web UI is Vue 3.5.46 + TypeScript 6 + Vite 8.4 + Pinia 4.1 + vue-router 5.6 + DaisyUI 5.8, 134 SFCs and 84 TS files under `frontend/src`, embedded into the Go binary via `//go:embed all:frontend/dist` (`web/web.go:22`), served under `/ui/`.
- There is no i18n of any kind: no library, no message catalogs, no language switcher. `index.html` and `web/embedded_fallback/index.html` are `lang="en"`.
- Approximately 4,000 literal user-facing strings (range 3,500-4,500): ~2,000 in views, ~1,680 in components, ~275 in utils. 88 hand-written `=== 1 ?` plural ternaries. ~500 attribute strings (`title`, `aria-label`, `placeholder`, `alt`). 127 `addToast` calls. 13 ad-hoc `toLocale*` calls bypass the house date helper.
- UI preferences persist client-side in localStorage (`mcpproxy-theme`, `stores/system.ts:13`; the theme menu lives in `components/SidebarNav.vue:296-346`). Daemon configuration is separate (`/api/v1/config`, `views/Settings.vue`, `views/settings/fields.ts`). No UI-preference API exists.
- Backend prose is displayed verbatim in places (`health.summary`, attention items, `err.message`); status enums are machine tokens already mapped to labels in the frontend.
- Tests: vitest + jsdom, 403 spec files under `frontend/tests/unit`; a Playwright sweep (`e2e/web-ui-sweep`, 23 specs, driven by `scripts/run-web-smoke.sh`) against the embedded UI. `npm run lint` is a stub; only `vue-tsc` constrains types.
- `specs/134-webui-simplify/spec.md:335` explicitly left localization out of scope for the Web UI; this spec supersedes that line for i18n only.
- Docs are English-only by policy (`specs/012-docusaurus-docs-site/spec.md:462`).

External research (December 2026): vue-i18n stable is 11.4.28; v12 is alpha and requires Vue 3.6, so it is not usable here. `@intlify/unplugin-vue-i18n` 11.2.x supports Vite 8. The Intlify CLI no longer has an `extract` command, so extraction is our own guard script plus agent work.

## Governing rules

- **R1 - English is the reference and does not change.** Every English message moved into a catalog keeps its exact wording. With locale `en` the rendered UI is textually identical to today. The existing unit suite and the existing Playwright sweep are the proof.
- **R2 - Every frontend-owned visible string is translatable.** Template text, static attributes (`title`, `aria-label`, `placeholder`, `alt`, `label`), toast/dialog/error strings written by the frontend, chart labels, navigation and document titles, including script-side UI literals. No half-localized screens.
- **R3 - Backend prose boundary is explicit.** Free-form prose produced by the Go backend (`health.summary`, attention `Summary`/`Detail`, `err.message` payloads, `Diagnostic.UserMessage`, `UpdateInfo.BehindSummary`) stays English in this iteration and is documented as a known boundary. Enum-like status tokens that the frontend already maps to labels are localized in the frontend.
- **R4 - Russian is not a second-class locale.** No raw keys, no untranslated frontend chrome, no clipped controls, no broken plural forms in `ru`.

## Decisions

| # | Decision | Rationale |
|---|----------|-----------|
| D1 | `vue-i18n@^11.4` (pin 11.4.28) + `@intlify/unplugin-vue-i18n@^11.2` in Vite; JSON catalogs | First-party Vue solution, stable on Vue 3.5, precompiles messages at build time |
| D2 | Catalogs as per-namespace fragments: `frontend/src/locales/{en,ru}/<namespace>.json`, assembled in `frontend/src/locales/index.ts` | One shared JSON per locale would serialize every agent and PR; fragments give disjoint ownership |
| D3 | Key convention `namespace.section.key` (e.g. `servers.detail.actions.restart`) | Stable, source-structured, translator-readable |
| D4 | EN fragments eager; RU fragments lazy via `import.meta.glob`, awaited before mount when needed | Small default bundle, no EN flash on RU boot |
| D5 | Locale preference `mcpproxy-locale` in localStorage, values `auto|en|ru`, default `auto` | Mirrors `mcpproxy-theme` (`system.ts:13`) |
| D6 | `auto` resolves from `navigator.languages` (`ru*` -> `ru`, else `en`); `fallbackLocale: 'en'` | Standard detection; no server dependency |
| D7 | Switcher in `SidebarNav.vue` next to the theme menu (Auto / English / Русский) | The only existing UI-preference surface; Settings is daemon config |
| D8 | `document.documentElement.lang` mirrors the active locale | Accessibility; static `index.html` keeps `lang="en"` as default |
| D9 | RU plural function maps `Intl.PluralRules('ru').select(n)` to vue-i18n choice indices `['one','few','many','other']`, clamped to `choicesLength`; exact `pluralRules` option signature verified against the installed vue-i18n types; unit-tested on 1/2/5/1.5/11/21/22/25 | CLDR-correct Russian forms |
| D10 | House ISO date format (`utils/datetime.ts`) is kept; English relative labels ("just now", "in the future") are localized; ad-hoc `toLocale*` calls are routed through the app locale or the house format | ISO is a deliberate locale-independent house style; browser-locale formatting would disagree with the app locale |
| D11 | Guard script `frontend/scripts/i18n-check.mjs` (`@vue/compiler-sfc` + TypeScript compiler API): raw template text/attributes, script-side UI literals, en/ru parity, placeholder sets, plural counts, message hygiene, ownership map | Machine-enforceable invariants; no `extract` CLI exists in 2026 |
| D12 | No `@intlify/eslint-plugin-vue-i18n` for now | ESLint here is a legacy stub; a plugin nothing runs is dead weight |
| D13 | Monaco content and `JsonViewer` stay as-is | Machine content (`json`), no natural-language strings |
| D14 | Backend localization recorded as follow-up in `IMPROVEMENTS.md` | Cross-surface change (Go + tray + CLI) beyond this feature |
| D15 | `tests/setup.ts` installs i18n via `config.global.plugins`; `vitest.config.ts` mirrors the VueI18n Vite plugin; test locale is `en`; full suite runs green in WP0 before extraction | `useI18n()` otherwise throws in 403 specs |
| D16 | Non-component modules (utils/stores/router) use `i18n.global.t` or an explicit `t` parameter | `useI18n()` is only valid in component setup |
| D17 | Custom `missing` and `fallback` handlers record `{key, locale}` into `window.__i18nIssues` in every build | Production strips console warnings; the sweep needs an assertable channel |
| D18 | `frontend/i18n-ownership.json` maps source globs to exactly one namespace; the guard enforces single ownership | Six agents in parallel need a machine-checked boundary |
| D19 | Extraction decodes HTML entities to Unicode; literal `\|`, `@`, `{`, `}` are escaped per vue-i18n syntax; a test compiles every message | `$t` output is text, not HTML; message syntax would swallow literals |

## Scope

In scope: `frontend/src/**`, `frontend/index.html` (`lang` handling only), frontend tests, the i18n guard script, the Playwright sweep additions, `docs/development/i18n.md`, `IMPROVEMENTS.md`.

Out of scope: Go backend messages, tray (`internal/tray`, `native/macos`), CLI, Docusaurus docs content translation, translating code samples / tool names / IDs / log payloads.

Accepted limitations (documented, not bugs): the language switcher exists only inside the app shell (login/authorize/onboarding surfaces follow auto-detection); backend prose stays English per R3.

## Architecture

```
frontend/src/
  i18n/
    index.ts        createI18n({ legacy:false, locale, fallbackLocale:'en', pluralRules:{ru} });
                    exports i18n, loadLocaleMessages(locale), detectLocale(); documents i18n.global.t for non-components
    locale.ts       detection + persistence + document.lang sync
  locales/
    index.ts        assembles namespace fragments into { en, ru } message trees
    en/<namespace>.json
    ru/<namespace>.json
  stores/system.ts  locale state beside the existing theme state (mcpproxy-theme pattern)
frontend/i18n-ownership.json   source glob -> namespace (single owner, guard-checked)
```

Namespaces (ownership unit = namespace; one agent per namespace during extraction):

| Namespace | Source areas |
|-----------|--------------|
| `common` | Shared actions/labels/empty states; owned exclusively by WP0 |
| `nav` | `navigation/navModel.ts`, `SidebarNav.vue`, `TopHeader.vue`, footer, `router/index.ts` titles, `App.vue` chrome |
| `home` | `views/Home.vue` |
| `servers` | `views/Servers.vue`, `views/ServerDetail.vue`, `views/AddServer.vue`, `components/server/**`, `ServerRow.vue`, `ServerFacts.vue`, `AddMenu.vue` |
| `activity` | `views/Activity.vue`, `components/activity/**` |
| `tools` | `views/Tools.vue`, `components/tools/**`, `ToolDescription.vue` |
| `usage` | `views/Usage.vue`, `components/usage/**` |
| `security` | `views/Security.vue`, `views/ScanReport.vue`, `components/security/**`, `ScannerSettings.vue`, `ScanHistory.vue` |
| `clients` | `views/Clients.vue`, `ClientConnectList.vue`, `components/clients/**`, `ImportServers.vue` |
| `profiles` | `views/ProfileEditor.vue`, `views/Profiles.vue`, `components/profiles/**` |
| `settings` | `views/Settings.vue`, `views/settings/fields.ts`, `components/settings/**` |
| `onboarding` | `OnboardingWizard.vue`, `stores/onboarding.ts` |
| `tokens` | `views/AgentTokens.vue`, `views/Secrets.vue`, `views/teams/UserTokens.vue` |
| `teams` | `views/teams/**` (except UserTokens) |
| `review` | `views/Review.vue`, `ReviewScreen.vue`, `FlaggedToolsPanel.vue`, `utils/reviewPresentation.ts` |
| `diagnostics` | diagnostics views/components, `AuthErrorModal.vue`, `ToastContainer.vue`, `ConnectionStatus.vue`, `views/Feedback.vue`, `views/NotFound.vue` |
| `datetime` | Relative labels in `utils/datetime.ts` |
| `errors` | Toast/error text constants in stores and utils |
| `misc` | Remaining utils/composables/stores labels (`useScopeLabels`, `sessionLabel`, `health`, ...) |

## Work packages

- **WP0 - Infrastructure** (one agent, first; shared files): dependencies + lockfile, `i18n/`, locale state in `stores/system.ts`, switcher, fragment index, ownership map, `i18n-check.mjs` (template + script passes), parity/hygiene vitest specs, test-harness wiring, `main.ts`, vite and vitest plugin config, boot-with-await, issue recorder.
- **WP1-WP5 - Extraction and translation** (partitioned agents, disjoint file sets and namespaces): each agent converts its assigned SFCs/TS files to `$t`/`useI18n`, writes EN (verbatim) and RU catalog entries only in its own fragments, converts plural ternaries to plural messages, and marks non-translatable content with `i18n-ignore`.
- **WP6 - Shared/utility surface** (one agent, after WP0 because both touch `stores/system.ts`): utils/stores/navigation/router/services, generated-enum label mapping, datetime relative labels, ad-hoc `toLocale*` cleanup, toast constants, `document.title`.
- **WP7 - Quality gates and fixes** (repeat until green): type-check, full vitest, `i18n:check`, RAM build, EN sweep regression, RU sweep with missing-key/overflow/console checks, dialog click-through.
- **WP8 - Review and documentation**: reviewer pass, `docs/development/i18n.md`, `IMPROVEMENTS.md` entries.

## Functional Requirements

### Infrastructure

- **FR-001** `main.ts` installs i18n before router; `useI18n()` is available in every SFC.
- **FR-002** The switcher offers Auto / English / Русский; the choice persists in `mcpproxy-locale` and applies immediately without reload.
- **FR-003** On `auto`, `navigator.languages` containing any `ru*` entry selects Russian; otherwise English.
- **FR-004** `document.documentElement.lang` equals the active locale at all times.
- **FR-005** RU messages load lazily; EN eagerly; switching twice does not refetch.
- **FR-006** Missing keys fall back to EN; in tests the missing handler throws.
- **FR-007** `tests/setup.ts` installs i18n globally, `vitest.config.ts` mirrors the Vite i18n plugin, tests default to `en`, and the full suite passes before extraction starts.
- **FR-008** When the resolved locale needs RU, messages are awaited before `app.mount` (no EN flash, no `lang` race); a failed chunk load falls back to EN without breaking the app.
- **FR-009** Custom `missing`/`fallback` handlers push into `window.__i18nIssues` in every build; tests and the sweep assert it empty.
- **FR-010** Non-component modules use `i18n.global.t` or an explicit `t`; `document.title` is localized.

### Catalogs and extraction

- **FR-011** EN catalog values are byte-identical to the literals they replace (whitespace normalization only where HTML collapses it).
- **FR-012** Every key exists in both `en` and `ru` fragments with identical placeholder sets (`{name}` tokens) and plural pipe counts (RU `{count}` keys use exactly 4 forms).
- **FR-013** No message is built by concatenating translated fragments; sentences use interpolation.
- **FR-014** Code samples, JSON snippets, tool names, IDs, secrets, URLs, protocol tokens, brand names and log payloads are not translated and are marked ignored in the guard.
- **FR-015** Script-side UI literals (`addToast` first argument, `label`/`message`/`title`/`placeholder`/`help`/`description`/`error`/`hint` properties) are moved to catalogs in the same pass as their file.
- **FR-016** Generated `types/contracts.ts` is never edited; status labels are mapped to i18n keys at the display site.
- **FR-017** HTML entities in source text are decoded into catalog values; literal `|`, `@`, `{`, `}` are escaped; every message compiles and renders with sample params without residual syntax tokens (tested).
- **FR-018** `frontend/i18n-ownership.json` assigns every `src` `.vue`/`.ts` file to exactly one namespace; the guard fails on unassigned or doubly-assigned files.

### Russian

- **FR-020** RU uses a consistent glossary (see below) and one chosen address style, applied everywhere.
- **FR-021** Plurals follow CLDR: `1 файл`, `2 файла`, `5 файлов`, `1,5 файла`.
- **FR-022** No layout overflow caused by RU expansion: buttons, badges, tabs and table headers keep content inside their box at 1440 px and 390 px (`scrollWidth <= clientWidth + 1`).
- **FR-023** Technical terms stay recognizable: `прокси`, `сервер`, `инструмент`, `профиль`, `карантин`, `токен`, `навык`, `upstream-сервер` - glossary in `docs/development/i18n.md`.
- **FR-024** Ad-hoc `toLocale*` calls either use the app locale via `Intl` or the house ISO format; no output depends on the browser locale while the app locale differs.

### Guards and tests

- **FR-030** `npm run i18n:check` exits 0 only when: no untranslated template text/attributes outside ignored nodes, no unextracted script-side UI literals, en/ru parity 100%, placeholder sets equal, plural counts valid, message hygiene clean, ownership map complete.
- **FR-031** A vitest spec runs the same catalog invariants so CI catches them without the script.
- **FR-032** The full existing vitest suite passes with locale `en`; any spec edited by this work is justified by a string move, not a weakened assertion.
- **FR-033** The existing Playwright sweep passes unchanged in EN.
- **FR-034** A RU sweep asserts, for every route: `window.__i18nIssues` empty, no visible raw key patterns, no overflowing controls, and captures screenshots into `specs/147-webui-i18n/verification/`. RU is selected via `test.use({ locale: 'ru-RU' })` or an init script; the sweep uses a fresh build/binary, never a stale `./mcpproxy`.
- **FR-035** Dialogs and menus not covered by the sweep are clicked through manually in RU via browser automation and screenshots; findings fixed or recorded.

### Docs and follow-ups

- **FR-040** `docs/development/i18n.md`: how to add a string, a namespace, or a locale; glossary; guard usage; plural rules; message escaping; non-component `t` pattern.
- **FR-041** `IMPROVEMENTS.md` records: backend prose localization, script-side extraction automation, ESLint plugin when lint is revived, other locales.

## Acceptance Scenarios

1. **Given** a fresh browser profile with `navigator.language = ru-RU`, **When** the UI opens, **Then** it renders in Russian with `<html lang="ru">` and no EN flash.
2. **Given** the switcher set to English, **When** the user reloads, **Then** the UI is English and the choice persisted.
3. **Given** the RU sweep over all routes, **Then** `window.__i18nIssues` is empty, zero raw keys, zero overflow, screenshots archived.
4. **Given** the full vitest suite in EN, **Then** all specs pass.
5. **Given** `npm run i18n:check`, **Then** exit 0 with parity report.
6. **Given** a count of 1/2/5/1.5, **Then** RU renders `файл/файла/файлов/файла`.
7. **Given** a backend error response, **Then** the English server prose is shown as today, and the boundary is documented.

## Verification Matrix

| Check | Command | Evidence |
|-------|---------|----------|
| Types | `cd frontend && npm run type-check` | exit code, output |
| Unit | `cd frontend && npx vitest run` | pass count |
| Catalog guard | `cd frontend && npm run i18n:check` | report |
| Build (RAM) | `rambuild npm run build` inside a build slot | exit code, dist |
| EN sweep | `scripts/run-web-smoke.sh` | all specs it runs |
| RU sweep | new Playwright i18n spec | report + screenshots |
| Click-through | browser automation | screenshots |

## Risks

| Risk | Mitigation |
|------|------------|
| RU text overflow in fixed-width DaisyUI controls | overflow assertions + screenshots at 1440/390 |
| 4,000-string churn breaks existing tests | EN-invariant (R1) + full suite gate before and after |
| Agent-merged catalog conflicts | fragment ownership + ownership map enforced by the guard |
| Inconsistent RU terminology | glossary + final RU review pass |
| Mixed EN backend prose confuses testers | explicit boundary in spec and UI docs |
| Script-side literals missed | guard v2 script pass + reviewer checklist |
| RU boot flash / missing lazy chunk in embedded build | await-before-mount + EN fallback + embedded chunk URL check |
| Message syntax swallowed (`|`, `@`, `{}`, entities) | hygiene guard + per-message compile test |

## Commit Plan

Local commits on `feat/i18n-ru-localization` only, conventional style, English and Russian fragments committed together so parity never breaks, no push:
`feat(i18n): add vue-i18n infrastructure and locale switcher` -> `feat(i18n): extract web UI strings into catalogs` (per wave, EN+RU together) -> `test(i18n): catalog parity and raw-text guards` -> `docs(i18n): developer notes and follow-ups`.
