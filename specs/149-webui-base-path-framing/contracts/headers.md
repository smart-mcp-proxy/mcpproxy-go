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

## Redirects (all site-relative; `P` = effective prefix, may be empty)

| From | Location |
|---|---|
| `/` (and `P/` under the alias) | `P/ui/` |
| prefix-less UI deep link (`uiRedirectTarget`) | `P/ui/<escaped path>[?query]` |
| Spec 132 authorize → consent | `P/ui/authorize?request=<id>` (today: `<origin>/ui/authorize…`) |
| server edition post-login default, credential connect | `P/ui/` |
| server edition `redirect_uri` | accepted only if it starts with `P/ui/` and passes the existing single-leading-slash rule |

## Cookies (server edition)

Session cookie: `Path=P/` when `P` non-empty, else `Path=/`; clearing uses the same path as setting. Other attributes unchanged.
