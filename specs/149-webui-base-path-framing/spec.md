# Feature Specification: Web UI base path and opt-in framing

**Feature Branch**: `149-webui-base-path-framing`
**Created**: 2026-12-14
**Status**: Draft (spec only — no implementation in this PR)
**Input**: GitHub issue #2254 — serve the Web UI under a path prefix (`X-Forwarded-Prefix` or a `base_path` setting) and allow framing, for deployments behind Home Assistant ingress or another reverse proxy that mounts MCPProxy at `https://host/some/prefix/`.

## Open questions (for the maintainer)

These are left open on purpose. Everything else in this spec is decided; the requirements that depend on an answer say so.

**OQ-1 — Where does the personal edition keep the API key when a base path is in effect?**
Today the UI stores it in `localStorage` (`mcpproxy-api-key`). Under a prefix on a shared origin — Home Assistant serves every app's ingress panel from the HA origin — every other app on that origin can read `localStorage`. FR-016 already forbids `localStorage` under a base path; the question is what replaces it. The reporter (felipecrs) has said that re-entering the key is acceptable to him.

| Option | What it means | Protects against | Does not protect against | Cost |
|--------|---------------|------------------|--------------------------|------|
| A. Memory only | Key lives in a JS variable; a reload asks for it again (or takes it once from `?apikey=` and strips it, as today). | Another app reading the key at rest from storage; the key surviving the tab. | Same-origin script running while the tab is open: it can reach into a same-origin frame or window (`contentWindow`) and read the variable or call `fetch` through it. | Paste the key on every reload; no server change. |
| B. HttpOnly session cookie | The UI trades the key once (`POST` with the key) for an HttpOnly, `SameSite=Strict`, `Path=<prefix>/` cookie; the REST API and `/events` accept the cookie in addition to `X-API-Key`. | Script reading the key value at all (HttpOnly); the key in SSE URLs (`/events?apikey=`). | Same-origin script making authenticated requests while the cookie exists (it is sent automatically) — this is CSRF-shaped, so cookie auth needs an `Origin` check plus a required custom header on every state-changing call. | A new cookie credential and CSRF defence in the personal edition's REST layer: the largest change and a new attack surface. |
| C. `sessionStorage` | Like today, but per tab. | The key outliving the tab. | Everything a shared origin can do: same-origin frames in the same tab share `sessionStorage`. | Smallest change; weakest protection. |

Recommendation for discussion: A for the first slice (no new credential type, honest about the limit), with B as a follow-up if operators find re-entering the key unusable. None of the three makes a shared origin safe against a hostile app on that origin; the docs must say so (FR-018).

**OQ-2 — resolved (2026-12-14): `X-Ingress-Path` is not read.** Home Assistant deprecates it (removal planned for 2027.12) and sends `X-Forwarded-Prefix` with the same value from 2026.12; the reporter asked for it not to be read. Only `X-Forwarded-Prefix` is honoured, and only on the ingress listener (FR-006).

**OQ-3 — Should framing be offered in the personal edition at all, or only in the server edition?**
The personal edition is a desktop app whose UI is normally opened by the tray on loopback; framing it is unusual. This spec offers `web_ui_frame_ancestors` in both editions (same rules). The alternative is server edition only, which removes the personal-edition clickjacking surface entirely. The reporter runs MCPProxy as a Home Assistant app, needs framing for the HA panel, and says `'self'` is enough for him.

**OQ-4 — Should the in-frame read-mostly rule (FR-024) apply only when the framing page is on another origin?**
The reporter asked that a same-origin frame (the HA panel, `'self'`) behave like a top-level tab. The risk: on a shared origin, `'self'` is not one party. Every other Home Assistant app panel is served from the same HA origin, so any of them can also frame the UI as `'self'`, overlay it and drive clicks — the clickjacking FR-024 exists to blunt. A same-origin page can also script a same-origin frame directly, which no frame rule stops (FR-018). Options: (a) keep the rule for every frame (this spec as written); (b) exempt same-origin frames, accepting that any app on the origin can drive one-click approvals by overlay; (c) exempt same-origin frames only when the page was served through the ingress listener without a shared-origin warning, which is not knowable server-side, so in practice (c) collapses to (b). The spec keeps (a) until this is answered.

## Clarifications

### Session 2026-12-14 (decisions made while writing, recorded for review)

- Q: Is the prefix stripped by the proxy, or forwarded? → A: Both work. A static `web_ui_base_path` is also accepted as a path alias (requests to `<base>/ui/...`, `<base>/api/v1/...`, `<base>/events` are answered as if the prefix were absent), so a proxy that strips the prefix (HA ingress, Traefik `StripPrefix`, nginx `proxy_pass .../;`) and one that does not both work, and the tray's direct loopback links keep working unchanged. A header-derived prefix is only ever "the proxy stripped it": it changes generated URLs, never routing.
- Q: `<base href>` or relative URLs? → A: One server-injected, escaped `<base href="<prefix>/ui/">` in the index document plus a relatively built bundle. Relative URLs alone break on deep links (`/ui/servers/foo` would resolve `./assets/x.js` to `/ui/servers/assets/x.js`); a `<base>` element makes every relative URL resolve from the UI root whatever the route, and the router and API client derive the prefix from `document.baseURI` so there is one source of truth. See research.md R1.
- Q: Hot reload or restart? → A: `web_ui_base_path` and `web_ui_frame_ancestors` are read per request and are hot-reloadable; open tabs keep their old prefix until reloaded. The ingress listener block (`web_ui_ingress`) opens or closes a socket, so a change needs a restart, like `listen` (FR-037).
- Q: Which prefix wins when both a static value and a header are present? → A: The static value. The header is then ignored (debug log only).
- Q (maintainer, 2026-12-14): Where is a proxy-supplied prefix trusted? → A: Only on a separate, opt-in ingress listener (option O3 of [research-ingress-vs-remote.md](research-ingress-vs-remote.md)). A request that reaches the main listener through a proxy carrying `X-Forwarded-Prefix` is classed remote by the Spec 145 classifier while remote mode is on, and telling an ingress from a tunnel on one listener by headers is not possible. The listener that accepted the connection, plus an exact peer allow-list or socket permissions, carries the trust instead. The main listener never reads the header, and `trusted_proxies` is not involved (FR-006, FR-030..FR-039).

