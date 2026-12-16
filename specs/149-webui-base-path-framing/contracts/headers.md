# Contract: response headers and redirects (Spec 149)

## UI documents (index for `/ui/` and every extensionless SPA route, incl. the stale-asset fallback)

| Setting | `Content-Security-Policy` | `X-Frame-Options` | `Cache-Control` |
|---|---|---|---|
| default | `frame-ancestors 'none'; base-uri 'self'` | `DENY` | `no-store` |
| `web_ui_frame_ancestors: ["'self'", "https://dash.example"]` | `frame-ancestors 'self' https://dash.example; base-uri 'self'` | absent | `no-store` |
| consent route (`/ui/authorize`, case-insensitive, cleaned path), any setting | `frame-ancestors 'none'; base-uri 'self'` | `DENY` | `no-store` |

Hashed assets (`/ui/assets/*`): framing headers as today; caching unchanged.

Body: the index contains exactly one `<base href="…">`, value `html.EscapeString(prefix + "/ui/")`. On the ingress listener it also carries `<meta name="mcpproxy-listener" content="ingress">` (fixed value).

The same header policy applies on both listeners. `X-Forwarded-Prefix` is read only on the ingress listener; `X-Ingress-Path` is never read.

## Always `'none'` / `DENY`, whatever the setting

- Spec 132 authorize endpoint responses including `oauthErrorPage` (today: CSP without `frame-ancestors` — add it).
- Spec 145 remote sign-in pages (`remote_oauth_http.go`, already `'none'`; unchanged).
- `/swagger/` HTML.
- Every response to a remote-classified request.

## Refusals

| Condition | Status | Body |
|---|---|---|
| ingress listener, static base unset, `X-Forwarded-Prefix` invalid, empty, `/`, repeated or a comma list | 400 | `invalid forwarded prefix` (fixed text) |
| ingress listener, route outside `/ui/`, `/api/v1/`, `/events` (incl. `/mcp*`, `/.well-known/*`, `/oauth/*`, `/swagger/`, `/ui/authorize`, `/api/v1/oauth/authorizations/*`, `/api/v1/oauth/remote/*`) | 404 |
| server edition, ingress listener, login or credential connect with `public_url` unset | 409 | fixed text naming `public_url` | standard not-found |
| ingress listener, peer not in `allowed_peers`, wrong socket credentials, or loopback match while remote mode is on | — | connection closed before any HTTP is read |
| consent route requested with `Sec-Fetch-Dest: iframe` | 403 | `this page cannot be shown in a frame` |
| `web_ui_base_path` on disk invalid, request for `/ui/*` or under the alias | 503 | `web_ui_base_path is invalid; see mcpproxy doctor` |

## Redirects (to the core's own pages: site-relative; `P` = effective prefix, may be empty)

Handlers emit the unprefixed path; the prefix middleware's response wrapper prepends `P` to any `Location` starting with exactly one `/`, and adds `Cache-Control: no-store` when `P` came from the header. Absolute redirects to external parties (IdP, provider, Spec 132 client `redirect_uri`) are unchanged.

| From | Location |
|---|---|
| `/` (and `P/` under the alias) | `P/ui/` |
| prefix-less UI deep link (`uiRedirectTarget`) | `P/ui/<escaped path>[?query]` |
| Spec 132 authorize → consent | `P/ui/authorize?request=<id>` (today: `<origin>/ui/authorize…`) |
| server edition post-login default, credential connect | `P/ui/` |
| mux trailing-slash redirect (e.g. `/swagger`) | `P/swagger/` |
| server edition `redirect_uri` | sent unprefixed; accepted only if it starts with `/ui/`, is in normal form (no dot segments, no `%2e`/`%2f`/`%5c`) and passes the existing rules; then `P` is prepended |

## UI session (personal edition, only under a prefix)

| Request | Answer |
|---|---|
| `POST /api/v1/ui-session` with the global API key in `X-API-Key` and an `Origin` | `204`, `Cache-Control: no-store`, `Set-Cookie: mcpproxy_ui_session=<random>; Path=P/; Max-Age=2592000; HttpOnly; SameSite=Strict` (plus `Secure` when the `Origin` is `https`) |
| same, wrong or missing key, also when only a UI session cookie is sent | `401` |
| same, agent token, client credential, `?apikey=` or `Authorization`; or `Origin` missing or `null` | `403` |
| same, no prefix in effect, remote-classified, or server edition | `404` |
| `DELETE /api/v1/ui-session` with the cookie | `204`, session revoked, cookie cleared with the same `Path` |
| any request authenticated by the cookie whose `Sec-Fetch-Site` is present and not `same-origin` (`none` is also accepted on `GET`/`HEAD`; a missing header is accepted) | `403` |
| any non-`GET`/`HEAD` request authenticated by the cookie with a different or missing `Origin`, or without `X-MCPProxy-UI: 1` | `403` |
| creating or regenerating an agent token, creating or rotating a client credential, or changing `api_key` through a configuration write, authenticated by the cookie | `403`, code `api_key_required` |
| expired, revoked or unknown session, or another prefix | `401` |

`Access-Control-Allow-Credentials` is never sent.

## Cookies (server edition)

Session cookie: `Path=P/` when `P` non-empty (static base, or a header prefix on the ingress listener), else `Path=/`; clearing uses the path recorded on the session. A session whose recorded path differs from the one the request requires is revoked and cleared. Other attributes unchanged.

Provider callbacks (login with any provider, credential connect): `<public origin> + web_ui_base_path + <callback path>`, public origin = `public_url` or the trusted forwarded scheme+host; static base only, never a header prefix.
