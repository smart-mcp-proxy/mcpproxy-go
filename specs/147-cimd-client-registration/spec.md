# Feature Specification: Client ID Metadata Documents for browser sign-in (opt-in)

**Feature Branch**: `147-cimd-client-registration`
**Created**: 2026-12-06
**Status**: Draft — open questions OQ-1..OQ-10 wait for the maintainer; no implementation before they are decided
**Input**: Maintainer, 2026-12-06, after testing Spec 145 through a real Cloudflare tunnel with ChatGPT on the web: ChatGPT's "Advanced OAuth settings" offer "User-Defined OAuth Client", "Dynamic Client Registration (DCR)" and "Client Identifier Metadata Document (CIMD) (Unavailable)". "I think we need CIMD to be implemented on mcpproxy too."

**Related**: [Spec 132](../132-client-oauth-login/spec.md) (browser sign-in for MCP clients, loopback only), [Spec 145](../145-remote-oauth-tunnel/spec.md) (remote sign-in through your own tunnel; its FR-030 and slice 5 defer this feature), [Spec 087/101](../101-tpa-db/) (the TPA bundle fetcher, whose outbound-request rules are reused). Sources and client facts: [research.md](./research.md).

## Summary

Today an MCP client that signs in to MCPProxy must first register itself with Dynamic Client Registration (DCR, RFC 7591): it posts its name and return addresses and receives a random `client_id`. A Client ID Metadata Document (CIMD, [draft-ietf-oauth-client-id-metadata-document-03](https://www.ietf.org/archive/id/draft-ietf-oauth-client-id-metadata-document-03.txt), 2 November 2026) replaces that step. The client's `client_id` **is an `https` URL**; MCPProxy fetches the small JSON document at that URL and reads the client's name and return addresses from it. Nothing is registered and no registration record piles up.

The MCP authorization specification asks servers to support CIMD (SHOULD, since revision 2025-11-25) and, in revision 2026-07-28, **deprecates DCR**. Clients that support several methods are told to prefer CIMD when the server advertises it. ChatGPT shows CIMD as "(Unavailable)" for MCPProxy because MCPProxy's authorization-server metadata does not contain `client_id_metadata_document_supported: true`: OpenAI's guide names that member as the switch for CIMD (research.md R3; the dialog label itself is not documented, so this is the documented condition, not a quoted explanation of the label).

CIMD changes one thing in the security model: **MCPProxy makes an outbound request to an address that the sign-in request names.** In remote mode that request can be started by anyone on the internet who knows the tunnel hostname, before any approval. This spec therefore adds CIMD as a separate, **opt-in** switch for each mode (off by default), fetches only from **hosts the administrator has allowed**, hardens the fetch against server-side request forgery, and treats everything the document says as unverified display text. It changes nothing else: the remote client and profile, the type-the-code approval, the `allow_remote` switch, the return-address allow-list, the tokens and the choke point all stay as Spec 145 defines them. DCR stays on.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Updating changes nothing (Priority: P1)

A user who updates MCPProxy and does not switch CIMD on sees no difference. The metadata documents are byte-for-byte what they were, a `client_id` that is a URL is an unknown client as before, and MCPProxy makes no outbound request because of a sign-in.

**Why this priority**: an outbound fetch started by an unauthenticated request must never appear by accident.

**Independent Test**: with CIMD off in both modes, compare both metadata documents with the previous release and send authorization requests with `https` `client_id` values on the local and the remote surface; the answers equal the previous release and a recording network stub sees no outbound connection.

**Acceptance Scenarios**:

1. **Given** the default configuration with `mcp_oauth_enabled` and remote mode on, **When** a client reads the authorization-server metadata locally or through the tunnel, **Then** the document has no `client_id_metadata_document_supported` member.
2. **Given** CIMD off, **When** an authorization request carries `client_id=https://chatgpt.com/oauth/client.json`, **Then** it is answered as an unknown `client_id` is answered today and no outbound request is made.
3. **Given** CIMD on for remote mode only, **When** a local client reads the loopback metadata, **Then** it is unchanged, and a local authorization request with a URL `client_id` is refused without a fetch.

---

### User Story 2 - ChatGPT signs in through the tunnel without registering (Priority: P1)

Algis has remote mode working (Spec 145): profile `chatgpt-ro` with `allow_remote` on, remote client `chatgpt` bound to it. He switches on CIMD for remote mode. In ChatGPT's connector dialog "Client Identifier Metadata Document (CIMD)" is now available and selected. ChatGPT opens the sign-in page with its own `https://chatgpt.com/…` `client_id`. MCPProxy fetches that document once, checks it, and shows the usual waiting page with a code. Algis runs `mcpproxy oauth requests list`, sees the request for `chatgpt` with profile `chatgpt-ro`, "registration: metadata document", the identifier host `chatgpt.com` and the name the document claims (both marked unverified), and approves it with the code. ChatGPT receives tokens and lists the tools of `chatgpt-ro`.

**Why this priority**: this is the request, and remote mode is where the clients that prefer CIMD are.

**Independent Test**: a scripted public client with a metadata document served by a test HTTPS server (reached through the injected test transport, FR-041) runs discovery, authorization with a URL `client_id`, approval by code, code exchange, a tool call and a refresh, with no call to `/oauth/register`.

**Acceptance Scenarios**:

1. **Given** remote CIMD on, **When** a client reads `/.well-known/oauth-authorization-server` through the tunnel, **Then** the document contains `client_id_metadata_document_supported: true` and still contains `registration_endpoint`.
2. **Given** remote CIMD on and `chatgpt.com` in the allowed hosts, **When** an authorization request names an allowed `client_id` URL, the eligible remote client `chatgpt` in `resource`, and a return address that is both in the document and in `remote_oauth.redirect_uris`, **Then** a pending remote request with a user code is created exactly as for a DCR client.
3. **Given** that pending request, **When** the administrator approves it with the code, **Then** the login is stored for remote client `chatgpt`, pinned to its profile, and behaves in every later respect (tokens, limits, `allow_remote`, revoke) as a Spec 145 login.
4. **Given** an approved CIMD login, **When** the client refreshes its token, **Then** no outbound request is made.

---

### User Story 3 - The fetch cannot be turned against the operator (Priority: P1)

Whatever a sign-in request says, MCPProxy connects only to public internet addresses of hosts the administrator allowed, over HTTPS, sends nothing that identifies the user or the install, reads a small bounded answer once, and follows no redirect. A request that fails any rule is refused **before** any connection is made where the rule can be checked without one.

**Why this priority**: in remote mode the fetch is reachable by the internet before approval. It must not become a way to probe the operator's network, their cloud metadata service or MCPProxy itself.

**Independent Test**: the table of FR-012/FR-013 is run against the fetcher with an injected resolver and dialer: every refused class is refused, and the dialer records no connection attempt for classes refused before the connection.

**Acceptance Scenarios**:

1. **Given** remote CIMD on, **When** an authorization request names `client_id=https://evil.example/c.json` (host not allowed), **Then** it gets the error page, no DNS lookup and no connection are made.
2. **Given** an allowed host whose name resolves to `127.0.0.1`, `10.0.0.5`, `169.254.169.254`, `[::1]`, `[fd00::1]` or `[::ffff:10.0.0.5]`, or to a mix of a public and one such address, **When** the fetch runs, **Then** no connection is made and the request is refused.
3. **Given** an allowed host that answers `302` to an internal address, **When** the fetch runs, **Then** the redirect is not followed and the request is refused.
4. **Given** an allowed host that sends a 10 MiB body, or sends one byte per second, **When** the fetch runs, **Then** it stops at the size limit or the deadline and the request is refused.
5. **Given** 100 authorization requests per second with different allowed-host `client_id` paths, **When** they arrive through the tunnel, **Then** at most the FR-016 number of outbound requests is made and the rest are refused without one.

---

### User Story 4 - A look-alike cannot pass as a known app (Priority: P1)

An attacker publishes `https://chatgpt.com.evil.example/oauth/client.json` with the name "ChatGPT". In remote mode the request is refused without a fetch because the host is not allowed, and even an allowed host could only ever have the code delivered to an address in `remote_oauth.redirect_uris`. In local mode the consent page shows the full identifier host and the return host as plain text, and labels the claimed name as unverified.

**Why this priority**: the name in the document is chosen by whoever publishes it. The operator must be shown what is checked (where the result goes) apart from what is only claimed.

**Independent Test**: sign-in requests with look-alike hosts, internationalised hosts, a `client_id` equal to the public origin, and documents whose `client_id` differs from the URL by case, port, trailing slash or percent-encoding are all refused or shown with the exact host.

**Acceptance Scenarios**:

1. **Given** a document at an allowed URL whose `client_id` member differs from the requested URL in any byte, **When** it is fetched, **Then** the request is refused and the document is not cached.
2. **Given** a valid document that lists `https://evil.example/cb` among its return addresses, **When** a remote authorization request presents that address, **Then** it is refused because the address is not in `remote_oauth.redirect_uris`.
3. **Given** a pending CIMD request, **When** the administrator views it in the CLI, the Web UI or the tray, **Then** the claimed name and the identifier host are each labelled unverified, shown as plain text, and the return host is shown separately.
4. **Given** a document with `logo_uri`, `client_uri`, `policy_uri`, `tos_uri` or `jwks_uri`, **When** it is processed, **Then** none of them is fetched, linked or rendered.

---

### User Story 5 - A desktop client signs in locally without registering (Priority: P2)

With local CIMD on, a desktop client that publishes a metadata document (research.md R4) opens `http://127.0.0.1:8080/oauth/authorize` with its URL `client_id` and a loopback return address. MCPProxy fetches the document and opens the usual consent page (Spec 132). The administrator approves it there, choosing or confirming the client and profile as today.

**Why this priority**: local DCR works today; this removes stale registrations and follows the direction of the MCP specification, but nothing is blocked without it.

**Independent Test**: the Spec 132 scripted client runs the local flow with a URL `client_id` and no registration call; the Spec 132 gate script still passes with CIMD off and on.

**Acceptance Scenarios**:

1. **Given** local CIMD on, **When** a client reads the loopback authorization-server metadata, **Then** it contains `client_id_metadata_document_supported: true` and `authorization_response_iss_parameter_supported: true`, and every local authorization response carries `iss`.
2. **Given** a document that lists `http://127.0.0.1/callback`, **When** the client presents `http://127.0.0.1:53124/callback`, **Then** it matches under the existing Spec 132 loopback rule (port ignored).
3. **Given** a local CIMD request, **When** the consent page opens, **Then** it shows the identifier host and the note that any program on this computer can present this identifier.

---

### User Story 6 - Switch off, revoke, reset (Priority: P2)

Switching CIMD off stops new CIMD sign-ins at once and stops existing CIMD logins until it is switched on again. Revoking a client or login, `oauth remote reset`, and a change of `public_origin` treat CIMD logins exactly as they treat DCR logins.

**Independent Test**: approve a CIMD login, switch CIMD off, observe refusal without token rotation, switch it on, observe the login working; then revoke and observe permanent refusal.

**Acceptance Scenarios**:

1. **Given** an approved remote CIMD login, **When** remote CIMD is switched off, **Then** pending CIMD requests and unexchanged codes are cancelled, the next MCP request gets 403, the next refresh gets `invalid_grant` with nothing rotated, and DCR logins are unaffected; **When** it is switched on again, **Then** the kept login works.
2. **Given** an approved CIMD login, **When** its host is removed from the allowed hosts, **Then** the same happens for logins of that host only.
3. **Given** CIMD logins exist, **When** `mcpproxy oauth remote clients revoke chatgpt` or `mcpproxy oauth remote reset` runs, **Then** they end as DCR logins do, and reset also removes every stored CIMD client record and clears the cache.

### Edge Cases

- **The metadata host is down or slow**: the sign-in is refused with an error page ("could not read the app's metadata document from `<host>`; try again"), no redirect to the client. Existing logins are not touched, because refresh never fetches.
- **The document changes after approval** (new name, new return addresses): existing logins continue. The next sign-in uses the new document; the approval view says "the app's metadata changed since it was last approved" when the name or the return-address list differs from the stored record.
- **The same URL `client_id` used for two remote clients** (two connectors pointing at `/mcp/oauth/a` and `/mcp/oauth/b`): two separate logins; the client record is per pair of `client_id` and resource (draft §10.12).
- **A vendor uses one `client_id` per connector** (ChatGPT's `https://chatgpt.com/oauth/{callback_id}/client.json` form, used only for servers that do not return `iss`; MCPProxy returns `iss`, so ChatGPT uses the stable `https://chatgpt.com/oauth/client.json`, research.md R3): the host allow-list covers both; every URL is its own cache entry and counts against the fetch budget.
- **Two apps on one host** (`chatgpt.com` serves the documents of ChatGPT and of Codex; `claude.ai` those of Claude and Claude Code): allowing the host allows both documents to be fetched. Which of them can complete a remote sign-in is decided by `remote_oauth.redirect_uris`, not by the host list.
- **A document that asks for `private_key_jwt` only**: refused with `invalid_client`; MCPProxy accepts public clients only (OQ-6).
- **A client sends client authentication (`client_secret`, `client_assertion`) to the token endpoint**: refused with `invalid_client` (draft §5).
- **A document with `client_secret`**: refused (draft §4.1).
- **`Cache-Control: no-store` or `max-age=0`**: the document is still kept for the minimum time (FR-015); the draft allows a server to fetch less often than the headers ask.
- **An outbound proxy is configured** (`HTTPS_PROXY`): the fetch does not use it (FR-013). If there is no direct route, CIMD sign-ins fail and DCR remains.
- **A switch change in the middle of a sign-in** (local): a client that read the metadata before CIMD was switched on or off and sends its authorization request after may get a response with or without `iss` that it did not expect, and reject it. It succeeds on the next attempt, when it reads the metadata again. Remote mode always sends `iss` and is not affected.
- **No DNS, air-gapped install**: every CIMD sign-in fails with the error page; DCR keeps working. The doctor reports the failures.
- **A DCR `client_id` that looks like a URL**: cannot happen; generated ids are 22 base62 characters. A `client_id` that starts with `https://` is always treated as CIMD or refused, never looked up as a registration.
- **Sign-in through the generic local address `/mcp/oauth`**: allowed locally as in Spec 132; never remotely (Spec 145 FR-007).
- **Server edition**: CIMD is unavailable, as Specs 132 and 145 are.

## Requirements *(mandatory)*

### Functional Requirements

**Configuration, defaults and advertisement**

- **FR-001**: CIMD has two independent switches, both default `false`, personal edition only, live on config reload:
  - `remote_oauth.cimd.enabled` — for remote requests (Spec 145).
  - `mcp_oauth_cimd.enabled` — for local requests (Spec 132).
  Each block also holds `client_id_hosts` (FR-004). CIMD is **active** for a mode only while its switch is on, its parent (`remote_oauth.enabled`, `mcp_oauth_enabled`) is on, and `client_id_hosts` is not empty; otherwise it is inactive and FR-002 applies. A CIMD switch left on never makes a configuration invalid: switching the parent off, or emptying the host list, is always accepted and simply makes CIMD inactive, so no CIMD setting can stand in the way of switching remote mode or browser sign-in off. Only a malformed host entry (FR-004, FR-006) or the server edition with a switch on is a configuration error naming the field. Wherever this spec says "CIMD on" it means active. (Field names are proposed; OQ-1.)
- **FR-002**: With CIMD inactive, that mode behaves exactly as before this feature: its authorization-server metadata has no new member, a `client_id` beginning with `https://` is answered exactly as an unknown `client_id` is answered today, no name is resolved and no connection is made. Pinned by a test that compares the metadata documents byte for byte and records outbound connections.
- **FR-003**: With CIMD active, the authorization-server metadata **of that mode only** (loopback origin for local, `public_origin` for remote) gains `client_id_metadata_document_supported: true`. `registration_endpoint` stays. `token_endpoint_auth_methods_supported` stays `["none"]`; claude.ai and Codex use CIMD only when it contains `none`, and ChatGPT, whose document prefers `private_key_jwt`, falls back to `none` when the server offers nothing else (research.md R3, R4). The local metadata also gains `authorization_response_iss_parameter_supported: true`, and every local authorization request created while it is advertised (DCR clients too) records that fact and gets `iss`, equal to the loopback issuer, on its response — success and error redirects; a request created while it was not advertised never gets `iss`. Metadata and responses therefore agree at every moment. A client that read the metadata on one side of a switch change and starts its request on the other may see one failed sign-in and succeeds when it reads the metadata again (edge cases; draft §7, RFC 9207; remote mode always sends `iss`, Spec 145 FR-011).
- **FR-004**: `client_id_hosts` is the list of hosts MCPProxy may fetch a metadata document from. An entry is one DNS host name in lower-case ASCII (A-labels for internationalised names), at least two labels, no port, no wildcard, no IP literal, no trailing dot. Matching is exact string equality with the host of the `client_id` URL; a subdomain does not match. Defaults: remote `["chatgpt.com", "claude.ai"]`; local `["claude.ai", "chatgpt.com", "vscode.dev"]` (Claude Code, Codex, VS Code; each confirmed by a fetch, research.md R4). An explicit empty list makes CIMD inactive (FR-001). No value means "any host" (OQ-2).

**The client identifier**

- **FR-005**: A `client_id` is handled as CIMD only when it begins with the exact bytes `https://` and CIMD is on for the request's mode. It is accepted only if all of these hold, checked on the string as received, with no normalisation: at most 512 bytes; parses as an absolute URL; scheme `https`; no userinfo; no port; no query; no fragment; a path other than `/`; no empty, `.` or `..` path segment, also when percent-encoded; no backslash, control character or space; the host is lower-case ASCII, is not an IP literal, and equals an entry of `client_id_hosts` for the mode. A `client_id` that fails is refused with an error page and no outbound activity. (The draft allows a port and discourages a query; refusing both is a deliberate narrowing, OQ-3.)
- **FR-006**: A `client_id` whose host equals the host of `remote_oauth.public_origin`, or that equals any issuer or resource identifier of this install, is refused (draft §10.1; it would also make MCPProxy call itself through the tunnel). Configuration validation refuses a `client_id_hosts` entry equal to the `public_origin` host. (Another host name the operator routes to the same tunnel is not detectable; such a name is only fetched if the operator lists it.)
- **FR-007**: Client identifiers are compared as byte strings everywhere (cache key, the document's `client_id` member, the token request, stored records). Two URLs that differ in case, encoding or a trailing slash are different clients.

**Fetching the document**

- **FR-008**: A document is fetched only from the authorization endpoint, only after every check that needs no document has passed, in this order: rate limit; CIMD on; FR-005 and FR-006; `response_type`, PKCE and `resource` syntax; for remote requests, `resource` names an eligible remote client (Spec 145 FR-018 rules) and the presented `redirect_uri` equals an entry of `remote_oauth.redirect_uris`; for local requests, FR-028, the presented `redirect_uri` has a valid Spec 132 shape and a per-client `resource` names an existing client; the pending-request caps have room; then the cache (FR-015) and the fetch budget (FR-016). The token endpoint, the MCP endpoint, the waiting page, the metadata documents and every local management surface never fetch.
- **FR-009**: The request is `GET <client_id>` over HTTPS with `Accept: application/json` and a fixed `User-Agent` that names MCPProxy without a version. It carries no cookie, no `Authorization`, no `Referer`, no forwarded-for header, nothing derived from the sign-in request other than the URL, and nothing that identifies the install or the user. No cookie from the answer is kept.
- **FR-010**: TLS uses the system trust store, verifies the certificate for the `client_id` host, and requires TLS 1.2 or later. There is no option to skip verification or to add a trust root for this fetch.
- **FR-011**: The answer is accepted only if: the status is exactly `200`; no redirect is followed (any `3xx` is a failure, draft §6); the `Content-Type` media type is `application/json` or `application/<something>+json`; the body is at most 5 KiB (5120 bytes; reading stops there and a longer body is a failure; this is the draft's recommended limit, and the documents observed are 317 to 590 bytes, research.md R4); the whole exchange — name resolution, connection, TLS, headers and body — finishes within 5 seconds; the body is one JSON object with nothing after it.
- **FR-012**: Outbound address rule. Before connecting, the host name is resolved once. **Every** address in the answer must be a public unicast address; if any is not, nothing is connected (no "try the next address"). Not public means: loopback, private (RFC 1918, unique-local), carrier-grade NAT (`100.64.0.0/10`), link-local (including `169.254.169.254` and `fe80::/10`), unspecified, multicast, broadcast, documentation, benchmarking, reserved and every other block of the IANA special-purpose registries (RFC 6890); an IPv4-mapped, IPv4-compatible, NAT64 (`64:ff9b::/96`), 6to4 or Teredo IPv6 address is judged by the IPv4 address inside it and refused if in doubt. The connection is made to one of the checked addresses, and the same rule is enforced again at dial time on the address actually connected to (so a second DNS answer cannot move the connection). Addresses that only the local network makes special (a network-specific NAT64 prefix, public space routed internally) cannot be told apart and are the residual case of the threat model. No configuration, environment variable, flag or build option of the shipped binary relaxes this rule; the draft's loopback exception for development is not implemented.
- **FR-013**: The egress rules are the TPA bundle fetcher's (`internal/security/scanner/tpa_fetch.go`: address classes, dial-time control, host-only logging), moved to a shared package and used in their strictest form: public addresses only, `https` only, zero redirects, **and never through a proxy**. The fetch always connects directly to an address it checked itself; `HTTPS_PROXY`, `ALL_PROXY` and any other proxy setting are ignored for it, because a proxy would resolve the name on its own and connect where FR-012 cannot see. On a machine that can reach the internet only through a proxy, CIMD sign-ins fail with the error page and DCR remains; the doctor says so (FR-037). The TPA fetcher's behaviour does not change.
- **FR-014**: Logs, activity rows, error pages and status fields about a fetch name the host and a fixed outcome word only (`ok`, `not_allowed`, `dns`, `address`, `connect`, `tls`, `status`, `redirect`, `type`, `size`, `timeout`, `json`, `mismatch`, `invalid`, `budget`). They never contain the URL path, the body, a header value or the resolved address. An error page shown to a remote browser names no outcome word beyond "could not read the app's metadata document".

**Caching and budgets**

- **FR-015**: A valid document is cached in memory by its `client_id`, separately per mode. Lifetime: the answer's `Cache-Control: max-age` when present, clamped to between 10 minutes and 24 hours; 1 hour otherwise; `no-store` and `no-cache` are treated as the minimum. The cache holds at most 32 documents per mode (least recently used is dropped). Failures and invalid documents are never cached as documents (draft §6.2). Each allowed host has, per mode, a **host epoch** that advances when the host is removed from `client_id_hosts` or CIMD becomes inactive for the mode (FR-001); it never goes back when the host or the switch returns, and adding or removing a *different* host, or changing `remote_oauth.redirect_uris`, does not touch it (the Spec 145 rules for a removed return address and a changed `public_origin` apply as they are). An advance drops the host's cached documents. Every fetch notes its host's epoch at the start; a result that arrives in a later epoch is discarded — not cached, and the authorization request that waited for it is refused with the error page. The epoch is read again, and the pending request created, under one lock that the configuration change also takes, so no request can be created from a result of an earlier epoch and none can be missed by the cancellation of FR-033. The cache is not persisted.
- **FR-016**: Fetch budget, per mode: at most 2 fetches in flight; at most 6 fetches per minute in total; after a failed fetch of a `client_id`, no new fetch of the same `client_id` for 60 seconds; concurrent requests for the same `client_id` share one fetch. A request that needs a fetch the budget does not allow is refused with the error page ("try again in a minute") and counted. The remote and local budgets are separate, so a remote flood cannot stop local sign-in. These limits are in addition to the existing per-endpoint and per-address limits of the authorization endpoint. There is one budget per mode, so SC-004 holds. A flood of requests that name allowed hosts can use it up and so delay **new** CIMD sign-ins whose document is not in the cache; logins that exist are not affected (refresh never fetches), a document fetched in the last 10 minutes or more is served from the cache, and DCR is unaffected. This is the same denial of new sign-ins that Spec 145 accepts for its pending-request caps; no fallback to stored data is made (OQ-10).

**Validating the document**

- **FR-017**: A fetched document is accepted only if:
  - `client_id` is a string equal, byte for byte, to the requested URL (draft §4);
  - `redirect_uris` is an array of 1 to 10 strings, each valid under the mode's existing rule (Spec 132: `https`, or `http` on `127.0.0.1`, `[::1]` or `localhost`; no fragment, no userinfo, no custom scheme). The cache keeps every valid entry. In remote mode a request may use only an entry that is also in `remote_oauth.redirect_uris` at the time of that request, so adding or removing an allow-list entry takes effect at once without a new fetch;
  - `grant_types`, when present, contains `authorization_code`; `response_types`, when present, contains `code` (draft §6);
  - `token_endpoint_auth_methods_supported`, when present, contains `none`; otherwise `token_endpoint_auth_method`, when present, is `none`; when neither is present the method is `none`. The RFC 7591 default (`client_secret_basic`) is never applied (draft §5);
  - it has no `client_secret` and no `client_secret_expires_at` member, and neither auth property names `client_secret_post`, `client_secret_basic` or `client_secret_jwt` (draft §4.1).
  Any other failure is `invalid`. An invalid or mismatching document is refused with the error page; the browser is **not** redirected to the client (draft §6.1).
- **FR-018**: From an accepted document MCPProxy uses only: `client_id`, the valid `redirect_uris`, and `client_name` (optional; cleaned and cut exactly as a DCR `client_name` is — control and format characters removed, 128 bytes). Every other member is ignored: `jwks`, `jwks_uri`, `logo_uri`, `client_uri`, `policy_uri`, `tos_uri`, `scope`, `software_statement`, `software_id` and any unknown member are neither fetched, stored, linked nor shown.
- **FR-019**: The presented `redirect_uri` must match a valid return address: exact string equality for `https`; for local requests the existing Spec 132 loopback rule (port ignored). Remote mode adds no new kind of return address in this spec; whatever `remote_oauth.redirect_uris` accepts is what a CIMD client may use.
- **FR-020**: A pending sign-in request stores a snapshot of what was validated: the `client_id`, the matched return address, the cleaned name and the valid return addresses. Approval, the waiting page, the redirect and the code exchange use the snapshot; they never fetch again and never read the cache. All Spec 145 re-checks at delivery and exchange (`redirect_uris`, `public_origin`, remote-mode generation, `allow_remote`) apply to the snapshot unchanged, The snapshot also records its host's epoch (FR-015); delivery of the code and the exchange succeed only while that epoch is still current, so a request made before its host was removed, or before CIMD was switched off, cannot complete after the host or the switch comes back, while a change to another host leaves it alone.

**Fit with remote mode (Spec 145)**

- **FR-021**: A CIMD client is not a remote client and does not create one. The remote client — and through it the profile — is the one named by the `resource` parameter (`<public_origin>/mcp/oauth/<client-id>`), which must already exist, be bound to a named profile with `allow_remote` on, and pass every Spec 145 eligibility rule. The metadata document replaces only the anonymous DCR registration record. There is no automatic creation or choice of a remote client or profile from anything in a document.
- **FR-022**: Approval is unchanged: the waiting page with the binding cookie, the user code typed on a local surface, the wrong-code counter, the 10-minute life, the pending caps (5 in total, 2 per remote client; CIMD and DCR requests share them). No document content can approve, pre-approve or shorten anything.
- **FR-023**: Tokens, lifetimes, limits, the tool surface, activity origin and every per-request check (`allow_remote`, binding, profile) are Spec 145's. The token endpoint accepts a CIMD login's code or refresh token only when the request's `client_id` equals the stored `client_id` byte for byte; it sends no outbound request. A token request that carries client authentication of any kind is refused with `invalid_client`.
- **FR-024**: The remote choke point and allow-list are unchanged: no remote route is added. CIMD requests arrive on the existing `GET /oauth/authorize` and `POST /oauth/token`. `POST /oauth/register` keeps working for DCR clients while CIMD is on (OQ-5).
- **FR-025**: A stored **CIMD client record** is written only when a login is stored (code exchange), keyed by mode, `client_id` and resource: the snapshot of FR-020, when it was first and last approved, and by whom. Before a login exists no CIMD client record, document or fetch result is persisted; there is no pool of unapproved records to cap or evict. The only writes an unapproved request can cause are the sign-in activity rows Spec 132 and Spec 145 already write for a pending request, bounded by the pending-request caps (FR-036).

**Fit with local sign-in (Spec 132)**

- **FR-026**: Local CIMD requests use the Spec 132 flow unchanged after the document is validated: the pending request, the consent page at `/ui/authorize`, the per-client and generic addresses, the client suggestion by reported name, profile choice and the binding guard. The reported name is the document's cleaned `client_name`, or the identifier host when there is none.
- **FR-027**: A CIMD `client_id` is public. Equality of `client_id` is never proof that two requests come from the same installation or the same program. Wherever Spec 132 relies on "this same registration signed in before" (the "Replace the previous browser login" option), a CIMD request is offered the option only un-selected, with the note of FR-031. Nothing is skipped, pre-approved or remembered because a `client_id` was approved before: every sign-in is approved by the administrator.
- **FR-028**: A local authorization request with a URL `client_id` whose `Sec-Fetch-Site` header is present and is neither `none` nor `same-origin` is refused before any fetch. A web page the user happens to visit can therefore not make MCPProxy fetch a document or raise a sign-in notification by navigating the browser; a client that opens the system browser itself is unaffected.

**What the operator sees**

- **FR-029**: Every surface that shows a pending request or a login (CLI `oauth requests list|show`, the Web UI approval and Clients pages, the tray row and notification, REST) shows for a CIMD client: registration kind "metadata document" (DCR: "registered"); the **identifier host** labelled "unverified"; the claimed name labelled "unverified" (as the reported name is today); and, separately and unchanged, the return host. REST and CLI JSON carry the full `client_id` URL; human-readable surfaces show the host and offer the full URL on request.
- **FR-030**: All text from a document or a `client_id` is shown as plain text only, cleaned as in FR-018, never as a link, an image or markup. Hosts are shown exactly as received, in ASCII; an `xn--` label is shown in that form and never converted for display.
- **FR-031**: Approval surfaces state what is and is not checked, in one sentence each: "The sign-in result will be sent to `<return host>`." and "The name and the identifier `<identifier host>` are what the app claims; MCPProxy cannot verify which program is asking." For a local request whose return address is a loopback address the second sentence continues "Any program on this computer can present this identifier."
- **FR-032**: When the name or the valid return addresses of a request differ from the CIMD client record of the same `client_id` and resource, the approval view says "This app's metadata changed since it was last approved" and shows the old and new name and return hosts. It is advice; it blocks nothing.

**Revoke, switch off, reset**

- **FR-033**: Switching a mode's CIMD off, or removing a host from its `client_id_hosts`: cancels the affected pending requests and unexchanged codes; closes the affected open streams; from then on every use of an affected CIMD login is refused — MCP requests with 403, refresh and code exchange with `invalid_grant` — with no rotation and no state change. Logins are kept and work again when the switch or the host comes back (the rule Spec 145 uses for `allow_remote`, OQ-17 there). At the token endpoint this check runs first, in both modes: a request whose `client_id` is a URL, or whose code or refresh token belongs to a CIMD login, is checked against the mode's CIMD state **before** any code consumption, rotation or replay detection, so a retry or a replayed code or refresh token that arrives while CIMD is inactive gets `invalid_grant` and revokes nothing (as Spec 145 FR-024 orders the origin check). DCR logins are never affected (OQ-7).
- **FR-034**: Revoking a login, revoking or removing a remote client, forgetting a local client, `mcpproxy oauth remote reset`, switching remote mode off and changing `public_origin` act on CIMD logins exactly as on DCR logins. Reset and forget also delete the CIMD client records in their scope. A change of the document at the client's URL never revokes or alters an existing login (no background fetch exists to notice it; OQ-8).
- **FR-035**: Remote CIMD logins and records live only under the remote-mode marker of Spec 145 FR-025a; local ones follow the Spec 132 lazy-bucket and ever-used rules. CIMD logins, their token lookups and their client records are stored where a binary that does not know CIMD does not read them (their own storage buckets, not a new field on the existing login records), so after a downgrade no CIMD token is accepted — also when CIMD was inactive at the time. A test with the previous release's readers on a database that holds CIMD logins pins this.

**Activity, audit and doctor**

- **FR-036**: Sign-in events (request created, approved, denied, expired, cancelled, code exchanged, refresh, revoke) for a CIMD client carry registration kind `cimd` and the `client_id`. Fetch attempts and refusals are **not** activity rows: they are counted in memory per minute by host and outcome word (FR-014) for the doctor, so a request that never becomes a pending request writes nothing. The `fetch` outcome of the request that did become pending is a field of its request-created event.
- **FR-037**: The doctor's `remote_oauth` section and the Spec 132 status gain: whether CIMD is on per mode; the allowed hosts; fetches and failures by host and outcome in the last 24 hours; a warning when CIMD is on and every fetch in the last hour failed (likely no direct outbound access); a note when a proxy is set in the environment that the metadata fetch does not use it.

**Documentation and acceptance**

- **FR-038**: `docs/features/remote-oauth.md` and `docs/features/client-oauth-login.md` gain a CIMD section: what it is, that it is optional and off, the outbound request it causes and to which hosts, how to enable it, what the approval view shows, how to add a host, how to switch off and what that does to logins, and the per-client table of research.md (which clients use CIMD, their identifier hosts).
- **FR-040 (automated)**: Table tests for FR-005, FR-011, FR-012 and FR-017 with an injected resolver, dialer and clock, each row asserting whether a connection was attempted. Flow tests for remote and local sign-in with a URL `client_id`, including: off-state equality (FR-002); every FR-008 early refusal makes no fetch; host removed and switch off (FR-033); document changed between two sign-ins (FR-032); two remote clients with one `client_id`; budget exhaustion; token request with a different `client_id` or with client authentication. The Spec 132 and Spec 145 gate scripts pass unchanged with CIMD off and with it on.
- **FR-041**: Tests reach a test HTTPS server through a transport injected in the test binary. The shipped binary has no switch that lets the fetch reach a loopback or private address (FR-012), so the end-to-end scripts that drive a built binary cover CIMD only up to the refusals; the positive path is covered by in-process tests and the manual check.
- **FR-042 (manual)**: A recorded check through a real tunnel: ChatGPT on the web shows CIMD as available and completes a sign-in with it; claude.ai does the same or its behaviour is recorded. For the local slice, a recorded check with one desktop client that publishes a document. Records go to `specs/147-cimd-client-registration/verification/`.

### Key Entities

- **CIMD settings**: `remote_oauth.cimd` and `mcp_oauth_cimd`, each `enabled` and `client_id_hosts`.
- **Client identifier**: an `https` URL that passed FR-005/FR-006; compared as bytes.
- **Fetched document**: `client_id`, valid return addresses, cleaned name, fetched-at and expires-at; memory only, at most 32 per mode.
- **Host epoch**: per mode and allowed host; advances on removal of the host or when CIMD becomes inactive (FR-015).
- **Request snapshot**: the part of a document a pending request was created from (FR-020); memory only, lives with the request.
- **CIMD client record**: per mode, `client_id` and resource; the last approved snapshot and approval times; stored with the first login.
- **Login (grant)**: the Spec 132 or Spec 145 login, whose registration reference is the `client_id` URL and whose registration kind is `cimd`.
- **Fetch counters**: per mode, by host and outcome, for the doctor.

## Threat model

Read with the Spec 145 threat model; only the differences are listed.

**What is new.** One outbound HTTPS request, made by the core, to a URL taken from an authorization request. Remotely the request can be sent by anyone who knows the tunnel hostname, before approval. Locally it can be sent by any local program.

**Server-side request forgery.** The attacker's lever is the `client_id`. It must name an allowed host (FR-004, FR-005), so with the defaults the only reachable hosts are the vendors' own. An operator who adds a host accepts that the internet can make MCPProxy send `GET` requests to `https` paths on it. For any allowed host: only public addresses, every resolved address checked and the connected one checked again (FR-012), no redirects, `https` on port 443 only, no credentials or identifying headers (FR-009), 5 KiB and 5 seconds (FR-011), and a small global budget (FR-016). The answer is never returned to the requester: the remote browser learns only "could not read" or gets the waiting page. A timing difference between failure kinds remains and reveals nothing about the operator's own network, because no inward address is ever contacted.

**Using MCPProxy as a traffic source.** At most 6 requests per minute per mode leave the machine, to allowed hosts only, whatever the inbound rate.

**Client impersonation by a look-alike URL.** A document proves one thing: its host served it. It does not prove that the program or the web session asking for sign-in belongs to that host. So:
- Remote: a code is delivered only to an address in `remote_oauth.redirect_uris` (exact match), whatever the document says, and only to the browser that holds the binding cookie. A look-alike host is not allowed and is not fetched. An attacker who uses the vendor's genuine `client_id` and return address gains what they could gain with DCR today: a pending request the administrator would have to approve by typing the attacker's code (Spec 145 threat model, unchanged).
- Local: any local program can present a well-known `client_id` together with a loopback return address (MCP specification, "Localhost Redirect URI Risks"). The consent page says so (FR-031), nothing is remembered between sign-ins (FR-027), and the administrator approves each one. This is the same trust as local DCR today, where any local program can register under any name.
- Names and hosts are shown as claimed and unverified (FR-029–FR-031); nothing from a document is fetched or rendered beyond text (FR-018).

**Return-address validation.** Three independent conditions must hold for a remote redirect: the address is in the document, it equals the presented one byte for byte, and it is in the operator's allow-list at request time and again at delivery and exchange (FR-017, FR-019, FR-020). A document can therefore only narrow where a code may go, never widen it. No error is redirected before all three hold.

**A changed or hijacked document** (vendor domain compromise, expired domain): affects new sign-ins only; each still needs approval by code and, remotely, an allow-listed return address. Existing logins neither gain nor lose anything (FR-034).

**Drive-by from a web page (local).** A page can navigate the user's browser to the loopback authorization endpoint. FR-028 refuses such a navigation for a URL `client_id` before any fetch, and the host allow-list bounds what could be fetched if a browser does not send `Sec-Fetch-Site`.

**Privacy.** The metadata host sees the egress address of the MCPProxy machine and the time of a sign-in attempt, at most once per cache lifetime per `client_id`. It sees no user identifier and no version (FR-009).

**What remains.** (1) An address that is public by every registry but that the operator's own network translates or routes inward — a network-specific NAT64 prefix (RFC 6052), a public block used internally — cannot be recognised. To use it the attacker must control the DNS answer for an **allowed** host; the result is one TLS handshake attempt to port 443 of that address, which fails certificate verification for the vendor host, sends no request and returns nothing to the requester. Operators of such networks should leave CIMD off or list only hosts whose DNS they trust; the docs say so (FR-038). (2) DNS for an allowed vendor host answering with a public address the attacker controls (DNS hijack) lets the attacker serve a document; it still needs a valid certificate for the vendor host. (3) Social engineering of the approval, as in Spec 145.

## Open questions (maintainer decides)

- **OQ-1 Opt-in and switch shape.** *Recommendation:* opt-in, off by default, one switch per mode (`remote_oauth.cimd.enabled`, `mcp_oauth_cimd.enabled`), because the two modes have different exposure and the local one changes the path of clients that work today with DCR. Alternative: one switch for both; or on by default with remote mode (not recommended: it adds outbound requests to an existing opt-in without a new decision).
- **OQ-2 Which hosts may be fetched.** *Recommendation:* an exact host allow-list in both modes, with vendor defaults; no "any host" value. It makes "MCPProxy only fetches from hosts you named" true by design and removes most of the SSRF and impersonation surface. Cost: a client whose host is not listed sees the server advertise CIMD, tries it, and gets the error page instead of falling back to DCR; the page and the doctor name the host to add. Alternatives: any public host locally (admin approval is the gate, as with DCR); exact `client_id` URLs instead of hosts (stricter, but ChatGPT's per-connector URL form cannot be listed in advance).
- **OQ-3 Port and query in a `client_id`.** *Recommendation:* refuse both (port 443 only, no query). No known client needs them; it removes port probing and cache-key games.
- **OQ-4 Order of delivery.** *Recommendation:* remote mode first (it is what ChatGPT and claude.ai use), local mode as the last slice and only after a recorded check with a desktop client. Alternative: drop local CIMD from this spec until a client needs it.
- **OQ-5 Does DCR stay on.** *Recommendation:* yes, unchanged, with no new switch now. The MCP specification deprecates DCR from 2026-07-28 but keeps it for at least twelve months, and several clients still use only DCR (research.md R4). Revisit a `dcr: off` switch for remote mode once the listed clients all work with CIMD; an operator who runs only CIMD clients would then stop accepting anonymous registrations.
- **OQ-6 `private_key_jwt`.** *Recommendation:* not now. Public clients only; a document that offers `none` among its methods works, one that offers only `private_key_jwt` is refused. Supporting it would need a second fetch (`jwks_uri`) and JWT validation, and it would be the first real evidence of which client is asking — worth its own spec if a vendor requires it.
- **OQ-7 Switching CIMD off.** *Recommendation:* existing CIMD logins stop and are kept (FR-033), matching `allow_remote` and remote mode: off means off. Alternative: off only stops new sign-ins and existing logins continue until revoked.
- **OQ-8 Re-reading documents for existing logins.** *Recommendation:* never (FR-034): no background outbound traffic and no login lost to a vendor outage. The draft suggests invalidating refresh tokens when a re-fetch shows a `client_id` mismatch; with no re-fetch this cannot be noticed until the next sign-in. Alternative: re-fetch on refresh once the cache entry has expired and refuse on mismatch.
- **OQ-10 A flood that uses up the fetch budget.** *Recommendation:* accept it (FR-016): it delays only new CIMD sign-ins with a cold cache, as a pending-request flood already can in Spec 145. Alternative: let a previously approved identifier proceed from its stored record when no fetch is possible; the review showed this needs an expiry, a rule for vendor outages and a persisted failure mark, which is more machinery than the risk justifies.
- **OQ-9 Body limit.** *Recommendation:* 5 KiB, the draft's recommended limit; the largest document seen is 590 bytes. Alternative: 16 KiB, the limit DCR bodies have today, if a vendor later publishes inline keys.

## Slice plan

1. **PR-1 — the fetcher, not wired**: shared egress package extracted from the TPA fetcher with its tests unchanged; `client_id` rules (FR-005–FR-007); fetch (FR-009–FR-014); document validation (FR-017, FR-018); cache and budget (FR-015, FR-016). Pure package with table tests (FR-040). No config, no route, no behaviour change.
2. **PR-2 — remote mode**: `remote_oauth.cimd` config and validation; metadata member (FR-003); authorize and token paths (FR-008, FR-019–FR-025); switch-off and host-removal behaviour (FR-033, FR-034); activity events and counters (FR-036); CLI and REST fields (FR-029); off-state test (FR-002); flow tests.
3. **PR-3 — surfaces and docs**: Web UI and tray text (FR-029–FR-032), doctor (FR-037), docs (FR-038), generated types and OpenAPI. Then the manual check with ChatGPT and claude.ai (FR-042).
4. **PR-4 — local mode**: `mcp_oauth_cimd` config; local metadata members and `iss` (FR-003); FR-026–FR-028; consent page text; Spec 132 gate script with CIMD on; recorded desktop-client check.

Each PR is behind the switches and leaves the default behaviour unchanged.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With CIMD off, both metadata documents and every answer to a sign-in request are identical to the previous release, and zero outbound connections are caused by sign-in requests (automated).
- **SC-002**: With remote CIMD on, ChatGPT's connector dialog offers CIMD and a sign-in completes with zero calls to the registration endpoint (manual, FR-042).
- **SC-003**: 100% of fetch attempts toward a non-public address, a host that is not allowed, a redirect, an oversized or slow answer are refused, and for every class that can be decided before connecting, zero connections are attempted (automated).
- **SC-004**: Under any inbound request rate, at most 6 outbound requests per minute per mode are made (automated).
- **SC-005**: No remote redirect ever goes to an address outside `remote_oauth.redirect_uris`, whatever a document lists (automated).
- **SC-006**: No sign-in completes without the administrator's approval — by typed code remotely, on the consent page locally — whether the client used CIMD or DCR (automated).
- **SC-007**: Switching CIMD off stops CIMD sign-ins and CIMD logins within 1 second and leaves DCR logins working (automated).

## Assumptions

- Specs 132 and 145 are merged and their flows, storage and tests are the base; no new dependency is needed (standard library HTTP, TLS and DNS).
- The machine that runs MCPProxy can reach the vendors' hosts over HTTPS when CIMD is on. Where it cannot, DCR remains.
- Client facts in research.md were read on 2026-12-06 and can change; defaults for `client_id_hosts` contain only hosts confirmed by a live fetch.
- Loopback return addresses for remote desktop clients are being specified separately; this spec adds no return-address rule and inherits whatever `remote_oauth.redirect_uris` accepts.

## Out of Scope

- Confidential clients, `private_key_jwt`, `jwks_uri` fetches, software statements (OQ-6).
- Showing logos or links from a document.
- Removing or switching off DCR (OQ-5).
- A hosted "CIMD service" for developers (draft §10.13).
- Any new remote route, any change to the choke point, the classification, the tokens or the approval by code.
- New kinds of return address in remote mode (separate work).
- Server edition.
- CIMD for MCPProxy as a **client** of upstream servers (the other direction).

## Commit Message Conventions *(mandatory)*

### Issue References
- ✅ **Use**: `Related #<issue>`
- ❌ **Do NOT use**: `Fixes #<issue>`, `Closes #<issue>`, `Resolves #<issue>`

### Example Commit Message
```
feat(oauth): fetch and validate client ID metadata documents (Spec 147 PR-1)

## Changes
- ...

## Testing
- ...
```