### Relation to Spec 145 (remote access)

- The main listener, the Spec 145 choke point and the FR-005 classifier are unchanged. Remote (tunnel) traffic stays on the one main listener.
- Spec 145 OQ-1 decided against a second listener **for remote traffic**: the tunnel connects to `localhost`, so the operator configures only the public origin. The ingress listener is not that: it is never a tunnel target, it does not serve `/mcp` or any Spec 145 remote OAuth route, and the classifier is not applied to it. It adds a trusted-proxy role beside the main listener; it does not move remote traffic. Pointing a tunnel at it is a misconfiguration that the peer allow-list refuses unless the operator lists the tunnel's own address (residual risk, FR-039).

## User Scenarios & Testing *(mandatory)*

### User Story 1 — Operator serves the UI behind a proxy that strips a prefix (Priority: P1)

An operator runs MCPProxy (either edition) behind a reverse proxy that publishes it at `https://home.example/mcpproxy/` and strips `/mcpproxy` before forwarding. They set `web_ui_base_path: "/mcpproxy"` and open `https://home.example/mcpproxy/ui/`. The page loads, every asset, API call, `/events` stream, in-app link, deep link and redirect stays under `/mcpproxy`, and a reload on a deep link works.

**Why this priority**: This is the core of the issue; without it no proxied deployment works.

**Independent Test**: Run the core with `web_ui_base_path` set behind a stripping proxy (a small test reverse proxy in the e2e harness), load the UI and a deep link, and check that no request leaves the prefix.

**Acceptance Scenarios**:

1. **Given** `web_ui_base_path: "/mcpproxy"` and a stripping proxy, **When** the browser loads `/mcpproxy/ui/servers/github`, **Then** the index is served with `<base href="/mcpproxy/ui/">`, all assets load from `/mcpproxy/ui/assets/...`, the API is called at `/mcpproxy/api/v1/...` and the SSE stream at `/mcpproxy/events`.
2. **Given** the same setup, **When** the browser requests `/mcpproxy/` (the proxy forwards `/`), **Then** the redirect target is the site-relative `/mcpproxy/ui/`.
3. **Given** the same setting and a proxy that does NOT strip the prefix, **When** the browser loads `/mcpproxy/ui/`, **Then** the page works the same way (the static value is also a path alias).
4. **Given** the same setting, **When** the tray opens `http://127.0.0.1:8080/ui/` directly, **Then** the UI still works (links stay under the alias, which loopback also answers).

This story uses the main listener. With Spec 145 remote mode on, a proxy in front of the main listener is classed remote and refused, as today; such a deployment uses the ingress listener (US2) instead.

---

### User Story 2 — Home Assistant app serves the UI through a dedicated ingress listener (Priority: P1)

A Home Assistant app runs MCPProxy behind HA ingress. The ingress path (`/api/hassio_ingress/<token>`) is supplied per request by HA in `X-Forwarded-Prefix`; Supervisor connects from `172.30.32.2`. The app enables the ingress listener — `web_ui_ingress: {"listen": "<app address>:8099", "allowed_peers": ["172.30.32.2"]}` — sets `web_ui_frame_ancestors: ["'self'"]` so the HA panel may frame it (US3), and sets `ingress_port: 8099` in its HA app config. In the personal edition this waits on OQ-1 (PR-3); in the server edition a login provider additionally needs a static base path and `public_url` (FR-014a). Its tunnel (if any) keeps pointing at the main listener, where remote mode works as in Spec 145. The UI loads inside the HA panel, and remote mode can stay on.

**Why this priority**: The reporter's deployment. Without it an HA app must either learn its own ingress token or give up remote mode.

**Independent Test**: Start the core with remote mode on and the ingress listener on a test address; from a listed peer send `/ui/` with `X-Forwarded-Prefix` and check the `<base href>`; from an unlisted peer check the connection is closed; check that `/mcp` and the remote OAuth routes are 404 on the ingress listener and that the main listener's classification is unchanged.

**Acceptance Scenarios**:

