# Implementation Plan: Web UI base path and opt-in framing

**Branch**: `149-webui-base-path-framing` | **Date**: 2026-12-14 | **Spec**: [spec.md](spec.md)
**Input**: Feature specification from `specs/149-webui-base-path-framing/spec.md` (issue #2254)

Open questions OQ-3 and OQ-4 are at the top of the spec (OQ-1 is resolved: a session cookie; OQ-2 is resolved: only `X-Forwarded-Prefix`, only on the ingress listener). PR-4..PR-6 wait on OQ-3 only for whether the personal edition gets framing; PR-5 waits on OQ-4 only for whether same-origin frames are exempt from the gate. The ingress listener follows the maintainer's 2026-12-14 choice of option O3 in [research-ingress-vs-remote.md](research-ingress-vs-remote.md).

## Summary

Publish the Web UI, REST API, `/events` and `/swagger` under a path prefix and let operators opt in to framing, without weakening the defaults. A static `web_ui_base_path` is accepted as a path alias and drives every generated URL; a proxy-supplied `X-Forwarded-Prefix` is used only on a separate, opt-in ingress listener (TCP with an exact peer allow-list, or a Unix socket with strict permissions) that serves only `/ui`, `/api/v1` and `/events`, still requires the API key, and is never a tunnel target; the main listener and the Spec 145 classifier are unchanged. The header is strictly validated and never used for routing. The prefix reaches the page once, as an escaped `<base href>` in the index document; the bundle is built with relative URLs and the browser derives everything else from `document.baseURI`. Framing stays denied unless `web_ui_frame_ancestors` lists exact HTTPS origins or `'self'`; consent, remote sign-in, swagger and remote-classified responses are never frameable, and the UI gates high-risk actions inside a frame.

## Technical Context

**Language/Version**: Go 1.26 (core), TypeScript 5.9 / Vue 3.5 (Web UI)
**Primary Dependencies**: stdlib `net/http`, `html`; Vite build config; Vue Router. **No new dependencies.**
**Storage**: none (config fields only; `config_change` activity rows reuse the existing type)
**Testing**: `go test -race` (unit, header tables), `./scripts/test-api-e2e.sh` plus a new prefix e2e script, Playwright `e2e/web-ui-sweep` run through a test proxy, vitest for the frontend helpers
**Target Platform**: both editions (personal desktop, server-edition Docker image)
**Project Type**: web application (Go backend serving an embedded Vue SPA)
**Performance Goals**: no measurable change; per-request work is one validation of a ≤256-byte string and one bounded `bytes.Replace` on the index document
**Constraints**: remote choke point stays outermost (Spec 145); Host/Origin validation unchanged; no body rewriting of hashed assets; hot-reloadable
**Scale/Scope**: ~30 Go touch points (incl. the ingress listener), ~35 frontend touch points (see [inventory.md](inventory.md))

## Constitution Check

| Principle | Status |
|---|---|
| I. Performance at Scale | Pass — O(1) per request, no blocking work |
| II. Actor-Based Concurrency | Pass — live config read through the existing provider; no new shared state |
| III. Configuration-Driven | Pass — three config fields, env overrides, REST `PATCH`; two hot-reloadable, `web_ui_ingress` restart-gated like `listen`; tray holds no state |
| IV. Security by Default | Pass — every new behaviour is off by default; the prefix header is honoured only on an opt-in listener that fails closed (exact peers or strict socket, no wildcard, no loopback with remote mode on, own route set, API key still required); framing allow-list only; fail closed on bad on-disk values |
| V. TDD | Pass — each slice starts with the failing header/validation/redirect tests listed below |
| VI. Documentation Hygiene | Pass — docs per slice (below) |

Post-design re-check: unchanged. One accepted trade-off is recorded under Complexity Tracking.

## Project Structure

### Documentation (this feature)

```text
specs/149-webui-base-path-framing/
├── spec.md          # requirements, open questions
├── plan.md          # this file
├── research.md      # R1–R7 decisions
├── research-ingress-vs-remote.md  # O1–O9 comparison behind the ingress listener (R7)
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
internal/webprefix/          # NEW stdlib-only leaf: Validate, FromRequest, WithPrefix/FromContext, ValidateFrameAncestors, ValidateIngress, CSP builder
internal/config/             # fields, env overrides, ValidateDetailed tier
internal/server/ingress_listener.go    # NEW ingress listener: own http.Server + mux, peer gate, socket perms, remote-mode check
internal/transport/          # NEW ConnectionSourceIngress (never admin-without-key)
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

**Structure Decision**: one stdlib-only leaf (`internal/webprefix`) holds every rule (validation, trust decision, CSP string), so the server, web handler, swagger and server-edition auth read one implementation, and an AST/source test can assert no other package reads `X-Forwarded-Prefix`, and that only the ingress listener's chain calls `webprefix.FromRequest` with header reading enabled.

## Design

### D1 — Request flow

```
http.Server → remoteChokePoint (unchanged, classifies first)
            → localHandler: webprefix middleware (NEW)
                 1. static base valid?  strip "<base>/" once at a segment boundary (alias), ctx prefix = base
                 2. static base invalid? /ui/* and alias → 503 (FR-004)
                 3. else ctx prefix = ""          (main listener never reads X-Forwarded-Prefix)
            → existing mux (/ui/, /api/v1, /events, /mcp*, /swagger/, …)

ingress http.Server (optional, own accept loop) → peer gate (FR-034/035: close before HTTP)
            → ConnContext: ConnectionSourceIngress
            → webprefix middleware (ingress mode)
                 1./2. as above for the static base
                 3. else X-Forwarded-Prefix present? validate → ctx prefix or 400
            → ingress mux: /ui/ (minus /ui/authorize), /api/v1/ (minus /api/v1/oauth/authorizations/*), /events — nothing else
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

### D6c — UI session (personal edition)

A small in-memory store (`internal/httpapi/ui_session.go`, one mutex, hash → record) holds the sessions. `authenticateWithPrecedence` gains one step after the three explicit credentials: in the personal edition, with an effective prefix in the context, and only when the alias-stripped path is under `/api/v1/` or is `/events` (the same middleware also guards `/metrics`, where the cookie must not count), look up `mcpproxy_ui_session`, then run the FR-016e checks, then install an admin context with the new `CredentialKindUISession`. `IsSessionPrincipal` stays server-edition only (its consumers call the user resolver); `CanRevealSecrets` excludes the new kind explicitly. `newSSECallerContextRefresher` gets a branch for the kind that looks the session up again without counting as use, plus a one-minute timer for a quiet stream. `POST /api/v1/ui-session` is registered outside the general auth middleware and checks the key itself, because the tray socket and other credentials must not qualify; `DELETE` goes through the middleware like any other write. In `api.ts` every call already goes through one transport function by PR-5; PR-3 adds `X-MCPProxy-UI: 1` wherever request headers are built, outside the `if (this.apiKey)` branches (after sign-in there is no key), guarded by a vitest, and PR-5 collapses them. The config-apply path calls the store to drop sessions when the API key or the static prefix changes; a lookup also compares the recorded prefix with the live one, not with the prefix captured when a stream opened. Credential-issuing handlers, and the configuration write handlers when the new document changes `api_key`, share one `requireAPIKeyNotSession` check. `hasAPIKey()` callers (`stores/auth.ts`, `stores/system.ts`, `App.vue`, `AuthErrorModal.vue`, `AuthorizeRequest.vue`) switch to a "signed in" state that covers both a key and a session.

### D6a — Swagger

HTML loads `doc.json` relative to its page; `buildServerURL` appends the effective prefix so the OpenAPI `servers` entry is `scheme://host<prefix>`; the page always carries `frame-ancestors 'none'` + `DENY`.

### D6b — Ingress listener

`web_ui_ingress` is validated by `webprefix.ValidateIngress(cfg, remoteModeState)` (one function for startup and doctor; at write time its remote-mode loopback rule runs only when the write introduces or changes `web_ui_ingress`, so turning remote mode on with an existing loopback block is accepted and suspends the listener, FR-035). At startup, if valid, `ingress_listener.go` opens it: TCP via `net.Listen` on the literal IP, wrapped in a listener whose `Accept` closes any connection whose `RemoteAddr` IP (IPv4-mapped normalised) is not in the set and, while Spec 145 remote mode is on or not reset, any loopback match; the listener also tracks open connections (`http.Server.ConnState`) and, on the remote-mode activation event, closes every tracked connection covered by the loopback rule, including keep-alive connections and `/events` streams; registration (`ConnState` `StateNew`) and the sweep take the same lock, and registration re-checks the live rule and closes a connection it now refuses before any request is read, so a connection accepted just before activation cannot escape the sweep. Unix: a new socket helper, not the tray's stale-socket cleanup — it checks every path component (owned by root or the core's user, not group/other-writable, sticky dirs refused), unlinks an existing entry only if it is a socket owned by the core's user that refuses connections (never a regular file, directory or symlink), creates the socket `0600`/`0660`, checks peer credentials, and registers it under `ConnectionSourceIngress`. Its `http.Server` uses a mux built by one constructor that registers only the three route families, reusing the same handlers as the main mux (web UI handler, `httpapi` router, events) so behaviour is identical, except for a fixed list of excluded `/api/v1` subtrees (`/api/v1/oauth/authorizations/*`, `/api/v1/oauth/remote/*`) answered 404 before the router; `apiKeyAuthMiddleware` treats `ConnectionSourceIngress` exactly like TCP. The Spec 145 choke point is not installed on it. The index rewrite adds `<meta name="mcpproxy-listener" content="ingress">`. Shutdown closes it with the main server. Restart-gated: `DetectConfigChanges` marks `web_ui_ingress` as `requires_restart`.

### D7 — Visibility

Doctor `web_ui_exposure` (management/diagnostics.go): warnings and errors per contracts/config.md, including the ingress listener (open, refused, restart pending) and its refused-connection counter; `mcpproxy status` prints `Web UI base path:`, `Ingress listener:` and `Framing:` lines when set. `config_change` rows via the existing hot-reload/PATCH paths (verify the three fields appear in `changed_fields` with old/new values; add them where the payload is built).

## Test plan

**Unit (Go, `-race`)**
- `webprefix.Validate`: table of ≥40 rejects (SC-002: `//x`, `/a//b`, `/..`, `/a/./b`, `/%2e%2e`, `/a%2Fb`, `\a`, `/a\b`, `https://x`, `/a:b`, `/a?b`, `/a#b`, ` /a`, `/a `, CR/LF/NUL/TAB, unicode `／` and `․`, trailing `/`, 257 bytes, 17 segments, empty header vs empty config) and accepts.
- `FromRequest`: main listener ignores `X-Forwarded-Prefix` from every peer (loopback, non-loopback, a `trusted_proxies` member, tray socket) with remote mode on and off; ingress mode reads it; static wins; repeated header, comma list; `X-Ingress-Path` never read.
- Ingress validation table (`ValidateIngress`, FR-035): empty/missing `allowed_peers`, `*`, `0.0.0.0`, `::`, `172.30.32.0/24`, `172.30.32.2/31`, hostname entry, hostname/wildcard/empty `listen` host, same port as main, both or neither of `listen`/`socket`, `allowed_peers` with `socket`, relative socket path, world-writable parent, socket on Windows; loopback bind/entry refused only with remote mode on or not reset; `172.30.32.2`, `172.30.32.2/32`, `::ffff:172.30.32.2` accepted (and the mapped form matches a v4 peer).
- Ingress listener, review round 5: `/api/v1/oauth/remote/requests/approve`, `/api/v1/oauth/remote/reset` and `/api/v1/oauth/authorizations/x/approve` → 404 with a valid admin key; remote mode turned on closes an open keep-alive connection and an open `/events` stream from a loopback peer; a regular file, a symlink and another user's socket at the socket path are left untouched and the listener does not open; a socket path under a group-writable or sticky ancestor is refused; PATCH turning remote mode on with an existing loopback ingress block succeeds and doctor reports the suspension, while PATCH introducing a loopback ingress block with remote mode on is refused; server-edition login on the ingress listener with `public_url` unset → 409.
- Ingress listener: unlisted peer closed before HTTP (raw TCP write gets EOF, no bytes); listed peer served; remote mode switched on at runtime closes loopback matches; socket with wrong UID closed; mux guard lists exactly the FR-031 patterns; `/mcp`, `/mcp/oauth/x`, `/.well-known/*`, `/oauth/*`, `/swagger/`, `/debug/pprof/`, `/healthz`, `/ui/authorize`, `/api/v1/oauth/authorizations/x/approve` → 404; `/api/v1/servers` without key → 401 on TCP and on the ingress socket (never `ConnectionSourceTray`); main listener classification golden unchanged with the ingress listener on.
- Alias: strips once (`/p/p/ui/` is not double-stripped), segment boundary (`/pp/ui/` not stripped for `/p`), `URL.Path`/`RawPath` consistency with an encoded slash (`/p/api/v1/servers/a%2Fb`), auth and `session_principal` see the stripped path, remote router never sees the alias (choke-point test with remote mode on), and the remote refusal writer's HTTP/1 hijack path still emits deny headers.
- FR-003a overlap table: `/api`, `/API/v1`, `/mcp`, `/servers`, `/swagger`, `/.well-known`, `/mcp/p/work`, `/ui/x` refused as static base; `/mcpproxy`, `/api/hassio_ingress/abc` accepted; header `/api/hassio_ingress/abc` accepted; a guard test enumerates the registered mux patterns and fails on one that is neither a catch-all (`/`, `/api/`) nor in the FR-003a family list.
- `/events` streams through the alias and on the ingress listener (flush reaches the client, write deadline cleared).
- `Location` wrapper: mux trailing-slash redirect under the alias (`/p/swagger` → `/p/swagger/`), ingress listener with a header prefix, absolute `Location` untouched, never `//`.
- Headers: table test over {default, `'self'`, two origins} × {index, deep route, `/ui/authorize`, `/ui/AUTHORIZE/`, asset, stale-asset fallback} for CSP, `X-Frame-Options`, `Cache-Control`; `Sec-Fetch-Dest: iframe` on the consent route → 403; swagger and `oauthErrorPage` always deny; remote-classified responses always deny.
- Index: exactly one `<base>`, escaped value, `no-store`; golden of default headers (SC-003).
- Redirects: root, deep link, Spec 132 authorize, server-edition login/connect — all site-relative and prefixed; fuzz `uiRedirectTarget` with prefixes to assert `Location` never starts with `//` or a scheme.
- Config: write-time refusals, load-time non-fatal (core starts, 503 on UI), `DetectConfigChanges` reports each field, env overrides.
- Server edition (`-tags server`): cookie `Path` set and clear under prefix change, sessions with a different recorded path revoked when the static base path changes (and on rollback) and at startup after an offline edit (legacy sessions without a recorded path count as `/`: an upgrade with no prefix revokes nothing), header-prefix mismatch on the ingress listener revoked on first request, credential-connect callback URL with base path, `sanitizeLoginRedirect` table (`/ui/../../x`, `/ui/%2e%2e/x`, `/ui/%2F/x` rejected), callback URL with base path, doctor error for an open ingress listener without static base when any login provider or credential connect is configured, login page link.
- Source guard: no package outside `internal/webprefix` reads `X-Forwarded-Prefix`; no code reads `X-Ingress-Path`.
- UI session: sign-in accepted only with the API key in `X-API-Key` (agent token, client credential, `?apikey=`, `Authorization`, cookie, keyless tray socket → refused); cookie attributes for `http` and `https` origins and for static and header prefixes; `404` without a prefix and in the server edition; idle and absolute expiry with a fake clock; sign-out, key change, prefix change and eviction end the session; a wrong explicit credential next to a valid cookie → `401`; cookie ignored on `/mcp` and `/metrics`, also in their prefixed forms; a correct key beside an expired cookie signs in; changing the static prefix and back does not revive a session or keep a stream open; credential-issuing routes and every configuration write door that changes `api_key` answer `api_key_required`, and the file is unchanged; FR-016e table over method × `Sec-Fetch-Site` × `Origin` × custom header, asserting the handler did not run; `GET /api/v1/info` over a session contains no API key; CORS answers never carry `Access-Control-Allow-Credentials`; an open `/events` stream ends within a minute of sign-out.
- Config: `web_ui_ingress` change reports `requires_restart: true` and writes a `config_change` row.

**Frontend (vitest)**: `uiPrefix()` on `/ui/`, `/p/ui/`, deep base; API URL building; `localStorage` and `sessionStorage` not written and old key removed under a prefix, key dropped after a confirmed sign-in, memory fallback when the cookie does not stick (incl. `/events` and export addresses), a browser that throws on storage access, a confirmation request that a cached answer cannot satisfy, `X-MCPProxy-UI` sent with no key held, sign-out (PR-3); `useFramed` and the gated-component list.

**E2E**: `scripts/test-webui-prefix-e2e.sh` starts the core plus a tiny Go reverse proxy (test-only binary under `internal/testutil`) in strip and keep modes, and with the ingress listener on a test address (listed and unlisted peer, remote mode on); checks the quickstart assertions and that `/events` streams through the prefix. Existing `./scripts/test-api-e2e.sh` must pass unchanged (default config).

**Playwright** (`e2e/web-ui-sweep`, required for `frontend/src/` changes): a `prefix` project that runs the existing sweep through the proxy with `BASE_PATH=/mcpproxy`, failing on any request outside the prefix (SC-001); a `framed` project that loads the UI in an iframe from an allowed and a disallowed origin and asserts the FR-024 gates and the consent refusal (SC-004).

**Manual**: Home Assistant ingress smoke test with the reporter's app through the ingress listener with remote mode on (confirms the Supervisor peer address, incl. `host_network`, that ingress passes `Cookie` and `Set-Cookie`, and that the ingress path survives an app restart), if felipecrs is willing; macOS tray "Open Web UI" with a base path set (loopback alias).

## Docs

- `docs/configuration.md`: three fields, defaults, validation, hot reload.
- `docs/operations/reverse-proxy.md`: new "Serving under a path prefix" section (static base on the main listener vs the ingress listener with the proxy's header; nginx/Traefik examples; the requirement that the proxy overwrite — not append to — any client-supplied prefix header; why a proxy in front of the main listener is refused while remote mode is on and the ingress listener is the answer; never point a tunnel at the ingress listener; the shared-origin warning of FR-018; `?apikey=` in proxy logs).
- New `docs/operations/home-assistant.md` (or a section): `web_ui_ingress` with `allowed_peers: ["172.30.32.2"]`, `ingress_port`, writing the container address, HA 2026.12+ for `X-Forwarded-Prefix`, the socket form behind the app's own proxy, the tunnel staying on the main listener.
- New `docs/features/web-ui-embedding.md`: framing setting, what is never framed, the in-frame gate and its honest limits (FR-025).
- `docs/web-ui/dashboard.md`, `docs/features/client-oauth-login.md` (consent redirect is now site-relative), `docs/development/server-edition-multiuser-auth.md` (cookie path, redirect rule), `docs/cli/status-command.md` (new lines).
- `docs/api/rest-api.md` if the config schema section lists fields; `make swagger`.
- CLAUDE.md "Recent Changes" one line per merged slice (do not let the speckit script rewrite it).

## PR slicing

Each PR is independently shippable and default-off; each starts with its failing tests.

| PR | Scope | Depends on |
|---|---|---|
| **PR-1** core prefix | `internal/webprefix` (incl. header validation for later use), alias middleware and `Location` wrapper wired to an internal (unexported, test-only) prefix source — no user-visible config field yet, index `<base>` rewrite + `no-store`, `base-uri 'self'`, site-relative redirects (root, deep link, Spec 132 consent), swagger relative URL, log redaction under prefix, unit tests, prefix e2e script (HTML/redirect level). Also ship `<base href="/ui/">` in `index.html` and production `base: './'` so the rewrite has a target. | — |
| **PR-2** UI under prefix + static field | the user-visible field `web_ui_base_path` (validation tiers, env, hot reload) — in the personal edition refused at write time and ignored on load (doctor note) until PR-3 lands, because the key would otherwise sit in shared-origin `localStorage`; `uiPrefix()`, `normalizeLocation()`, router base, `api.ts`, `auth-api.ts`, teams views, `/events`, export, MCP snippets, ESLint guard, vitest, Playwright `prefix` project | PR-1 |
| **PR-2i** ingress listener | `web_ui_ingress` (validation, env, restart-gated, `config_change`), `ingress_listener.go` (peer gate, socket perms, remote-mode check), `ConnectionSourceIngress`, ingress mux + guard test, header prefix on that listener only, listener `<meta>` + UI snippet rule (FR-019/033), ingress e2e, doctor entries for the listener; personal edition refused like PR-2 until PR-3 | PR-2 |
| **PR-3** personal UI session | backend: session store, `POST`/`DELETE /api/v1/ui-session`, cookie step in `authenticateWithPrecedence`, forged-request checks, new credential kind, `/events` re-check; frontend: sign-in, sign-out, no stored key; docs incl. FR-018; may land as a backend and a frontend PR, backend first | PR-2 |
| **PR-3s** server edition | cookie `Path`, login/logout/connect redirects, `sanitizeLoginRedirect`, login page link, `-tags server` tests | PR-1 (parallel with PR-2) |
| **PR-4** framing headers | `web_ui_frame_ancestors` (validation, hot reload), header policy, consent route + `Sec-Fetch-Dest`, swagger/`oauthErrorPage` deny, header table tests | PR-1; OQ-3 for personal edition |
| **PR-5** frame gate | `useFramed`, API-client write gate + `FRAME_WRITE_ALLOWLIST`, consent and token-reveal refusal, Playwright `framed` project | PR-4 |
| **PR-6** visibility + docs | doctor `web_ui_exposure` (static prefix, framing; the ingress entries land with PR-2i), `status` lines, `config_change` check, `public_url` path warning, docs listed above incl. Home Assistant | PR-1, PR-2i, PR-4 |

Ordering rule: no release exposes a setting whose browser side is missing. Hence `web_ui_base_path` arrives with PR-2 and `web_ui_ingress` with PR-2i (server edition, after PR-3s or in the same release), and the personal edition accepts them only from PR-3. PR-2i ships its doctor warning and refusal reporting itself, because a listener that opens silently is worse than none. PR-4 must not merge before PR-5 is ready to follow in the same release: framing without the gate is a weaker state than either default or the full feature. Release notes mark the whole feature as experimental until PR-6.

## Wiring checklist (config fields)

For each of the three fields (`web_ui_base_path`, `web_ui_ingress`, `web_ui_frame_ancestors`): `config.Config` field + JSON tag; default; `ValidateDetailed` write-time rule and non-fatal load-time handling; env override block in `loader.go`; `DetectConfigChanges` clause (`slices.Equal` for the list; `web_ui_ingress` sets `RequiresRestart`); `make swagger`; `docs/configuration.md`; REST `PATCH` round-trip test; `config_change` activity coverage.

## Complexity Tracking

| Decision | Why needed | Simpler alternative rejected because |
|---|---|---|
| Static base is also a path alias | Serves stripping and non-stripping proxies and keeps the tray's loopback links working with one setting | Strip-only would break direct loopback use whenever a base path is set; alias-only (no header prefix) would force HA apps to discover their ingress token |
| Separate ingress listener for the header prefix (O3) | With Spec 145 remote mode on, an ingress request on the main listener is classed remote (peer and forwarding headers), and headers cannot tell an ingress from a tunnel on one listener; the accepting listener plus exact peers or socket permissions carries the trust | Header exemption in the classifier (O2) weakens "any proxy sign = remote" and does not fix HA alone; an exact ingress peer on the shared listener (O4) breaks behind the app's own proxy and puts the tunnel and the trusted role on one mux; `trusted_proxies` + a flag (the earlier draft) cannot work while remote mode is on and would let an HA Cloudflared range into the trusted set |
| Client-side frame gate | Server cannot see framing on `fetch()` | Header-only protection already fails for in-app navigation (comment in `createSelectiveWebUIProtectedHandler`) |
