# Feature Specification: Web UI base path and opt-in framing

**Feature Branch**: `149-webui-base-path-framing`
**Created**: 2026-12-14
**Status**: Draft (spec only — no implementation in this PR)
**Input**: GitHub issue #2254 — serve the Web UI under a path prefix (`X-Forwarded-Prefix` or a `base_path` setting) and allow framing, for deployments behind Home Assistant ingress or another reverse proxy that mounts MCPProxy at `https://host/some/prefix/`.

## Open questions (for the maintainer)

These are left open on purpose. Everything else in this spec is decided; the requirements that depend on an answer say so.

**OQ-1 — Where does the personal edition keep the API key when a base path is in effect?**
Today the UI stores it in `localStorage` (`mcpproxy-api-key`). Under a prefix on a shared origin — Home Assistant serves every add-on's ingress panel from the HA origin — every other app on that origin can read `localStorage`. FR-016 already forbids `localStorage` under a base path; the question is what replaces it.

| Option | What it means | Protects against | Does not protect against | Cost |
|--------|---------------|------------------|--------------------------|------|
| A. Memory only | Key lives in a JS variable; a reload asks for it again (or takes it once from `?apikey=` and strips it, as today). | Another app reading the key at rest from storage; the key surviving the tab. | Same-origin script running while the tab is open: it can reach into a same-origin frame or window (`contentWindow`) and read the variable or call `fetch` through it. | Paste the key on every reload; no server change. |
| B. HttpOnly session cookie | The UI trades the key once (`POST` with the key) for an HttpOnly, `SameSite=Strict`, `Path=<prefix>/` cookie; the REST API and `/events` accept the cookie in addition to `X-API-Key`. | Script reading the key value at all (HttpOnly); the key in SSE URLs (`/events?apikey=`). | Same-origin script making authenticated requests while the cookie exists (it is sent automatically) — this is CSRF-shaped, so cookie auth needs an `Origin` check plus a required custom header on every state-changing call. | A new cookie credential and CSRF defence in the personal edition's REST layer: the largest change and a new attack surface. |
| C. `sessionStorage` | Like today, but per tab. | The key outliving the tab. | Everything a shared origin can do: same-origin frames in the same tab share `sessionStorage`. | Smallest change; weakest protection. |

Recommendation for discussion: A for the first slice (no new credential type, honest about the limit), with B as a follow-up if operators find re-entering the key unusable. None of the three makes a shared origin safe against a hostile app on that origin; the docs must say so (FR-018).

**OQ-2 — Do we read `X-Ingress-Path` as well as `X-Forwarded-Prefix`?**
Home Assistant's supervisor sends `X-Ingress-Path`; Traefik and most nginx setups send `X-Forwarded-Prefix`. This spec accepts both under the same rules (FR-006) and prefers `X-Forwarded-Prefix` when both are present and differ — a request with two different trusted prefixes is refused (FR-007). The alternative is `X-Forwarded-Prefix` only, with Home Assistant users configuring the static `web_ui_base_path` instead (the ingress path is stable per add-on install). Confirm whether HA support should rely on the header.

**OQ-3 — Should framing be offered in the personal edition at all, or only in the server edition?**
The issue reporter runs the server edition image. The personal edition is a desktop app whose UI is normally opened by the tray on loopback; framing it is unusual. This spec offers `web_ui_frame_ancestors` in both editions (same rules). The alternative is server edition only, which removes the personal-edition clickjacking surface entirely.

## Clarifications

### Session 2026-12-14 (decisions made while writing, recorded for review)

