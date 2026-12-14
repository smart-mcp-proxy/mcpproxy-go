# Research: Web UI base path and opt-in framing (Spec 149)

Sources: issue #2254 and its repro; Traefik CVE-2020-15129 and CVE-2024-52003; OWASP Clickjacking Defense Cheat Sheet; Grafana `root_url` / `serve_from_sub_path` / `allow_embedding`; Home Assistant add-on ingress docs; MDN on `<base>`, `base-uri`, `frame-ancestors`, `X-Frame-Options`, `Sec-Fetch-Dest`, storage partitioning. Code facts are from `origin/main` at 2b098a774.

## R1 — How the prefix reaches the page: `<base href>` vs relative URLs

**Decision**: The bundle is built with relative asset URLs (Vite `base: './'` for production builds), and the server rewrites exactly one `<base href="/ui/">` element shipped in `frontend/index.html` into `<base href="<escaped prefix>/ui/">` when it serves the index document. The router, the API client, the SSE URL and the swagger link derive the prefix from `document.baseURI`.

**Rationale**:
- Relative URLs alone break history routing: the index is served for every extensionless route (`web/web.go`), so at `/ui/servers/github` a relative `./assets/index.js` resolves to `/ui/servers/assets/index.js`. A `<base>` element makes every relative URL resolve from the UI root whatever the route, so deep links and reloads work.
- One server-written value is the single source of truth; the browser computes `prefix = baseURI.pathname` minus the trailing `ui/`. A second injected value (a `<meta>` or a JS global) could disagree with it.
- The index document is already rewritten per serve (`addServerEditionHint`), so this adds no new mechanism, only a second bounded replacement. Hashed assets stay byte-identical and cacheable.
- Vite emits dynamic-import and CSS `url()` references relative to the importing module or stylesheet, so lazy route chunks resolve correctly under any `<base>`.
- `base-uri 'self'` in the CSP (FR-010) stops any injected `<base>` from pointing to another origin; ours is a path on the same origin.

**Alternatives considered**:
- *Rewrite every `/ui/` occurrence in HTML/JS at serve time*: brittle across minified, hashed bundles (the reporter rejected proxy-side rewriting for the same reason).
- *Relative URLs plus `history: createWebHashHistory`*: hash routing changes every link, bookmark and doc, and breaks the server redirect into `/ui/authorize?request=` (Spec 132), and the tray's route links.
- *Grafana-style `root_url` in a JS global*: two sources of truth with the `<base>` the assets need anyway.

## R2 — Accepting a prefix from a proxy header

**Decision**: A static `web_ui_base_path` is the primary mechanism. `X-Forwarded-Prefix` (and `X-Ingress-Path`, OQ-2) are honoured only when `web_ui_trust_forwarded_prefix` is on, the static value is empty and the TCP peer is in `trusted_proxies` (the existing `config.ForwardedHeaders` trust decision). Validation rejects, never sanitises (FR-003). A header prefix changes generated URLs only, never routing.

**Rationale**:
- Traefik CVE-2020-15129: Traefik built a redirect `Location` from `X-Forwarded-Prefix` taken from the client, giving an open redirect (`X-Forwarded-Prefix: //evil.example`). Lessons: never trust the header from an arbitrary peer; never put it in a redirect raw; refuse `//` and schemes.
- Traefik CVE-2024-52003: years after the first fix, the header was still accepted from an untrusted client and could still steer a redirect to an external site. Lessons: the trust check must be on the peer, not on the header's shape; and a deny-list of bad shapes is fragile — an allow-list character set without `:`, `%`, `\`, with `//` and dot segments refused, plus site-relative redirect building, removes the class.
- A trusted-peer check alone is not enough when `trusted_proxies` was set for another reason (Spec 107 server edition behind an ingress): a separate opt-in flag keeps an existing deployment's behaviour unchanged.
- Routing stays static so that no header can move a request onto a different handler (path confusion between what the proxy authorised and what the core serves).
- The `remoteChokePoint` (`internal/server/remote_ingress.go`) is the outermost handler and classifies first (Spec 145 FR-005); prefix handling sits inside the local chain, so it cannot change classification.

