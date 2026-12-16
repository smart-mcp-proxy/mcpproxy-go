# Inventory: every place that builds or assumes a UI, API, SSE, redirect, OAuth or cookie URL

From `origin/main` 2b098a774. Line numbers may drift by a few lines. "Change" says what Spec 149 does there (slice in brackets, see plan.md).

## Frontend (`frontend/`)

| Where | Builds today | Change |
|---|---|---|
| `vite.config.ts:8` | `base: '/ui/'` → asset URLs `/ui/assets/…` | production `base: './'`; dev keeps `/ui/` [PR-2] |
| `index.html:5` | favicon `/favicon.svg` (rewritten to `/ui/favicon.svg` at build) | relative under `<base>`; add `<base href="/ui/">` as the one element the server rewrites [PR-2] |
| `src/router/index.ts:5` | `createWebHistory(import.meta.env.BASE_URL)` | history base from `document.baseURI` [PR-2] |
| `src/services/api.ts:109-117` | `baseUrl = ''`; ~100 `'/api/v1/…'` literals | `baseUrl = prefix` from one helper `uiPrefix()` [PR-2] |
| `src/services/api.ts:766-778` | `/events[?apikey=]` | `${prefix}/events` [PR-2] |
| `src/services/api.ts:1357-1389` | activity export URL for `window.open` | prefixed [PR-2] |
| `src/services/api.ts:127-179` | API key from `?apikey=`, kept in `localStorage` | under a prefix: no `localStorage`, remove old entry; UI session cookie instead (FR-016a..FR-016f) [PR-3] |
| `src/services/auth-api.ts:2,51-108` | `API_BASE='/api/v1'`; `getLoginUrl` → `/api/v1/auth/login?redirect_uri=<pathname>` | prefixed via helper [PR-2] |
| `src/stores/auth.ts:155` | `window.location.href = getLoginUrl(pathname)` | send the route path WITHOUT the prefix (`/ui/...`, FR-011a); only the login URL itself is prefixed [PR-2] |
| `src/views/teams/{UserServers,UserActivity,UserTokens,UserDiagnostics,AdminDashboard,AdminUsers,AdminServers}.vue` | raw `fetch('/api/v1/…')` (≈25 calls) | route through the API helper; ESLint rule forbids `'/api/v1` literals outside `services/` [PR-2] |
| `src/utils/mcpEndpoint.ts:3-12`, `utils/routingMode.ts`, `components/ModeSwitcher.vue` | `origin + '/mcp…'` snippets | `origin + prefix + '/mcp…'`, labelled "through the proxy" [PR-2]; on a page served by the ingress listener (`<meta name="mcpproxy-listener">`) no proxied MCP address, a note that MCP clients use the main listener [PR-2i] |
| `src/components/OnboardingWizard.vue:1263` | `router.resolve(path).href` | already router-relative |
| `src/utils/navigate.ts`, `utils/oauthLogin.ts`, `CommandPalette.vue:159` | external URLs | unchanged |
| new: `src/composables/useFramed.ts` + gate component | — | FR-024 gate [PR-5] |

## Go core