- Q: Is the prefix stripped by the proxy, or forwarded? → A: Both work. A static `web_ui_base_path` is also accepted as a path alias (requests to `<base>/ui/...`, `<base>/api/v1/...`, `<base>/events` are answered as if the prefix were absent), so a proxy that strips the prefix (HA ingress, Traefik `StripPrefix`, nginx `proxy_pass .../;`) and one that does not both work, and the tray's direct loopback links keep working unchanged. A header-derived prefix is only ever "the proxy stripped it": it changes generated URLs, never routing.
- Q: `<base href>` or relative URLs? → A: One server-injected, escaped `<base href="<prefix>/ui/">` in the index document plus a relatively built bundle. Relative URLs alone break on deep links (`/ui/servers/foo` would resolve `./assets/x.js` to `/ui/servers/assets/x.js`); a `<base>` element makes every relative URL resolve from the UI root whatever the route, and the router and API client derive the prefix from `document.baseURI` so there is one source of truth. See research.md R1.
- Q: Hot reload or restart? → A: Both new settings are read per request and are hot-reloadable; open tabs keep their old prefix until reloaded.
- Q: Which prefix wins when both a static value and a trusted header are present? → A: The static value. The header is then ignored (debug log only).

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

---

### User Story 2 — Home Assistant add-on uses the proxy-supplied prefix (Priority: P1)

A Home Assistant add-on runs MCPProxy behind ingress. The ingress path (`/api/hassio_ingress/<token>`) is supplied per request by the supervisor. The add-on sets `trusted_proxies: ["172.30.32.2"]` and `web_ui_trust_forwarded_prefix: true`. The UI loads inside the HA panel.

**Why this priority**: The reporter's deployment. Without header support an add-on must learn its own ingress token and write it into the config.

**Independent Test**: Send a request from a trusted peer address with `X-Forwarded-Prefix` / `X-Ingress-Path`, check the injected `<base href>`; send the same header from an untrusted peer and check it is ignored.

**Acceptance Scenarios**:

1. **Given** the flag on and the peer in `trusted_proxies`, **When** a request carries `X-Ingress-Path: /api/hassio_ingress/abc`, **Then** the index carries `<base href="/api/hassio_ingress/abc/ui/">` and `Cache-Control: no-store`.
2. **Given** the flag on and the peer NOT in `trusted_proxies`, **When** a request carries the same header, **Then** the header is ignored and the index is the unprefixed one.
3. **Given** the flag off, **When** a trusted peer sends the header, **Then** it is ignored.
4. **Given** the flag on and a trusted peer, **When** the header value is `//evil.example`, `/a/../b`, `https://x`, `/a\b` or longer than the limit, **Then** the request is answered `400` with a fixed message and nothing derived from the value is reflected.

---

### User Story 3 — Operator embeds the UI in a dashboard (Priority: P2)

An operator wants the UI inside a Home Assistant panel (same origin as the ingress URL) or a dashboard at `https://dash.example`. They set `web_ui_frame_ancestors: ["'self'"]` or `["https://dash.example"]`. The UI renders inside the frame; risky actions ask to open a new tab.

**Why this priority**: Requested, but useful only once US1/US2 work, and it relaxes a deliberate protection.

**Independent Test**: Header test on UI documents for each setting; Playwright loads the UI inside an iframe from an allowed and a disallowed origin.

**Acceptance Scenarios**:

1. **Given** no setting, **When** any UI document is served, **Then** it carries `Content-Security-Policy: frame-ancestors 'none'; base-uri 'self'` and `X-Frame-Options: DENY` (today's behaviour plus `base-uri`).
2. **Given** `web_ui_frame_ancestors: ["'self'", "https://dash.example"]`, **When** a UI document is served, **Then** it carries `frame-ancestors 'self' https://dash.example` and no `X-Frame-Options` header.
3. **Given** framing allowed, **When** the consent page (`/ui/authorize`) is loaded directly, or reached by in-app navigation inside a frame, **Then** the server sends `frame-ancestors 'none'` for the direct load and the UI refuses to render the consent view inside a frame, offering "open in a new tab".
4. **Given** framing allowed, **When** the user inside a frame clicks Approve on a quarantined tool, creates an agent token, or switches remote access, **Then** the UI does not perform it and offers to open the same page in a new tab.
5. **Given** framing allowed in the server edition, **When** the frame is cross-site, **Then** the session cookie (`SameSite=Lax`) is not sent and the framed UI shows the login prompt.

---

### User Story 4 — Operator sees that the protections were relaxed (Priority: P3)

`mcpproxy doctor` (CLI, REST diagnostics, Web UI) reports when a base path or framing is in effect, and the activity log records when either setting is turned on or changed.

**Independent Test**: Change the settings via config file reload and via REST, check the doctor output and the `config_change` activity row.

**Acceptance Scenarios**:

1. **Given** `web_ui_frame_ancestors` non-empty, **When** doctor runs, **Then** it reports a warning naming the allowed origins and the actions that are gated in a frame.
2. **Given** a base path in effect (static or header trust on), **When** doctor runs in the personal edition, **Then** it reports a warning about shared-origin storage (FR-018).
3. **Given** either setting changes, **When** the change is applied (reload or REST), **Then** one `config_change` activity row records the field, old and new values, and the actor.

### Edge Cases

- Static value and trusted header both present → static wins; header ignored (FR-008).
- Two different trusted prefix headers on one request → `400` (FR-007).
- Repeated prefix header (two `X-Forwarded-Prefix` fields, or a comma list) → `400`; proxies send one value.
- Config value `""` → no prefix (feature off). Config value `"/"` or a trailing slash (`/mcpproxy/`) → validation error, not trimmed (reject-not-sanitise). A prefix header that is present but empty or `/` → `400` (FR-007).
- Percent-encoded input (`/%2e%2e/`, `%2F`, `%5C`) → rejected: the character set excludes `%` (FR-003).
- Request under the alias for a non-UI path (`/mcpproxy/debug/pprof/`) → served exactly as the unprefixed path would be (same auth); the alias adds no route and removes no check.
- Remote mode on (Spec 145) and a proxy in front: an ingress peer is a non-loopback peer, so the choke point classifies it remote and the UI is refused, as today. The prefix does not change that (FR-012); docs say remote mode and ingress-mounted UI do not mix on one listener.
- Third-party storage partitioning: a cross-site frame gets an empty, partitioned storage; the personal-edition framed UI asks for the key.
- Old tab after a base path change: its API calls go to the old prefix; with a stripping proxy they still reach the core; the next reload picks up the new value.
- The index of a stale hashed asset fallback (missing asset served the index) still gets the injected `<base>` and `no-store`.
- Invalid static value on disk → core still starts, MCP keeps working, the UI answers `503` with a fixed message and doctor reports the error (FR-004).

## Requirements *(mandatory)*

### Functional Requirements

**Prefix — configuration and validation**

- **FR-001**: A new top-level setting `web_ui_base_path` (string, default empty = off) MUST name the public path prefix under which the UI, REST API, `/events` and `/swagger` are published. A new setting `web_ui_trust_forwarded_prefix` (bool, default false) MUST gate the use of a proxy-supplied prefix (FR-006). Both exist in both editions.
- **FR-002**: Both settings MUST be hot-reloadable: read per request, listed in the hot-reload change detection, and applied without a restart. A tab already open keeps the prefix it loaded with until it reloads.
- **FR-003**: A prefix value — from config or from a header — MUST be accepted only if it is a strictly valid prefix, and MUST otherwise be rejected, never cleaned up: it starts with exactly one `/`; it does not end with `/`; it contains no `//`; no segment is `.` or `..`; it contains no `\`, `%`, `?`, `#`, `:`, whitespace or control characters; every character is in `[A-Za-z0-9._~/-]`; it is at most 256 bytes with at most 16 segments. `:` excluded means no scheme can appear; `%` excluded means no encoded form can smuggle `.`/`/`/`\`. The empty string means "no prefix" in config; a header that is present but empty, or equal to `/`, is invalid (FR-007).
- **FR-003a**: In addition, a STATIC `web_ui_base_path` MUST NOT overlap a path family the core actually serves, so the alias can never shadow a route. The families are a fixed, concrete list — `/api/v1`, `/events`, `/mcp`, `/swagger`, `/oauth`, `/.well-known`, `/debug/pprof`, `/ui`, `/v1/tool_code`, `/v1/tool-code`, the health and metrics paths, and every entry of `uiRoutePrefixes` (such as `/servers`) — not the mux's catch-all patterns (`/`, `/api/`), which answer 404 for anything outside the families. A base is refused when it equals, is an ancestor of, or is a descendant of any family (segment-boundary prefix either way, compared case-insensitively). Examples: `/api`, `/mcp`, `/servers`, `/API/v1` (ancestors or equal) and `/mcp/p/work`, `/ui/x`, `/oauth/callback/x` (descendants) refused; `/mcpproxy` and `/api/hassio_ingress/abc` accepted. A guard test enumerates the registered mux patterns and fails when one is neither a catch-all nor covered by the list, so a new route family cannot be forgotten. A HEADER prefix is never routed and is not subject to this rule (Home Assistant's `/api/hassio_ingress/<token>` must pass).
- **FR-004**: An invalid `web_ui_base_path` MUST be refused at write time (REST/PATCH config, CLI) with a message naming the rule broken. A well-typed but invalid value already on disk MUST NOT stop the core from starting: the UI and alias answer `503 Service Unavailable` with a fixed text naming the setting, every other route is unaffected, and doctor reports an error. A value of the wrong JSON type (e.g. a string where a list is expected) is a malformed config file and follows the loader's existing behaviour for any malformed field (refused at startup; a hot reload keeps the previous config and reports the error) — the spec does not change that.

