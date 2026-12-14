# Contract: response headers and redirects (Spec 149)

## UI documents (index for `/ui/` and every extensionless SPA route, incl. the stale-asset fallback)

| Setting | `Content-Security-Policy` | `X-Frame-Options` | `Cache-Control` |
|---|---|---|---|
| default | `frame-ancestors 'none'; base-uri 'self'` | `DENY` | `no-store` |
| `web_ui_frame_ancestors: ["'self'", "https://dash.example"]` | `frame-ancestors 'self' https://dash.example; base-uri 'self'` | absent | `no-store` |
| consent route (`/ui/authorize`, case-insensitive, cleaned path), any setting | `frame-ancestors 'none'; base-uri 'self'` | `DENY` | `no-store` |

Hashed assets (`/ui/assets/*`): framing headers as today; caching unchanged.

Body: the index contains exactly one `<base href="…">`, value `html.EscapeString(prefix + "/ui/")`.

## Always `'none'` / `DENY`, whatever the setting

- Spec 132 authorize endpoint responses including `oauthErrorPage` (today: CSP without `frame-ancestors` — add it).
- Spec 145 remote sign-in pages (`remote_oauth_http.go`, already `'none'`; unchanged).
- `/swagger/` HTML.
- Every response to a remote-classified request.

## Refusals

| Condition | Status | Body |
|---|---|---|
| trusted peer, header trust on, prefix header invalid, repeated, comma list, or both headers differ | 400 | `invalid forwarded prefix` (fixed text) |
| consent route requested with `Sec-Fetch-Dest: iframe` | 403 | `this page cannot be shown in a frame` |
| `web_ui_base_path` on disk invalid, request for `/ui/*` or under the alias | 503 | `web_ui_base_path is invalid; see mcpproxy doctor` |

## Redirects (to the core's own pages: site-relative; `P` = effective prefix, may be empty)

Handlers emit the unprefixed path; the prefix middleware's response wrapper prepends `P` to any `Location` starting with exactly one `/`. Absolute redirects to external parties (IdP, provider, Spec 132 client `redirect_uri`) are unchanged.

| From | Location |
|---|---|
| `/` (and `P/` under the alias) | `P/ui/` |
| prefix-less UI deep link (`uiRedirectTarget`) | `P/ui/<escaped path>[?query]` |
| Spec 132 authorize → consent | `P/ui/authorize?request=<id>` (today: `<origin>/ui/authorize…`) |
| server edition post-login default, credential connect | `P/ui/` |
| mux trailing-slash redirect (e.g. `/swagger`) | `P/swagger/` |
| server edition `redirect_uri` | sent unprefixed; accepted only if it starts with `/ui/`, is in normal form (no dot segments, no `%2e`/`%2f`/`%5c`) and passes the existing rules; then `P` is prepended |

## Cookies (server edition)

Session cookie: `Path=P/` when `P` non-empty, else `Path=/`; clearing uses the path recorded on the session. A session whose recorded path differs from the one the request requires is revoked and cleared. Other attributes unchanged.

Provider callbacks (login with any provider, credential connect): `<public origin> + web_ui_base_path + <callback path>`, public origin = `public_url` or the trusted forwarded scheme+host; static base only, never a header prefix.
