# Implementation Plan: Web UI base path and opt-in framing

**Branch**: `149-webui-base-path-framing` | **Date**: 2026-12-14 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/149-webui-base-path-framing/spec.md` (issue #2254)

Open questions OQ-1..OQ-3 are at the top of the spec. Only PR-3 (personal-edition key storage) waits on OQ-1; PR-1 must land with the OQ-2 answer (which headers are read) but can default to `X-Forwarded-Prefix` only if it is unanswered; PR-4..PR-6 wait on OQ-3 only for whether the personal edition gets framing.

## Summary

Publish the Web UI, REST API, `/events` and `/swagger` under a path prefix and let operators opt in to framing, without weakening the defaults. A static `web_ui_base_path` is accepted as a path alias and drives every generated URL; a proxy-supplied `X-Forwarded-Prefix` is used only from a `trusted_proxies` peer with an explicit opt-in flag, strictly validated and never used for routing. The prefix reaches the page once, as an escaped `<base href>` in the index document; the bundle is built with relative URLs and the browser derives everything else from `document.baseURI`. Framing stays denied unless `web_ui_frame_ancestors` lists exact HTTPS origins or `'self'`; consent, remote sign-in, swagger and remote-classified responses are never frameable, and the UI gates high-risk actions inside a frame.

## Technical Context

**Language/Version**: Go 1.26 (core), TypeScript 5.9 / Vue 3.5 (Web UI)
**Primary Dependencies**: stdlib `net/http`, `html`; Vite build config; Vue Router. **No new dependencies.**
**Storage**: none (config fields only; `config_change` activity rows reuse the existing type)
**Testing**: `go test -race` (unit, header tables), `./scripts/test-api-e2e.sh` plus a new prefix e2e script, Playwright `e2e/web-ui-sweep` run through a test proxy, vitest for the frontend helpers
**Target Platform**: both editions (personal desktop, server-edition Docker image)
**Project Type**: web application (Go backend serving an embedded Vue SPA)
**Performance Goals**: no measurable change; per-request work is one validation of a ≤256-byte string and one bounded `bytes.Replace` on the index document
**Constraints**: remote choke point stays outermost (Spec 145); Host/Origin validation unchanged; no body rewriting of hashed assets; hot-reloadable
**Scale/Scope**: ~25 Go touch points, ~35 frontend touch points (see [inventory.md](inventory.md))

## Constitution Check

| Principle | Status |
|---|---|
| I. Performance at Scale | Pass — O(1) per request, no blocking work |
| II. Actor-Based Concurrency | Pass — live config read through the existing provider; no new shared state |
| III. Configuration-Driven | Pass — three config fields, env overrides, REST `PATCH`, hot reload; tray holds no state |
| IV. Security by Default | Pass — every new behaviour is off by default; header trust needs two opt-ins; framing allow-list only; fail closed on bad on-disk values |
| V. TDD | Pass — each slice starts with the failing header/validation/redirect tests listed below |
| VI. Documentation Hygiene | Pass — docs per slice (below) |

Post-design re-check: unchanged. One accepted trade-off is recorded under Complexity Tracking.

## Project Structure

### Documentation (this feature)

```text
specs/149-webui-base-path-framing/
├── spec.md          # requirements, open questions
├── plan.md          # this file
├── research.md      # R1–R6 decisions
├── data-model.md    # config fields, validation tiers, effective state
├── inventory.md     # every touch point, with the slice that changes it
├── quickstart.md    # manual verification
├── contracts/
│   ├── config.md    # fields, PATCH errors, HA/nginx examples
│   └── headers.md   # header/redirect/cookie table
└── checklists/requirements.md
```

### Source Code (repository root)

```text
internal/webprefix/          # NEW stdlib-only leaf: Validate, FromRequest, WithPrefix/FromContext, ValidateFrameAncestors, CSP builder
internal/config/             # fields, env overrides, ValidateDetailed tier, trusted-peer helper export
internal/runtime/config_hotreload.go   # DetectConfigChanges clauses
internal/server/             # alias middleware in localHandler, redirects, UI header policy, consent route, Sec-Fetch-Dest
web/web.go                   # <base> rewrite, Cache-Control: no-store on index documents
internal/httpapi/swagger.go  # relative doc URL, framing deny
internal/serveredition/auth/ # cookie Path, login redirects, login page link
internal/management/diagnostics.go     # web_ui_exposure check
frontend/                    # vite base, index.html <base>, uiPrefix() helper, router base, teams views, useFramed gate
e2e/web-ui-sweep/            # prefix project + proxy fixture
scripts/test-webui-prefix-e2e.sh       # NEW
```

**Structure Decision**: one stdlib-only leaf (`internal/webprefix`) holds every rule (validation, trust decision, CSP string), so the server, web handler, swagger and server-edition auth read one implementation, and an AST/source test can assert no other package reads `X-Forwarded-Prefix` / `X-Ingress-Path`.

## Design

### D1 — Request flow

```
http.Server → remoteChokePoint (unchanged, classifies first)
            → localHandler: webprefix middleware (NEW)
                 1. static base valid?  strip "<base>/" once at a segment boundary (alias), ctx prefix = base
                 2. static base invalid? /ui/* and alias → 503 (FR-004)
                 3. else header trust on + peer trusted? validate header → ctx prefix or 400
                 4. else ctx prefix = ""
            → existing mux (/ui/, /api/v1, /events, /mcp*, /swagger/, …)
```

The middleware runs before `hostValidationMiddleware` and auth, which see the stripped path exactly as they would without a prefix (both `URL.Path` and `URL.RawPath` are stripped, so an encoded slash in a server name survives). It never touches the remote router. It also wraps the `ResponseWriter` (implementing `Flush` and `Unwrap` so `http.ResponseController` — used by `streamingNoDeadline` for `/events` and MCP streams — still reaches the connection; covered by an SSE-through-alias test): on `WriteHeader`, a `Location` that starts with exactly one `/` gets the effective prefix prepended (FR-011). That single wrapper covers the root redirect, `uiRedirectTarget`, the Spec 132 consent redirect (made site-relative), server-edition landing redirects and the mux's own trailing-slash redirects (`/swagger` → `/swagger/`); no handler adds the prefix itself. Absolute `Location` values (IdP, provider, client `redirect_uri`) pass through untouched.

### D2 — Index document

`web/web.go` already rewrites the index (edition `<meta>`). Add: replace the single `<base href="/ui/">` with `<base href="{{html.EscapeString(P)}}/ui/">` (a build-time test asserts the dist index contains exactly one `<base`), and set `Cache-Control: no-store` on every index document (simpler than caching only the unprefixed one and avoids a `Vary` on proxy headers).

### D3 — Browser side

`frontend/src/services/uiPrefix.ts`: `uiPrefix()` = `new URL(document.baseURI).pathname` with the trailing `/ui/` removed, so `/ui/` → `""` and `/p/ui/` → `/p` (never a trailing `/`; throws in tests if the path does not end in `/ui/`). `main.ts` runs `normalizeLocation()` before creating the router: if `location.pathname` starts with `/ui/` but not with `uiPrefix() + '/ui/'`, `history.replaceState` to the same route under the prefix (FR-009a: tray deep links on loopback while a static base path is set). Router `createWebHistory(uiPrefix() + '/ui/')`; `api.ts` `baseUrl = uiPrefix()`; teams views move to `api.ts` helpers; `/events`, export and swagger links use it. ESLint `no-restricted-syntax` forbids string literals starting with `/api/v1` or `/events` outside `src/services/`.

### D4 — Header policy

`webprefix.UIDocumentHeaders(cfg, route)` returns the CSP and whether to send `X-Frame-Options`, per the table in contracts/headers.md. `createSelectiveWebUIProtectedHandler` calls it with the live config and the cleaned, lower-cased route; the consent route and `Sec-Fetch-Dest: iframe` checks live there. Swagger and `oauthErrorPage` call the fixed-deny variant.

### D5 — Frame gate (frontend)

`useFramed()` = `window.top !== window.self` (wrapped in try/catch: cross-origin access throws, which also means framed). The gate lives in one transport function in `api.ts`; PR-5 first routes `request`, `requestRaw`, the registry `fetch()` calls and anything else onto it, and ESLint forbids `fetch(` elsewhere in `src/`: inside a frame, any non-GET/HEAD call whose endpoint is not on `FRAME_WRITE_ALLOWLIST` throws a typed `FramedWriteRefused`; a global handler shows "Open in a new tab" (`window.open(location.href, '_blank', 'noopener')`).  `AuthorizeRequest.vue` and token-reveal views refuse to render inside a frame. The vitest guard pins the allow-list.

### D6 — Server-edition cookie

`SetSessionCookie(w, r, session)` and the clearing path read `webprefix.FromContext(r.Context())`; `Path = P + "/"` or `/`. The session record stores the cookie path it was issued with. `GetSessionFromRequest` compares it with the path the current request requires: on mismatch it revokes the session server-side and clears the cookie with the recorded path, so a pre-prefix `Path=/` session cannot outlive a logout under the prefix (FR-014). Every provider callback URL (login for any provider, credential connect) = `<public origin> + web_ui_base_path + callbackPath`, public origin being `public_url` or the trusted forwarded scheme+host (FR-014a); `ValidatePublicURL` is unchanged. Login `redirect_uri` is sent unprefixed and checked by the stricter `sanitizeLoginRedirect` (FR-011a).

### D6a — Swagger

HTML loads `doc.json` relative to its page; `buildServerURL` appends the effective prefix so the OpenAPI `servers` entry is `scheme://host<prefix>`; the page always carries `frame-ancestors 'none'` + `DENY`.

### D7 — Visibility

Doctor `web_ui_exposure` (management/diagnostics.go): warnings and errors per contracts/config.md; `mcpproxy status` prints `Web UI base path:` and `Framing:` lines when set. `config_change` rows via the existing hot-reload/PATCH paths (verify the three fields appear in `changed_fields` with old/new values; add them where the payload is built).

## Test plan

**Unit (Go, `-race`)**
- `webprefix.Validate`: table of ≥40 rejects (SC-002: `//x`, `/a//b`, `/..`, `/a/./b`, `/%2e%2e`, `/a%2Fb`, `\a`, `/a\b`, `https://x`, `/a:b`, `/a?b`, `/a#b`, ` /a`, `/a `, CR/LF/NUL/TAB, unicode `／` and `․`, trailing `/`, 257 bytes, 17 segments, empty header vs empty config) and accepts.
- `FromRequest`: trusted vs untrusted peer (IPv4, IPv6, unix socket), flag off, static wins, repeated header, comma list, both headers differ, header from `X-Forwarded-For` chain spoof.
- Alias: strips once (`/p/p/ui/` is not double-stripped), segment boundary (`/pp/ui/` not stripped for `/p`), `URL.Path`/`RawPath` consistency with an encoded slash (`/p/api/v1/servers/a%2Fb`), auth and `session_principal` see the stripped path, remote router never sees the alias (choke-point test with remote mode on), and the remote refusal writer's HTTP/1 hijack path still emits deny headers.
- FR-003a overlap table: `/api`, `/API/v1`, `/mcp`, `/servers`, `/swagger`, `/.well-known`, `/mcp/p/work`, `/ui/x` refused as static base; `/mcpproxy`, `/api/hassio_ingress/abc` accepted; header `/api/hassio_ingress/abc` accepted; a guard test enumerates the registered mux patterns and fails on one that is neither a catch-all (`/`, `/api/`) nor in the FR-003a family list.
- `/events` streams through the alias and in header mode (flush reaches the client, write deadline cleared).
- `Location` wrapper: mux trailing-slash redirect under the alias (`/p/swagger` → `/p/swagger/`), header mode, absolute `Location` untouched, never `//`.
- Headers: table test over {default, `'self'`, two origins} × {index, deep route, `/ui/authorize`, `/ui/AUTHORIZE/`, asset, stale-asset fallback} for CSP, `X-Frame-Options`, `Cache-Control`; `Sec-Fetch-Dest: iframe` on the consent route → 403; swagger and `oauthErrorPage` always deny; remote-classified responses always deny.
- Index: exactly one `<base>`, escaped value, `no-store`; golden of default headers (SC-003).
- Redirects: root, deep link, Spec 132 authorize, server-edition login/connect — all site-relative and prefixed; fuzz `uiRedirectTarget` with prefixes to assert `Location` never starts with `//` or a scheme.
- Config: write-time refusals, load-time non-fatal (core starts, 503 on UI), `DetectConfigChanges` reports each field, env overrides.
- Server edition (`-tags server`): cookie `Path` set and clear under prefix change, sessions with a different recorded path revoked when the static base path changes (and on rollback) and at startup after an offline edit (legacy sessions without a recorded path count as `/`: an upgrade with no prefix revokes nothing), header-mode mismatch revoked on first request, credential-connect callback URL with base path, `sanitizeLoginRedirect` table (`/ui/../../x`, `/ui/%2e%2e/x`, `/ui/%2F/x` rejected), callback URL with base path, doctor error for header mode without static base when any login provider or credential connect is configured, login page link.
- Source guard: no package outside `internal/webprefix` reads `X-Forwarded-Prefix` / `X-Ingress-Path`.

**Frontend (vitest)**: `uiPrefix()` on `/ui/`, `/p/ui/`, deep base; API URL building; `localStorage` not written and old key removed under a prefix (PR-3); `useFramed` and the gated-component list.

**E2E**: `scripts/test-webui-prefix-e2e.sh` starts the core plus a tiny Go reverse proxy (test-only binary under `internal/testutil`) in strip and keep modes, and in header mode from a trusted address; checks the quickstart assertions and that `/events` streams through the prefix. Existing `./scripts/test-api-e2e.sh` must pass unchanged (default config).

**Playwright** (`e2e/web-ui-sweep`, required for `frontend/src/` changes): a `prefix` project that runs the existing sweep through the proxy with `BASE_PATH=/mcpproxy`, failing on any request outside the prefix (SC-001); a `framed` project that loads the UI in an iframe from an allowed and a disallowed origin and asserts the FR-024 gates and the consent refusal (SC-004).

**Manual**: Home Assistant ingress smoke test with the reporter's add-on, if felipecrs is willing; macOS tray "Open Web UI" with a base path set (loopback alias).

## Docs

- `docs/configuration.md`: three fields, defaults, validation, hot reload.
- `docs/operations/reverse-proxy.md`: new "Serving under a path prefix" section (static vs header mode, nginx/Traefik/HA examples, the requirement that the trusted proxy overwrite — not append to — any client-supplied prefix header, remote-mode interaction, the shared-origin warning of FR-018, `?apikey=` in proxy logs).
- New `docs/features/web-ui-embedding.md`: framing setting, what is never framed, the in-frame gate and its honest limits (FR-025).
- `docs/web-ui/dashboard.md`, `docs/features/client-oauth-login.md` (consent redirect is now site-relative), `docs/development/server-edition-multiuser-auth.md` (cookie path, redirect rule), `docs/cli/status-command.md` (new lines).
- `docs/api/rest-api.md` if the config schema section lists fields; `make swagger`.
- CLAUDE.md "Recent Changes" one line per merged slice (do not let the speckit script rewrite it).

## PR slicing

Each PR is independently shippable and default-off; each starts with its failing tests.

| PR | Scope | Depends on |
|---|---|---|
| **PR-1** core prefix | `internal/webprefix`, alias middleware and `Location` wrapper wired to an internal (unexported, test-only) prefix source — no user-visible config field yet, header mode, index `<base>` rewrite + `no-store`, `base-uri 'self'`, site-relative redirects (root, deep link, Spec 132 consent), swagger relative URL, log redaction under prefix, unit tests, prefix e2e script (HTML/redirect level). Also ship `<base href="/ui/">` in `index.html` and production `base: './'` so the rewrite has a target. | OQ-2 (or default to `X-Forwarded-Prefix` only) |
| **PR-2** UI under prefix + config | the user-visible fields `web_ui_base_path` + `web_ui_trust_forwarded_prefix` (validation tiers, env, hot reload) — in the personal edition refused at write time and ignored on load (doctor note) until PR-3 lands, because the key would otherwise sit in shared-origin `localStorage`; `uiPrefix()`, `normalizeLocation()`, router base, `api.ts`, `auth-api.ts`, teams views, `/events`, export, MCP snippets, ESLint guard, vitest, Playwright `prefix` project | PR-1 |
| **PR-3** personal key storage | FR-016 replacement per OQ-1; doc FR-018 | PR-2, OQ-1 |
| **PR-3s** server edition | cookie `Path`, login/logout/connect redirects, `sanitizeLoginRedirect`, login page link, `-tags server` tests | PR-1 (parallel with PR-2) |
| **PR-4** framing headers | `web_ui_frame_ancestors` (validation, hot reload), header policy, consent route + `Sec-Fetch-Dest`, swagger/`oauthErrorPage` deny, header table tests | PR-1; OQ-3 for personal edition |
| **PR-5** frame gate | `useFramed`, API-client write gate + `FRAME_WRITE_ALLOWLIST`, consent and token-reveal refusal, Playwright `framed` project | PR-4 |
| **PR-6** visibility + docs | doctor `web_ui_exposure`, `status` lines, `config_change` check, `public_url` path warning, docs listed above | PR-1, PR-4 |

Ordering rule: no release exposes a setting whose browser side is missing. Hence the prefix fields arrive with PR-2 (server edition, after PR-3s or in the same release), and the personal edition accepts them only from PR-3. PR-4 must not merge before PR-5 is ready to follow in the same release: framing without the gate is a weaker state than either default or the full feature. Release notes mark the whole feature as experimental until PR-6.

## Wiring checklist (config fields)

For each of the three fields: `config.Config` field + JSON tag; default; `ValidateDetailed` write-time rule and non-fatal load-time handling; env override block in `loader.go`; `DetectConfigChanges` clause (`slices.Equal` for the list); `make swagger`; `docs/configuration.md`; REST `PATCH` round-trip test; `config_change` activity coverage.

## Complexity Tracking

| Decision | Why needed | Simpler alternative rejected because |
|---|---|---|
| Static base is also a path alias | Serves stripping and non-stripping proxies and keeps the tray's loopback links working with one setting | Strip-only would break direct loopback use whenever a base path is set; alias-only (no header mode) would force HA add-ons to discover their ingress token |
| Two opt-ins for header mode (`trusted_proxies` + flag) | `trusted_proxies` may already be set for Spec 107 reasons; honouring a new header there would change existing deployments silently | One opt-in repeats the Traefik pattern of trusting the header as soon as a proxy is trusted for anything |
| Client-side frame gate | Server cannot see framing on `fetch()` | Header-only protection already fails for in-app navigation (comment in `createSelectiveWebUIProtectedHandler`) |