**Prefix — where the value comes from**

- **FR-005**: With `web_ui_base_path` set and valid, requests whose path starts with `<base>/` at a segment boundary MUST be answered as if that prefix were absent (path alias), exactly once (no repeated stripping), for the whole local handler chain, with `URL.Path` and `URL.RawPath` stripped consistently. Requests without the prefix are answered unchanged. Generated URLs carry `<base>` in both cases (see FR-009a for direct loopback deep links).
- **FR-006**: When `web_ui_trust_forwarded_prefix` is true, `web_ui_base_path` is empty, and the TCP peer is in `trusted_proxies` (the existing `config.ForwardedHeaders` trust decision, read live), the request's `X-Forwarded-Prefix` (and `X-Ingress-Path`, subject to OQ-2) MUST be used as the prefix for URLs generated in that response. It MUST NOT change routing: a header-derived prefix assumes the proxy stripped it. From any other peer, or with the flag off, the headers MUST be ignored entirely.
- **FR-007**: A trusted request carrying an invalid prefix header, more than one field of the same header, a comma-separated value, or both headers with different values MUST be answered `400` with a fixed message that does not echo the value; the log records the reason and the value's length only.
- **FR-008**: When `web_ui_base_path` is set, prefix headers are ignored even from a trusted peer.

**Prefix — what it may reach**

