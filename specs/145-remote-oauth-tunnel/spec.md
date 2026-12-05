# Feature Specification: Remote browser login through your own tunnel (opt-in)

**Feature Branch**: `145-remote-oauth-tunnel`
**Created**: 2026-12-05
**Status**: Draft — open design questions at the end are the maintainer's to decide
**Input**: Issue [#2139](https://github.com/smart-mcp-proxy/mcpproxy-go/issues/2139): run the personal edition in Kubernetes behind an existing Cloudflare Tunnel and add it as a custom MCP connector in ChatGPT, without a separate OAuth gateway. Keep loopback mode and the defaults unchanged; explicit approval and a scoped profile for remote clients; never expose the admin UI.

**Related**: [Spec 132](../132-client-oauth-login/spec.md) and its [design](../132-client-oauth-login/design.md) (browser login for MCP clients, loopback only — everything here builds on it), [Spec 089](../089-remote-access-tunnel/spec.md) (remote access tunnel; this spec is its first slice: bring your own tunnel, no tunnel management), [Spec 108](../108-profiles-v3/) (profiles and client bindings), [Spec 118](../118-pin-visibility-boundary/) (pin is a visibility boundary), [Spec 133](../133-admin-action-audit/) (audit lines). ChatGPT facts and their sources: [research.md](./research.md).

## Summary

Spec 132 made MCPProxy an OAuth authorization server for its own MCP endpoint, but only for requests that come straight from a loopback peer with a loopback `Host` and no proxy header. A tunnel connector in the same pod is a loopback peer, so a tunnel can reach the core, but every request it carries is refused. That is correct for local mode and stays so.

This spec adds a second, separate way in: a **remote listener**, off by default, that serves only the browser-login addresses and their discovery documents under one **public HTTPS origin written in the configuration**. Requests are classified as remote by the listener they arrive on, never by a header. The admin approves a remote sign-in from a local surface (Web UI on the loopback listener, CLI, tray) by typing the short code the remote browser shows. A remote client is always bound to a named profile and is never an administrator.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Updating changes nothing (Priority: P1)

A user who updates MCPProxy and does not turn on remote mode sees no difference: no new listener, no new route, no new stored data, no notice. Loopback browser login (Spec 132) behaves exactly as before, including its refusal of proxied requests.

**Why this priority**: same condition as Spec 132. A remote surface must never appear by accident.

**Independent Test**: with the default configuration, compare the open ports, the route table and the answers on every Spec 132 address with the previous release; they are identical.

**Acceptance Scenarios**:

1. **Given** the default configuration, **When** MCPProxy starts, **Then** it listens only where it listened before and writes no remote-mode data.
2. **Given** `mcp_oauth_enabled` on and remote mode off, **When** a request with `X-Forwarded-For` or a non-loopback `Host` reaches `/oauth/authorize`, **Then** it gets 404 exactly as in Spec 132.
3. **Given** remote mode on, **When** a local client uses `http://127.0.0.1:8080/mcp/oauth/cursor`, **Then** its loopback login works exactly as before, with the loopback origin as issuer and resource.

---

### User Story 2 - Connect ChatGPT through my Cloudflare Tunnel (Priority: P1)

Algis runs MCPProxy in a Kubernetes pod with a `cloudflared` sidecar. He creates a client `chatgpt` bound to a read-only profile `dot-readonly`, sets the public origin `https://mcp.example.com`, turns remote mode on, and points the tunnel at the remote listener. In ChatGPT he adds a custom connector with the URL `https://mcp.example.com/mcp/oauth/chatgpt`. ChatGPT discovers the authorization server, registers, and opens a browser window on the public origin. That window shows "Waiting for approval — code `K7QM-4XTP`". Algis runs `mcpproxy oauth requests approve --code K7QM-4XTP` through `kubectl exec` (or types the code in the local Web UI through `kubectl port-forward`). The window returns to ChatGPT, which receives tokens and lists the tools of `dot-readonly`. A read-only tool call succeeds.

**Why this priority**: this is the issue.

**Independent Test**: the scripted public client of FR-040 runs the whole flow through a reverse proxy that adds forwarding headers and a public `Host`; the manual ChatGPT check of FR-041 confirms the real client.

**Acceptance Scenarios**:

1. **Given** remote mode on with public origin `https://mcp.example.com`, **When** a client fetches `/.well-known/oauth-protected-resource/mcp/oauth/chatgpt` through the tunnel, **Then** `resource` is `https://mcp.example.com/mcp/oauth/chatgpt` and `authorization_servers` is `["https://mcp.example.com"]`, whatever `X-Forwarded-Host`, `X-Forwarded-Proto` or `Forwarded` the request carries (its `Host` is the public host, FR-006).
2. **Given** a pending remote sign-in showing code `K7QM-4XTP`, **When** the admin approves it with that code, **Then** the waiting browser is sent to the client's registered redirect URI with a single-use authorization code, the client's `state` and `iss=https://mcp.example.com`.
3. **Given** an approved remote client, **When** it lists tools, **Then** it sees exactly the tools its profile allows, and never a management tool.
4. **Given** an approved remote client, **When** its access token expires, **Then** it refreshes with the rotating refresh token and continues without a new approval.

---

### User Story 3 - The tunnel never reaches the admin surfaces (Priority: P1)

Whatever arrives through the tunnel can reach only the remote browser-login addresses. The REST API, Web UI, `/events`, `/metrics`, plain `/mcp` and every other routing-mode endpoint answer 404 on the remote listener. If the tunnel is mistakenly pointed at the main listener, the main listener refuses requests addressed to the public host or carrying tunnel headers.

**Why this priority**: the security boundary of the feature. Without it, remote mode is an admin exposure.

**Independent Test**: through the reverse proxy, request every route of the main listener's route table on the remote listener; through a proxy pointed at the main listener, request the same with the public `Host`.

**Acceptance Scenarios**:

1. **Given** remote mode on, **When** a request through the remote listener targets `/api/v1/status` (with a valid API key), `/ui/`, `/events`, `/mcp`, `/mcp/all`, `/mcp/s/github` or `/mcp/oauth` (generic address), **Then** it gets 404 and the core does no other work.
2. **Given** remote mode on, **When** a request on the main listener carries `Host: mcp.example.com`, **Then** it gets 421 Misdirected Request on every path and the doctor reports "tunnel points at the admin listener".
3. **Given** remote mode on, **When** a request on the main listener carries `CF-Connecting-IP`, `Cf-Ray` or the configured `client_ip_header` from any peer, or `Forwarded` / `X-Forwarded-For` from a peer that is not in `trusted_proxies`, **Then** it gets 421 on every path (see OQ-9).
4. **Given** remote mode on, **When** a remote access token is presented on the main listener, or a loopback token on the remote listener, **Then** it is refused with 401.

---

### User Story 4 - Approve without exposing the admin UI (Priority: P1)

The approval never happens on the public origin. The remote browser sees only a waiting page with the request's code. The admin sees the pending request on a local surface — Web UI on the loopback listener, `mcpproxy oauth requests` CLI, or the macOS tray notification — with the client, the profile it will get, the redirect host, the requester's reported name (unverified) and the network address the tunnel reported, and approves it by entering the code from the remote browser.

**Why this priority**: consent is the only thing between an internet visitor and a token.

**Independent Test**: start two remote sign-ins for the same client; approve one by code; the other stays pending and its browser never receives a code.

**Acceptance Scenarios**:

1. **Given** pending remote requests, **When** the admin enters a code that matches none of them, **Then** nothing is approved and the wrong code is counted; after 5 wrong codes within 10 minutes every pending remote request is cancelled and each waiting browser is sent `error=access_denied`.
2. **Given** a pending remote request, **When** the admin denies it, **Then** the waiting browser is sent `error=access_denied` with the client's `state`.
3. **Given** a pending remote request, **When** 10 minutes pass, **Then** it expires and the waiting page says so and returns the browser to the client with `error=access_denied`.
4. **Given** the waiting page URL is opened in a different browser (no binding cookie), **Then** it shows the status but never delivers the authorization code.

---

### User Story 5 - Least privilege for remote clients (Priority: P1)

A remote client is always bound to a named profile, locked. It cannot be "All servers", cannot switch profile, and never gets administrator access or management tools. Remote clients are separate from local clients: a remote client has no API key, and a local client cannot be signed in remotely.

**Why this priority**: the issue asks for "a small set of approved tools". A tunnel turns any over-grant into an internet-facing one.

**Independent Test**: try to approve a remote sign-in for a client with no binding, for one bound to "All servers", and for a local client with an API key; all three are refused before the code is checked.

**Acceptance Scenarios**:

1. **Given** profile `dot-readonly` with two servers, **When** the remote client calls a tool of a third server, **Then** the call is refused exactly as for a pinned agent token.
2. **Given** a remote client, **When** it calls any built-in outside the FR-022 allow-list (`upstream_servers`, `quarantine_security`, `profiles`, `set_profile`, `credentials`, `list_registries`, `search_servers`, `code_execution`, …), **Then** that tool is not listed and a direct call is refused (OQ-7).
3. **Given** `require_mcp_auth` off and no `anonymous_profile`, **When** the admin binds the remote-only client to a named profile, **Then** the binding guard does not refuse it, because the remote listener has no anonymous path (see OQ-8); the same binding for a local client is still refused as today.

---

### User Story 6 - Revoke and switch off (Priority: P2)

The admin can revoke one remote login, a whole remote client, or switch remote mode off. Switching off closes the remote listener and stops every remote token at once; grants are kept and come back when it is switched on again. Revoking is permanent.

**Independent Test**: revoke a grant while its client holds an open MCP session; the next message on that session is refused. Switch remote mode off; the remote listener stops accepting within one second.

**Acceptance Scenarios**:

1. **Given** an open remote session, **When** its grant is revoked, **Then** the next request on that session gets 401 (no restart).
2. **Given** remote mode on, **When** it is switched off by config reload, **Then** the remote listener closes, pending remote requests are cancelled, and turning it on again restores the kept grants.

---

### User Story 7 - See what remote clients did (Priority: P2)

Every remote MCP request is an activity row marked with origin `remote`, the client id, the credential kind `oauth` and the grant id. Sign-in events (registration, request, approval, denial, wrong code, token exchange, refresh, replay, revoke) are recorded. Unauthenticated probes are counted, not logged one by one. The doctor lists remote-mode warnings.

**Independent Test**: run the scripted flow, then filter the activity log by origin `remote` and compare with the calls made.

### Edge Cases

- **Tunnel rewrites `Host`** (e.g. `cloudflared` `httpHostHeader: localhost`) and points at the main listener: the main listener cannot see the public host, so the tunnel-header rule (Story 3, scenario 3) is what refuses it. The docs show a working tunnel config and warn against the rewrite.
- **Tunnel rewrites `Host` toward the remote listener**: the remote listener refuses any `Host` other than the public host with 421 (FR-006), so the misconfiguration is visible at once.
- **Public origin changes**: grants bound to the old resource are revoked (FR-025) and open remote streams are closed; restoring the old origin does not revive them. The client signs in again.
- **cloudflared in another pod**: the remote listener binds a pod address; `remote_oauth.allowed_peers` must name the connector's addresses; a peer outside the list is closed before any HTTP is read.
- **Several tunnel replicas**: all reach the same listener; no state lives in the connector.
- **Clock skew** between pod and client: code and token expiry tolerate 60 seconds.
- **ChatGPT keeps the authorization window open only for a limited time** (not documented; see research.md): if it closes before approval, the request expires unused and the user starts again.
- **Approval code typed on the wrong request**: codes are unique among pending requests; a code matches at most one.
- **Profile deleted or emptied while a remote client is bound**: the client is deny-all (Spec 108 dangling rule) and the doctor warns.
- **Remote client tries the generic `/mcp/oauth`**: 404 on the remote listener (OQ-3).
- **Two sign-ins in tabs of one browser**: each request has its own binding cookie (name derived from the request handle), so the second does not break delivery to the first.
- **Registration evicted by the cap before first use**: ChatGPT reuses its registration; sign-in then fails with `invalid_client` and the docs say to remove and re-add the connector.
- **Registration flood**: pending remote registrations and requests have their own caps, separate from loopback, so a flood never blocks local sign-in.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration and defaults**

- **FR-001**: A new configuration block `remote_oauth` (personal edition only) holds: `enabled` (default `false`), `public_origin` (required when enabled; `https://` scheme, host, optional port, no path, query, fragment or userinfo), `listen` (address of the remote listener, default `127.0.0.1:8090`), `allowed_peers` (CIDRs or addresses allowed to connect to the remote listener, default loopback only), `redirect_uris` (exact allow-list for remote registrations, default in OQ-6), `client_ip_header` (optional, see FR-031). Env overrides follow the existing `MCPPROXY_*` pattern and are process-only.
- **FR-002**: Remote mode requires `mcp_oauth_enabled` to be on (OQ-2). Enabling remote mode with it off, a non-HTTPS `public_origin`, a `listen` address equal to or overlapping the main listener, or an empty `redirect_uris` is a configuration error naming the field; the core refuses to start (or a reload is rejected) rather than serving a partial surface.
- **FR-003**: With `remote_oauth.enabled` false, nothing is listened on, created, stored, shown or logged for remote mode, and every existing route answers as in the previous release (pinned by a test).
- **FR-004**: Switching `enabled` on or off takes effect on config reload without restart. Changing `listen` or `allowed_peers` requires a restart and the doctor says so until it happens (OQ-11).

**Ingress and classification**

- **FR-005**: Remote traffic is exactly the traffic accepted on the remote listener. The classification comes from the socket the connection was accepted on and is fixed for the connection. No header, `Host`, path or query can make a main-listener request remote or a remote-listener request local.
- **FR-006**: The remote listener closes a connection whose peer is outside `allowed_peers` before reading a request. It answers 421 to any request whose `Host` is not the host (and port, if given) of `public_origin`. Forwarding headers are expected there and never refused for being present.
- **FR-007**: The remote listener serves only these routes; everything else is 404 with no further work:
  - `GET|POST|DELETE /mcp/oauth/<client-id>` (Streamable HTTP), authenticated per FR-020;
  - `GET /.well-known/oauth-protected-resource/mcp/oauth/<client-id>`;
  - `GET /.well-known/oauth-authorization-server`;
  - `POST /oauth/register`, `GET /oauth/authorize`, `POST /oauth/token`;
  - `GET /oauth/wait` (the waiting page, FR-014).
  The generic `/mcp/oauth`, `/mcp`, every other `/mcp/*` routing endpoint, `/api/*`, `/ui/*`, `/events`, `/metrics`, `/healthz`, `/.well-known/openid-configuration` and the Spec 132 consent REST calls are not served.
- **FR-008**: While remote mode is on, the main listener answers 421 on every path to a request (a) whose `Host` matches the public host; (b) that carries `CF-Connecting-IP`, `Cf-Ray` or the configured `client_ip_header`, from any peer, `trusted_proxies` included; (c) that carries `Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host` or `X-Real-IP` from a peer not in `trusted_proxies` (OQ-9). Rule (b) is what catches a tunnel pointed at the main port with a rewritten `Host` even when the same loopback peer is a trusted proxy. Each refusal increments a counter the doctor reads. With remote mode off this rule does not exist.
- **FR-009**: The remote listener uses its own server timeouts (header read, body read, idle) and header-size limit, no larger than the main listener's, so slow clients on the internet cannot hold connections indefinitely.

**Origin, metadata and resource**

- **FR-010**: On the remote listener the issuer is `public_origin` and the resource of `/mcp/oauth/<client-id>` is `public_origin + "/mcp/oauth/<client-id>"`. Both are taken from configuration only; `Host`, `X-Forwarded-*` and TLS state of the request are never used to build them.
- **FR-011**: The authorization-server metadata on the remote listener has the Spec 132 shape with remote endpoints and adds `authorization_response_iss_parameter_supported: true`; every authorization response from the remote flow (success and error redirects) carries `iss` equal to the issuer (RFC 9207). ChatGPT requires this to use its stable redirect URI (research.md R3).
- **FR-012**: Protected-resource metadata is served for any syntactically valid client id, so an unregistered visitor cannot list clients. `/oauth/authorize` does reveal to a registered caller whether an id names an eligible remote client (waiting page) or not (one generic error page for unknown, local-only and unbound ids). This is accepted: as in Spec 132 a client address is not a secret and grants nothing; authorize is rate limited.
- **FR-013**: `scope` values are accepted and not used for access decisions; `offline_access` is accepted. The metadata advertises no OpenID scopes. Access is always the bound profile.

**Remote sign-in and consent**

- **FR-014**: A valid remote authorization request (known remote client, registered redirect URI from the allow-list, `code_challenge_method=S256`, `resource` equal to the client's remote resource) creates a pending **remote authorization request** (10-minute life) with a random **user code** of 8 characters from an unambiguous alphabet, shown as `XXXX-XXXX`, unique among pending requests. The browser is redirected to `/oauth/wait?request=<handle>` and receives a `__Host-` cookie whose name is derived from the request handle (so two pending requests in one browser do not overwrite each other), `Secure`, `HttpOnly`, `SameSite=Lax`, bound to that request.
- **FR-015**: The waiting page is a static HTML page with no script, a strict CSP, `frame-ancestors 'none'`, `no-store`, and periodic refresh. It shows the client's display name, the reported name labelled unverified, the redirect host, the user code and the time left, and nothing about servers, profiles or other clients. When the request is decided it redirects (only when the binding cookie matches) to the stored redirect URI with `code` or `error=access_denied`, the client's `state` and `iss`. Without the cookie it shows status only. A decided, expired or cancelled remote request is kept (redirect URI, `state`, outcome, cookie hash; no code once delivered) for 10 more minutes so the waiting page can still return the browser to the client with the outcome; after that the page says the request is unknown.
- **FR-016**: Remote requests can be approved only through local surfaces: the Spec 132 consent REST calls on the main listener (used by the Web UI), a new CLI `mcpproxy oauth requests list|show|approve|deny` (over the socket or the main listener), and the macOS tray notification. Approval of a remote request requires the user code (OQ-4). The CLI approves by code alone (`approve --code K7QM-4XTP`; the code identifies the request); REST and Web UI send the request id and the code, and a mismatch is refused. Wrong codes are counted across all remote requests: 5 within 10 minutes cancel every pending remote request. For a remote request the approve and deny answers never contain the redirect URL or the authorization code; the code is delivered only to the waiting browser that holds the binding cookie (FR-015). (Spec 132's loopback approval, which returns the redirect URL to the consent page, is unchanged.)
- **FR-017**: The local approval view shows: client id and display name, bound profile (and its `max_tier`), redirect host, reported name (unverified), requester address as reported by a trusted header (FR-031) or "unknown", time requested, and whether the client already has remote logins.
- **FR-018**: Approval is refused before the code is checked if the client is not a remote client, has no binding, is bound to "All servers" or to a profile that does not exist. A remote request is decided once, as in Spec 132 (`pending → approved | denied | expired | cancelled`).
- **FR-019**: A new pending remote request emits the existing `oauth.authorization_pending` SSE event with a `remote: true` field; the tray notification says "Remote sign-in request for <client> — code shown in the requesting browser".

**Clients, profiles and tokens**

- **FR-020**: A **remote client** is a Clients hub client marked remote at creation (`mcpproxy client add <id> --remote --profile <name>`, Web UI, REST). It has no API key and can hold only remote grants; a local client cannot hold remote grants (OQ-3). Its binding is a named profile in `locked` mode; "All servers" and `switchable` are refused. Every existing path that issues or rotates an API key, reconnects a client, or changes bindings in bulk refuses a remote client or a change that would break these rules.
- **FR-021**: A remote access token authenticates to the client `AuthContext` of Spec 132 with the profile pin bound per Spec 118, never to an administrator context. It is accepted only on the remote listener, only on its own `/mcp/oauth/<client-id>`, only while remote mode is on, and only if its grant's resource equals the current configured resource.
- **FR-022**: The remote surface is an allow-list, not a deny-list. It offers only: `retrieve_tools`, `describe_tool` and `call_tool_read|write|destructive` scoped to the profile; or, when the main `routing_mode` is `direct`, the profile's direct tools and `describe_tool`; plus `read_cache` for cache keys returned to the same grant (so truncated results stay readable), plus the read-only skills built-ins (`retrieve_skills`, `load_skill`, `read_skill_file`) when `enable_skills` is on, within the profile's reach. When the main `routing_mode` is `code_execution`, the remote surface uses the `retrieve_tools` set. Every other built-in — `upstream_servers`, `quarantine_security`, `profiles`, `set_profile`, `credentials`, `list_registries`, `search_servers`, `code_execution`, and any built-in added later unless added to this list — is neither listed nor callable (OQ-7).
- **FR-023**: The binding guard (`binding_bypassable_without_auth`) does not count a remote-only client's binding as bypassable, because no anonymous request can reach the remote listener; this exception is covered by a test that proves the remote listener has no anonymous path. `anonymous_profile` and `require_mcp_auth` have no effect on the remote listener; their local meaning is unchanged (OQ-8).
- **FR-024**: Codes, access and refresh tokens keep the Spec 132 formats, lifetimes and rules (code 60 s single-use; access 1 h; refresh rotated on every use, 30 days sliding, replay revokes the grant). Remote grants also have an absolute lifetime (OQ-10), after which the client must sign in again. Tokens are bound to the public resource and issuer stored on the grant.
- **FR-025**: Revoking a remote grant or client, forgetting a client, switching remote mode off, or changing `public_origin` stops the affected tokens on the next request and closes the affected open remote streams (including SSE responses already in progress). Changing `public_origin` revokes every remote grant bound to the old resource permanently and cancels every pending or approved-but-unexchanged remote request and its outstanding code, so restoring the old origin revives nothing. A code exchange also checks that the code's stored resource equals the currently configured resource. Switching off and on again (same origin) restores kept grants; revoke and forget are permanent.

**Registration and abuse limits**

- **FR-026**: `POST /oauth/register` on the remote listener accepts only redirect URIs that exactly match an entry of `remote_oauth.redirect_uris` (scheme, host, port, path; no prefix or wildcard; `https` only; entries and registered URIs carry no query or fragment). Other registration rules are Spec 132's (public clients, `none` auth method, two grant types, 16 KiB body).
- **FR-027**: Remote registrations, pending remote requests and remote rate-limit buckets are separate from the loopback ones. Limits: at most 50 remote registrations without a grant, with no time expiry (ChatGPT registers when the connector is added and may authorize days or weeks later); when the cap is reached the least recently used is dropped. A registration moves out of this pool only when a grant is stored for it (token exchange), and is kept while that grant exists; an approval whose code is never exchanged leaves it in the pool. At most 5 pending remote requests in total and 2 per client. Per-endpoint budgets for register, authorize and wait. At the token endpoint only failed requests (unknown client, bad or reused code, bad refresh MAC, PKCE failure) draw from the shared failure budget; a refresh that presents an authentic refresh token is limited only by its grant's budget, so unauthenticated traffic cannot make an approved client fail its refresh. A code exchange is a new sign-in: it is refused while the failure budget is spent, and charges it only if it fails. Admission runs before any storage read, write or shared lock: a request that does not pass the stateless refresh-token MAC check of Spec 132 must first reserve a failure slot (refunded if the request succeeds), so a concurrent burst cannot pass on one remaining slot; and at most 4 such requests are in flight on the remote listener at once, further ones get 429 immediately. A remote flood cannot exhaust the loopback limits.
- **FR-028**: Every remote MCP request without a valid token gets 401 with `WWW-Authenticate: Bearer resource_metadata="<public_origin>/.well-known/oauth-protected-resource/mcp/oauth/<client-id>"` and no upstream work, profile resolution or tool index access.
- **FR-029**: Authenticated remote MCP traffic has a per-grant request budget (default 120 requests per minute) in addition to existing per-server limits.
- **FR-030**: Client ID Metadata Documents are not supported in this slice; the metadata does not advertise them (OQ-6, slice 5).
- **FR-031**: When `client_ip_header` is set (e.g. `CF-Connecting-IP`), the remote listener uses its value for per-address rate limits and for display; every peer of the remote listener is by FR-006 an allowed tunnel peer, so no `trusted_proxies` entry is needed or used for this. The header must hold exactly one address (as `CF-Connecting-IP` does); if `X-Forwarded-For` is configured, only its rightmost entry (added by the tunnel) is used; any other value counts as "unknown". The approval view labels the address "reported by the tunnel". The value is an operator assertion that the tunnel sets or overwrites the header (Cloudflare overwrites `CF-Connecting-IP`; the docs say not to configure a header the tunnel passes through). Because per-address limits apply in addition to the per-endpoint budgets of FR-027, a spoofed value can at worst move a caller between per-address buckets; it cannot exceed the per-endpoint budgets. Without the header, remote traffic shares one budget per endpoint and the address is "unknown" — for `/oauth/token` that shared budget is the failure budget of FR-027 only. The address never affects authorization.

**Activity, audit and doctor**

- **FR-032**: Activity rows of remote MCP requests carry `origin: remote`, the client id, credential kind `oauth` and the grant id; the activity list, export, CLI and Web UI can filter by origin. Rows never contain codes, verifiers, tokens, cookies or user codes.
- **FR-033**: Remote sign-in events are recorded: registration, request created, approval (with the approving local actor and "code matched"), denial, wrong code, expiry, cancellation, token exchange, refresh, refresh replay, revoke. Audit lines (Spec 133) caused by a remote token use a new caller kind `oauth` keyed by grant id (OQ-12).
- **FR-034**: Unauthenticated and refused remote requests (401, 404, 421, rate-limited) are counted per minute by reason, not logged per request.
- **FR-035**: The doctor gains a `remote_oauth` section: mode and origin; listener address and peer rule; warnings for `allowed_peers` wider than a private range, a `trusted_hosts` entry matching the public host, any FR-008 refusal in the last 24 hours ("tunnel points at the admin listener"), a remote client bound to a profile whose `max_tier` allows writes, grants whose resource no longer matches the origin, pending-request cap hits in the last hour, remote mode on while `trusted_proxies` is non-empty and `require_mcp_auth` is off (a trusted proxy that rewrites `Host` to loopback and sends only generic forwarding headers is indistinguishable from a local caller; see threat model), remote mode on for more than an hour with no request ever accepted on the remote listener (tunnel not pointed at it), and a pending restart (FR-004).

**Documentation and acceptance**

- **FR-036**: `docs/features/remote-oauth.md` covers the security model, a Kubernetes example with a `cloudflared` sidecar (tunnel → remote listener only, no `Host` rewrite, main listener on loopback, admin through `kubectl exec` / `kubectl port-forward`), the ChatGPT setup with its plan and surface limits (research.md), Claude custom connectors, and how to revoke and switch off.
- **FR-037**: The Spec 132 loopback behaviour, its tests and its gate script stay unchanged. In particular a remote grant never writes Spec 132's `oauth_ever_used` marker; the loopback off-state (legacy handler while never used locally) depends only on loopback grants. Remote mode records its own first-use marker, used only by remote-mode surfaces.

### Acceptance tests

- **FR-040 (scripted)**: `scripts/test-remote-oauth-e2e.sh` builds the core, starts it with remote mode on, and puts a small reverse proxy in front of the remote listener that adds `X-Forwarded-For`, `X-Forwarded-Proto: https`, `CF-Connecting-IP` and the public `Host`. A scripted public client: discovers (401 → resource metadata → AS metadata, all with the configured origin); registers with an allow-listed `https` redirect URI; authorizes and reads the user code from the waiting page; the script approves with the code through the CLI on the main listener; the waiting page redirects with `code`, `state` and `iss`; the client exchanges the code, lists tools (profile only), calls a read tool (succeeds) and a tool outside the profile (refused); refreshes, replays the old refresh token (grant revoked), signs in again, is revoked through the CLI while a session is open (next request 401, and an SSE response in progress is closed within 1 second). Two sign-ins started in tabs of one browser both complete. Negative checks: every route of FR-007's "not served" list through the proxy → 404; the main listener with the public `Host` or a tunnel header → 421; a remote token on the main listener → 401; a wrong code five times → cancelled; remote mode switched off → connection refused. The same script runs with remote mode off and checks FR-003.
- **FR-041 (manual)**: a recorded check with a real ChatGPT custom connector (plan named in the record) through Cloudflare Tunnel: add the connector, approve by code, call a read-only tool from ChatGPT on the web. Then try the same connector from the ChatGPT iOS or Android app and record what happens; OpenAI's help center says custom MCP connectors are web-only (research.md R7), so a failure there is documented as a ChatGPT limitation, not a bug. Record whether the "Dots" feature named in the issue can use it (unverified at spec time).

### Key Entities

- **Remote mode configuration**: `remote_oauth` block (FR-001); personal edition only.
- **Remote client**: Clients hub client with the remote marker, a locked named-profile binding and no API key.
- **Remote authorization request**: Spec 132 authorization request plus user code, binding-cookie hash, wrong-code count, requester address (display only); memory only, 10 minutes.
- **Remote grant**: Spec 132 grant whose resource and issuer are the public ones, plus origin `remote` and absolute expiry.
- **Remote counters**: per-minute refusal counts by reason and FR-008 refusal count for the doctor.

## Threat model

Attacker: anyone on the internet who knows the tunnel hostname (assume it is public; certificate transparency logs list it).

**Before any approval, the attacker can:**
- Read the two metadata documents. They reveal that an OAuth server exists and its endpoints. After registering, the attacker can learn at authorize whether a guessed client id is an eligible remote client (FR-012); the id grants nothing by itself.
- Register clients, but only with redirect URIs from the allow-list (FR-026), so any code is delivered to the allow-listed vendor (e.g. chatgpt.com), not to the attacker. Registrations are capped and expire (FR-027).
- Start sign-ins, creating pending requests the admin will see. Using their own ChatGPT account (which would receive the code) they would need the admin to approve their request. The admin approves by typing the code shown in **the admin's own** browser window; the attacker's request has a different code, so an attacker cannot ride on a legitimate sign-in that is happening at the same time. Residual risk: social engineering ("please approve code XXXX-XXXX"); the approval view shows the requester's reported address and time to help, and the docs say to approve only a code you are looking at.
- Flood pending requests and registrations: bounded caps make new remote sign-ins temporarily unavailable and can evict registrations not yet approved (a denial of service of new remote sign-in only); approved clients keep refreshing (FR-027), and loopback sign-in and everything local are unaffected. Per-address limits work only with a trusted client-IP header (FR-031).
- Probe MCP and token endpoints: 401/400 with no upstream work (FR-028); tokens are 256-bit random; budgets apply.
- Hit any other path: 404 on the remote listener; the admin surfaces are not routed there (FR-007).
- Hold connections open: bounded by FR-009 timeouts.

**After an approval, an attacker who steals a remote access token** (e.g. a breach at the client vendor) can call the bound profile's tools for at most 1 hour; with a refresh token they can continue until the legitimate client refreshes, at which point the replay revokes the grant (FR-024). Revocation stops either at once (FR-025).

**The approved client itself** (ChatGPT, or a prompt injection inside it) can do anything the profile allows within its `max_tier`. This is the inherent risk of the feature; mitigations are the mandatory named profile (FR-020), no management tools or `code_execution` (FR-022), ChatGPT's own confirmation for tools without `readOnlyHint` (research.md R8), the doctor warning for write-capable remote profiles (FR-035), and the activity log (FR-032). Tool responses go to the vendor's cloud; sensitive-data detection applies as for local traffic.

**A local process** can connect to the remote listener, but gets only the remote surface and needs a remote token; it can set `Host` to the public host on the main listener, which only gets it 421. It gains nothing it does not already have locally.

**Misconfigured tunnel**: pointed at the main listener with the public `Host` → 421 (FR-008); with a rewritten `Host` → refused by the Cloudflare/`client_ip_header` rule, which applies even to a trusted-proxy peer (FR-008 (b), OQ-9); a tunnel that strips all forwarding headers *and* rewrites `Host` toward the main listener — or a proxy the user listed in `trusted_proxies` that rewrites `Host` to loopback and sends only generic forwarding headers — is indistinguishable from a local client — the docs, the doctor (FR-035: nothing ever arrived on the remote listener while remote mode is on) and the default main listener on loopback are the only defences, which is stated in the docs; the docs also recommend `require_mcp_auth` on whenever remote mode is on, and the doctor warns about the trusted-proxy case (FR-035).

**Out of scope**: compromise of the pod, the tunnel provider or the Kubernetes API; a malicious upstream server (existing quarantine applies).

## Slice plan

1. **PR-1 — ingress, off by default**: `remote_oauth` config and validation, remote listener with peer filter, `Host` check, route allow-list and timeouts, FR-008 on the main listener, configured origin for metadata (with `iss` support), FR-003 unchanged-behaviour test. Authorization still answers 404 on the remote listener. Tests first.
2. **PR-2 — remote sign-in**: remote clients (CLI/REST), redirect allow-list at registration, remote authorization request with user code, waiting page with binding cookie, approval by code (REST + new CLI `mcpproxy oauth requests`), token exchange and refresh bound to the public resource, per-grant budget, FR-021–FR-025, activity origin and sign-in events, `scripts/test-remote-oauth-e2e.sh`.
3. **PR-3 — surfaces and docs**: Web UI approval with code entry and remote marker in the Clients hub, Connect-free "Add remote client" action, macOS tray text, doctor section, audit caller kind `oauth`, `docs/features/remote-oauth.md` with the Kubernetes/cloudflared example.
4. **Manual check** (FR-041) after PR-2/PR-3 merge, recorded in `specs/145-remote-oauth-tunnel/verification/`.
5. **Later, separate spec or slice**: Client ID Metadata Documents with a host allow-list (ChatGPT prefers them), RFC 7009 revocation endpoint, Go tray notification, Spec 089 managed tunnels.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With remote mode off, the listener set, route table and answers on all Spec 132 addresses are identical to the previous release (automated).
- **SC-002**: 100% of requests on the remote listener to paths outside FR-007 get 404, and 100% of unauthenticated MCP requests there get 401 with no upstream work (automated, every route of the main route table).
- **SC-003**: In 100% of remote responses the issuer equals the configured origin and the resource and token audience equal the configured origin plus `/mcp/oauth/<client-id>`, whatever forwarding headers are sent (automated).
- **SC-004**: A user with a running tunnel goes from "remote mode off" to "ChatGPT on the web calls a read-only tool" in under 15 minutes following the docs (manual check, FR-041).
- **SC-005**: A revoked remote grant, or remote mode switched off, stops remote access within 1 second of the change, including on open sessions (automated).
- **SC-006**: No approval succeeds without the matching user code (automated, including concurrent requests for the same client).

## Assumptions

- The tunnel (Cloudflare Tunnel or any reverse proxy) terminates TLS and is configured by the user; MCPProxy does not start or manage it.
- The admin can reach a local surface (loopback Web UI through port-forward, CLI through `kubectl exec` or the socket, or the tray) within the 10-minute request life.
- ChatGPT supports DCR with a stable redirect URI when the server advertises `iss` (research.md R2, R3). Custom MCP connectors are documented for ChatGPT Business and Enterprise/Edu and as web-only (R7); Plus eligibility, mobile use and "Dots" could not be verified and are recorded by FR-041.
- Spec 132's storage, token formats and consent state machine are reused; no new dependencies.

## Out of Scope

- Starting, supervising or discovering a tunnel (rest of Spec 089).
- Exposing the Web UI, REST API, `/events` or plain `/mcp` remotely; approving through the public origin.
- Server edition (its users and front door are Spec 107/024 territory); remote mode is refused there.
- Confidential clients, CIMD, token introspection, RFC 7009 revocation endpoint (slice 5).
- Changing the loopback Spec 132 flow.

## Relation to Spec 089

This slice implements 089's FR-005, FR-007 (binding to the public resource), FR-009, FR-010 (remote origin marker), FR-013 and FR-014 (dedicated ingress) for a user-run tunnel. It deliberately differs from 089's FR-006: consent is not a credential-protected page served through the tunnel, but an out-of-band approval on a local surface matched by a user code, so no admin credential ever crosses the tunnel. 089's per-server exposure allowlist is replaced by the remote client's profile (a profile already is a server allow-list, evaluated per dispatch).

## Open design questions for the maintainer

Each has a recommendation; nothing here is decided until the maintainer says so.

- **OQ-1 Ingress classification.** (a) Dedicated remote listener, classification by socket — *recommended*: unforgeable, matches 089 FR-014, works with a sidecar connector that is a loopback peer. (b) One listener, remote when `Host` equals the public host — simpler config, but the boundary is a header and admin routes share the listener.
- **OQ-2 Master switch.** Require `mcp_oauth_enabled` on for remote mode — *recommended* (one experimental switch, one storage) — or make `remote_oauth.enabled` independent.
- **OQ-3 Remote client identity.** Remote-only clients (no API key, per-client address only, generic `/mcp/oauth` not served remotely) — *recommended*: no client choice at approval and a clean boundary. Alternative: any client may hold both local and remote logins under one binding (fewer rows, but the binding guard and revocation become mixed).
- **OQ-4 Approval check.** Admin types the user code — *recommended* (defeats concurrent attacker requests and click-through). Alternatives: admin sees the code and clicks Approve (weaker against habituation); no code (Spec 132 style; unsafe on a public origin).
- **OQ-5 CLI approval.** Add `mcpproxy oauth requests approve --code` — *recommended*, because a headless pod has no tray and the Web UI needs a port-forward. Spec 132 listed CLI approval as a non-goal for loopback; this reverses it for remote (and the same command could serve loopback requests).
- **OQ-6 Registration and redirect URIs.** DCR with an exact allow-list now, CIMD later — *recommended*. Default allow-list: ChatGPT's stable `https://chatgpt.com/connector_platform_oauth_redirect` plus Claude's `https://claude.ai/api/mcp/auth_callback` and `https://claude.com/api/mcp/auth_callback` (the `claude.com` path is inferred, research.md, and is checked before it ships) — *recommended*, editable; alternative: empty by default (safest, but every user must look up URIs). CIMD first would give a domain-verified client name but needs an outbound fetch with SSRF controls.
- **OQ-7 Remote tool surface.** The FR-022 allow-list, with `code_execution` off and `routing_mode: code_execution` falling back to the `retrieve_tools` set — *recommended* (`code_execution` orchestrates many tools in one call and is the largest remote attack surface). Alternative: follow `routing_mode` and the profile like local clients.
- **OQ-8 Binding guard.** Exempt remote-only clients (no anonymous path exists on the remote listener) — *recommended*. Alternative: keep the guard as is, which forces `require_mcp_auth` or `anonymous_profile` changes on the local side just to enable a remote client.
- **OQ-9 Tunnel headers on the main listener.** While remote mode is on, refuse with 421 requests carrying Cloudflare headers or the configured `client_ip_header` from any peer, and generic forwarding headers from peers not in `trusted_proxies` — *recommended* (catches a tunnel pointed at the wrong port with a rewritten `Host`, even from a trusted loopback peer). Cost: a user who also runs a reverse proxy in front of the main listener must list it in `trusted_proxies`, and cannot front the main listener with Cloudflare while remote mode is on. Alternative: only the public-`Host` rule.
- **OQ-10 Remote token lifetimes.** Keep Spec 132's 1 h / 30 days sliding and add an absolute 90-day grant lifetime — *recommended*. Alternatives: no absolute cap; shorter refresh window (e.g. 7 days) for remote.
- **OQ-11 Live reload.** `enabled` live, `listen` / `allowed_peers` restart-gated — *recommended*. Alternative: everything live (more listener lifecycle code) or everything restart-gated.
- **OQ-12 Audit caller kind.** Add `oauth` to the closed caller-kind enum, keyed by grant id — *recommended*. Alternative: reuse `agent_token` with a credential-kind field.
- **OQ-13 Write-capable remote profiles.** Allow any `max_tier` and warn in the doctor — *recommended*. Alternative: refuse remote bindings to profiles above `read` in this slice (matches the issue's read-only goal, but blocks legitimate write use).
- **OQ-14 Require `require_mcp_auth` with remote mode.** Recommend it in the docs and warn in the doctor (FR-035) — *recommended*, because forcing it changes local behaviour for every local client. Alternative: make `require_mcp_auth: true` a precondition of remote mode (FR-002), which closes the residual "trusted proxy rewrites `Host` to loopback" case in the threat model at the cost of breaking local clients that rely on unauthenticated `/mcp`.

## Commit Message Conventions *(mandatory)*

### Issue References
- ✅ **Use**: `Related #2139`
- ❌ **Do NOT use**: `Fixes #2139`, `Closes #2139`, `Resolves #2139`

### Example Commit Message
```
feat(oauth): remote listener for browser login (Spec 145 PR-1)

Related #2139

## Changes
- ...

## Testing
- ...
```