1. **Given** the ingress listener with `allowed_peers: ["172.30.32.2"]`, **When** a request from `172.30.32.2` carries `X-Forwarded-Prefix: /api/hassio_ingress/abc`, **Then** the index carries `<base href="/api/hassio_ingress/abc/ui/">` and `Cache-Control: no-store`.
2. **Given** the same listener, **When** a connection comes from any other address, **Then** it is closed before any HTTP is read.
3. **Given** the same listener, **When** a listed peer requests `/api/v1/servers` without an API key, **Then** the answer is `401`, exactly as on the main listener.
4. **Given** the same listener, **When** a listed peer requests `/mcp`, `/mcp/oauth/...`, `/.well-known/oauth-authorization-server`, `/swagger/` or `/debug/pprof/`, **Then** the answer is `404`.
5. **Given** the same listener, **When** the header value is `//evil.example`, `/a/../b`, `https://x`, `/a\b` or longer than the limit, **Then** the request is answered `400` with a fixed message and nothing derived from the value is reflected.
6. **Given** the main listener (any mode), **When** a request carries `X-Forwarded-Prefix`, **Then** the header is ignored for URL generation (and, with remote mode on, the request is classed remote as today).
7. **Given** `web_ui_ingress` with an empty `allowed_peers`, a wildcard, a CIDR wider than one address, a wildcard bind, or (with remote mode on) a loopback bind or loopback entry, **When** the core starts, **Then** the ingress listener does not open, the core and main listener start normally, and doctor reports an error naming the rule.

---

### User Story 3 — Operator embeds the UI in a dashboard (Priority: P2)

An operator wants the UI inside a Home Assistant panel (same origin as the ingress URL) or a dashboard at `https://dash.example`. They set `web_ui_frame_ancestors: ["'self'"]` or `["https://dash.example"]`. The UI renders inside the frame; risky actions ask to open a new tab.

**Why this priority**: Requested, but useful only once US1/US2 work, and it relaxes a deliberate protection.

**Independent Test**: Header test on UI documents for each setting; Playwright loads the UI inside an iframe from an allowed and a disallowed origin.

**Acceptance Scenarios**:

1. **Given** no setting, **When** any UI document is served, **Then** it carries `Content-Security-Policy: frame-ancestors 'none'; base-uri 'self'` and `X-Frame-Options: DENY` (today's behaviour plus `base-uri`).
2. **Given** `web_ui_frame_ancestors: ["'self'", "https://dash.example"]`, **When** a UI document is served, **Then** it carries `frame-ancestors 'self' https://dash.example` and no `X-Frame-Options` header.
3. **Given** framing allowed, **When** the consent page (`/ui/authorize`) is loaded directly, or reached by in-app navigation inside a frame, **Then** the server sends `frame-ancestors 'none'` for the direct load and the UI refuses to render the consent view inside a frame, offering "open in a new tab".
4. **Given** framing allowed, **When** the user inside a frame clicks Approve on a quarantined tool, creates an agent token, or switches remote access, **Then** the UI does not perform it and offers to open the same page in a new tab (subject to OQ-4).
5. **Given** framing allowed in the server edition, **When** the frame is cross-site, **Then** the session cookie (`SameSite=Lax`) is not sent and the framed UI shows the login prompt.

---

### User Story 4 — Operator sees that the protections were relaxed (Priority: P3)

`mcpproxy doctor` (CLI, REST diagnostics, Web UI) reports when a base path, the ingress listener or framing is in effect, and the activity log records when any of these settings is turned on or changed.

**Independent Test**: Change the settings via config file reload and via REST, check the doctor output and the `config_change` activity row.

**Acceptance Scenarios**:

1. **Given** `web_ui_frame_ancestors` non-empty, **When** doctor runs, **Then** it reports a warning naming the allowed origins and the actions that are gated in a frame.
2. **Given** a static base path or the ingress listener in effect, **When** doctor runs in the personal edition, **Then** it reports a warning about shared-origin storage (FR-018).
3. **Given** the ingress listener open, **When** doctor runs, **Then** it reports a warning naming the bind address or socket path and the allowed peers, and that no tunnel may point at it.
4. **Given** any of the three settings changes, **When** the change is applied or saved (reload or REST), **Then** one `config_change` activity row records the field, old and new values, and the actor.

### Edge Cases

- Static value and a valid prefix header both present (ingress listener) → static wins; header ignored (FR-008).
- Repeated prefix header (two `X-Forwarded-Prefix` fields, or a comma list) on the ingress listener → `400`; proxies send one value.
- Config value `""` → no prefix (feature off). Config value `"/"` or a trailing slash (`/mcpproxy/`) → validation error, not trimmed (reject-not-sanitise). A prefix header that is present but empty or `/` → `400` (FR-007).
- Percent-encoded input (`/%2e%2e/`, `%2F`, `%5C`) → rejected: the character set excludes `%` (FR-003).
- Request under the alias for a non-UI path (`/mcpproxy/debug/pprof/`) on the main listener → served exactly as the unprefixed path would be (same auth); the alias adds no route and removes no check. On the ingress listener the same path is `404` (FR-031).
- Remote mode on (Spec 145) and a proxy in front of the MAIN listener: the proxy peer is non-loopback and sends forwarding headers, so the choke point classifies it remote and the UI is refused, as today; a prefix does not change that (FR-013). Remote mode and an ingress-mounted UI work together only when ingress uses the ingress listener (FR-030).
- Remote mode switched on at runtime while the ingress listener is loopback-bound or lists a loopback peer → new connections that match the loopback rule are closed before any HTTP is read until remote mode is off and reset (FR-035); doctor reports an error.
- A tunnel pointed at the ingress listener → refused unless the tunnel's own address is listed (operator error, FR-039); even then it gets no `/mcp` and every REST call keeps the main listener's credential rules (FR-032, FR-039).
- Home Assistant before 2026.12 forwards a client-supplied `X-Forwarded-Prefix` unchanged. A client can then only choose the prefix of its own, uncached response (validated, site-relative, `no-store`; the FR-011 wrapper also sets `Cache-Control: no-store` on any redirect whose `Location` it prefixed from the header, including the mux's 301s); docs say to run HA 2026.12 or later.
- Third-party storage partitioning: a cross-site frame gets an empty, partitioned storage; the personal-edition framed UI asks for the key.
- Old tab after a base path change: its API calls go to the old prefix; with a stripping proxy they still reach the core; the next reload picks up the new value.
- The index of a stale hashed asset fallback (missing asset served the index) still gets the injected `<base>` and `no-store`.
- Invalid static value on disk → core still starts, MCP keeps working, the UI answers `503` with a fixed message and doctor reports the error (FR-004).

## Requirements *(mandatory)*

### Functional Requirements

**Prefix — configuration and validation**

- **FR-001**: A new top-level setting `web_ui_base_path` (string, default empty = off) MUST name the public path prefix under which the UI, REST API, `/events` and `/swagger` are published. A proxy-supplied prefix is accepted only on the ingress listener (FR-006, FR-030); there is no separate flag for it, and `trusted_proxies` plays no part in it. Both settings (`web_ui_base_path`, `web_ui_ingress`) exist in both editions.
- **FR-002**: `web_ui_base_path` MUST be hot-reloadable: read per request, listed in the hot-reload change detection, and applied without a restart. A tab already open keeps the prefix it loaded with until it reloads. (`web_ui_ingress` is restart-gated, FR-037.)
- **FR-003**: A prefix value — from config or from a header — MUST be accepted only if it is a strictly valid prefix, and MUST otherwise be rejected, never cleaned up: it starts with exactly one `/`; it does not end with `/`; it contains no `//`; no segment is `.` or `..`; it contains no `\`, `%`, `?`, `#`, `:`, whitespace or control characters; every character is in `[A-Za-z0-9._~/-]`; it is at most 256 bytes with at most 16 segments. `:` excluded means no scheme can appear; `%` excluded means no encoded form can smuggle `.`/`/`/`\`. The empty string means "no prefix" in config; a header that is present but empty, or equal to `/`, is invalid (FR-007).
- **FR-003a**: In addition, a STATIC `web_ui_base_path` MUST NOT overlap a path family the core actually serves, so the alias can never shadow a route. The families are a fixed, concrete list — `/api/v1`, `/events`, `/mcp`, `/swagger`, `/oauth`, `/.well-known`, `/debug/pprof`, `/ui`, `/v1/tool_code`, `/v1/tool-code`, the health and metrics paths, and every entry of `uiRoutePrefixes` (such as `/servers`) — not the mux's catch-all patterns (`/`, `/api/`), which answer 404 for anything outside the families. A base is refused when it equals, is an ancestor of, or is a descendant of any family (segment-boundary prefix either way, compared case-insensitively). Examples: `/api`, `/mcp`, `/servers`, `/API/v1` (ancestors or equal) and `/mcp/p/work`, `/ui/x`, `/oauth/callback/x` (descendants) refused; `/mcpproxy` and `/api/hassio_ingress/abc` accepted. A guard test enumerates the registered mux patterns and fails when one is neither a catch-all nor covered by the list, so a new route family cannot be forgotten. A HEADER prefix is never routed and is not subject to this rule (Home Assistant's `/api/hassio_ingress/<token>` must pass).
- **FR-004**: An invalid `web_ui_base_path` MUST be refused at write time (REST/PATCH config, CLI) with a message naming the rule broken. A well-typed but invalid value already on disk MUST NOT stop the core from starting: the UI and alias answer `503 Service Unavailable` with a fixed text naming the setting, every other route is unaffected, and doctor reports an error. A value of the wrong JSON type (e.g. a string where a list is expected) is a malformed config file and follows the loader's existing behaviour for any malformed field (refused at startup; a hot reload keeps the previous config and reports the error) — the spec does not change that.

**Prefix — where the value comes from**

- **FR-005**: With `web_ui_base_path` set and valid, requests whose path starts with `<base>/` at a segment boundary MUST be answered as if that prefix were absent (path alias), exactly once (no repeated stripping), for the whole local handler chain of the listener (main or ingress), with `URL.Path` and `URL.RawPath` stripped consistently. Requests without the prefix are answered unchanged. Generated URLs carry `<base>` in both cases (see FR-009a for direct loopback deep links).
- **FR-006**: On the ingress listener only (FR-030), when `web_ui_base_path` is empty, the request's `X-Forwarded-Prefix` MUST be used as the prefix for URLs generated in that response. It MUST NOT change routing: a header-derived prefix assumes the proxy stripped it. The main listener (TCP, tray socket or pipe) MUST ignore `X-Forwarded-Prefix` entirely for URL generation, whatever the peer, `trusted_proxies` or remote mode. `X-Ingress-Path` is never read on any listener.
- **FR-007**: An ingress-listener request carrying an invalid prefix header, more than one field of the header, or a comma-separated value MUST be answered `400` with a fixed message that does not echo the value; the log records the reason and the value's length only.
- **FR-008**: When `web_ui_base_path` is set, the prefix header is ignored on the ingress listener too.

**Prefix — what it may reach**

- **FR-009**: The prefix MUST reach the index document exactly once, as `<base href="<prefix>/ui/">` (`<base href="/ui/">` with no prefix), HTML-attribute-escaped by the server's HTML escaper (defence in depth on top of FR-003). The UI bundle MUST be built with relative asset URLs. The browser computes `prefix` as the `document.baseURI` path with the trailing `/ui/` removed — the empty string by default, never ending in `/` — and derives from it the router base (`<prefix>/ui/`), the API base (`<prefix>/api/v1`), the SSE URL (`<prefix>/events`) and the swagger link; there is no second injected prefix value. (The index may separately say which listener served it, FR-033.)
- **FR-009a**: Before the router starts, if the page's own path is under `/ui/` but the computed router base is `<prefix>/ui/` with a non-empty prefix (a direct loopback request such as the tray opening `http://127.0.0.1:8080/ui/servers/github` while a static base path is set), the UI MUST replace the location with the same route under `<prefix>/ui/` (`history.replaceState`, query and hash kept), which the alias (FR-005) answers on reload. Behind a stripping proxy the browser's path already starts with the prefix and nothing is replaced.
- **FR-010**: Every UI document MUST carry `base-uri 'self'` in its Content-Security-Policy, so an injected `<base>` element cannot point elsewhere.
- **FR-011**: Every redirect the core sends to one of its OWN pages (root → UI, prefix-less deep link → UI, Spec 132 authorize → consent page, server-edition post-login/logout/credential-connect landing, and the mux's automatic trailing-slash redirects such as `/swagger` → `/swagger/`) MUST reach the browser as a site-relative path (`/<...>`, never `//`, never a scheme or host taken from the request) carrying the effective prefix. One mechanism does this: handlers keep producing unprefixed site-relative `Location` values, and one response wrapper installed by the prefix middleware prepends the prefix to any `Location` that starts with exactly one `/`; handlers MUST NOT add the prefix themselves. Spec 132's authorize redirect, which today prefixes the request origin, becomes site-relative (`/ui/authorize?request=…`). Redirects to an EXTERNAL party are not site-relative by nature and are unchanged: the server-edition handoff to the configured IdP, the credential-connect handoff to a provider, and Spec 132's redirect back to the registered client `redirect_uri`. Server-rendered links (the login error page's "Try again" link) are built from the same prefix, escaped.
- **FR-011a**: Server-edition `redirect_uri` (post-login return target) is sent by the UI as the route path WITHOUT the prefix (`/ui/...`). `sanitizeLoginRedirect` MUST, in addition to its current rules, accept it only if it starts with `/ui/` and is already in normal form: no `.` or `..` segment, no `%2e`/`%2f`/`%5c` (any case), and `path.Clean` of its path part equals the path part. Anything else falls back to `/ui/`. The FR-011 wrapper then adds the prefix.
- **FR-012**: Every index document (UI root, every extensionless SPA route, the stale-asset fallback) MUST be sent with `Cache-Control: no-store`, because its content can depend on the request (header-derived prefix, listener). Hashed assets keep their current caching.
- **FR-013**: On the main listener, the Spec 145 remote choke point MUST stay the outermost handler and classify the request before any prefix handling; a static prefix MUST NOT change the local/remote decision, and the alias MUST NOT apply to the remote router. The FR-005 classifier, its header and peer rules, and Host/Origin validation (`trusted_hosts`) are unchanged. The ingress listener has its own handler chain (FR-031) and is never classified.
- **FR-014**: Server edition, cookies: when a prefix applies to a request, the session cookie MUST be set and cleared with `Path=<prefix>/` (so it is not sent to other apps on a shared origin); otherwise `Path=/` as today. HttpOnly, `SameSite=Lax` and the Secure policy are unchanged. Each session records the cookie path it was issued with. When the static `web_ui_base_path` changes (set, changed or removed, by reload or REST), every session whose recorded path differs from the new one MUST be revoked server-side at apply time and, because the value can also change on disk while the core is stopped, at startup (every persisted session whose recorded path differs from the current one is revoked before the listener opens; a session stored before this feature has no recorded path and counts as `Path=/`, the only path ever issued, so an upgrade with no prefix revokes nothing), so a stale cookie that a browser still sends — to MCPProxy or to a sibling app on the same origin — no longer authenticates, including after a rollback. In addition, a session presented on a request whose required cookie path differs from its recorded one (a header-derived prefix on the ingress listener, where the prefix is per request, or the same session used on both listeners) MUST be revoked and its cookie cleared with its recorded path; the user signs in again.
- **FR-014a**: Server edition, provider callbacks: `public_url` stays origin-only (its validator rejects a path today and this spec keeps that). Every callback URL the server edition hands to an external provider — the login callback (`/api/v1/auth/callback`, any login provider: OIDC, GitHub, …) and the credential-connect callback (`/api/v1/user/credentials/…/callback`) — MUST be built as `<public origin> + web_ui_base_path + <callback path>`, where `<public origin>` is `public_url` when set and otherwise the trusted forwarded scheme and host as today. The operator registers that URL at the provider. A header-derived prefix is never used for a provider callback (callbacks are registered in advance and cannot vary per request); in the server edition, an open ingress listener without a static base path while any login provider or credential connect is configured MUST be reported by doctor as an error (the provider would return outside the mount). The ingress listener never reads forwarded scheme or host (`trusted_proxies` is not used there), so a provider flow started on the ingress listener MUST use `public_url` as the public origin; with `public_url` unset, login and credential connect on the ingress listener answer `409` with a fixed message naming `public_url`, and doctor reports an error. The main listener keeps today's fallback.
- **FR-015a**: Log redaction that recognises `?apikey=` in UI addresses MUST also recognise it under any prefix, so a prefixed address never logs the key.
- **FR-015**: Swagger UI (`/swagger/`) MUST load its spec from a URL relative to its own page, so it works under the static prefix on the main listener.

**Prefix — personal-edition credential on a shared origin**

- **FR-016**: When a prefix is in effect for the page (`document.baseURI` path is not `/ui/`), the personal-edition UI MUST NOT write the API key to `localStorage`, and MUST remove an existing `mcpproxy-api-key` entry it finds there. What replaces it is OQ-1. The API key stays required behind any proxy and on every listener: a prefix grants no access and does not relax REST or `/events` authentication.
- **FR-017**: Without a prefix, today's behaviour (including `localStorage`) is unchanged.
- **FR-018**: Documentation and the doctor warning MUST state plainly that on a shared origin (Home Assistant and its apps) other apps on that origin can act as the signed-in user of the UI while it is open, whatever storage is chosen.

**Prefix — clients of the core that build UI addresses**

- **FR-019**: Links the core and its local clients build for a human on the same machine (tray "Open Web UI" and per-route links, `mcpproxy status` and the API-key banner, `web_ui_url` in status) MUST keep pointing at the direct main listener (`http://<listen>/ui/...`), which keeps working under FR-005 and FR-009a; `web_ui_url` therefore never carries the prefix and never names the ingress listener (the macOS tray already keeps only its scheme, host and port). Links meant for a remote human (server-edition links built from `public_url`) MUST include `web_ui_base_path`. The UI's own "copy MCP endpoint" snippets MUST be built as `<origin><prefix>/mcp` and labelled as the address through the proxy, except on a page served by the ingress listener (FR-033), where `/mcp` is not reachable through the proxy: there the UI shows no proxied MCP address and says that MCP clients connect to the main listener. Swagger's OpenAPI `servers` entry MUST include the effective prefix so "Try it out" calls `<prefix>/api/v1/...`.

**Ingress listener (trusted proxy role)**

- **FR-030**: A new top-level setting `web_ui_ingress` (object, default absent = off) MUST, when present, open one additional listener with the ingress role, in either of two forms (exactly one): `listen` — a TCP address whose host is a literal IP address — with `allowed_peers`, a list of exact peer IP addresses (at most 8, no duplicates; an IPv4-mapped IPv6 address is compared as its IPv4 form; a CIDR is accepted only as `/32` or `/128`); or `socket` — an absolute Unix socket path, created by the core with mode `0600` (or `0660` with `socket_group` set) and different from the tray socket. Every directory on the path, from `/` to the parent, MUST be owned by root or the core's user and not writable by group or others (a sticky world-writable directory such as `/tmp` is refused too), so no other user can replace a path component. An existing entry at the path is removed only if it is a socket owned by the core's user that refuses connections (stale); a regular file, directory, symlink or another user's socket at the path is never unlinked and the listener does not open. The tray socket's stale-socket cleanup is not reused as is. `allowed_peers` MUST NOT be set with `socket`. `trusted_proxies` is not read by this listener and does not feed it: that list is used for client-IP and forwarded scheme/host decisions elsewhere, and an HA Cloudflared app documents trusting its whole network range there, which would put a tunnel inside it.
- **FR-031**: The ingress listener MUST have its own `http.Server` and its own mux that registers only `/ui/` (and the root redirect to it), `/api/v1/` and `/events`. It MUST NOT serve `/mcp` or any path under it (including `/mcp/oauth` and Spec 132 client sign-in), any Spec 145 remote OAuth or metadata route (`/.well-known/*`, `/oauth/*`, the remote sign-in pages), `/swagger/`, `/debug/pprof/`, health or metrics paths, or `/v1/tool_code`. It MUST also refuse, with `404`, the Spec 132 consent decisions (`/api/v1/oauth/authorizations/*`) and the consent document (`/ui/authorize`), because Spec 132 binds consent to loopback, and every Spec 145 remote-access administration route under `/api/v1/oauth/remote/*` (approve and deny of remote sign-in requests, client bindings, reset), because Spec 145 keeps those local-only. The excluded `/api/v1` subtrees are a fixed list in the ingress router constructor, tested with valid admin credentials. The route set is a separate mux, not a filter on the main mux, so a routing mistake cannot expose a main-listener route; a guard test lists the ingress mux patterns and fails on any addition.
- **FR-032**: Every request on the ingress listener MUST be authenticated exactly as a TCP request on the main listener is: the API key (or an agent token, or in the server edition a session) is required on `/api/v1` and `/events` wherever the main listener requires it; the routes public on the main listener today stay public, decided by the same code as on the main listener (today: the UI's static files; in the server edition `/api/v1/auth/login`, `/api/v1/auth/callback`, `/api/v1/auth/session` and `/api/v1/auth/provider`), and nothing else is. No connection source on this listener grants access without a credential. In particular a connection on the ingress Unix socket MUST carry its own connection source (not the tray's `ConnectionSourceTray`), so it never receives the tray socket's admin-without-key context; the source is decided by which listener accepted the connection, not by the socket type.
- **FR-033**: The ingress listener MUST read `X-Forwarded-Prefix` per FR-006/FR-007/FR-008 and MUST tell the page it was served by the ingress listener (one fixed `<meta>` value in the index rewrite, beside the edition hint), so the UI can apply FR-019. It applies the static alias (FR-005), the `Location` wrapper (FR-011), the framing policy (FR-020..FR-026) and the server-edition cookie rules (FR-014) like the main listener.
- **FR-034**: A TCP connection on the ingress listener whose peer is not in `allowed_peers` MUST be closed before any HTTP is read (no response, a warn log with the peer address and a counter). A Unix socket connection whose peer credentials (UID, or GID with `socket_group`) do not match MUST be closed the same way.
- **FR-035**: Fail closed. The ingress listener MUST NOT open (the core and the main listener start normally; doctor reports an error naming the rule; a write through REST/CLI is refused with the same rule) when: `listen` and `socket` are both or neither set; `allowed_peers` is empty or missing with `listen`; an entry is not an IP literal, is a wildcard (`*`, `0.0.0.0`, `::`), or is a CIDR wider than one address; the `listen` host is a wildcard or empty (`0.0.0.0`, `::`, `:8099`) or a hostname; the `listen` port equals the main listener's; the socket path, parent directory or `socket_group` check fails; or the Unix socket form is used on Windows (not supported; use TCP). While Spec 145 remote mode is on, or was used and not reset (the same condition under which the main listener classifies), a loopback `listen` host or a loopback entry in `allowed_peers` is incompatible: at startup the listener does not open; a config write that introduces or changes `web_ui_ingress` into an incompatible state is refused; a write that turns remote mode on while an existing ingress block is loopback is NOT refused for that reason — it suspends the ingress path instead: when remote mode turns on, every open ingress connection covered by the loopback rule (including keep-alive connections and `/events` streams) is closed at once, and new matching connections are closed before any HTTP is read until remote mode is off and reset. Doctor reports the suspension as an error. A loopback TCP peer cannot be told from a local tunnel agent.
- **FR-036**: The ingress listener MUST NOT be advertised: it is not in `web_ui_url`, status links, tray links, MCP snippets or the Spec 145 public origin; doctor and `mcpproxy status` name it as the ingress listener.
- **FR-037**: `web_ui_ingress` MUST be restart-gated: a change through reload or REST is saved, reported with `requires_restart: true`, and written as a `config_change` row; it takes effect at the next start. (The remote-mode loopback rule of FR-035 is checked per connection and needs no restart.)
- **FR-038**: Doctor MUST report a warning while the ingress listener is open (bind address or socket path, allowed peers or socket owner/group, and "no tunnel may point at this listener"), and an error when it is configured but refused (FR-035) or when a saved change waits for a restart.
- **FR-039**: Residual risk, stated in the docs and the doctor text: an operator who lists a tunnel agent's own address in `allowed_peers`, or points a tunnel at the ingress socket from the core's own user, gives tunnel traffic the UI and REST API. It still gets no `/mcp`, and every REST and `/events` call keeps the main listener's credential requirements (FR-032): the API key, an agent token or a server-edition session wherever the main listener requires one; only the routes public there today (UI static files, server-edition `/api/v1/auth/login`, `/api/v1/auth/callback`, `/api/v1/auth/session` and `/api/v1/auth/provider`) are reachable without one.

**Framing**

- **FR-020**: Default unchanged: every UI document carries `frame-ancestors 'none'` and `X-Frame-Options: DENY`.
- **FR-021**: A new top-level, hot-reloadable setting `web_ui_frame_ancestors` (list of strings, default empty) MUST accept only `'self'` and exact origins of the form `https://host[:port]` (lower-case host, no path, no query, no fragment, no userinfo, no wildcard, no `http:`), at most 8 entries; anything else is refused at write time and, on disk, makes the setting count as empty (framing denied) with a doctor error. Default stays deny.
- **FR-022**: When the list is non-empty, UI documents MUST carry `frame-ancestors <list>` and MUST NOT carry `X-Frame-Options` (`ALLOW-FROM` is not supported by current browsers; `SAMEORIGIN` would contradict a cross-origin list).
- **FR-023**: Whatever the setting, these MUST keep `frame-ancestors 'none'` and `X-Frame-Options: DENY`: the Spec 132 consent document (`/ui/authorize` and any route alias of it), every response of the Spec 132 authorize endpoint (including its HTML error page, which today has no `frame-ancestors`), the Spec 145 remote sign-in pages (`internal/server/remote_oauth_http.go`), Swagger UI, and every response to a remote-classified request. A UI document request carrying `Sec-Fetch-Dest: iframe` for the consent route MUST be refused.
- **FR-024**: Inside a frame (`window.top !== window.self`, or the check throws), the UI is read-mostly, enforced at ONE choke point — the single transport function through which every REST call of the UI passes (today `request`, `requestRaw` and several direct `fetch()` calls such as registry installs and the teams views all have to be routed through it first, and a lint rule then forbids `fetch(` anywhere else) — rather than per button: every non-`GET`/`HEAD` REST call is refused before it is sent unless its endpoint is on a short, reviewed allow-list of low-risk writes (UI-only preferences, dismissing notices, search and preview calls that change nothing; an entry qualifies only if it cannot change configuration, approval, enablement, credential or remote-access state — so server restart, which enables a disabled server, is NOT on it), and the UI offers "Open in a new tab" for the same route instead. Everything else is therefore gated without listing it, including: approving or unquarantining a server, tool, title, skill or instructions; changing a server's `trust_mode`; any configuration write from any surface (Settings, config editor, the onboarding wizard's `require_mcp_auth` toggle, …); adding, enabling or importing a server; creating, regenerating or revealing tokens, keys or secrets; Spec 132 consent and login revocation; every Spec 145 remote-access control; and server-edition sign-in (FR-026). The consent view and token-reveal views do not render inside a frame at all. A vitest guard fails when an endpoint is added to the allow-list without a test naming why it is low-risk. Whether a same-origin frame is exempt is OQ-4; until it is answered the rule applies to every frame.
- **FR-025**: The spec, docs and doctor text MUST state honestly what this gate is: a client-side mitigation against clickjacking by an allowed-but-hostile or compromised ancestor. The server can enforce response headers on document loads, and can refuse consent documents requested as frames (`Sec-Fetch-Dest`); it cannot tell whether a REST call came from a framed UI, so a page that is allowed to frame the UI and is itself hostile is trusted by the operator's choice.
- **FR-026**: Server-edition session cookies stay `SameSite=Lax`: a cross-site frame arrives logged out. Inside any frame the UI's "Sign in" MUST open the login in a new top-level tab (IdPs refuse to be framed); after sign-in the framed UI picks the session up on its next request when the frame is same-site, and stays signed out when it is cross-site.