- **FR-009**: The prefix MUST reach the index document exactly once, as `<base href="<prefix>/ui/">` (`<base href="/ui/">` with no prefix), HTML-attribute-escaped by the server's HTML escaper (defence in depth on top of FR-003). The UI bundle MUST be built with relative asset URLs. The browser computes `prefix` as the `document.baseURI` path with the trailing `/ui/` removed — the empty string by default, never ending in `/` — and derives from it the router base (`<prefix>/ui/`), the API base (`<prefix>/api/v1`), the SSE URL (`<prefix>/events`) and the swagger link; there is no second injected value.
- **FR-009a**: Before the router starts, if the page's own path is under `/ui/` but the computed router base is `<prefix>/ui/` with a non-empty prefix (a direct loopback request such as the tray opening `http://127.0.0.1:8080/ui/servers/github` while a static base path is set), the UI MUST replace the location with the same route under `<prefix>/ui/` (`history.replaceState`, query and hash kept), which the alias (FR-005) answers on reload. Behind a stripping proxy the browser's path already starts with the prefix and nothing is replaced.
- **FR-010**: Every UI document MUST carry `base-uri 'self'` in its Content-Security-Policy, so an injected `<base>` element cannot point elsewhere.
- **FR-011**: Every redirect the core sends to one of its OWN pages (root → UI, prefix-less deep link → UI, Spec 132 authorize → consent page, server-edition post-login/logout/credential-connect landing, and the mux's automatic trailing-slash redirects such as `/swagger` → `/swagger/`) MUST reach the browser as a site-relative path (`/<...>`, never `//`, never a scheme or host taken from the request) carrying the effective prefix. One mechanism does this: handlers keep producing unprefixed site-relative `Location` values, and one response wrapper installed by the prefix middleware prepends the prefix to any `Location` that starts with exactly one `/`; handlers MUST NOT add the prefix themselves. Spec 132's authorize redirect, which today prefixes the request origin, becomes site-relative (`/ui/authorize?request=…`). Redirects to an EXTERNAL party are not site-relative by nature and are unchanged: the server-edition handoff to the configured IdP, the credential-connect handoff to a provider, and Spec 132's redirect back to the registered client `redirect_uri`. Server-rendered links (the login error page's "Try again" link) are built from the same prefix, escaped.
- **FR-011a**: Server-edition `redirect_uri` (post-login return target) is sent by the UI as the route path WITHOUT the prefix (`/ui/...`). `sanitizeLoginRedirect` MUST, in addition to its current rules, accept it only if it starts with `/ui/` and is already in normal form: no `.` or `..` segment, no `%2e`/`%2f`/`%5c` (any case), and `path.Clean` of its path part equals the path part. Anything else falls back to `/ui/`. The FR-011 wrapper then adds the prefix.
- **FR-012**: Every index document (UI root, every extensionless SPA route, the stale-asset fallback) MUST be sent with `Cache-Control: no-store`, because its content can depend on the request (header-derived prefix). Hashed assets keep their current caching.
- **FR-013**: The Spec 145 remote choke point MUST stay the outermost handler and classify the request before any prefix handling; a prefix (static alias or header) MUST NOT change the local/remote decision, and the alias MUST NOT apply to the remote router. Host/Origin validation (`trusted_hosts`) is unchanged.
- **FR-014**: Server edition, cookies: when a prefix applies to a request, the session cookie MUST be set and cleared with `Path=<prefix>/` (so it is not sent to other apps on a shared origin); otherwise `Path=/` as today. HttpOnly, `SameSite=Lax` and the Secure policy are unchanged. Each session records the cookie path it was issued with. When the static `web_ui_base_path` changes (set, changed or removed, by reload or REST), every session whose recorded path differs from the new one MUST be revoked server-side at apply time and, because the value can also change on disk while the core is stopped, at startup (every persisted session whose recorded path differs from the current one is revoked before the listener opens; a session stored before this feature has no recorded path and counts as `Path=/`, the only path ever issued, so an upgrade with no prefix revokes nothing), so a stale cookie that a browser still sends — to MCPProxy or to a sibling app on the same origin — no longer authenticates, including after a rollback. In addition, a session presented on a request whose required cookie path differs from its recorded one (header mode, where the prefix is per request) MUST be revoked and its cookie cleared with its recorded path; the user signs in again.
- **FR-014a**: Server edition, provider callbacks: `public_url` stays origin-only (its validator rejects a path today and this spec keeps that). Every callback URL the server edition hands to an external provider — the login callback (`/api/v1/auth/callback`, any login provider: OIDC, GitHub, …) and the credential-connect callback (`/api/v1/user/credentials/…/callback`) — MUST be built as `<public origin> + web_ui_base_path + <callback path>`, where `<public origin>` is `public_url` when set and otherwise the trusted forwarded scheme and host as today. The operator registers that URL at the provider. A header-derived prefix is never used for a provider callback (callbacks are registered in advance and cannot vary per request); in the server edition, header mode without a static base path while any login provider or credential connect is configured MUST be reported by doctor as an error (the provider would return outside the mount).
- **FR-015a**: Log redaction that recognises `?apikey=` in UI addresses MUST also recognise it under any prefix, so a prefixed address never logs the key.
- **FR-015**: Swagger UI (`/swagger/`) MUST load its spec from a URL relative to its own page, so it works under the prefix.

