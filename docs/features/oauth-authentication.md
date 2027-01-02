---
id: oauth-authentication
title: OAuth Authentication
sidebar_label: OAuth Authentication
sidebar_position: 2
description: Configure OAuth 2.1 authentication for MCP servers
keywords: [oauth, authentication, security, tokens]
---

# OAuth Authentication

MCPProxy supports OAuth 2.1 authentication with PKCE for secure authentication to remote MCP servers.

## Overview

OAuth authentication is used when connecting to MCP servers that require authorization, such as:

- GitHub MCP servers
- Enterprise API gateways
- Third-party service integrations

## Configuration

### Basic OAuth Setup

```json
{
  "mcpServers": [
    {
      "name": "github-server",
      "url": "https://api.github.com/mcp",
      "protocol": "http",
      "oauth": {
        "client_id": "your-client-id",
        "scopes": ["repo", "user"]
      },
      "enabled": true
    }
  ]
}
```

### OAuth Configuration Options

| Option | Type | Description |
|--------|------|-------------|
| `client_id` | string | OAuth client identifier (uses Dynamic Client Registration if empty) |
| `client_secret` | string | OAuth client secret (optional, can reference secure storage) |
| `redirect_uri` | string | Pins the loopback callback URL. Must be `http`, a loopback host and an explicit port (e.g. `http://127.0.0.1:54108/oauth/callback`), without a user name or password; the path can be anything the provider requires — a pin with no path at all binds `/`, not `/oauth/callback` (that remains the default only when `redirect_uri` is omitted entirely). Register the identical URL with the provider. Omit it to let mcpproxy allocate a port and persist it. See [Pinning the callback port](../configuration/upstream-servers.md#pinning-the-callback-port-with-redirect_uri). |
| `scopes` | array | Requested OAuth scopes |
| `pkce_enabled` | boolean | PKCE is always enabled for security; this flag is currently ignored |
| `extra_params` | object | Additional OAuth parameters (e.g., RFC 8707 resource). Credentials among them go only to the token endpoint, not into the browser URL. See [OAuth extra parameters](https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/oauth-extra-params.md) |
| `skip_issuer_validation` | boolean | Default `false`. Accepts a sign-in response whose RFC 9207 `iss` is wrong or missing, and authorization server metadata that names another issuer, for a provider known to misreport it; such sign-ins are not protected against mix-up. See [Which authorization server answered](#which-authorization-server-answered-rfc-9207-iss) |

**Note:** OAuth authorization and token endpoints are discovered by default from the server's OAuth metadata (RFC 8414 `.well-known/oauth-authorization-server`). They can be overridden explicitly with `authorization_endpoint` and `token_endpoint` (and `registration_endpoint`); if metadata discovery fails and both authorization and token overrides are set, MCPProxy builds the metadata from them.

### Advanced Configuration

For OAuth providers that require additional parameters (like RFC 8707 resource indicators):

```json
{
  "oauth": {
    "client_id": "your-client-id",
    "client_secret": "your-client-secret",
    "scopes": ["read", "write"],
    "extra_params": {
      "audience": "https://api.example.com",
      "resource": "https://api.example.com"
    }
  }
}
```

### Viewing and editing a server's OAuth settings

The server detail page's **Configuration** tab has an **OAuth** card for every
HTTP/SSE server. It shows the configured block (the client secret is shown
masked, or as its `${keyring:…}` reference) and **Edit** / **Configure** opens a
form for the client ID, secret, scopes, redirect URI and extra parameters, with
the callback base URL, endpoint overrides, PKCE and the two policy switches
under **Advanced**. The secret field is a password input with a **Show**
toggle. Leave the masked secret as it is to keep it; clear the field to remove
it. If you move an endpoint override to another host, type the secret again:
the stored secret is never sent to a new host. With `reveal_secret_headers:
true` the card (and `GET /api/v1/servers`) shows an admin the secret in clear.
Fields you don't touch are saved exactly as stored. An extra parameter whose
value has line breaks or leading or trailing spaces is shown as a JSON string
(`claims="{\n  ...}"`), and you can type one the same way.

**Save** never deletes the block: clearing every field saves an empty block,
and turning a switch off saves it as `false`. An empty block is not the same as
no block: it still makes the server use OAuth, and the card says so. To delete
the block, use **Remove settings**, which asks you to confirm first.

Agents edit the same block through the `upstream_servers` MCP tool. On `update`
and `patch`, `oauth_json` replaces the whole block, so a field left out is
cleared; read the block with `list` and send it back whole. A masked value
copied from `list` keeps the stored secret unless an endpoint override moves
to another host (then send the secret again), any other mask is refused, and
`oauth_json: "null"` removes the block. A credential change signs the server
out, exactly as described next for the Web UI.

Saving writes the whole block through `PATCH /api/v1/servers/{name}` (see the
[REST API](../api/rest-api.md#patch-apiv1serversname)). Changing anything but
**Refresh replay** and **Skip issuer validation** signs the server out, and so
does removing a block that holds anything else: its stored tokens and dynamic
client registration are cleared, and you sign in again. An edit made in `mcp_config.json` while mcpproxy runs (or while it is
stopped) is applied the same way when the file is reloaded.

A client secret typed as plain text sits in `mcp_config.json`. **Convert to
secret**, next to it on the card, moves it into the OS keyring and leaves a
`${keyring:<name>}` reference in its place (through
[`config-to-secret`](../api/rest-api.md#post-apiv1serversnameconfig-to-secret)
with `scope: "oauth"`). The server stays signed in: a client secret whose text
changes but whose resolved value does not is not a credential change, whether
the change comes from this button or from editing the file by hand. A reference
that resolves to a different value, or that cannot be resolved, still signs the
server out.

### What discovery found and the stored sign-in

Most servers configure no OAuth settings: mcpproxy discovers the authorization
server and registers a client on its own. The **Sign-in** section of the OAuth
card shows what it found, read only: whether the server is signed in, when the
token expires and whether it can be refreshed, the client ID and redirect URI
of a dynamic registration, and the issuer, endpoints and metadata URL of the
authorization server. Discovery is kept in memory, so after a restart the
endpoints appear once the server connects or you sign in. No token or client
secret is ever shown.

**Forget registration** (with a confirmation) deletes the stored registration
and sign-in through `POST /api/v1/servers/{name}/logout`, so the next sign-in
registers a new client. Use it when the provider rejects the registered client,
or a sign-in was abandoned after the client was registered. Like every logout,
it also asks the provider to revoke the stored token (see
[Logging out](#logging-out)).

## Authentication Flow

### Initial Authentication

1. MCPProxy detects OAuth requirement on first connection
2. Opens browser to authorization URL
3. User completes authentication
4. MCPProxy receives callback with authorization code
5. Exchanges code for access token
6. Stores the tokens in `config.db` in the data directory (encrypted when [`oauth_token_encryption_key`](oauth-token-encryption.md) is set)

#### What the callback accepts

The provider sends you back to MCPProxy's callback address with the result of
the sign-in in the query string. MCPProxy reads that query once and refuses it,
before it exchanges a code or shows a result page, when:

- `code`, `state`, `iss` or `error` appears more than once;
- both `code` and `error` are present, or neither is;
- `code` or `error` is present but empty;
- `state` is missing or empty;
- the query cannot be parsed (a bad `%` escape, `;` used as a separator).

Nothing is signed in, and a refused response does not cancel the sign-in: if
the provider then sends a correct response for the same sign-in, it still
completes. What the browser shows depends on the callback:

- the local callback shows **Authorization Failed** ("The sign-in response was
  malformed (…)", naming the rule);
- the callback behind a remote Web UI (`oauth.callback_base_url`) answers a
  plain HTTP 400 `invalid OAuth callback`;
- in the server edition, the brokered credential connect callback redirects
  to the Web UI with `connect_failed`.

#### Which authorization server answered (RFC 9207 `iss`)

When MCPProxy builds the authorization URL it records the issuer of the
authorization server metadata that URL came from, and whether that metadata
says the server always sends `iss`
(`authorization_response_iss_parameter_supported`). When the browser comes
back, the callback compares the response's `iss` with that record before the
page is chosen and before anything is exchanged. This covers the local and the
remote (`oauth.callback_base_url`) callback; the server edition's brokered
credential connect callback does not check `iss` yet:

| Response | Result |
|---|---|
| `iss` equal to the recorded issuer (exact match) | accepted |
| `iss` names another issuer, or is present and empty | refused |
| no `iss`, and the metadata advertises it | refused |
| no `iss`, and the metadata does not advertise it | accepted; this sign-in is not protected against mix-up |

A refused response shows **Authorization Failed** ("The sign-in response could
not be confirmed as coming from the expected authorization server"), names the
expected server by its origin only, and is reported as
[`MCPX_OAUTH_ISSUER_MISMATCH`](../errors/MCPX_OAUTH_ISSUER_MISMATCH.md). The
authorization code is never sent to the token endpoint. An error response
(`error=...`) gets the same check first, so a refused one is reported as the
issuer mismatch, not as the provider's error. The value the response carried
is never shown, only logged after scrubbing.

The same rules apply when `oauth.auth_server_metadata_url` is configured: the
recorded issuer is the `issuer` in that document. When endpoint overrides make
MCPProxy serve metadata built from them (the real document could not be
fetched), the overrides are the trust anchor and any `iss` is accepted, with a
warning in the log when it differs.

For a provider that is known to send a wrong `iss`, or to advertise `iss` and
then omit it, the check can be turned off for that one server:

```json
{
  "name": "legacy-provider",
  "url": "https://mcp.legacy.example/mcp",
  "oauth": { "skip_issuer_validation": true }
}
```

With it on, a wrong `iss`, or a missing one the metadata advertises, is
accepted with a warning, and the sign-in is not protected against mix-up. The strict parse above is still
applied. Changing the setting does not sign the server out.

#### The stored sign-in belongs to one authorization server

MCPProxy stores a sign-in together with the authorization server that issued
it. A sign-in from before this was recorded is attributed to the server found
on its first use; you do not have to sign in again for that.

If the MCP server later names another authorization server, MCPProxy does not
send it the stored refresh token or client registration, and stops using the
stored access token. The server shows
**Authorization server changed** with
[`MCPX_OAUTH_ISSUER_CHANGED`](../errors/MCPX_OAUTH_ISSUER_CHANGED.md). If you
expected the change, sign in again; MCPProxy then registers a new client with
the new server. If the old authorization server comes back, the stored sign-in
works again.

These count as a change: another issuer, another address the issuer is found
at, and a switch between published metadata and the default endpoints. When
`oauth.authorization_endpoint` and `oauth.token_endpoint` are both configured,
only the configured authorization endpoint counts. `skip_issuer_validation`
ignores a different issuer at the same address, but nothing else. If a metadata
address is failing and the authorization server cannot be confirmed, the
refresh is postponed rather than reported as a change.

The check runs each time the stored sign-in is used, for a request or for a
refresh. A connection keeps the metadata it started with, so a change is
noticed at the next connect. An access token that is still valid keeps working
while the metadata is unavailable.

A client secret you configured (`oauth.client_secret`, or a credential in
`oauth.extra_params`) belongs to the authorization server it was first used
with. MCPProxy remembers that server apart from the sign-in, as a fingerprint of
the secret, so logging out does not reset it. A sign-in that would send the
secret to another server is refused before the browser opens, and a refresh
before its request. This also applies when you edit `url`,
`oauth.auth_server_metadata_url` or the host of `oauth.token_endpoint` yourself
so that the secret would go to another server. Configure a new secret, or, if the same secret is right
for the new server, remove the server from MCPProxy and add it again. Changing
only `client_id` or the scopes does not reset it, and renaming the server keeps
it.

#### Whose metadata it is (metadata `issuer`)

The metadata document MCPProxy discovers must name, in `issuer`, the
authorization server it was looked up for (one trailing `/` is ignored):

| Where the lookup started | `issuer` that is accepted |
|---|---|
| Protected Resource Metadata names an authorization server | exactly that URL, path included |
| it names none | the MCP server URL, or its origin |
| `oauth.auth_server_metadata_url` is configured | any, but there must be one |

If it names another issuer, or none, or the request for it is redirected to
another origin, nothing is registered, no sign-in starts and no token is sent.
The server shows **Authorization server metadata refused** with
[`MCPX_OAUTH_METADATA_ISSUER_MISMATCH`](../errors/MCPX_OAUTH_METADATA_ISSUER_MISMATCH.md).
This also applies to a server that is already signed in, on its next connect.

An authorization server URL with a path (`https://auth.example.com/tenant`) is
looked up only at addresses that contain the path. The document of the bare
origin is no longer used for it. OpenID Connect addresses
(`/.well-known/openid-configuration`) are tried after the OAuth ones.

#### When there is no metadata document

MCPProxy does this search itself, once for each connection: a connection keeps
the document it started with. If the server answers that no document exists and
no endpoint is configured, MCPProxy uses the default endpoints of the
authorization server's host (`/authorize`, `/token`, `/register`). It does not
guess them when:

- the authorization server URL has a path, because the host never published
  endpoints for that path;
- a server is failing (no answer, 5xx, 429) or the document is incomplete. The
  lookup is repeated when a sign-in or a token refresh needs it.

An access token that is still valid keeps working in both cases; a token
refresh fails until the metadata can be read. If the
provider publishes no metadata, set `oauth.authorization_endpoint` and
`oauth.token_endpoint`.

`skip_issuer_validation` accepts a document that names another issuer, with a
warning, and sign-ins on it are not protected against mix-up. It does not lift
the other refusals.

#### Client registration type

When MCPProxy registers itself with Dynamic Client Registration it sends
`application_type` (OpenID Connect Dynamic Client Registration 1.0, section 2):

| Redirect URI | `application_type` |
|---|---|
| `http://` on a loopback host: any `127.x.x.x` address, `[::1]` or `localhost` | `native` |
| anything else, including `https://127.0.0.1` and a `oauth.callback_base_url` address | `web` |

`native` tells an OpenID provider that a loopback redirect URI is expected; a
provider that assumes `web` may refuse one. A provider that refuses the field
gets no second registration without it; the sign-in fails with the provider's
error.

#### Redirects are not followed

Requests that exchange a code, refresh a token or register a client are sent
only to the endpoint itself. If it answers with a redirect, to any address,
MCPProxy does not follow it and the request fails with that HTTP status
(301, 302, 303, 307 or 308). This keeps the refresh token and client secret
from being sent on to another address. There is no setting to turn it off.

#### Reused client registrations

When a server has no static `oauth.client_id`, MCPProxy registers a client with
Dynamic Client Registration on the first sign-in and reuses that `client_id`
on later sign-ins. Some providers delete these registrations after a while
(Cloudflare's MCP servers do). The provider then answers the authorization URL
with HTTP 400 `{"error":"invalid_request","error_description":"Invalid client_id"}`
and never redirects back to MCPProxy.

Before handing out an authorization URL that uses a **reused** registration,
MCPProxy sends one request to that URL (no redirects followed, 5 s timeout). If
the response says the client is unknown (`invalid_client`, or
`invalid_request` with a description such as "Invalid client_id" or "Client
not found"), MCPProxy:

1. clears the stored registration, but only if it still holds that same
   `client_id` (if another sign-in has already replaced it, this sign-in stops
   and asks you to sign in again rather than registering yet another client);
2. registers a new client once and stores it, unless another sign-in stored
   one in the meantime (then this sign-in stops and asks you to sign in
   again). A rejected registration that had a `client_secret` is removed and
   you are asked to sign in again, so the new client is registered without
   the old secret;
3. builds the authorization URL again with the new `client_id`.

If the provider also rejects the new client, sign-in stops with an error
instead of registering again; configure a static `oauth.client_id` in that
case. A static `oauth.client_id`, a client registered during the same sign-in,
and a `client_id` set through `oauth.extra_params` are never checked or
cleared. If the check itself fails (network error, timeout, 5xx, a redirect, a
login page or an unrecognised error), sign-in continues as before.

### What MCPProxy checks before it sends credentials

Just before a token or client registration request leaves, MCPProxy checks that
it goes to exactly the endpoint this sign-in uses and carries only this client's
credentials. The browser URL must be at this sign-in's authorization endpoint,
with its `client_id` and no secret. Otherwise nothing is sent, and the error
says `not sent` or `the authorization URL was not used`, with the reason.

A provider whose published token or authorization endpoint has a credential or
`client_id` in its own query string is refused. Set `oauth.token_endpoint` or
`oauth.authorization_endpoint` to the address without it.

### Token Refresh

MCPProxy automatically refreshes tokens before expiration:

1. Checks token expiration before each request
2. Uses refresh token to get new access token
3. Falls back to browser re-authentication if refresh fails

Refreshes are **serialized per server**. Whether a refresh is triggered by a
request that finds the token about to expire or by the background refresh
schedule, at most one refresh request is sent to the authorization server per
expiry; every caller waiting at that moment receives the same new token (or
the same error). This matters for providers that rotate refresh tokens and
revoke the whole grant when an old refresh token is reused. A scheduled
refresh that fires within 5 seconds of a token being saved (by another
refresh or a sign-in) uses that token instead of rotating it again.

Refresh failures are classified from the RFC 6749 §5.2 `error` code and the
HTTP status of the token endpoint response:

| Response | Behaviour |
|---|---|
| `invalid_grant` | Stops retrying; sign in again. |
| `invalid_client`, dynamically registered client | The stored client registration is cleared; sign in again to register a new client. If the provider rejects the new registration too, configure a static `oauth.client_id`. |
| `invalid_client`, static `oauth.client_id` | Stops retrying; fix `oauth.client_id` / `oauth.client_secret`. |
| `unauthorized_client`, `unsupported_grant_type`, `invalid_scope` | Stops retrying; the code is shown in the error. |
| `server_error`, `temporarily_unavailable`, HTTP 5xx or 429, network errors | Retried with exponential backoff (10 s doubling to 5 min). |
| Anything else | Retried with backoff, then marked failed after the retry limit. |

The `mcpproxy_oauth_refresh_total` metric labels these as `failed_invalid_grant`,
`failed_invalid_client`, `failed_server_error`, `failed_network`,
`failed_server_gone` and `failed_other`.

### Signing in from the Web UI

When an OAuth-protected server has no usable token, the Web UI does **not**
render it as a generic red "Server Error". Instead it surfaces a calm,
actionable **Sign-in** state:

- The server's status chip reads an amber **"Sign-in required"** (rather than a
  red "Disconnected"/"Unhealthy"), on both the Servers list and the server
  detail page.
- The server detail page shows a calm amber **"🔑 Sign in to {server}"** panel
  with a primary **Log in** button (it triggers the same browser OAuth flow as
  `mcpproxy auth login`) and a link to this page. No "file a bug" prompt is
  shown for OAuth states — signing in is the fix.
- If a prior session **expired or was revoked**, the panel keeps an error tone
  and leads with a **Re-login** button.
- A server can be both quarantined and login-required: you may sign in while it
  is quarantined, but its tools stay blocked until you **Approve** the server.
  The panel makes both gates explicit.

### Servers that ask you to sign in themselves (stdio)

MCP authorization covers HTTP servers only; a stdio server gets its credentials from its environment. A server that needs the user to sign in somewhere (its own OAuth with a third-party API, an account link) says so with the standard [URL elicitation required error](https://modelcontextprotocol.io/specification/2025-11-25/client/elicitation#url-elicitation-required-error) (JSON-RPC `-32042`): it keeps running and answers `tools/list` or `tools/call` with

```json
{"code": -32042, "message": "Sign-in required", "data": {"elicitations": [
  {"mode": "url", "elicitationId": "e1", "url": "https://example.com/connect", "message": "Connect your Example account."}
]}}
```

The MCP SDKs have this error built in (`URLElicitationRequiredError`). It works for stdio and HTTP servers alike. MCPProxy then:

- Shows the server as **Sign-in required** with the server's message. The process is not restarted. The page to open is in `health.sign_in_url`, apart from the message, so the message cannot pose as the link. Agent tokens get neither that field nor the server's message (it may hold a link too): they see the generic sign-in text. Neither does any MCP client: `upstream_servers list` shows the generic text, since no MCP tool can open the page. If the error names several pages, they are shown one at a time; a page a later refusal no longer names counts as finished, since servers need not send a completion. A quarantined server can show **Sign-in required** with its URL too, the same way OAuth login is offered to quarantined servers; its tools stay blocked until you approve it.
- Opens that page only after you have seen the full URL, as the MCP spec requires. In the Web UI, **Sign in** takes you to the server's detail page, which shows the host and the full URL above **Log in**; the page's other sign-in buttons scroll to that panel instead of opening anything. `mcpproxy auth login --server <name>` (and `--all`) prints them and asks before opening; `--force` skips the question. These need MCPProxy running: the sign-in request lives in the running server. The TUI shows the URL and where to open it, and doesn't open it itself. The tray and the macOS app show the same message, host and URL in a dialog and open the page only after you choose the dialog's confirm button (**OK** in the tray on Windows, **Log in** on macOS). Over REST, `POST /api/v1/servers/{id}/login` opens it only when the body echoes the URL as `{"sign_in_url": "…"}`, and answers `409` with the URL otherwise. The URL may carry one-time state, so it goes only to the caller: the log records the refusal without it.
- Opens only `https` URLs, or `http` to a loopback host, in printable ASCII (an internationalized domain comes as Punycode; a percent-encoded host is refused), with no user info and a valid port. With `HEADLESS` set, the URL is returned for you to open.
- Clears the state when the server sends `notifications/elicitation/complete` for every page it named (any `elicitationId` it used for a page counts), when every request it refused succeeds again (the refused tools, and `tools/list` if it was refused), on disconnect, or on reconnect. If `tools/list` was refused, MCPProxy lists the tools again every 5 seconds for 10 minutes after you open the page, until the list succeeds, so the server's tools appear once you finish. A tool call can't be retried for you, so a minute after you open the page, refused tools stop holding the state; if the next call is refused again, it comes back. A refused tool that the server no longer lists stops holding it too.
- Lets OAuth go first: while the server is disconnected or its own MCP sign-in (OAuth) is failing, the login is the OAuth one.

A server that exits when it isn't signed in can't be told apart from one that crashed, so it is retried like any other failure.

### Switching accounts and retrying sign-in

To switch accounts or recover an OAuth error, use **Sign in again** in the
server card’s **More actions** menu or the detail page’s **Actions** menu.
For an OAuth-capable upstream this remains available during reconnect attempts
and generic timeout errors, even when the health panel does not suggest login.
After logout it is labelled **Sign in**. It starts a real authorization even
while the stored token still works (also for a server with no `oauth` block),
and MCPProxy keeps waiting for that sign-in until you finish it or the
30-minute window ends, even if it refreshes the old token meanwhile.
Select the intended account/workspace
at the provider; if the provider reuses its own browser session, switch that
account before starting sign-in again.

## CLI Commands

### Start Authentication

```bash
mcpproxy auth login --server=github-server
```

### Check Status

```bash
mcpproxy auth status
```

### Debug Authentication

```bash
mcpproxy auth login --server=github-server --log-level=debug
```

### Logging out

```bash
mcpproxy auth logout --server=github-server
```

Logging out (the CLI, `POST /api/v1/servers/{name}/logout`, the Web UI and the
tray, which use that endpoint) deletes the stored token and client registration
and disconnects the server. Then, when the authorization server's metadata lists
a `revocation_endpoint`, MCPProxy asks it to revoke the token it just deleted
([RFC 7009](https://www.rfc-editor.org/rfc/rfc7009)): the refresh token with
`token_type_hint=refresh_token`, then the access token if it has not expired.
The client is the one the token requests use: the configured `oauth.client_id`
(with its secret reference resolved), else the dynamically registered client. A
client secret goes in the request body, as at the token endpoint (retried once
as HTTP Basic after a 401 or a 400 `invalid_client` when the metadata names no
method), unless the
metadata's `revocation_endpoint_auth_methods_supported` lists only
`client_secret_basic`. With an `oauth.token_endpoint` override the revocation
endpoint must be on the same origin as that token endpoint, otherwise nothing
is sent (`endpoint_origin_mismatch`).

Revocation is best effort and never undoes or blocks the logout:

- The local token is deleted first. The revocation sends exactly the token that
  was deleted, so a sign-in that completes meanwhile keeps its new token.
- It waits at most 8 seconds. A missing endpoint, a network error, a timeout or
  an error response leaves the local logout complete; the token may then stay
  valid at the provider until it expires.
- The token goes only to an `https` endpoint (plain `http` only on a loopback
  host), over the same connection rules as the server's own token requests, and
  a redirect is never followed.
- An encrypted token that cannot be read
  ([OAuth Token Encryption](oauth-token-encryption.md)) is deleted but cannot
  be sent, so it is not revoked.
- Only an explicit logout revokes. Removing a server, changing its OAuth
  settings and reconnects clear tokens without contacting the provider.

The CLI prints the outcome, and the REST response carries it in `revocation`:

| `status` | Meaning |
|----------|---------|
| `revoked` | The provider answered 200 to every revocation request (RFC 7009 also answers 200 for a token it already considered invalid) |
| `failed` | A request was refused, timed out or could not be sent; `detail` says which (for example `refresh_token: http_status_400`, `refresh_token: timeout`, `insecure_endpoint`, `endpoint_origin_mismatch`, `metadata_unavailable`). Every token is still tried after a failure |
| `unsupported` | The provider's metadata lists no `revocation_endpoint` |
| `skipped` | Nothing could be revoked: `no_token`, `no_live_token` (only an expired access token), `token_unreadable`, or `unresolved_secret` (the client id or secret still holds an unresolved `${env:...}` / `${keyring:...}` / `${file:...}` reference, so the reference text is not sent) |

Logs and the response name the endpoint by host only; no token, client secret
or provider response body is logged or returned.

## RFC 8707 Resource Parameter

MCPProxy supports automatic RFC 8707 resource parameter detection for OAuth providers that require it:

```json
{
  "oauth": {
    "client_id": "your-client-id",
    "extra_params": {
      "resource": "https://api.example.com"
    }
  }
}
```

For providers like Runlayer, MCPProxy can auto-detect the resource parameter from the server's OAuth metadata.

## Token Storage

MCPProxy stores upstream OAuth credentials in the `oauth_tokens` bucket of `config.db` in the data directory (default `~/.mcpproxy/`). For each server that is stored: the access token, the refresh token, and the client secret from dynamic client registration (DCR), if there is one.

By default these values are **not encrypted**, and they are never kept in the operating system keyring. They are stored as readable JSON. What protects them is file permissions: on macOS and Linux the data directory is created `0700` and `config.db` `0600` (POSIX creation modes; tightening an already-existing file is best-effort and a failure is only logged), so other users cannot read them. On Windows these mode bits have no meaning, and protection is the ACL of the data directory, which it inherits from its parent: the user profile for the default location. A custom data directory (`--data-dir`, `data_dir`) gets whatever ACL its location has, so secure it yourself. Anyone or anything that can read `config.db` as that user, or that obtains a copy of the file (a backup, a disk or VM snapshot), can read the tokens. This includes a stdio upstream server that runs outside Docker isolation, because it runs as the same user.

With [`oauth_token_encryption_key`](oauth-token-encryption.md) set, the rows are encrypted with AES-256-GCM. A copy of `config.db` made without the key yields no tokens only after the startup migration has encrypted the existing rows **and** the database file has been compacted (otherwise old plaintext pages remain in the file), and not for any row the migration skipped (a row that is not a valid token record, or is larger than 1 MiB, is logged and left as it was). This does not protect against a process running as the same user as mcpproxy, which can read the key from the same place. See [OAuth Token Encryption](oauth-token-encryption.md) for key delivery, the threat model and recovery.

The system keyring is used only for secrets you reference from configuration with `${keyring:NAME}` (see [Keyring Integration](/features/keyring-integration)); it is not used for upstream OAuth tokens.

## Error Handling

MCPProxy provides structured error responses for OAuth failures, making it easier to diagnose and fix authentication issues.

### Error Types

| Error Type | Description | Common Causes |
|------------|-------------|---------------|
| `client_id_required` | OAuth client ID is missing | Server requires pre-registered client, DCR not supported |
| `dcr_failed` | Dynamic Client Registration failed | Server rejected registration, permission denied |
| `metadata_discovery_failed` | Could not discover OAuth metadata | Server unreachable, missing `.well-known` endpoints |
| `code_flow_failed` | Authorization code flow failed | User denied, invalid redirect, network issues |

### CLI Error Output

When OAuth fails, the CLI displays rich error information:

```
❌ OAuth Error: dcr_failed

Server: github-server
Message: Dynamic Client Registration failed: 403 Forbidden
Suggestion: Check if the OAuth server requires pre-registered clients

🔍 Debug:
   Server logs: mcpproxy upstream logs github-server
   Activity log: mcpproxy activity list --request-id req-xyz-123
   Request ID: req-xyz-123
   Correlation ID: a1b2c3d4e5f6789012345678
```

### API Error Response

The REST API returns structured `OAuthFlowError` responses:

```json
{
  "success": false,
  "error_type": "dcr_failed",
  "server_name": "github-server",
  "message": "Dynamic Client Registration failed: 403 Forbidden",
  "suggestion": "Check if the OAuth server requires pre-registered clients",
  "correlation_id": "a1b2c3d4e5f6789012345678",
  "request_id": "req-xyz-123",
  "details": {
    "metadata": {
      "status": "ok",
      "protected_resource_url": "https://api.example.com/.well-known/oauth-protected-resource"
    },
    "dcr": {
      "attempted": true,
      "status": "failed",
      "error": "403 Forbidden"
    }
  }
}
```

### Log Correlation

Use the `request_id` from error responses to find related logs:

```bash
# Find activity records for a specific request
mcpproxy activity list --request-id req-xyz-123

# View server-specific logs
mcpproxy upstream logs github-server --tail 50
```

## Troubleshooting

### Signing in through a remote Web UI

When MCPProxy runs on a headless host, the Web UI opens the authorization URL
in the browser where you clicked **Log in**. A blocked popup leaves a clickable
sign-in link; the proxy's API key is never placed in that URL.

OAuth's default loopback callback reaches the browser's machine, which may be
different from the proxy host. To finish sign-in without an SSH port forward,
serve MCPProxy's HTTP listener through an HTTPS reverse proxy (including
Tailscale Serve), and set the upstream's `oauth.callback_base_url` to that
external origin:

```json
{
  "name": "linear",
  "url": "https://mcp.linear.app/mcp",
  "protocol": "http",
  "oauth": {
    "callback_base_url": "https://proxy.example.ts.net:8447"
  }
}
```

The provider receives `https://proxy.example.ts.net:8447/oauth/callback/linear`
as its redirect URI. Forward that path to the main MCPProxy HTTP listener, just
like `/ui/` and `/api/`. Static OAuth clients must register this exact callback
URL with their provider; dynamically registered clients are re-registered when
their saved redirect URI changes. The provider must permit HTTPS callbacks.

`callback_base_url` accepts an HTTPS origin with no credentials, path, query or
fragment. It is explicit configuration, never inferred from request headers.
Only upstreams opting into it accept remote callbacks, validated against their
existing single-use state and PKCE flow. The callback needs no API key and does
not start an OAuth flow; missing, expired, reused and cross-server states fail.
Callback responses disable caching and referrer disclosure.

#### One callback origin for every server

When every upstream sits behind the same reverse proxy (a container behind
Home Assistant ingress or Tailscale Serve, say), set the origin once at the top
level instead of in each server's `oauth` block:

```json
{
  "oauth_callback_base_url": "https://proxy.example.ts.net:8447",
  "mcpServers": [
    { "name": "linear", "url": "https://mcp.linear.app/mcp", "protocol": "http" },
    { "name": "github", "url": "https://api.githubcopilot.com/mcp/", "protocol": "http",
      "oauth": { "client_id": "Iv1.abc", "callback_base_url": "loopback" } }
  ]
}
```

or, for one process, `MCPPROXY_OAUTH_CALLBACK_BASE_URL=https://proxy.example.ts.net:8447`
(never written to the config file). The rules for each server:

| Server's `oauth.callback_base_url` | Callback used |
|---|---|
| unset or `""` | the top-level `oauth_callback_base_url`, or loopback when that is unset |
| an HTTPS origin | that origin; the server's own value always wins |
| `"loopback"` | the loopback callback, whatever the top-level value |

`"loopback"` is the only non-URL value accepted, and only per server; the
top-level value follows the same HTTPS-origin rules as the per-server field,
and an invalid one stops MCPProxy from loading the config.

Changing `oauth_callback_base_url` needs no restart. Servers that are already
signed in keep their tokens and keep refreshing them; each inheriting server
sends the new redirect URI on its next sign-in. A dynamically registered public client
(no client secret) recorded for the old redirect URI is kept while its refresh
token needs it and registered again at that sign-in. A dynamically registered
confidential client is registered again on the server's next reconnect, so
that server needs one sign-in. A static client must have the new callback URL
registered with its provider first. If a server shows that it needs a login,
sign in again in the Web UI or with `mcpproxy auth login --server=<name>`. Editing a server's own
`oauth.callback_base_url` (including setting `"loopback"`) still applies at
once and signs that server out, like any other change to its `oauth` block.

If remote sign-in through a tunnel is on (`remote_oauth`, see
[Remote sign-in](remote-oauth.md)) and a server's effective callback origin
(its own `callback_base_url`, or the top-level `oauth_callback_base_url` it
inherits) equals `remote_oauth.public_origin`, the callback is answered through
the tunnel while that server's sign-in is waiting; any other remote request to
it, including one for a server set to `"loopback"`, gets `404`.

Leave `HEADLESS=true` on a remote host: the Web UI opens the user's browser;
turning off headless mode only attempts to open a browser on the proxy host.
Without `callback_base_url` (per server or the top-level
`oauth_callback_base_url`), loopback callbacks behave as before. A configured
`redirect_uri` continues to pin the private loopback listener; the external
callback takes precedence for provider registration and token exchange.

### The browser says the sign-in response was malformed

The local callback page reports **Authorization Failed** with "The sign-in
response was malformed (…)" (a remote callback answers HTTP 400
`invalid OAuth callback`) when the provider's redirect broke one of the rules in
[What the callback accepts](#what-the-callback-accepts); the text in
parentheses names the rule, for example `repeated iss parameter`. MCPProxy did
not exchange anything. Start the login again; if the provider keeps sending
such a response, report it to the provider, since a repeated or conflicting
parameter is not a valid OAuth authorization response.

### The browser says the sign-in response could not be confirmed

The callback page reports **Authorization Failed** with "The sign-in response
could not be confirmed as coming from the expected authorization server" when
the response's `iss` did not match the authorization server the sign-in
started with (see [Which authorization server answered](#which-authorization-server-answered-rfc-9207-iss)).
Nothing was exchanged or stored. Start the sign-in again. If it fails every
time, see
[`MCPX_OAUTH_ISSUER_MISMATCH`](../errors/MCPX_OAUTH_ISSUER_MISMATCH.md).

### The browser says the sign-in was invalidated

The callback page reports **Authorization Failed** with "This sign-in was
invalidated before it could finish: the server's connection was retired
(restarted, replaced, removed or quarantined) while the sign-in was in
progress" when the upstream's instance was torn down between the moment you
started the login and the moment the provider redirected back. The code it
delivered belongs to a flow that no longer exists, so nothing was signed in;
start the login again and approve it.

Two background paths used to cause this on their own (GH #1722) and no longer
do:

- A security scan (the admission scan, the informational rescan after a tool
  change, or a manual scan) does not restart a server that is waiting on your
  OAuth login — a login flow in flight, or a server parked in **Pending Auth** —
  because the restart would retire the pending flow. The scan runs with what it
  can export without a reconnect and logs
  `Server is waiting on an OAuth login; scanning without reconnecting it`.
- A new server starts quarantined with a temporary review connection. That
  connection window is held open while a login for the server is in flight (it
  is extended in 5-minute steps and outlives the login by at most that grace),
  and a later, shorter grant never cuts an earlier one short. The log line is
  `Inspection exemption held: an OAuth login for the server is in flight`.

An operator action that retires the instance during the login — removing or
restarting the server by hand, or quarantining it — still invalidates the
flow; the page above is how you learn about it.

### Browser Doesn't Open

```bash
# Print the authorization URL instead of opening a browser
mcpproxy auth login --server=github-server --no-browser

# The same: HEADLESS set for the auth login command
HEADLESS=true mcpproxy auth login --server=github-server
```

Both print the full authorization URL to open yourself, for example in a browser profile signed in
to the account you mean to use. With `mcpproxy serve` running the login happens in the daemon: the
CLI asks it to open no browser for this login only, and the daemon's own setting stays as it is. A
daemon from a release before this option ignores the request and opens the browser; the
CLI says so. To keep such a daemon from opening a browser for any login, start it with
`HEADLESS=true mcpproxy serve`.

### Token Refresh Fails

1. Check token expiration in `auth status`
2. Verify refresh token is stored
3. Re-authenticate if needed

If the error shows HTTP status 301, 302, 303, 307 or 308, the token endpoint
has moved: MCPProxy [does not follow redirects](#redirects-are-not-followed)
there. Ask the provider to publish the new address in its metadata, or set
`oauth.token_endpoint` to it.

### Invalid Scope Errors

Verify the requested scopes are valid for the OAuth provider:

```bash
mcpproxy auth login --server=github-server --log-level=debug
```

### Connection Errors

Ensure the OAuth server URLs are accessible:

```bash
curl -I https://auth.example.com/.well-known/oauth-authorization-server
```

## Security Best Practices

1. **Use PKCE**: MCPProxy uses PKCE by default for public clients
2. **Minimal Scopes**: Request only necessary permissions
3. **Token Storage**: Tokens are stored as readable JSON in `config.db`, protected only by file permissions (`0600`/`0700` creation modes on macOS and Linux, best-effort on existing files; the data directory's inherited ACL on Windows); keep the data directory and any backups of `config.db` private; set [`oauth_token_encryption_key`](oauth-token-encryption.md) to encrypt them (same-user processes can still read the key; a copy of `config.db` is protected only after migration and compaction, see that page)
4. **Callback Security**: Uses dynamic port allocation to prevent port conflicts
