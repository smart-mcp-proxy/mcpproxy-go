# Feature Specification: Remote browser login through your own tunnel (opt-in)

**Feature Branch**: `145-remote-oauth-tunnel`
**Created**: 2026-12-05
**Revised**: 2026-12-05 — maintainer decisions applied: one listener, header-based fail-closed classification, remote allow-list at one choke point, per-profile `allow_remote` switch (see "Decisions"); security review round 1 fixes.
**Status**: Draft — OQ-1..OQ-17 decided by the maintainer; per-profile `allow_remote` switch added; no open questions
**Input**: Issue [#2139](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/2139): run the personal edition in Kubernetes behind an existing Cloudflare Tunnel and add it as a custom MCP connector in ChatGPT, without a separate OAuth gateway. Keep loopback mode and the defaults unchanged; explicit approval and a scoped profile for remote clients; never expose the admin UI.

**Related**: [Spec 132](../132-client-oauth-login/spec.md) and its [design](../132-client-oauth-login/design.md) (browser login for MCP clients, loopback only — everything here builds on it), [Spec 089](../089-remote-access-tunnel/spec.md) (remote access tunnel; this spec is its first slice: bring your own tunnel, no tunnel management), [Spec 108](../108-profiles-v3/) (profiles and client bindings), [Spec 118](../118-pin-visibility-boundary/) (pin is a visibility boundary), [Spec 133](../133-admin-action-audit/) (audit lines). ChatGPT and Cloudflare facts and their sources: [research.md](./research.md).

## Summary

Spec 132 made MCPProxy an OAuth authorization server for its own MCP endpoint, but only for requests that come straight from a loopback peer with a loopback `Host` and no proxy header. A tunnel connector in the same pod (`cloudflared` → `http://localhost:8080`) is a loopback peer, so a tunnel can reach the core, but every request it carries is refused. That is correct for local mode and stays so.

This spec keeps **one listener** and adds a **remote mode**, off by default. While it is on, every request is classified **before routing**, at one choke point in front of everything else: a request is **remote** when it shows any sign of having come through a proxy or tunnel — a `Host` that is not a loopback host, a TCP peer that is not loopback, or any forwarding or tunnel header (`Forwarded`, `X-Forwarded-*`, `X-Real-IP`, `Via`, `CDN-Loop`, any `CF-*` header such as `CF-Connecting-IP` or `CF-Ray`, the configured client-IP header). Everything else is local and is served exactly as today. The classification fails closed: a local caller who sends one of these headers only reduces its own access.

A remote request can reach only an **allow-list**: the per-client MCP address `/mcp/oauth/<client-id>` (token required), `/oauth/{register,authorize,token,wait}` and the two metadata documents. Every other path — plain `/mcp`, `/mcp/all`, `/mcp/s/<server>`, the generic `/mcp/oauth`, the REST API, the Web UI, `/events`, health, and any route added later — answers 404 to a remote request, whatever the rest of the configuration says. Issuer and resource come from one **public HTTPS origin written in the configuration**. The admin approves a remote sign-in from a local surface (Web UI, CLI, tray) by typing the short code the remote browser shows. A remote client is always bound to a named profile **whose own `allow_remote` switch is on** — off by default on every profile, set only by the administrator, and checked on every remote request — and is never an administrator.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Updating changes nothing (Priority: P1)

A user who updates MCPProxy and does not turn on remote mode sees no difference: no new route, no new stored data, no notice, no change in how any request is classified or answered. Loopback browser login (Spec 132) behaves exactly as before, including its refusal of proxied requests.

**Why this priority**: same condition as Spec 132. A remote surface must never appear by accident.

**Independent Test**: with the default configuration, compare the route table and the answers on every route (with and without forwarding headers) with the previous release; they are identical.

**Acceptance Scenarios**:

1. **Given** the default configuration, **When** MCPProxy starts, **Then** it listens only where it listened before and writes no remote-mode data.
2. **Given** `mcp_oauth_enabled` on and remote mode off (never used), **When** a request with `X-Forwarded-For` or a non-loopback `Host` reaches `/oauth/authorize`, **Then** it gets 404 exactly as in Spec 132, and a request with the same headers to any other route is answered exactly as in the previous release.
3. **Given** remote mode on, **When** a local client uses `http://127.0.0.1:8080/mcp/oauth/cursor` with no forwarding header, **Then** its loopback login works exactly as before, with the loopback origin as issuer and resource.

---

### User Story 2 - Connect ChatGPT through my Cloudflare Tunnel (Priority: P1)

Algis runs MCPProxy in a Kubernetes pod with a `cloudflared` sidecar whose ingress points at `http://localhost:8080` (the normal listener). He switches on "Allow remote connection through the tunnel" (`allow_remote`) on a read-only profile `dot-readonly`, creates a client `chatgpt` bound to it, sets the public origin `https://mcp.example.com` and turns remote mode on. In ChatGPT he adds a custom connector with the URL `https://mcp.example.com/mcp/oauth/chatgpt`. ChatGPT discovers the authorization server, registers, and opens a browser window on the public origin. That window shows "Waiting for approval — code `K7QM-4XTP`". Algis runs `mcpproxy oauth requests approve --code K7QM-4XTP` through `kubectl exec` (or types the code in the Web UI through `kubectl port-forward`). The window returns to ChatGPT, which receives tokens and lists the tools of `dot-readonly`. A read-only tool call succeeds.

**Why this priority**: this is the issue.

**Independent Test**: the scripted public client of FR-040 runs the whole flow through a reverse proxy that adds forwarding headers and a public `Host`, and again through a proxy that rewrites `Host` to `localhost` and adds only `CF-Ray`; the manual ChatGPT check of FR-041 confirms the real client.

**Acceptance Scenarios**:

1. **Given** remote mode on with public origin `https://mcp.example.com`, **When** a client fetches `/.well-known/oauth-protected-resource/mcp/oauth/chatgpt` through the tunnel, **Then** `resource` is `https://mcp.example.com/mcp/oauth/chatgpt` and `authorization_servers` is `["https://mcp.example.com"]`, whatever `Host`, `X-Forwarded-Host`, `X-Forwarded-Proto` or `Forwarded` the request carries.
2. **Given** a pending remote sign-in showing code `K7QM-4XTP`, **When** the admin approves it with that code, **Then** the waiting browser is sent to the client's registered redirect URI with a single-use authorization code, the client's `state` and `iss=https://mcp.example.com`.
3. **Given** an approved remote client, **When** it lists tools, **Then** it sees exactly the tools its profile allows, and never a management tool.
4. **Given** an approved remote client, **When** its access token expires, **Then** it refreshes with the rotating refresh token and continues without a new approval.

---

### User Story 3 - The tunnel never reaches anything else (Priority: P1)

Whatever arrives through the tunnel can reach only the remote allow-list. The REST API (even with a valid API key), the Web UI, `/events`, health and metrics, plain `/mcp` and every other routing-mode endpoint answer 404 to a remote request. No setting opens unauthenticated `/mcp` to a remote request.

**Why this priority**: the security boundary of the feature. Without it, remote mode is an admin exposure, and with `require_mcp_auth` off (the default) anyone who knows the hostname could call tools.

**Independent Test**: for every route the main router registers, send a request classified remote by each signal of FR-005 in turn, under each configuration of FR-008; every route outside FR-007 answers 404.

**Acceptance Scenarios**:

1. **Given** remote mode on, **When** a remote request targets `/api/v1/status` (with a valid API key), `/ui/`, `/events`, `/healthz`, `/mcp`, `/mcp/all`, `/mcp/s/github` or `/mcp/oauth` (generic address), **Then** it gets 404 and the core does no other work.
2. **Given** remote mode on with `require_mcp_auth: false`, `anonymous_profile` set and `trusted_hosts: ["*"]`, **When** a remote request calls `tools/list` on `/mcp`, **Then** it gets 404.
3. **Given** remote mode on, **When** a request from `127.0.0.1` with `Host: localhost:8080` carries only `CF-Ray` (a tunnel with a rewritten `Host`), **Then** it is remote and `/api/v1/status` answers 404.
4. **Given** remote mode on, **When** a remote access token is presented on a local request, or a loopback token on a remote request, **Then** it is refused with 401.

---

### User Story 4 - Approve without exposing the admin UI (Priority: P1)

The approval never happens through the tunnel. The remote browser sees only a waiting page with the request's code. The admin sees the pending request on a local surface — Web UI on a local request, `mcpproxy oauth requests` CLI, or the macOS tray notification — with the client, the profile it will get, the redirect host, the requester's reported name (unverified) and the address the tunnel reported (unverified), and approves it by entering the code from the remote browser.

**Why this priority**: consent is the only thing between an internet visitor and a token.

**Independent Test**: start two remote sign-ins for the same client; approve one by code; the other stays pending and its browser never receives a code.

**Acceptance Scenarios**:

1. **Given** pending remote requests, **When** the admin enters a code that matches none of them, **Then** nothing is approved and the wrong code is counted; after 5 wrong codes within 10 minutes every pending remote request is cancelled and each waiting browser is sent `error=access_denied`.
2. **Given** a pending remote request, **When** the admin denies it, **Then** the waiting browser is sent `error=access_denied` with the client's `state`.
3. **Given** a pending remote request, **When** 10 minutes pass, **Then** it expires and the waiting page says so and returns the browser to the client with `error=access_denied`.
4. **Given** the waiting page URL is opened in a different browser (no binding cookie), **Then** it shows the status but never delivers the authorization code.
5. **Given** remote mode on, **When** a remote request calls the consent REST calls or opens the Web UI approval page, **Then** it gets 404.

---

### User Story 5 - Least privilege for remote clients (Priority: P1)

A remote client is always bound to a named profile, locked, and that profile must have `allow_remote` switched on by the administrator. It cannot be "All servers", cannot switch profile, and never gets administrator access or management tools. Switching `allow_remote` off on the profile cuts its remote clients off at the next request. Remote clients are separate from local clients: a remote client has no API key, and a local client cannot be signed in remotely.

**Why this priority**: the issue asks for "a small set of approved tools". A tunnel turns any over-grant into an internet-facing one.

**Independent Test**: try to approve a remote sign-in for a client with no binding, for one bound to "All servers", for one bound to a profile with `allow_remote` off, and for a local client with an API key; all four are refused before the code is checked. Then switch `allow_remote` off on the profile of an approved remote client; its next request is refused.

**Acceptance Scenarios**:

1. **Given** profile `dot-readonly` with two servers, **When** the remote client calls a tool of a third server, **Then** the call is refused exactly as for a pinned agent token.
2. **Given** a remote client, **When** it calls any built-in outside the FR-022 allow-list (`upstream_servers`, `quarantine_security`, `profiles`, `set_profile`, `credentials`, `list_registries`, `search_servers`, `code_execution`, …), **Then** that tool is not listed and a direct call is refused.
3. **Given** `require_mcp_auth` off and no `anonymous_profile`, **When** the admin binds the remote-only client to a named profile, **Then** the binding guard does not refuse it (FR-023); the same binding for a local client is still refused as today.
4. **Given** no profile has `allow_remote` on, **When** the admin tries to create a remote client or approve a remote sign-in, **Then** it is refused with "No profile allows remote connections — switch on 'Allow remote connection through the tunnel' on the profile this client should use", and nothing is changed.
5. **Given** an approved remote client bound to `dot-readonly`, **When** the admin switches `allow_remote` off on `dot-readonly`, **Then** the client's next MCP request gets 403 and its next refresh gets `invalid_grant` without rotating anything; open remote streams are closed; **When** the admin switches it back on, **Then** the kept grant works again (OQ-17).
6. **Given** an approved remote client, **When** its profile is renamed, **Then** access continues under the new name with the switch unchanged; **When** the profile is deleted or force-deleted, or the client is rebound, **Then** the next request is checked against the new state: no profile or a profile with `allow_remote` off → refused; a rebind to a profile with `allow_remote` off is itself refused.
7. **Given** an existing install with profiles, **When** it is upgraded, **Then** no profile has `allow_remote` on, including the default profile.

---

### User Story 6 - Revoke and switch off (Priority: P2)

The admin can revoke one remote login, a whole remote client, or switch remote mode off. Switching off stops every remote token at once; grants are kept and come back when it is switched on again. Revoking is permanent. A tunnel left running after remote mode is switched off reaches nothing (OQ-16).

**Independent Test**: revoke a grant while its client holds an open MCP session; the next message on that session is refused. Switch remote mode off; remote requests get 404 on every path within one second.

**Acceptance Scenarios**:

1. **Given** an open remote session, **When** its grant is revoked, **Then** the next request on that session gets 401 (no restart).
2. **Given** remote mode on, **When** it is switched off by config reload, **Then** open remote streams are closed, pending remote requests are cancelled, every remote request gets 404 on every path (FR-025a), and turning it on again restores the kept grants.

---

### User Story 7 - See what remote clients did (Priority: P2)

Every remote MCP request is an activity row marked with origin `remote`, the client id, the credential kind `oauth` and the grant id. Sign-in events (registration, request, approval, denial, wrong code, token exchange, refresh, replay, revoke) are recorded. Unauthenticated and refused remote requests are counted, not logged one by one. The doctor lists remote-mode warnings.

**Independent Test**: run the scripted flow, then filter the activity log by origin `remote` and compare with the calls made.

### Edge Cases

- **Tunnel rewrites `Host`** (e.g. `cloudflared` `httpHostHeader: localhost`): the request is still remote because Cloudflare always adds `CF-Ray`, which a Cloudflare customer cannot remove (research.md R9, R10). Issuer and resource come from config, so the rewrite does not change them.
- **A proxy or tunnel that both rewrites `Host` to a loopback host and sends none of the FR-005 headers, from a loopback peer**: indistinguishable from a local caller and served as local. This is the one residual case (threat model). The docs' setup check (FR-036) and the doctor (FR-035) exist to catch it.
- **A tunnel pointed at the Unix socket or named pipe** (`cloudflared` supports `unix:` services): the socket normally bypasses the API key; the header rule (FR-005 (d)) applies there too, so tunnel traffic is remote. A socket tunnel that strips every header is the same residual case as above.
- **cloudflared in another pod**, main listener on a pod or cluster address: the peer is not loopback, so every request it carries is remote. Note that every other non-loopback caller (kubelet probes, LAN browsers) is remote too while remote mode is on (OQ-15).
- **Kubernetes probes** on the pod address are remote and get 404 on health routes; the docs use an `exec` probe that runs inside the container against the loopback listener (a `tcpSocket` or `httpGet` probe connects to the pod IP and cannot reach a loopback bind).
- **A reverse proxy the user runs in front of the Web UI** (nginx with `trusted_hosts` / `trusted_proxies`): while remote mode is on, its requests are remote and the Web UI and REST API are unreachable through it. The doctor says so (FR-035); OQ-15 records the trade-off.
- **Public origin changes**: grants bound to the old resource are revoked (FR-025) and open remote streams are closed; restoring the old origin does not revive them. The client signs in again.
- **Several tunnel replicas**: all reach the same listener; no state lives in the connector.
- **Clock skew** between pod and client: code and token expiry tolerate 60 seconds.
- **ChatGPT keeps the authorization window open only for a limited time** (not documented; see research.md): if it closes before approval, the request expires unused and the user starts again.
- **Approval code typed on the wrong request**: codes are unique among pending requests; a code matches at most one.
- **Profile deleted or emptied while a remote client is bound**: the client is deny-all (Spec 108 dangling rule) and the doctor warns.
- **Two sign-ins in tabs of one browser**: each request has its own binding cookie (name derived from the request handle), so the second does not break delivery to the first.
- **Registration evicted by the cap before first use**: ChatGPT reuses its registration; sign-in then fails with `invalid_client` and the docs say to remove and re-add the connector.
- **Registration flood**: pending remote registrations and requests have their own caps, separate from loopback, so a flood never blocks local sign-in.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration and defaults**

- **FR-001**: A new configuration block `remote_oauth` (personal edition only) holds: `enabled` (default `false`), `public_origin` (required when enabled; `https://` scheme, host, optional port, no path, query, fragment or userinfo; the host must not be a loopback name or address, so the public issuer can never equal a loopback issuer), `redirect_uris` (exact allow-list for remote registrations, default in FR-026), `client_ip_header` (optional, see FR-031). There is no separate listen address: remote traffic arrives on the existing listener. Env overrides follow the existing `MCPPROXY_*` pattern and are process-only.
- **FR-002**: Remote mode requires `mcp_oauth_enabled` to be on. Enabling remote mode with it off, with a non-HTTPS or malformed `public_origin`, with an empty `redirect_uris`, or in the server edition is a configuration error naming the field; the core refuses to start (or a reload is rejected and the previous configuration stays) rather than serving a partial surface.
- **FR-003**: With `remote_oauth.enabled` false and remote mode never used (no FR-025a marker), nothing is created, stored, shown or logged for remote mode, no request is classified, and every existing route answers as in the previous release, with or without forwarding headers (pinned by a test).
- **FR-004**: Every `remote_oauth` field takes effect on config reload without restart. Turning remote mode on starts classifying the next request; requests already in progress keep the classification they had.

**Classification and the remote choke point**

- **FR-005**: While remote mode is on (and while FR-025a applies), every request on every listener — TCP, Unix socket and Windows named pipe — is classified once, before any other handler (before DNS-rebinding host validation, API-key or token checks, CORS, the Spec 132 gate and the router). A request is **remote** if any of these hold, otherwise **local**:
  - (a) its authority is not a **strict loopback authority**. A strict loopback authority is `host` or `host:port` where `host` is exactly `localhost` (case-insensitive, no trailing dot), an IPv4 literal in `127.0.0.0/8` in dotted-decimal form, or `[::1]`; `port`, if present, is 1–5 decimal digits with a value 1–65535; nothing else (no userinfo, no `*.localhost`, no trailing dot, no IPv4-mapped or other IPv6 forms, no percent-encoding). The rule is checked on every authority the request carries: the `Host` header field as received (each one if there are several, which is itself remote), the authority of an absolute-form request target, and HTTP/2 `:authority`; a missing authority is remote on TCP, and when the request carries more than one of these they must all be equal (compared case-insensitively as strings, no port defaulting), otherwise it is remote. This is a new strict function, not `httpx.IsLoopbackHost`, which accepts forms this rule must refuse. `trusted_hosts` does not make an authority local.
  - (b) the request target is not in origin form (`/path…`): absolute-form, authority-form (`CONNECT`) and asterisk-form (`OPTIONS *`) requests are remote.
  - (c) on a TCP listener: the peer address is not loopback.
  - (d) the request carries any header named `Forwarded`, `Via`, `X-Real-IP`, `True-Client-IP`, `CDN-Loop`, any name starting with `X-Forwarded-`, any name starting with `CF-`, or any client-IP header name that `remote_oauth.client_ip_header` has ever held on this install (FR-025a keeps them). Presence counts, whatever the value (an empty value included); names are compared case-insensitively on the received names, before any canonicalisation that could merge or drop them. `trusted_proxies` does not make such a request local.
  On the socket and named pipe, (a), (b) and (d) apply; a missing `Host` there is local, because first-party IPC clients use `Host: localhost` (Go CLI) and any other `Host` is remote. The lists in (a) and (d) can be extended but not narrowed. The classification is fixed for the request and is never revised by a later handler.
- **FR-005a**: Remote-mode behaviour that a handler cannot enforce is set on the server itself while remote mode is on or FR-025a applies: the server does not answer `OPTIONS *` on its own (it reaches the choke point and is remote by (b)); with remote mode never used, today's `OPTIONS *` answer is kept. A refused remote request (404, 401, 429) is answered without any handler reading, parsing or processing its body. At the transport level, on HTTP/1.x the connection is taken over, the response is written with `Connection: close`, the write side is half-closed so the response is delivered, and bytes still arriving are discarded unread for at most 1 second (a time-bounded lingering close; no byte cap, so a queued upload cannot cut the linger short), then the connection is closed; the server's own end-of-request body drain never runs. A client whose upload outlasts the linger may see a connection reset instead of the response — the request is refused either way; on HTTP/2 the stream is reset right after the response. Every remote request has a read deadline set at the choke point (header-to-end-of-body 30 s, except an authenticated remote MCP stream), whatever the global `http_read_timeout`.
- **FR-006**: A local request goes through exactly the handler chain it goes through today; remote mode adds no other check to it. A remote request never reaches that chain: the choke point hands it to a separate **remote router** that contains only the FR-007 routes. A remote request that does not match an FR-007 method and path gets 404 with no further work (no body read, no storage access, no logging beyond the FR-034 counter).
- **FR-007**: The remote router serves only:
  - `GET|POST|DELETE /mcp/oauth/<client-id>` (Streamable HTTP), authenticated per FR-021;
  - `GET /.well-known/oauth-protected-resource/mcp/oauth/<client-id>`;
  - `GET /.well-known/oauth-authorization-server`;
  - `POST /oauth/register`, `GET /oauth/authorize`, `POST /oauth/token`;
  - `GET /oauth/wait` (the waiting page, FR-014).
  Everything else is not served to a remote request, in particular: the generic `/mcp/oauth`, `/mcp`, `/mcp/all`, `/mcp/s/<server>`, every other `/mcp/*` routing endpoint, `/api/*` (the Spec 132 consent REST calls included), `/ui/*` (the `/ui/authorize` consent page included), `/events`, `/metrics`, `/healthz` and other health routes, `/.well-known/openid-configuration`, `OPTIONS` on any path, and any route added to the main router later.
- **FR-008**: The boundary is closed by default and is covered by a mandatory test. (1) The main router's routes are registered through one inventory that the test enumerates; the test sends every registered route (each method, and a sample path for each subtree pattern) plus unknown paths as a remote request under each FR-005 signal, and expects 404 for everything outside FR-007. A route registered outside the inventory fails a source guard test. (2) The test repeats under each of these configurations: `require_mcp_auth` false and true, `anonymous_profile` set, `trusted_hosts: ["*"]`, non-empty `trusted_proxies`, `enable_web_ui` on, each `routing_mode`, `enable_skills` on. No configuration may make a non-FR-007 route answer a remote request, and nothing may make unauthenticated MCP reachable to a remote request.
- **FR-009**: Remote requests share the listener's header timeout and header-size limit (classification needs the headers). The remote router adds: request-body limits per route (16 KiB for register and token, none accepted on GET routes), a processing deadline for every non-streaming remote route, and the in-flight cap of FR-027.

**Origin, metadata and resource**

- **FR-010**: For a remote request the issuer is `public_origin` and the resource of `/mcp/oauth/<client-id>` is `public_origin + "/mcp/oauth/<client-id>"`. Both come from configuration only; `Host`, `X-Forwarded-*`, `Forwarded` and the TLS state of the request are never used to build them. A local request keeps the Spec 132 loopback origin.
- **FR-011**: The authorization-server metadata returned to a remote request has the Spec 132 shape with remote endpoints and adds `authorization_response_iss_parameter_supported: true`; every authorization response from the remote flow (success and error redirects) carries `iss` equal to the issuer (RFC 9207). ChatGPT requires this to use its stable redirect URI (research.md R3).
- **FR-012**: Protected-resource metadata is served for any syntactically valid client id, so an unregistered visitor cannot list clients. `/oauth/authorize` does reveal to a registered caller whether an id names an eligible remote client (waiting page) or not (one generic error page for unknown, local-only and unbound ids). This is accepted: as in Spec 132 a client address is not a secret and grants nothing; authorize is rate limited.
- **FR-013**: `scope` values are accepted and not used for access decisions; `offline_access` is accepted. The metadata advertises no OpenID scopes. Access is always the bound profile.

**Remote sign-in and consent**

- **FR-014**: A valid remote authorization request (known remote client, registered redirect URI from the allow-list, `code_challenge_method=S256`, `resource` equal to the client's remote resource) creates a pending **remote authorization request** (10-minute life) with a random **user code** of 8 characters from an unambiguous alphabet, shown as `XXXX-XXXX`, unique among pending requests. The browser is redirected to `/oauth/wait?request=<handle>` on the public origin and receives a `__Host-` cookie whose name is derived from the request handle (so two pending requests in one browser do not overwrite each other), `Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/`, no `Domain`, expiring with the request (plus the FR-015 grace period), holding a 256-bit random secret whose hash is stored on the request. The user code is drawn uniformly from a cryptographic generator (8 symbols from a 32-symbol alphabet, 40 bits); the request handle is 256-bit random.
- **FR-015**: The waiting page is a static HTML page with no script, a strict CSP, `frame-ancestors 'none'`, `no-store`, and periodic refresh. It shows the client's display name, the reported name labelled unverified, the redirect host, the user code and the time left, and nothing about servers, profiles or other clients. Display text from registration (client name) is HTML-escaped; every response from the page and its redirects carries `Referrer-Policy: no-referrer`. When the request is decided it redirects (only when the binding cookie matches, and only if the stored redirect URI is still in `remote_oauth.redirect_uris` — otherwise it shows "cancelled" and redirects nowhere) to the stored redirect URI with `code` or `error=access_denied`, the client's `state` and `iss`. Without the cookie it shows status only. A decided, expired or cancelled remote request is kept (redirect URI, `state`, outcome, cookie hash; no code once delivered) for 10 more minutes so the waiting page can still return the browser to the client with the outcome; after that the page says the request is unknown.
- **FR-016**: Remote requests can be approved only from local requests: the Spec 132 consent REST calls (used by the Web UI), a new CLI `mcpproxy oauth requests list|show|approve|deny` (over the socket or a local TCP request), and the macOS tray notification. Approval of a remote request requires the user code. The CLI approves by code alone (`approve --code K7QM-4XTP`; the code identifies the request); REST and Web UI send the request id and the code, and a mismatch is refused. Wrong codes are counted across all remote requests: 5 within 10 minutes cancel every pending remote request. Only authenticated local approval submissions (administrator REST with its CSRF protection, CLI, tray) are counted; nothing on the remote router can submit a code, and a repeated submission of the same wrong code for the same request counts once. For a remote request the approve and deny answers never contain the redirect URL or the authorization code; the code is delivered only to the waiting browser that holds the binding cookie (FR-015). (Spec 132's loopback approval, which returns the redirect URL to the consent page, is unchanged.)
- **FR-017**: The local approval view shows: client id and display name, bound profile (and its `max_tier`), redirect host, reported name (unverified), requester address as reported by `client_ip_header` (FR-031, labelled "reported by the tunnel, unverified") or "unknown", time requested, and whether the client already has remote logins.
- **FR-018**: Approval is refused before the code is checked if the client is not a remote client, has no binding, is bound to "All servers", to a profile that does not exist, or to a profile with `allow_remote` off; the refusal message says which (FR-020a). Profile choice at approval, where offered, lists only profiles with `allow_remote` on. A remote request is decided once, as in Spec 132 (`pending → approved | denied | expired | cancelled`).
- **FR-019**: A new pending remote request emits the existing `oauth.authorization_pending` SSE event with a `remote: true` field (delivered only to local `/events` subscribers, since `/events` is not served remotely); the tray notification says "Remote sign-in request for <client> — code shown in the requesting browser".

**Clients, profiles and tokens**

- **FR-020**: A **remote client** is a Clients hub client marked remote at creation (`mcpproxy client add <id> --remote --profile <name>`, Web UI, REST). It has no API key and can hold only remote grants; a local client cannot hold remote grants. Its binding is a named profile in `locked` mode whose `allow_remote` is on (FR-020a); "All servers", `switchable` and a profile with `allow_remote` off are refused, at creation, at rebinding and at approval (FR-018). Every existing path that issues or rotates an API key, reconnects a client, or changes bindings in bulk refuses a remote client or a change that would break these rules.
- **FR-020a**: Profiles gain a field `allow_remote` (boolean, default `false`; UI label "Allow remote connection through the tunnel"). It is set only from administrator contexts — admin REST, CLI, Web UI and macOS profile editors, and the `profiles` built-in for administrator callers; agent tokens and remote clients cannot set it (and remote clients never see the `profiles` built-in, FR-022). No migration, upgrade, default or template switches it on; the default profile is never switched on automatically. Remote access needs both switches: global remote mode (FR-001) and the bound profile's `allow_remote`. The check runs at **every** use, not only at approval: every remote MCP request, every remote refresh and every code exchange resolves the client's current binding to its current profile and refuses when there is no binding, the profile does not exist (deleted, force-deleted, dangling after a rename that did not carry the binding), or its `allow_remote` is off — MCP requests get 403 with a JSON-RPC error naming the reason, refresh and code exchange get `invalid_grant` with no state change, and open remote streams of that client are closed. A profile rename keeps the switch and the binding follows the rename as Spec 108 bindings do. `allow_remote` is never replaced by a whole-profile save: a profile update (REST, CLI, `profiles` built-in, Web UI, macOS) that omits it leaves it unchanged, and an update that sets it must also carry the value it expects to replace (`allow_remote_base`); if the stored value differs, the whole update is refused with 409 and nothing is saved. So an editor opened before a pause can neither drop nor restore the switch, and editors that do not know the field leave it alone. Switching the field off keeps grants (they are refused while it is off and work again when it is switched back on, like the global switch, FR-025; OQ-17). The access explainer (`profiles explain`, effective-tools) reports for a remote client whether remote access is allowed, or which switch blocks it.
- **FR-021**: A remote access token authenticates to the client `AuthContext` of Spec 132 with the profile pin bound per Spec 118, never to an administrator context. It is accepted only on a remote request, only on its own `/mcp/oauth/<client-id>`, only while remote mode is on, and only if its grant's resource equals the current configured resource. A loopback (Spec 132) token, an API key or an agent token presented on a remote request is refused with 401. Remote codes, access tokens and refresh tokens carry their own prefixes (`mcp_rac_`, `mcp_rat_`, `mcp_rrt_`), distinct from Spec 132's. Whenever remote mode is on or FR-025a applies, the choke point refuses with 401 any **local** request that carries a remote-prefixed credential anywhere a credential is read (`Authorization`, `X-API-Key`, `apikey` query) — before the local chain runs, so no local fallback (anonymous `/mcp` under `require_mcp_auth: false`, the socket's administrator context, the Spec 132 off-state legacy handler) ever sees it.
- **FR-022**: The remote tool surface is an allow-list, not a deny-list. It offers only: `retrieve_tools`, `describe_tool` and `call_tool_read|write|destructive` scoped to the profile; or, when the main `routing_mode` is `direct`, the profile's direct tools and `describe_tool`; plus `read_cache` for cache keys returned to the same grant (so truncated results stay readable), plus the read-only skills built-ins (`retrieve_skills`, `load_skill`, `read_skill_file`) when `enable_skills` is on, within the profile's reach. When the main `routing_mode` is `code_execution`, the remote surface uses the `retrieve_tools` set. Every other built-in — `upstream_servers`, `quarantine_security`, `profiles`, `set_profile`, `credentials`, `list_registries`, `search_servers`, `code_execution`, and any built-in added later unless added to this list — is neither listed nor callable.
- **FR-023**: The binding guard (`binding_bypassable_without_auth`) does not count a remote-only client's binding as bypassable: a remote request reaches MCP only with that client's remote token (FR-006–FR-008, FR-021), and a local request can never act as a remote-only client because the client has no local credential. This exception is covered by the FR-008 test. `anonymous_profile` and `require_mcp_auth` have no effect on remote requests; their local meaning is unchanged.
- **FR-024**: Codes, access and refresh tokens keep the Spec 132 formats (except the remote prefixes of FR-021), lifetimes and rules (code 60 s single-use; access 1 h; refresh rotated on every use, 30 days sliding, replay revokes the grant). Remote grants also have an absolute lifetime of 90 days, after which the client must sign in again. Tokens are bound to the public resource and issuer stored on the grant, and every code, grant and refresh token records its origin (`local` or `remote`). The token endpoint checks the request's classification against that origin **before** any consumption, rotation or replay detection: a remote code or refresh token presented on a local request, or a loopback one on a remote request, gets `invalid_grant` and changes no state (the code is not consumed, nothing rotates, no replay revocation fires). Issuer equality is never used to decide this.
- **FR-025**: Revoking a remote grant or client, forgetting a client, switching remote mode off, or changing `public_origin` stops the affected tokens on the next request and closes the affected open remote streams (including SSE responses already in progress). Changing `public_origin` revokes every remote grant bound to the old resource permanently and cancels every pending or approved-but-unexchanged remote request and its outstanding code, so restoring the old origin revives nothing. A code exchange also checks that the code's stored resource equals the currently configured resource. Switching remote mode off (and `oauth remote reset`) also cancels every pending and approved-but-unexchanged remote request and invalidates its code; each remote code records the remote-mode generation it was issued in, and an exchange — including one already in flight when the switch happens — succeeds only if that generation is still current. Removing an entry from `redirect_uris` cancels pending and approved-but-unexchanged requests whose redirect URI it was, and both the waiting page and the code exchange re-check the current list. More generally, no remote response sends the browser to a **client callback** whose registered redirect URI — compared before `code`, `error`, `state` or `iss` are added — is not in the current `redirect_uris`; this includes error redirects from `/oauth/authorize` for an old registration, which get an error page with no redirect instead. The redirect from `/oauth/authorize` to the public origin's own `/oauth/wait` is not a client callback and is unaffected. Switching off and on again (same origin) restores kept grants; revoke and forget are permanent.
- **FR-025a** (OQ-16): The first time remote mode is switched on, a persistent **remote-mode marker** is written. The marker also records every `client_ip_header` name ever configured, so FR-005 (d) keeps recognising them after the field is changed or the `remote_oauth` block is removed. While the marker exists and remote mode is off — whether `enabled` is false or the block is missing — requests are still classified (FR-005) and every remote request gets 404 on every path, so a tunnel left running after switching off reaches nothing. `mcpproxy oauth remote reset` (local only, refused while remote mode is on) revokes every remote grant, removes the remote marker from every remote client and deletes the marker; after it, the install behaves as never used (FR-003).

**Registration and abuse limits**

- **FR-026**: `POST /oauth/register` on a remote request accepts only redirect URIs that exactly match an entry of `remote_oauth.redirect_uris` (scheme, host, port, path; no prefix or wildcard; `https` only; entries and registered URIs carry no query or fragment). Default list: `https://chatgpt.com/connector_platform_oauth_redirect`, `https://claude.ai/api/mcp/auth_callback` and `https://claude.com/api/mcp/auth_callback` (the last is inferred and is checked before it ships; if it cannot be confirmed it is left out of the default). Other registration rules are Spec 132's (public clients, `none` auth method, two grant types, 16 KiB body).
- **FR-027**: Remote registrations, pending remote requests and remote rate-limit buckets are separate from the loopback ones. Limits: at most 50 remote registrations without a grant, with no time expiry (ChatGPT registers when the connector is added and may authorize days or weeks later); when the cap is reached the least recently used is dropped. A registration moves out of this pool only when a grant is stored for it (token exchange), and is kept while that grant exists; an approval whose code is never exchanged leaves it in the pool. At most 5 pending remote requests in total and 2 per client. Per-endpoint budgets for register, authorize and wait. At the token endpoint only failed requests (unknown client, bad or reused code, bad refresh MAC, PKCE failure) draw from the shared failure budget; a refresh that presents an authentic refresh token is limited only by its grant's budget, so unauthenticated traffic cannot make an approved client fail its refresh. A code exchange is a new sign-in: it is refused while the failure budget is spent, and charges it only if it fails. Admission runs before any storage read, write or shared lock: a request that does not pass the stateless refresh-token MAC check of Spec 132 must first reserve a failure slot (refunded if the request succeeds), so a concurrent burst cannot pass on one remaining slot; and at most 4 such token-endpoint requests (those without an authentic refresh token) are in flight at once across all remote traffic, further ones get 429 immediately; this cap counts nothing else. A remote flood cannot exhaust the loopback limits, and a local caller that adds a forwarding header is charged to the remote buckets.
- **FR-028**: Every remote MCP request without a valid token gets 401 with `WWW-Authenticate: Bearer resource_metadata="<public_origin>/.well-known/oauth-protected-resource/mcp/oauth/<client-id>"` and no upstream work, profile resolution or tool index access.
- **FR-029**: Authenticated remote MCP traffic has a per-grant request budget (default 120 requests per minute) in addition to existing per-server limits, and a cap on open streams (at most 4 open streaming responses per grant and 32 across all remote grants, counting every response that stays open — a GET SSE stream and a POST answered with an SSE stream alike; a request that would open one beyond the cap gets 429). Admission happens before dispatch: every remote MCP GET, and every POST that the transport may answer with a stream, reserves a slot before any tool runs; with no slot free it gets 429 and nothing is dispatched. The slot is released when the response ends, whether or not it streamed. Register, authorize and wait have per-endpoint concurrency caps of their own; the waiting page's periodic refresh is budgeted per request handle.
- **FR-030**: Client ID Metadata Documents are not supported in this slice; the metadata does not advertise them (slice 5).
- **FR-031**: When `client_ip_header` is set (e.g. `CF-Connecting-IP`), its value on a remote request is used for per-address rate limits and for display. The header must hold exactly one address (as `CF-Connecting-IP` does); if `X-Forwarded-For` is configured, only its rightmost entry is used; any other value counts as "unknown". Any caller can send this header, so the value is never trusted for anything but bucketing and display: per-address limits apply in addition to the per-endpoint budgets of FR-027, and a spoofed value can at worst move a caller between per-address buckets; it cannot exceed the per-endpoint budgets. Without the header, remote traffic shares one budget per endpoint and the address is "unknown" — for `/oauth/token` that shared budget is the failure budget of FR-027 only. The address never affects authorization or classification beyond FR-005 (d).

**Activity, audit and doctor**

- **FR-032**: Activity rows of remote MCP requests carry `origin: remote`, the client id, credential kind `oauth` and the grant id; the activity list, export, CLI and Web UI can filter by origin. Rows never contain codes, verifiers, tokens, cookies or user codes.
- **FR-033**: Remote sign-in events are recorded: registration, request created, approval (with the approving local actor and "code matched"), denial, wrong code, expiry, cancellation, token exchange, refresh, refresh replay, revoke. Audit lines (Spec 133) caused by a remote token use a new caller kind `oauth` keyed by grant id.
- **FR-034**: Remote requests that are refused (404 outside the allow-list, 401, 429) are counted per minute by reason and by the FR-005 signal that classified them, not logged per request.
- **FR-035**: The doctor gains a `remote_oauth` section (shown while remote mode is on or the FR-025a marker exists): mode and origin; counts of remote requests in the last 24 hours by classifying signal; and warnings for: (1) the main `listen` address not loopback, or non-empty `trusted_hosts` or `trusted_proxies` — requests from LAN clients and local reverse proxies are now remote and get only the allow-list (OQ-15); (2) remote mode on for more than an hour with no request ever classified remote — the tunnel may be stripping every header and rewriting `Host`, which makes its traffic local (threat model); (3) remote mode on while `require_mcp_auth` is off — the residual case of (2) would then expose unauthenticated `/mcp`; (4) a profile with `allow_remote` on whose `max_tier` allows write or destructive tools (whether or not a remote client is bound to it yet); (4a) a profile with `allow_remote` on while global remote mode is off (informational); (5) grants whose resource no longer matches the origin; (6) pending-request cap hits in the last hour; (7) remote mode off with the FR-025a marker present (tunnel traffic still refused; `mcpproxy oauth remote reset` restores the previous behaviour).

**Documentation and acceptance**

- **FR-036**: `docs/features/remote-oauth.md` covers: the security model and the classification rule; a Kubernetes example with a `cloudflared` sidecar whose ingress is `http://localhost:8080`, the main listener on loopback, admin through `kubectl exec` / `kubectl port-forward`, an `exec` probe run inside the container against the loopback listener (not `tcpSocket` or `httpGet`, which connect to the pod IP); an HTTP ingress service only (`http://localhost:8080`), never a `tcp://` service, which carries raw bytes with no tunnel headers; a mandatory **setup check** after the tunnel is up — `curl -i https://<public-origin>/api/v1/status` must answer 404 and `https://<public-origin>/mcp` must answer 404; any other answer means the tunnel's traffic is classified local and the tunnel must be stopped; a recommendation to turn `require_mcp_auth` on with remote mode; the ChatGPT setup with its plan and surface limits (research.md); Claude custom connectors; how to revoke, switch off and reset.
- **FR-037**: The Spec 132 loopback behaviour, its tests and its gate script stay unchanged for local requests. A remote grant never writes Spec 132's `oauth_ever_used` marker; the loopback off-state (legacy handler while never used locally) depends only on loopback grants. Remote mode uses its own marker (FR-025a), read only by remote-mode code.

### Acceptance tests

- **FR-040 (scripted)**: `scripts/test-remote-oauth-e2e.sh` builds the core, starts it with remote mode on, and runs the flow through two reverse proxies on loopback pointed at the main listener: proxy A adds `X-Forwarded-For`, `X-Forwarded-Proto: https`, `CF-Connecting-IP`, `CF-Ray` and the public `Host`; proxy B rewrites `Host` to `localhost:<port>` and adds only `CF-Ray` (the `httpHostHeader` case). Through each, a scripted public client: discovers (401 → resource metadata → AS metadata, all with the configured origin); registers with an allow-listed `https` redirect URI; authorizes and reads the user code from the waiting page; the script approves with the code through the CLI as a local request; the waiting page redirects with `code`, `state` and `iss`; the client exchanges the code, lists tools (profile only), calls a read tool (succeeds) and a tool outside the profile (refused); refreshes, replays the old refresh token (grant revoked), signs in again, is revoked through the CLI while a session is open (next request 401, and an SSE response in progress is closed within 1 second). Two sign-ins started in tabs of one browser both complete. Negative checks: every route of the main route table through each proxy → 404 except FR-007, with `require_mcp_auth` off and a valid API key; a remote token on a local request → 401; a loopback token through a proxy → 401; a wrong code five times → cancelled; `allow_remote` switched off on the bound profile → next MCP request 403, refresh `invalid_grant` with the refresh token still usable after it is switched back on, open stream closed; approval with no remote-enabled profile → refused with the FR-020a message; profile delete and rebind → refused at the next request; remote mode switched off → every path through the proxies 404 (FR-025a); `oauth remote reset` → previous-release answers. The same script runs with remote mode never enabled and checks FR-003.
- **FR-041 (manual)**: a recorded check with a real ChatGPT custom connector (plan named in the record) through Cloudflare Tunnel with `cloudflared` pointed at `http://localhost:8080`: run the FR-036 setup check, add the connector, approve by code, call a read-only tool from ChatGPT on the web. Record the request headers that arrive (names only) and which FR-005 signal classified them. Then try the same connector from the ChatGPT iOS or Android app and record what happens; OpenAI's help center says custom MCP connectors are web-only (research.md R7), so a failure there is documented as a ChatGPT limitation, not a bug. Record whether the "Dots" feature named in the issue can use it (unverified at spec time).

### Key Entities

- **Remote mode configuration**: `remote_oauth` block (FR-001); personal edition only.
- **Request classification**: `local` or `remote`, decided once per request at the choke point (FR-005), carried on the request context for the remote router, activity and counters.
- **Remote client**: Clients hub client with the remote marker, a locked named-profile binding (profile with `allow_remote` on) and no API key.
- **Profile `allow_remote`**: per-profile boolean, default false, administrator-set (FR-020a).
- **Remote authorization request**: Spec 132 authorization request plus user code, binding-cookie hash, wrong-code count, requester address (display only); memory only, 10 minutes.
- **Remote grant**: Spec 132 grant whose resource and issuer are the public ones, plus origin `remote` and absolute expiry.
- **Remote-mode marker**: persistent record that remote mode was used (FR-025a).
- **Remote counters**: per-minute refusal counts by reason and classifying signal, for the doctor.

## Threat model

Attacker: anyone on the internet who knows the tunnel hostname (assume it is public; certificate transparency logs list it). The tunnel delivers their requests to the core's normal listener.

**The boundary is a classification, not a socket.** Every request is remote unless it looks exactly like a direct local request: loopback peer, loopback `Host`, and none of the FR-005 headers. Fail-closed means a mistake in a header value never opens anything; the only way in is to look local. Cloudflare always sends `CF-Ray` to the origin and does not let customers remove `cf-` headers (research.md R9, R10), so Cloudflare Tunnel traffic is remote even when `cloudflared` rewrites `Host` to `localhost`. A remote request reaches only the FR-007 allow-list; the admin surfaces and unauthenticated MCP are not routed for it under any configuration (FR-006, FR-008).

**Before any approval, the attacker can:**
- Read the two metadata documents. They reveal that an OAuth server exists and its endpoints. After registering, the attacker can learn at authorize whether a guessed client id is an eligible remote client (FR-012); the id grants nothing by itself.
- Register clients, but only with redirect URIs from the allow-list (FR-026), so any code is delivered to the allow-listed vendor (e.g. chatgpt.com), not to the attacker. Registrations are capped (FR-027).
- Start sign-ins, creating pending requests the admin will see. Using their own ChatGPT account (which would receive the code) they would need the admin to approve their request. The admin approves by typing the code shown in **the admin's own** browser window; the attacker's request has a different code, so an attacker cannot ride on a legitimate sign-in that is happening at the same time. Residual risk: social engineering — "please approve code XXXX-XXXX", or a phishing link that opens a genuine authorization page on the real public origin in the admin's own browser, so the admin sees a real code for the attacker's request. The approval view shows the client, redirect host, requester's reported address and time to help, and the docs say to approve only a sign-in **you started yourself from the client's own UI** and whose code you are looking at.
- Flood pending requests and registrations: bounded caps make new remote sign-ins temporarily unavailable and can evict registrations not yet approved (a denial of service of new remote sign-in only); approved clients keep refreshing (FR-027), and loopback sign-in and everything local are unaffected. Per-address limits use a header the attacker can set, so they only spread budgets; the per-endpoint budgets hold (FR-031).
- Probe MCP and token endpoints: 401/400 with no upstream work (FR-028); tokens are 256-bit random; budgets apply.
- Hit any other path: 404 (FR-006, FR-007), with no body read and no storage access.
- Hold connections open: bounded by the listener's existing 60-second header timeout and the remote router's body limits, deadlines and in-flight cap (FR-009, FR-027). The listener is shared, so a slow-header flood competes with local traffic for connections until the header timeout; this is the same exposure as any reverse-proxied deployment today and is bounded by the tunnel's own connection handling.
- Send a forged `Host: localhost` or omit headers: not possible through Cloudflare (the edge adds `CF-Ray` and `CF-Connecting-IP`; the attacker cannot remove them), so the request stays remote.

**After an approval, an attacker who steals a remote access token** (e.g. a breach at the client vendor) can call the bound profile's tools for at most 1 hour; with a refresh token they can continue until the legitimate client refreshes, at which point the replay revokes the grant (FR-024). Revocation stops either at once (FR-025).

**The approved client itself** (ChatGPT, or a prompt injection inside it) can do anything the profile allows within its `max_tier`. This is the inherent risk of the feature; mitigations are the mandatory named profile with its own `allow_remote` switch (FR-020, FR-020a), no management tools or `code_execution` (FR-022), ChatGPT's own confirmation for tools without `readOnlyHint` (research.md R8), the doctor warning for write-capable remote profiles (FR-035), and the activity log (FR-032). Tool responses go to the vendor's cloud; sensitive-data detection applies as for local traffic.

**The per-profile switch (`allow_remote`, FR-020a)** limits *which* tool sets can ever be reached through the tunnel: a profile the administrator never marked cannot be bound to a remote client, so a mistaken binding or approval cannot expose it, and switching one profile off cuts every remote client on it at the next request without touching global remote mode or other profiles. It does not limit what an approved client does inside a marked profile, does not protect against the administrator marking a broad or write-capable profile (the doctor warns, FR-035 (4)), and does not replace global remote mode or the classification boundary — a request classified local is not checked against it.

**A local process** can make its requests remote by adding a header or using a non-loopback `Host`; it then gets only the remote surface and needs a remote token. It can present a stolen remote token on a remote-looking request and get what the remote client gets — no more than it would get through the tunnel. It gains nothing it does not already have locally.

**Header-based boundary — specific cases:**
- *Tunnel rewrites `Host`* (`httpHostHeader`, `originRequest.httpHostHeader`, nginx `proxy_set_header Host localhost`): still remote through any FR-005 header the tunnel or edge adds. For Cloudflare this is `CF-Ray` at least.
- *`trusted_hosts` / `trusted_proxies`*: neither makes a request local while remote mode is on. The earlier open item — a proxy listed in `trusted_proxies` that rewrites `Host` to loopback and sends generic forwarding headers — is closed: any `X-Forwarded-*`, `Forwarded` or `Via` header makes the request remote.
- *A local reverse proxy* (nginx on the same host for LAN access to the Web UI): its requests carry forwarding headers or a LAN `Host`, so they are remote and get only the allow-list. This is a loss of function for such setups while remote mode is on, not a hole (FR-035 (1), OQ-15).
- *Tunnel or local relay aimed at the Unix socket or named pipe*: the header rule (d) and the authority rule (a) apply there, so a relay that keeps a public `Host` or adds any listed header is remote; the socket's administrator context never applies to a remote request.
- *Malformed or alternate authorities*: `localhost.`, `localhost:abc`, `user@localhost`, `127.1`, `[::ffff:127.0.0.1]`, `foo.localhost`, absolute-form targets, `CONNECT`, `OPTIONS *`, duplicate `Host` fields and an HTTP/2 `:authority` that differs from `Host` are all remote (FR-005 (a), (b)).
- *Cloudflare Tunnel `tcp://` service*: carries raw bytes, so the edge adds no headers and a client with access to that TCP route could send a request that looks local. The docs require an HTTP service (FR-036); a `tcp://` ingress to the core is in the residual case.
- *DNS rebinding*: a rebinding page reaches the core with a non-loopback `Host`, so it is remote and gets only the remote allow-list — the same surface the tunnel offers the internet, which is designed to be public. A rebinding to `localhost` names is not possible because the attacker's page carries its own host name.

**What remains**: a proxy or tunnel on a loopback peer (or on the socket) that rewrites the authority to a strict loopback authority, sends an origin-form target **and** sends none of the FR-005 (d) headers (including a Cloudflare `tcp://` route) is indistinguishable from a local caller, and its traffic is served as local — including, with `require_mcp_auth` off, unauthenticated `/mcp`. Cloudflare Tunnel cannot produce such traffic (R10); a self-run proxy configured to strip headers can. Defences: the FR-036 setup check (a single `curl` that must return 404), the doctor warnings FR-035 (2) and (3), the documented recommendation to turn `require_mcp_auth` on with remote mode, and the default main listener on loopback. Making `require_mcp_auth` a precondition of remote mode would close this case at the cost of local clients that rely on unauthenticated `/mcp`; the maintainer chose the doctor warning instead (OQ-14).

**Out of scope**: compromise of the pod, the tunnel provider or the Kubernetes API; a malicious upstream server (existing quarantine applies).

## To be settled by tests in PR-1

The security review could not settle these statically; PR-1 tests them against real listeners.

- What `cloudflared` actually sends to the origin, with default and overridden `httpHostHeader`, HTTP/1.1 and HTTP/2 origin transport, and `unix:` ingress; that at least one FR-005 (d) header survives every supported transform setting and visitor hop-by-hop header nominations (`Connection: CF-Ray`).
- Classification on real IPv4, IPv6, Unix-socket and named-pipe listeners, per request on a reused connection; mixed-case, empty and duplicate forwarding fields; configured header names that Go stores outside `Header` (e.g. `Host`); what `Host` the macOS tray and other first-party IPC clients send (must be `localhost` or absent).
- HTTP/1.1 wire `Host` versus absolute-form targets, HTTP/2 `:authority` versus a conflicting `Host`, missing and duplicate authorities, ports, brackets, trailing dots, userinfo, `localhost.evil`, `*.localhost`, IPv4-mapped IPv6, h2c, `CONNECT`; parser rejection versus routing.
- The route-inventory walk with `//`, dot segments, `%2F`, `%2E`, `RawPath` differences, trailing slashes, case changes, `HEAD`, both forms of `OPTIONS`, `X-HTTP-Method-Override`, WebSocket upgrade and SSE negotiation; refused requests neither redirect nor reach local middleware, the embedded UI or storage.
- Refusal and body limits on real HTTP/1.1 and HTTP/2 connections with slow, chunked, oversized and `Expect: 100-continue` uploads; refusal stays prompt and local requests stay responsive under remote load.
- The FR-008 configuration matrix with credentials on TCP and IPC; PR-1 exposes only the two metadata routes; remote-prefixed credentials never reach the local chain.
- Races between requests and enable, disable, header and origin changes, rejected reloads and reset; restart after disabling; a failed marker write. The enabled state and the marker never diverge; off-after-use answers 404; never-enabled and reset installs keep the previous behaviour.
- The documented pod setup: the public setup check reaches MCPProxy and returns 404, and the in-container `exec` probe succeeds.

## Slice plan

1. **PR-1 — classification and the remote choke point, off by default**: `remote_oauth` config and validation (FR-001–FR-004); the classifier (FR-005) as one pure function with table tests per signal and listener kind; the choke point as the outermost handler on every listener, handing remote requests to a remote router (FR-006); the route inventory, the source guard and the walk-every-route test under every FR-008 configuration; remote-mode marker and off-after-use behaviour (FR-025a) with `oauth remote reset`; configured origin for metadata with `iss` (FR-010, FR-011); body limits, deadlines and in-flight cap (FR-009); refusal counters (FR-034); the FR-003 unchanged-behaviour test. In this PR the remote router serves only the two metadata documents; every other route, FR-007 ones included, answers 404 to a remote request. Tests first.
2. **PR-2 — remote sign-in**: profile field `allow_remote` (config, validation, REST, CLI flag, enforcement at approval and at every token use per FR-020a, access explainer) — enforcement lands here because this is the first slice that issues or accepts remote tokens; the Web UI and macOS profile editors build their save payload from their own draft and drop fields they do not know, FR-020a's omit-means-unchanged rule makes those saves harmless, and PR-2 tests that a Web UI or macOS save of an unrelated field changes nothing about `allow_remote`, and that a stale `allow_remote_base` gets 409; remote clients (CLI/REST), redirect allow-list at registration, remote authorization request with user code, waiting page with binding cookie, approval by code (REST + new CLI `mcpproxy oauth requests`), token exchange and refresh bound to the public resource, `/mcp/oauth/<client-id>` on the remote router with the FR-022 surface, per-grant budget, FR-021–FR-025, activity origin and sign-in events, `scripts/test-remote-oauth-e2e.sh`.
3. **PR-3 — surfaces and docs**: the visible "Allow remote connection through the tunnel" checkbox in the Web UI and macOS profile editors (wired through `draftFrom`/`toConfig` and `ProfileConfigPayload`, with generated types and the OpenAPI spec), Web UI approval with code entry and remote marker in the Clients hub, "Add remote client" action, macOS tray text, doctor section (FR-035), audit caller kind `oauth`, `docs/features/remote-oauth.md` with the Kubernetes/cloudflared example and the setup check.
4. **Manual check** (FR-041) after PR-2/PR-3 merge, recorded in `specs/145-remote-oauth-tunnel/verification/`.
5. **Later, separate spec or slice**: Client ID Metadata Documents with a host allow-list (ChatGPT prefers them), RFC 7009 revocation endpoint, Go tray notification, Spec 089 managed tunnels.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With remote mode never enabled, the route table and the answers on every route, with and without forwarding headers, are identical to the previous release (automated).
- **SC-002**: 100% of remote requests to paths outside FR-007 get 404, under every FR-005 signal and every FR-008 configuration, and 100% of unauthenticated remote MCP requests get 401 with no upstream work (automated, every registered route).
- **SC-003**: In 100% of remote responses the issuer equals the configured origin and the resource and token audience equal the configured origin plus `/mcp/oauth/<client-id>`, whatever `Host` and forwarding headers are sent (automated).
- **SC-004**: A user with a running tunnel goes from "remote mode off" to "ChatGPT on the web calls a read-only tool" in under 15 minutes following the docs (manual check, FR-041).
- **SC-005**: A revoked remote grant, or remote mode switched off, stops remote access within 1 second of the change, including on open sessions (automated).
- **SC-006**: No approval succeeds without the matching user code (automated, including concurrent requests for the same client).

## Assumptions

- The tunnel (Cloudflare Tunnel or any reverse proxy) terminates TLS, connects to the core's normal listener (or socket), and is configured by the user; MCPProxy does not start or manage it.
- Cloudflare adds `CF-Ray`, `CF-Connecting-IP` and `X-Forwarded-For` to proxied requests and does not let customers remove `cf-` headers (research.md R9, R10, stated); that these reach an origin served by `cloudflared` is inferred from "passes all HTTP request headers to your origin" and is checked by FR-041.
- The admin can reach a local surface (Web UI through port-forward, CLI through `kubectl exec` or the socket, or the tray) within the 10-minute request life.
- ChatGPT supports DCR with a stable redirect URI when the server advertises `iss` (research.md R2, R3). Custom MCP connectors are documented for ChatGPT Business and Enterprise/Edu and as web-only (R7); Plus eligibility, mobile use and "Dots" could not be verified and are recorded by FR-041.
- Spec 132's storage, token formats and consent state machine are reused; no new dependencies.

## Out of Scope

- Starting, supervising or discovering a tunnel (rest of Spec 089).
- A second listener for remote traffic (decided against, OQ-1).
- Exposing the Web UI, REST API, `/events` or plain `/mcp` remotely; approving through the public origin.
- Server edition (its users and front door are Spec 107/024 territory); remote mode is refused there.
- Confidential clients, CIMD, token introspection, RFC 7009 revocation endpoint (slice 5).
- Changing the loopback Spec 132 flow.

## Relation to Spec 089

This slice implements 089's FR-005, FR-007 (binding to the public resource), FR-009, FR-010 (remote origin marker) and FR-013 for a user-run tunnel. It deliberately differs from 089 in two places: (1) ingress is not a dedicated listener (089 FR-014) but a fail-closed classification on the existing listener with a remote allow-list at one choke point, because the tunnel connects to `localhost` (maintainer decision, OQ-1); (2) consent is not a credential-protected page served through the tunnel (089 FR-006) but an out-of-band approval on a local surface matched by a user code, so no admin credential ever crosses the tunnel. 089's per-server exposure allowlist is replaced by the remote client's profile (a profile already is a server allow-list, evaluated per dispatch).

## Decisions (maintainer, 2026-12-05)

- **OQ-1 Ingress classification — decided: one listener.** The tunnel connects to the normal `localhost` listener; the operator configures only the public origin. A request is remote when its `Host` is not loopback, its TCP peer is not loopback, or it carries any forwarding or tunnel header (FR-005); remote requests reach only the FR-007 allow-list, enforced at one choke point in front of the router (FR-006) and pinned by a walk-every-route test (FR-008). No configuration may open unauthenticated `/mcp` to a remote request. (The peer rule (c) and the request-target rule (b) are fail-closed additions to the maintainer's wording; they change nothing for a sidecar tunnel, whose peer is loopback and whose requests are origin-form.)
- **OQ-2 Master switch — decided as recommended:** remote mode requires `mcp_oauth_enabled` (FR-002).
- **OQ-3 Remote client identity — decided as recommended:** remote-only clients; the generic `/mcp/oauth` is not served remotely (FR-007, FR-020).
- **OQ-4 Approval check — decided as recommended:** the admin types the user code (FR-016).
- **OQ-5 CLI approval — decided as recommended:** `mcpproxy oauth requests approve --code` (FR-016).
- **OQ-6 Registration — decided as recommended:** DCR with an exact HTTPS allow-list; default ChatGPT and Claude callbacks, the `claude.com` one checked before it ships; CIMD later (FR-026, FR-030).
- **OQ-7 Remote tool surface — decided as recommended:** the FR-022 allow-list without `code_execution`.
- **OQ-8 Binding guard — decided as recommended:** remote-only clients are exempt (FR-023).
- **OQ-9 Tunnel headers — decided: they mark the request remote** (FR-005 (d)); there is no 421 rule.
- **OQ-10 Token lifetimes — decided as recommended:** Spec 132 lifetimes plus a 90-day absolute grant lifetime (FR-024).
- **OQ-11 Live reload — decided, simplified for one listener:** every `remote_oauth` field is live (FR-004).
- **OQ-12 Audit caller kind — decided as recommended:** new caller kind `oauth` keyed by grant id (FR-033).
- **OQ-13 Write-capable profiles — decided as recommended, folded into the profile switch:** any `max_tier`; the doctor warns for every profile with `allow_remote` on that allows write or destructive tools (FR-035 (4)).
- **Per-profile remote switch — decided (maintainer, 2026-12-05):** a profile checkbox "Allow remote connection through the tunnel", off by default, enabled manually by the administrator; both it and global remote mode must be on (FR-020a). The field name `allow_remote` is proposed.
- **OQ-14 `require_mcp_auth` — decided as recommended:** not a precondition; recommended in the docs and warned in the doctor (FR-035 (3), FR-036).

- **OQ-15 LAN and local reverse-proxy access — decided as recommended:** while remote mode is on, a request with a LAN `Host`, a non-loopback peer or a forwarding header is remote, so LAN users and a local reverse proxy lose Web UI and REST access; the doctor warns (FR-035 (1)). Not taken: treating `trusted_hosts` + `trusted_proxies` as local, or refusing remote mode in such setups.
- **OQ-16 Switching off after use — decided as recommended:** once remote mode has been used, tunnel traffic stays refused (404 on every path) after it is switched off, until `mcpproxy oauth remote reset` (FR-025a).
- **OQ-17 Switching `allow_remote` off — decided as recommended:** that profile's remote clients are refused at the next request, refresh or code exchange, and their logins are kept, so switching it back on restores them; permanent removal is `client revoke` (FR-020a).

## Amendment: desktop clients (2026-12-06)

**Why.** In the maintainer's real-tunnel test a desktop MCP client (the Codex app) connected to the public tunnel URL and was refused at registration: it returns from the browser to a listener on its own machine, `http://127.0.0.1:<port>/callback`, and FR-026 accepts only `https` allow-list entries. Codex connects to the remote MCPProxy through the tunnel; only its OAuth return address is loopback, on the computer Codex runs on (RFC 8252 §7.3).

**What the clients send** (primary sources, 2026-12-06):

| Client | Redirect URI | Port | Source |
|---|---|---|---|
| Codex CLI and app (shared `rmcp-client` code) | `http://127.0.0.1:<port>/callback`; `/callback/<id>` when the server does not advertise `authorization_response_iss_parameter_supported` (MCPProxy advertises it) | ephemeral, already in the registered URI (listener bound before DCR); fixed with `mcp_oauth_callback_port` | openai/codex `4a7cc49a`, `codex-rs/rmcp-client/src/perform_oauth_login.rs` (`local_redirect_uri`), `oauth_callback.rs` (`callback_mode`); DCR `application_type: native`, `token_endpoint_auth_method: none`, PKCE S256 (rmcp `b11a40d8` `auth.rs`) |
| Claude Code | `http://localhost:<port>/callback` | random; `--callback-port` / `oauth.callbackPort` | code.claude.com/docs/en/mcp (v2.1.231 restored `localhost` after v2.1.229 sent `127.0.0.1`) |
| Cursor desktop | `http://localhost:8787/callback` (also registers `https://www.cursor.com/agents/mcp/oauth/callback`) | fixed 8787 | cursor.com/docs/mcp, "Static redirect URL" (archived 2026-11-27) |

- **FR-026a** A remote client has a **desktop client** flag (`native`), default off, set by the administrator at creation (`mcpproxy oauth remote clients add <id> --profile <p> --native`, REST `POST /api/v1/oauth/remote/clients` with `"native": true`, Web UI "Desktop app" checkbox) or later (`mcpproxy oauth remote clients set-native <id> on|off`, REST `PUT /api/v1/oauth/remote/clients/{client}/native`, the checkbox in the clients table). Lists and views show it.
- **FR-026b** A desktop client's return address is a **loopback redirect**: exactly `http://127.0.0.1[:port]/…`, `http://[::1][:port]/…` or `http://localhost[:port]/…` (`localhost` is kept because Claude Code and Cursor use it). The host is compared as written: no other spelling (`127.1`, `2130706433`, `127.0.0.2`, `[::ffff:127.0.0.1]`, `LOCALHOST`, `localhost.`, `x.localhost`), no userinfo, no fragment, no dot segment, no empty first path segment, RFC 3986 path and query characters only, at most 512 bytes; the port is 1–65535 without sign or leading zero. No other `http` URI, no custom URI scheme and no wildcard is ever accepted. The https rule of FR-026 is unchanged.
- **FR-026c** `POST /oauth/register` accepts a loopback redirect only while at least one remote client is a desktop client (a registration does not say which client it is for). With no desktop client the answer is the FR-026 refusal, as before this amendment.
- **FR-026d** At `/oauth/authorize`, a loopback `redirect_uri` is accepted only when the `resource` names a remote client that is eligible (FR-020a) **and** is a desktop client, and it matches a loopback entry of the registration with the same host spelling and the same path and query byte for byte, any port (RFC 8252 §7.3). Otherwise nothing redirects (the FR-025 no-redirect refusal) — also for a web connector, the generic address and an unknown client. The callback used afterwards is rebuilt from the stored entry and the validated port; no other byte of the request is used. The waiting page, every redirect and the token exchange re-check the flag; the token request must name the same redirect URI as the authorization (port included).
- **FR-026e** Switching the flag off ends the client's open sign-in requests, and a code not yet exchanged is refused. Existing logins stay (as when an https address leaves the allow-list); `revoke` ends them. Token classes, `allow_remote`, revoke, remove and reset behave as for any remote client.
- **FR-026f** The waiting page says the client is a desktop app and that the browser returns to a program on the computer it runs on, naming the loopback address and port; the local approval views (CLI, Web UI) mark the request "desktop app".

**Risk, stated plainly.** For a web connector the code goes to the vendor's https address; for a desktop client it goes to whatever listens on that loopback port of the computer where the browser runs. Any local process there that wins the port, or reads the browser's address bar, can see the authorization code. PKCE S256 (mandatory) makes that code useless without the verifier the real client holds, and the approval code typed on the MCPProxy computer is still what binds the sign-in to the operator: no login is issued that the operator did not approve. The flag widens the return addresses of that one client only, and only to the requesting machine's loopback. Turn it on only for desktop apps you run yourself.

**Assumptions.** The flag is per remote client, not a config entry, because the decision is about the client and the operator already manages remote clients there; the registration gate (FR-026c) is "any desktop client exists" because RFC 7591 registration happens before the client names its resource. CIMD (which Codex offers when advertised) stays out of scope.

## Commit Message Conventions *(mandatory)*

### Issue References
- ✅ **Use**: `Related #2139`
- ❌ **Do NOT use**: `Fixes #2139`, `Closes #2139`, `Resolves #2139`

### Example Commit Message
```
feat(oauth): classify remote requests and add the remote choke point (Spec 145 PR-1)

Related #2139

## Changes
- ...

## Testing
- ...
```