**Prefix — personal-edition credential on a shared origin**

- **FR-016**: When a prefix is in effect for the page (`document.baseURI` path is not `/ui/`), the personal-edition UI MUST NOT write the API key to `localStorage`, and MUST remove an existing `mcpproxy-api-key` entry it finds there. What replaces it is OQ-1. The API key stays required behind any proxy: a prefix grants no access and does not relax REST or `/events` authentication.
- **FR-017**: Without a prefix, today's behaviour (including `localStorage`) is unchanged.
- **FR-018**: Documentation and the doctor warning MUST state plainly that on a shared origin (Home Assistant and its add-ons) other apps on that origin can act as the signed-in user of the UI while it is open, whatever storage is chosen.

**Prefix — clients of the core that build UI addresses**

- **FR-019**: Links the core and its local clients build for a human on the same machine (tray "Open Web UI" and per-route links, `mcpproxy status` and the API-key banner, `web_ui_url` in status) MUST keep pointing at the direct listener (`http://<listen>/ui/...`), which keeps working under FR-005 and FR-009a; `web_ui_url` therefore never carries the prefix (the macOS tray already keeps only its scheme, host and port). Links meant for a remote human (server-edition links built from `public_url`) MUST include `web_ui_base_path`. The UI's own "copy MCP endpoint" snippets MUST be built as `<origin><prefix>/mcp` and labelled as the address through the proxy. Swagger's OpenAPI `servers` entry MUST include the effective prefix so "Try it out" calls `<prefix>/api/v1/...`.

**Framing**

- **FR-020**: Default unchanged: every UI document carries `frame-ancestors 'none'` and `X-Frame-Options: DENY`.
- **FR-021**: A new top-level, hot-reloadable setting `web_ui_frame_ancestors` (list of strings, default empty) MUST accept only `'self'` and exact origins of the form `https://host[:port]` (lower-case host, no path, no query, no fragment, no userinfo, no wildcard, no `http:`), at most 8 entries; anything else is refused at write time and, on disk, makes the setting count as empty (framing denied) with a doctor error. Default stays deny.
- **FR-022**: When the list is non-empty, UI documents MUST carry `frame-ancestors <list>` and MUST NOT carry `X-Frame-Options` (`ALLOW-FROM` is not supported by current browsers; `SAMEORIGIN` would contradict a cross-origin list).
- **FR-023**: Whatever the setting, these MUST keep `frame-ancestors 'none'` and `X-Frame-Options: DENY`: the Spec 132 consent document (`/ui/authorize` and any route alias of it), every response of the Spec 132 authorize endpoint (including its HTML error page, which today has no `frame-ancestors`), the Spec 145 remote sign-in pages (`internal/server/remote_oauth_http.go`), Swagger UI, and every response to a remote-classified request. A UI document request carrying `Sec-Fetch-Dest: iframe` for the consent route MUST be refused.
- **FR-024**: Inside a frame (`window.top !== window.self`, or the check throws), the UI is read-mostly, enforced at ONE choke point — the single transport function through which every REST call of the UI passes (today `request`, `requestRaw` and several direct `fetch()` calls such as registry installs and the teams views all have to be routed through it first, and a lint rule then forbids `fetch(` anywhere else) — rather than per button: every non-`GET`/`HEAD` REST call is refused before it is sent unless its endpoint is on a short, reviewed allow-list of low-risk writes (UI-only preferences, dismissing notices, search and preview calls that change nothing; an entry qualifies only if it cannot change configuration, approval, enablement, credential or remote-access state — so server restart, which enables a disabled server, is NOT on it), and the UI offers "Open in a new tab" for the same route instead. Everything else is therefore gated without listing it, including: approving or unquarantining a server, tool, title, skill or instructions; changing a server's `trust_mode`; any configuration write from any surface (Settings, config editor, the onboarding wizard's `require_mcp_auth` toggle, …); adding, enabling or importing a server; creating, regenerating or revealing tokens, keys or secrets; Spec 132 consent and login revocation; every Spec 145 remote-access control; and server-edition sign-in (FR-026). The consent view and token-reveal views do not render inside a frame at all. A vitest guard fails when an endpoint is added to the allow-list without a test naming why it is low-risk.
- **FR-025**: The spec, docs and doctor text MUST state honestly what this gate is: a client-side mitigation against clickjacking by an allowed-but-hostile or compromised ancestor. The server can enforce response headers on document loads, and can refuse consent documents requested as frames (`Sec-Fetch-Dest`); it cannot tell whether a REST call came from a framed UI, so a page that is allowed to frame the UI and is itself hostile is trusted by the operator's choice.
- **FR-026**: Server-edition session cookies stay `SameSite=Lax`: a cross-site frame arrives logged out. Inside any frame the UI's "Sign in" MUST open the login in a new top-level tab (IdPs refuse to be framed); after sign-in the framed UI picks the session up on its next request when the frame is same-site, and stays signed out when it is cross-site.

