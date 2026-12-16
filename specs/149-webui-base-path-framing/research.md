# Research: Web UI base path and opt-in framing (Spec 149)

Sources: issue #2254 and its repro; [research-ingress-vs-remote.md](research-ingress-vs-remote.md) (ingress vs remote tunnel on one listener, nine options, the basis of the ingress-listener decision; its unconfirmed CVE IDs are marked there and are not relied on here); Traefik CVE-2020-15129 and CVE-2024-52003; OWASP Clickjacking Defense Cheat Sheet; Grafana `root_url` / `serve_from_sub_path` / `allow_embedding`; Home Assistant add-on ingress docs; MDN on `<base>`, `base-uri`, `frame-ancestors`, `X-Frame-Options`, `Sec-Fetch-Dest`, storage partitioning. Code facts are from `origin/main` at 2b098a774.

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

**Decision**: A static `web_ui_base_path` is the primary mechanism. `X-Forwarded-Prefix` is honoured only on the opt-in ingress listener (R7), when the static value is empty; the main listener never reads it, and `X-Ingress-Path` is not read anywhere (HA deprecates it). Validation rejects, never sanitises (FR-003). A header prefix changes generated URLs only, never routing.

*Superseded draft*: an earlier version honoured the header on the main listener from a `trusted_proxies` peer behind a separate flag. It could not work while Spec 145 remote mode is on (the request is classed remote first), and `trusted_proxies` is a poor trust key (an HA Cloudflared app tells users to trust its whole network range there). Replaced by R7.

**Rationale**:
- Traefik CVE-2020-15129: Traefik built a redirect `Location` from `X-Forwarded-Prefix` taken from the client, giving an open redirect (`X-Forwarded-Prefix: //evil.example`). Lessons: never trust the header from an arbitrary peer; never put it in a redirect raw; refuse `//` and schemes.
- Traefik CVE-2024-52003: years after the first fix, the header was still accepted from an untrusted client and could still steer a redirect to an external site. Lessons: the trust check must be on the peer, not on the header's shape; and a deny-list of bad shapes is fragile — an allow-list character set without `:`, `%`, `\`, with `//` and dot segments refused, plus site-relative redirect building, removes the class.
- The trust check must not reuse `trusted_proxies`: it is set for other reasons (Spec 107 client IP, forwarded scheme/host) and honouring a new header there would change existing deployments silently.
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

**Decision** (maintainer, 2026-12-16, OQ-1): under a prefix the UI stops using `localStorage` for the key, removes the old entry, and trades the key once for an HttpOnly session cookie (FR-016..FR-016f).

| Option | Protects against | Does not protect against | Cost |
|---|---|---|---|
| Memory only | Another app reading the key at rest; the key surviving the tab. | Same-origin script while the tab is open (it can reach into the frame). | Paste the key after every reload; no server change. |
| **HttpOnly cookie (chosen)** | Script reading the key after sign-in (a same-origin script present while the key is typed can still see it); the key in `/events` and export URLs. | Same-origin script sending requests for the whole life of the session, tab open or not. | New cookie credential and forged-request checks in the REST layer. |
| `sessionStorage` | The key outliving the tab. | Same-origin frames in the same tab share it. | Smallest change; weakest protection. |

**Rationale**:
- Home Assistant ingress serves every add-on panel from the HA origin; storage is per origin, not per path, so any add-on's script can read `localStorage.getItem('mcpproxy-api-key')`.
- Same-origin script can also reach a same-origin frame's JS state and make requests on its behalf, so no browser storage choice fully isolates two apps on one origin. The realistic goal is "the key is not at rest where any same-origin page can read it later", plus honest docs (FR-018).
- `?apikey=` in the URL (tray links, banner) is stripped by the UI on load today (`api.ts`); behind a proxy it may still be in the proxy's access log, which the docs should say.
- Why the cookie: a Home Assistant panel reloads often, and the reporter asked for a better sign-in than re-entering the key. Any later sign-in method would need a session too.
- `SameSite=Strict` does not break links from elsewhere: the UI document is public and the page's own requests are same-site.
- `SameSite` and `Origin` do not separate two apps on one origin. The FR-016e checks stop other sites, and other ports or sibling subdomains that count as the same site; they do not stop a sibling app on the same origin.
- The core cannot compare `Origin` with its own public address behind the ingress listener (no forwarded host is read there), so it records the origin at sign-in, when the API key proves the request is genuine.
- The admin key must not be readable through the cookie: `GET /api/v1/info` puts it into `web_ui_url` for a caller that satisfies `CanRevealSecrets`, so the new credential kind must not satisfy it.
- In memory rather than in `config.db`: no new secret at rest, and a restart is a simple way to end every session.

## R5 — Hot reload

**Decision**: `web_ui_base_path` and `web_ui_frame_ancestors` are read per request from the live config and listed in `DetectConfigChanges` (`internal/runtime/config_hotreload.go`), like `trusted_proxies` at line 458. No route is registered differently: the alias is a middleware in the local chain that reads the live value. `web_ui_ingress` opens a socket, so it is restart-gated (`RequiresRestart`), like `listen`; its remote-mode loopback rule is checked per connection.

## R6 — Interaction with Spec 145 remote mode

**Finding**: When remote mode is on (or was used and not reset), the choke point classifies every request on the main listener; an ingress peer (`172.30.32.2`) is a non-loopback peer and carries forwarding headers, so it is remote and the UI is refused. This spec keeps that on the main listener (FR-013) and gives ingress its own listener (R7).

## R7 — A separate ingress listener (maintainer decision, 2026-12-14)

**Decision**: Option O3 of [research-ingress-vs-remote.md](research-ingress-vs-remote.md): an opt-in second listener with the ingress role (TCP with an exact peer allow-list, or a Unix socket with strict permissions), serving only `/ui`, `/api/v1` and `/events`, with the API key still required and its own connection source, reading `X-Forwarded-Prefix`; fail closed on an empty list, wildcard, CIDR wider than one address, wildcard bind, or a loopback bind/entry while remote mode is on.

**Rationale** (detail in the report):
- The classifier is strict on purpose: any forwarding header or a non-loopback peer makes a request remote. An HA ingress request carries both, so exempting one header (O2) does not help, and a header cannot separate ingress from a tunnel on one listener.
- The only transport-level proof that a request came through Supervisor is the peer address (`172.30.32.2`); a dedicated port pinned to that peer is the HA app norm (Node-RED, Zigbee2MQTT templates).
- A separate mux, not a filter on the main mux, so a routing mistake cannot expose `/mcp`.
- The tray socket's admin-without-key source must not leak to an ingress socket: the source is decided by the accepting listener.

**Relation to Spec 145 OQ-1**: that decision rejected a second listener for remote traffic (the tunnel connects to `localhost`). The ingress listener is never a tunnel target and serves no remote route, so remote traffic stays on the one listener; the maintainer approved it explicitly.

**Alternatives considered**: O1 static path plus a header-stripping proxy (works today, relies on Spec 145's residual case); O2 header exemption; O4 exact peer on the shared listener (second choice; breaks behind the app's own proxy); O5 shared secret header, O6 PROXY protocol, O7 mTLS (possible add-ons, out of scope); O8 Host split and O9 dedicated remote listener (rejected: not fail closed).