**Visibility**

- **FR-027**: `mcpproxy doctor` (and REST diagnostics, which feed the Web UI) MUST warn when framing is enabled (listing origins), when a static prefix is in effect, and when the ingress listener is open (FR-038), with the FR-018 note in the personal edition, and MUST report errors for invalid on-disk values (FR-004, FR-021, FR-035).
- **FR-028**: Any change to the three settings (`web_ui_base_path`, `web_ui_ingress`, `web_ui_frame_ancestors`; config file reload, REST, CLI) MUST write one `config_change` activity row naming the field and the old and new values, with the actor taken from the request context.
- **FR-029**: A request refused under FR-007 or FR-023 (`Sec-Fetch-Dest`), and a connection closed under FR-034 or FR-035, MUST be counted (doctor or diagnostics counter) and logged at warn level without the header value; it is not an activity row (it is not an attempt at a tool).

### Key Entities

- **Prefix**: a validated path string (FR-003), from the static setting or, on the ingress listener only, from `X-Forwarded-Prefix` for one request; never stored per request.
- **Ingress listener**: an optional second listener (TCP with an exact peer allow-list, or a Unix socket with strict permissions) with its own route set and connection source; never a tunnel target.
- **Frame-ancestor list**: validated list of `'self'` and HTTPS origins.
- **UI document**: the index HTML served for the UI root and every extensionless SPA route (including the stale-asset fallback).

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With a prefix set, the Playwright Web UI sweep run through a stripping proxy and through a non-stripping proxy passes with zero requests that leave the prefix (checked by a network log assertion); the same sweep through a proxy to the ingress listener (header prefix) passes too.
- **SC-002**: 100% of the FR-003 rejection corpus (at least 40 cases: traversal, encodings, schemes, protocol-relative, backslash, unicode look-alikes, length, segment count, CR/LF) is refused for both the config and header paths, and no refused value appears in any response body or header.
- **SC-003**: With default settings, every UI document's headers are byte-identical to today's except for the added `base-uri 'self'` and `Cache-Control: no-store`, and no second listener is opened.
- **SC-004**: With framing enabled, every action in FR-024 is refused inside an iframe in the Playwright sweep, and the consent page never renders inside a frame.
- **SC-005**: An operator can publish the UI at a fixed prefix with one setting (static), or behind Home Assistant ingress with remote mode on with the `web_ui_ingress` block, `web_ui_frame_ancestors: ["'self'"]` for the panel and the HA `ingress_port` (plus the FR-014a prerequisites for server-edition provider login), and no proxy body rewriting.
- **SC-006**: With the ingress listener on, 100% of the FR-035 refusal cases keep it closed, every non-listed peer's connection is closed before HTTP, and every route outside FR-031's list answers 404 on it.