**Visibility**

- **FR-027**: `mcpproxy doctor` (and REST diagnostics, which feed the Web UI) MUST warn when framing is enabled (listing origins) and when a prefix is in effect or header trust is on (with the FR-018 note in the personal edition), and MUST report errors for invalid on-disk values (FR-004, FR-021).
- **FR-028**: Any change to the three settings (config file reload, REST, CLI) MUST write one `config_change` activity row naming the field and the old and new values, with the actor taken from the request context.
- **FR-029**: A request refused under FR-007 or FR-023 (`Sec-Fetch-Dest`) MUST be counted (doctor or diagnostics counter) and logged at warn level without the header value; it is not an activity row (it is not an attempt at a tool).

### Key Entities

- **Prefix**: a validated path string (FR-003), from the static setting or a trusted header for one request; never stored per request.
- **Frame-ancestor list**: validated list of `'self'` and HTTPS origins.
- **UI document**: the index HTML served for the UI root and every extensionless SPA route (including the stale-asset fallback).

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With a prefix set, the Playwright Web UI sweep run through a stripping proxy and through a non-stripping proxy passes with zero requests that leave the prefix (checked by a network log assertion).
- **SC-002**: 100% of the FR-003 rejection corpus (at least 40 cases: traversal, encodings, schemes, protocol-relative, backslash, unicode look-alikes, length, segment count, CR/LF) is refused for both the config and header paths, and no refused value appears in any response body or header.
- **SC-003**: With default settings, every UI document's headers are byte-identical to today's except for the added `base-uri 'self'` and `Cache-Control: no-store`.
- **SC-004**: With framing enabled, every action in FR-024 is refused inside an iframe in the Playwright sweep, and the consent page never renders inside a frame.
- **SC-005**: An operator can publish the UI at a prefix with one setting (static) or two settings (header mode, plus `trusted_proxies`) and no proxy body rewriting.

## Assumptions

- Proxies that strip the prefix send the stripped part in `X-Forwarded-Prefix` or `X-Ingress-Path` (Traefik, nginx when configured, Home Assistant supervisor).
- One prefix per deployment; multiple simultaneous static prefixes are out of scope.
- The MCP endpoint itself under a prefix works through the alias, but whether a given proxy lets MCP clients through (HA ingress requires an HA session) is the proxy's business.
- `trusted_proxies` semantics (Spec 107 FR-027) are reused unchanged.

## Out of scope

- Rewriting proxied HTML/JS bodies.
- `X-Forwarded-Prefix` affecting MCP, OAuth upstream callbacks (#2253) or the remote route (#2255).
- Framing any page in any mode other than through `web_ui_frame_ancestors`.
- Changing Spec 145 classification so ingress peers can be local.
- Cookies and redirects of the Spec 145 remote route (`internal/server/remote_oauth_http.go`, `Path=/`): remote-classified requests never get a prefix.