**Alternatives considered**: header-only (rejected: the issue's own maintainer reply asks for a static setting first); Grafana's `serve_from_sub_path` as a separate boolean (folded in: a static value is always also accepted as an alias, which serves both stripping and non-stripping proxies and keeps the tray's loopback links working).

## R3 — Framing and clickjacking

**Decision**: Default unchanged (`frame-ancestors 'none'` + `X-Frame-Options: DENY`). Opt-in `web_ui_frame_ancestors` of `'self'` and exact `https://` origins; when set, `frame-ancestors <list>` is sent and `X-Frame-Options` is dropped. Consent, remote sign-in, swagger and remote-classified responses are never frameable. Inside a frame the UI gates high-risk actions behind "Open in a new tab".

**Rationale**:
- OWASP: `frame-ancestors` is the primary control; `X-Frame-Options` is a fallback for old browsers. `ALLOW-FROM` is ignored by current browsers, so it cannot express a list; sending `DENY` together with a permissive `frame-ancestors` is resolved in favour of CSP by modern browsers but by `DENY` in old ones, which is inconsistent, so it is dropped when a list is set.
- Wildcards (`https://*.example`) and `http:` origins widen the set to hosts the operator does not control or to network attackers; Home Assistant ingress is same-origin with the HA frontend, so `'self'` covers it.
- The existing comment in `createSelectiveWebUIProtectedHandler` is right: client-side routing reaches the consent view and remote-access controls from any page, so a per-path header cannot protect them inside an allowed frame. Hence the in-UI gate (FR-024) for in-app navigation, and per-path `'none'` plus `Sec-Fetch-Dest: iframe` refusal for direct loads (FR-023).
- Honest limit (FR-025): the server sees `Sec-Fetch-Dest` only on navigations; `fetch()` from a framed page looks the same as from a top-level page. An allowed ancestor that turns hostile can overlay the UI; the gate only removes the highest-value one-click targets.
- Grafana's `allow_embedding` is a single boolean that drops the header entirely; we keep an origin list instead.
- `SameSite=Lax` (server edition) already means a cross-site frame has no session; browsers' third-party storage partitioning means a cross-site framed personal-edition UI has empty `localStorage`.

## R4 — The personal-edition API key on a shared origin

**Decision**: Under a prefix the UI stops using `localStorage` for the key (FR-016) and removes the old entry. The replacement is OQ-1 (memory / HttpOnly cookie / `sessionStorage`).

**Rationale**:
- Home Assistant ingress serves every add-on panel from the HA origin; storage is per origin, not per path, so any add-on's script can read `localStorage.getItem('mcpproxy-api-key')`.
- Same-origin script can also reach a same-origin frame's JS state and make requests on its behalf, so no browser storage choice fully isolates two apps on one origin. The realistic goal is "the key is not at rest where any same-origin page can read it later", plus honest docs (FR-018).
- `?apikey=` in the URL (tray links, banner) is stripped by the UI on load today (`api.ts`); behind a proxy it may still be in the proxy's access log, which the docs should say.
- Option B (HttpOnly cookie) is the strongest against reading the value but introduces cookie auth on the personal-edition REST API, which needs CSRF defences (`Origin` check plus a required custom header) — new surface, so it is a decision for the maintainer.

## R5 — Hot reload

**Decision**: All three settings are read per request from the live config and listed in `DetectConfigChanges` (`internal/runtime/config_hotreload.go`), like `trusted_proxies` at line 458. No route is registered differently: the alias is a middleware in the local chain that reads the live value.

## R6 — Interaction with Spec 145 remote mode

**Finding**: When remote mode is on (or was used and not reset), the choke point classifies every request; an ingress peer (`172.30.32.2`) is a non-loopback peer and carries forwarding headers, so it is remote and the UI is refused. This spec keeps that (FR-013) and documents it.