## Assumptions

- Proxies that strip the prefix send the stripped part in `X-Forwarded-Prefix` (Traefik, nginx when configured, Home Assistant 2026.12 and later).
- Home Assistant Supervisor reaches an app from `172.30.32.2` (the HA app guide's rule; not verified at runtime for `host_network` apps). An HA app that sets `listen` needs to know its own container address, because a wildcard bind is refused (FR-035); the app's start script writes it, or the app uses the socket form behind its own proxy.
- One prefix per deployment; multiple simultaneous static prefixes are out of scope. At most one ingress listener.
- The MCP endpoint itself under a static prefix works through the alias on the main listener, but whether a given proxy lets MCP clients through (HA ingress requires an HA session) is the proxy's business. The ingress listener never serves MCP.
- `trusted_proxies` semantics (Spec 107 FR-027) are unchanged and unused by this spec except for the existing forwarded scheme/host in FR-014a.

## Out of scope

- Rewriting proxied HTML/JS bodies.
- `X-Forwarded-Prefix` affecting MCP, OAuth upstream callbacks (#2253) or the remote route (#2255).
- Reading `X-Ingress-Path`.
- Framing any page in any mode other than through `web_ui_frame_ancestors`.
- Changing the Spec 145 classifier (FR-005) so ingress peers can be local on the main listener.
- A second listener for remote (tunnel) traffic (Spec 145 OQ-1 stands).
- PROXY protocol, mTLS or a shared-secret header on the ingress listener (research options O5–O7; possible later add-ons).
- Cookies and redirects of the Spec 145 remote route (`internal/server/remote_oauth_http.go`, `Path=/`): remote-classified requests never get a prefix.