| Where | Today | Change |
|---|---|---|
| `internal/server/server.go:4172` | `remoteChokePoint(s.localHandler)` outermost | unchanged; alias middleware goes inside `localHandler` [PR-1] |
| `internal/server/server.go:4086-4087` | `StripPrefix("/ui")`, mount `/ui/` | unchanged (alias strips `<base>` before the mux) [PR-1] |
| `internal/server/server.go:4089-4100` | root → `/ui/`; deep link → `uiRedirectTarget` | `P/ui/` [PR-1] |
| `internal/server/ui_redirect.go:66` | `"/ui" + escaped` | unchanged: the FR-011 `Location` wrapper adds `P`; the handler must NOT [PR-1] |
| `internal/server/server.go:874-893` `createSelectiveWebUIProtectedHandler` | `frame-ancestors 'none'` + `DENY` on every UI response | policy from live config, consent route always `'none'`, `base-uri 'self'`, `Sec-Fetch-Dest` refusal [PR-1 base-uri, PR-4 framing] |
| `web/web.go:66-130` | serves index for SPA routes; adds edition `<meta>` | rewrite the one `<base>`; `Cache-Control: no-store` on index documents [PR-1] |
| `internal/server/web_ui_handler.go` | wraps the handler with startup config | reads live config [PR-1] |
| `internal/server/oauth_login_http.go:286` | `origin+"/ui/authorize?request="` | site-relative `P/ui/authorize…` [PR-1] |
| `internal/server/oauth_login_http.go:133-143` `oauthErrorPage` | CSP without `frame-ancestors` | add `frame-ancestors 'none'` + `DENY` [PR-4] |
| `internal/server/remote_oauth_http.go:399-405,443,521-522` | remote cookies `Path=/`, `DENY` | unchanged (remote route, out of scope) |
| `internal/server/host_validation.go` | Host/Origin checks on `/mcp*` | unchanged |
| `internal/httpapi/swagger.go:31,134` | HTML `url: "/swagger/doc.json"`, no framing header | relative `doc.json`; `buildServerURL` (108-116) adds the prefix to OpenAPI `servers`; `'none'` + `DENY` [PR-1 / PR-4] |
| `internal/httpapi/server.go:1927-2000` `buildWebUIURL` | `web_ui_url` from listen address + `/ui/` | unchanged by design (FR-019) |
| `internal/httpapi/credential_delivery.go:27-77` | links from `mcpEndpointURL()` + `/ui` | unchanged (local listener); server edition links from `public_url` already include the operator's path [PR-1 check] |
| `internal/httpapi/session_principal.go:105` | `/events`, `/api/v1` path tests | run after the alias strip, so unchanged; test it [PR-1] |
| `internal/config/trusted_proxies.go` | `ForwardedHeaders` trust | unchanged and not read by this feature (the ingress listener has its own `allowed_peers`) |
| `internal/config/config.go`, `loader.go` env block, `config_hotreload.go:458` | — | three fields, validation tiers, env, `DetectConfigChanges` (`web_ui_ingress` → `RequiresRestart`) [PR-2, PR-2i, PR-4] |
| `internal/server/server.go:4145-4185` | one TCP listener + optional Unix socket / named pipe in one `http.Server` | unchanged; a second, optional `http.Server` for the ingress listener with its own mux (`/ui/`, `/api/v1/`, `/events` only), no choke point, closed with the main server [PR-2i] |
| `internal/server/remote_ingress.go`, `internal/remoteingress/classify.go` | Spec 145 choke point and FR-005 classifier | unchanged; a golden test proves main-listener classification is the same with the ingress listener on [PR-2i] |
| `internal/server/listener_unix.go:33-64` | tray socket, `0600`, UID check | its stale-socket cleanup removes the path after a failed connect without checking the entry type, so it is NOT reused for the ingress socket: a new helper checks every path component, unlinks only a stale socket owned by the core's user, sets `0600`/`0660` + group and checks peer UID/GID, under a different connection source [PR-2i] |
| `internal/httpapi/remote_oauth.go:96` and `oauth_login.go:42` | Spec 145 admin routes `/api/v1/oauth/remote/*` (local-only) | excluded from the ingress router with `/api/v1/oauth/authorizations/*` [PR-2i] |
| `internal/httpapi/server.go:611-697` `apiKeyAuthMiddleware` (tray branch :617-628) | `ConnectionSourceTray` → admin without key | add `ConnectionSourceIngress`, treated exactly like TCP (key required); a test proves an ingress socket request without a key is 401 [PR-2i] |
| `internal/httpapi/server.go:991-1033` CORS by Origin | Origin checks for REST | verify that same-origin calls through a proxy to the ingress listener (Origin = proxy's public origin) pass as they do through a proxy to the main listener today; no change expected [PR-2i check] |
| `internal/server/host_validation.go:38-47` | `trusted_hosts` only on `/mcp*`, only on loopback local address | unchanged; `/mcp*` is not served on the ingress listener [PR-2i] |
| `internal/oauth/logging.go:1157-1230` | redacts `/ui/…apikey=` | also under any prefix (FR-015a) [PR-1] |
| `internal/management/diagnostics.go` | — | `web_ui_exposure` check [PR-6] |
| `internal/runtime/activity_service.go:1334` | `config_change` rows | new fields included [PR-6] |

## Server edition (`internal/serveredition/`)

| Where | Today | Change |
|---|---|---|
| `auth/session_store.go:113-124` | session cookie `Path=/` | `Path=P/` when a prefix applies; set/clear symmetric [PR-3s] |
| `auth/oauth_handler.go:188,923-940` | `defaultLoginRedirect="/ui/"`; `sanitizeLoginRedirect` | default stays `/ui/` (wrapper adds `P`); accept only unprefixed, normal-form `/ui/…` (FR-011a) [PR-3s] |
| `auth/oauth_handler.go:268-272,964` | callback from `public_url` + `/api/v1/auth/callback` | `<public origin> + web_ui_base_path + callbackPath` (public origin = `public_url` or the trusted forwarded scheme+host), for login (any provider) and credential connect; doctor error for an open ingress listener without static base when any login provider or credential connect is configured [PR-3s, PR-2i] |
| `config/server_edition_config.go:246` `ValidatePublicURL` | rejects any path | unchanged (public_url stays origin-only) |
| `auth/login_pages.go:42` | `<a href="/api/v1/auth/login">` | `P/api/v1/auth/login` (escaped) [PR-3s] |
| `api/credential_handlers.go:33,308-341` | `/ui/?…` landing redirects; provider callback URL | landing unchanged (wrapper adds `P`); provider callback built per FR-014a with the static base [PR-3s] |

## CLI (`cmd/mcpproxy`)

`api_key_banner.go:42`, `status_cmd.go:526-541` build `http://<listen>/ui/…`; `activity_cmd.go`, `credential_cmd.go`, `internal/cliclient` append `/api/v1/…` to a local base URL. All talk to the direct listener: unchanged (FR-019). `status` shows the effective base path and framing state as extra lines [PR-6].

## Trays

- macOS: `State/WebUILink.swift:10-22`, `MCPProxyApp.swift:2191-2215` build `<base>/ui…`; `CoreProcessManager.swift:1583-1591` keeps only scheme/host/port from `web_ui_url`. Loopback, unchanged (FR-019).
- Go tray: `cmd/mcpproxy-tray/internal/api/client.go:889-960` appends routes to `web_ui_url`. Unchanged.

## Docs that state the UI lives at `/ui`

`docs/getting-started/installation.md`, `docs/web-ui/dashboard.md`, `docs/cli/status-command.md`, `docs/setup.md`, `docs/web-ui/activity-log.md`, `docs/web-ui/server-detail.md`, `docs/features/settings-page.md`, `docs/features/skills.md`, `docs/features/mcp-credential-lifecycle.md`, `docs/features/client-oauth-login.md`, `docs/features/remote-oauth.md`, `docs/features/oauth-authentication.md`, `docs/operations/reverse-proxy.md`, `docs/development/server-edition-multiuser-auth.md`, `docs/development/web-ui-verification.md`. Only `reverse-proxy.md`, `configuration.md`, `web-ui/dashboard.md`, `client-oauth-login.md` and the multi-user auth doc need edits; the rest describe the direct listener and stay true.
