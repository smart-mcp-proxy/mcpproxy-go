---
id: remote-oauth
title: Remote sign-in through your own tunnel
sidebar_label: Remote sign-in (tunnel)
description: Let ChatGPT and claude.ai sign in to one profile of MCPProxy through a Cloudflare Tunnel you run, with approval by code and nothing else exposed.
---

# Remote sign-in through your own tunnel

> Experimental, personal edition only (Spec 145). Off by default; nothing changes until you
> switch it on.

Remote sign-in lets a web AI client — ChatGPT custom connectors, claude.ai custom
connectors — use MCPProxy through a tunnel **you** run, for example Cloudflare Tunnel
(`cloudflared`). The client signs in with OAuth in the browser, you approve each sign-in on
the MCPProxy computer by typing a short code, and the client then sees the tools of **one
profile you opened for remote use**. Nothing else of MCPProxy — Web UI, REST API, `/mcp`,
events — is reachable through the tunnel.

It builds on [browser login for MCP clients](client-oauth-login.md), which must be on.

## Security model

MCPProxy decides for every request whether it is **local** or **remote**, once, before any
other handler runs. A request is remote when any of these hold (TCP, Unix socket and named
pipe alike):

- its `Host` (or absolute-form target, or HTTP/2 `:authority`) is not exactly `localhost`,
  a `127.x.x.x` address or `[::1]`, with an optional port — or those forms disagree;
- its target is unusual (`CONNECT`, absolute-form, `OPTIONS *`);
- the TCP peer is not a loopback address;
- it carries any forwarding or tunnel header (`Forwarded`, `Via`, `X-Forwarded-*`,
  `X-Real-IP`, `CF-*`, `True-Client-IP`, `CDN-Loop` and similar), or the configured
  `client_ip_header`.

No header ever makes a request local. A remote request is answered only on:

| Path | Purpose |
|---|---|
| `GET /.well-known/oauth-authorization-server` | authorization server metadata |
| `GET /.well-known/oauth-protected-resource/mcp/oauth/<client-id>` | protected resource metadata |
| `POST /oauth/register` | client registration (return address must be on the allow-list) |
| `GET /oauth/authorize`, `GET /oauth/wait` | sign-in start and the waiting page with the code |
| `POST /oauth/token` | code exchange and refresh |
| `/mcp/oauth/<client-id>` (GET, POST, DELETE) | the client's MCP address, remote token required |
| `GET /oauth/callback/<server>` | an upstream server's OAuth callback, only while that server's sign-in is waiting and its effective callback origin (`oauth.callback_base_url`, else the inherited top-level `oauth_callback_base_url`; never for `"loopback"`) is `public_origin` |

Everything else answers `404` to a remote request, whatever `require_mcp_auth` says and
whatever key is sent. The upstream callback answers the same `404` when any of its conditions
fails (another origin, unknown server, no sign-in waiting for that `state`, a malformed query,
another method or a body), so the tunnel does not reveal server names or sign-ins in progress;
such a refusal leaves the waiting sign-in untouched. Issuer and resource come from `public_origin` in the configuration,
never from request headers.

What a remote login gets:

- **Its own tokens** (`mcp_rac_` code, `mcp_rat_` access, `mcp_rrt_` refresh). A remote token
  is refused on every local address; a local token or the API key is refused remotely.
- **One profile**, the one its client is bound to, which must have **Allow remote connection
  through the tunnel** (`allow_remote`) on. Checked on every request; switching it off stops
  the client at once.
- **A small tool surface**: `retrieve_tools`, `describe_tool`, `call_tool_read|write|destructive`,
  `read_cache`, the read-only skills tools (when `enable_skills` is on) and the profile's
  direct tools (in the routing modes that list them). Never
  `upstream_servers`, `quarantine_security`, `code_execution` or profile tools.
- **A short list of MCP methods**: `initialize`, `ping`, `tools/list`, `tools/call`, the
  `initialized`, `cancelled` and `progress` notifications, and `server/discover`. The remote
  address speaks the same protocol versions as the local ones (up to 2025-11-25), so a
  2026-07-28 client such as ChatGPT gets "method not found" for its `server/discover` probe
  and falls back to `initialize`. Any other request (prompts, resources, logging, completion,
  tasks, subscriptions) is answered "method not found" without reaching MCPProxy's MCP
  server; a notification, batch or malformed message outside the list gets `403`.
- **Bounded connections**: per login at most 16 requests in progress (64 across all
  logins), 16 open listening streams (`GET`, 64 in all), 32 sessions, and 600 MCP requests a
  minute with bursts of 150. ChatGPT opens a new session for every tool call (about 6
  requests) and runs up to 10 calls at once; these numbers carry that with room for its
  retries. A login's new stream ends its own oldest one instead of being refused (an ended
  stream that has not closed yet still counts; a login has at most 32 streams open or
  closing). Past the request, stream or rate limits the answer is `429` with `Retry-After`
  and a JSON-RPC error; past the session limit the oldest session ends.
- **Never administrator rights.** Approval happens only on a local surface, by code.

The threat to keep in mind: if your tunnel removed every header **and** rewrote `Host` to
`localhost`, its traffic would look local. Cloudflare Tunnel cannot do that (Cloudflare adds
`CF-Ray`, which cannot be removed), but run the [setup check](#setup-check) anyway, and turn
on `require_mcp_auth` so plain `/mcp` would still need a key.

## Configuration

```json
{
  "listen": "127.0.0.1:8080",
  "require_mcp_auth": true,
  "mcp_oauth_enabled": true,
  "remote_oauth": {
    "enabled": true,
    "public_origin": "https://mcp.example.com",
    "client_ip_header": "CF-Connecting-IP"
  }
}
```

- `public_origin` — the public HTTPS address of the tunnel; no path. Every remote login is
  bound to it: changing it while MCPProxy runs revokes every remote login for good, and a login
  issued for another origin is never accepted.
- `client_ip_header` — optional; the header that carries the visitor address, used for
  per-address limits and display only. Its presence also marks a request remote, and every
  name it ever held keeps doing so until `mcpproxy oauth remote reset`.
  The Clients page shows the address in its **From** column with the header's name. For
  this display only, `CF-Connecting-IP` is also read when this field is not set. ChatGPT and claude.ai
  connect from their own servers, so the address you see is the provider's, not your device's.
- `redirect_uris` — optional; replaces the default allow-list of client return addresses
  (`https://chatgpt.com/connector_platform_oauth_redirect`,
  `https://claude.ai/api/mcp/auth_callback`). Matching is exact.

Environment overrides for one process: `MCPPROXY_REMOTE_OAUTH_ENABLED`,
`MCPPROXY_REMOTE_OAUTH_PUBLIC_ORIGIN`.

Keep `listen` on loopback. With a LAN address, `trusted_hosts` or `trusted_proxies` set, LAN
users and local reverse proxies become remote and lose the Web UI and REST API while remote
mode is on; `mcpproxy doctor` warns about it.

## Open a profile and add a client

Every profile starts with remote connections off. Open one, preferably read-only:

- Web UI: **Profiles → edit → Allow remote connection through the tunnel**.
- macOS tray: the same switch in the profile editor.
- CLI: `mcpproxy profile update chatgpt-ro --allow-remote on` (`mcpproxy profile show chatgpt-ro -o table`
  then prints `Allow remote: on`)

Then add a remote client bound to it:

- Web UI: **Clients → Remote → Add remote client**.
- CLI: `mcpproxy oauth remote clients add chatgpt --profile chatgpt-ro --name ChatGPT`

The client's connector URL is `<public_origin>/mcp/oauth/<client-id>`, for example
`https://mcp.example.com/mcp/oauth/chatgpt`. You do not have to build it: the Web UI shows it
with a **Copy** button in the **MCP URL** column and right after **Add remote client**, the CLI
prints it in the `URL` row of `clients add` / `clients show` and the `URL` column of
`clients list`, and the REST client payload carries it as `mcp_url`. While remote mode is off
or has no public origin there is no URL yet; the surfaces say so and show only the path.

A desktop app (Codex, Claude Code, Cursor) returns from the browser to a loopback address on
its own computer. Add it with `--native` (Web UI: **Desktop app**), for example
`mcpproxy oauth remote clients add codex --profile chatgpt-ro --name Codex --native`. Cursor
also registers an https address that must be added to `redirect_uris`. See
[Desktop clients (Codex)](client-oauth-login.md#desktop-clients-codex) for the setup and the
trade-off.

## Connect through your own Cloudflare tunnel

1. In Cloudflare, create a tunnel and a public hostname, for example `mcp.example.com`.
2. Point the tunnel at the **normal MCPProxy listener over HTTP**. `config.yml` for
   `cloudflared`:

   ```yaml
   tunnel: <tunnel-id>
   credentials-file: /etc/cloudflared/credentials.json
   ingress:
     - hostname: mcp.example.com
       service: http://localhost:8080
     - service: http_status:404
   ```

   - Use an `http://` service. Never a `tcp://` service: it carries raw bytes with no tunnel
     headers.
   - Leave `originRequest.httpHostHeader` unset. Do not add transform rules that remove
     `CF-*` or `X-Forwarded-*` headers: they are what marks the traffic remote (Cloudflare
     always adds `CF-Ray`, so the traffic is remote either way, but do not rely on less).
   - No header needs to be added. `CF-Connecting-IP` is passed by Cloudflare; without
     `client_ip_header` it is only shown on the Clients page.
3. **First** set `remote_oauth` as above and restart MCPProxy (or let the config watcher reload
   it), and confirm `mcpproxy doctor` shows **Remote mode: on**. Until remote mode is on — or
   was used and not reset — MCPProxy does not classify requests, so a running tunnel would reach
   the Web UI and health routes like a local client.
4. Then run `cloudflared tunnel run <tunnel-name>` on the MCPProxy computer (or as a sidecar,
   below).
5. Run the [setup check](#setup-check) **before** adding the connector anywhere.

### Kubernetes with a `cloudflared` sidecar

Remote sign-in requires the personal edition. Run `ghcr.io/smart-mcp-proxy/mcpproxy-personal:latest`
next to `cloudflared` in one pod so both containers share the loopback interface.
The image supports Linux amd64 and arm64. Pin a stable `vX.Y.Z` tag for repeatable deployments.

The container runs as UID and GID `10001`. Before starting the pod, make `/data` and
`/data/mcp_config.json` writable by that user on the persistent volume. Mounting the
volume replaces the permissions of the image's `/data` directory.

For stdio servers that need additional runtimes, extend the personal image and switch
back to the unprivileged user after installing packages. For example:

```dockerfile
FROM ghcr.io/smart-mcp-proxy/mcpproxy-personal:latest
USER root
RUN apk add --no-cache python3
USER 10001:10001
```

The image listens on `127.0.0.1:8080`, which suits the sidecar pod below but is not
reachable through Docker's bridge network. For a plain `docker run`, set
`-e MCPPROXY_LISTEN=0.0.0.0:8080`. The REST API then requires the API key (`X-API-Key`
header), and you should publish the port on the host's loopback only
(`-p 127.0.0.1:8080:8080`) unless something in front of it handles authentication:

```bash
docker run -d -v mcpproxy-data:/data -e MCPPROXY_LISTEN=0.0.0.0:8080 \
  -p 127.0.0.1:8080:8080 ghcr.io/smart-mcp-proxy/mcpproxy-personal:latest
```

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mcpproxy
spec:
  replicas: 1
  selector:
    matchLabels: { app: mcpproxy }
  template:
    metadata:
      labels: { app: mcpproxy }
    spec:
      containers:
        - name: mcpproxy
          image: ghcr.io/smart-mcp-proxy/mcpproxy-personal:latest
          # Config and data (logins, the remote-mode marker) both on the volume, so a
          # replaced pod keeps refusing tunnel traffic. The config sets listen 127.0.0.1:8080
          # and remote_oauth.enabled true before the pod is first started.
          args: ["serve", "--config", "/data/mcp_config.json", "--data-dir", "/data"]
          env:
            - { name: HEADLESS, value: "true" }
          volumeMounts:
            - { name: data, mountPath: /data }
          # The listener is on loopback, so tcpSocket and httpGet probes (which
          # connect to the pod IP) cannot reach it. Probe from inside the container.
          livenessProbe:
            exec:
              command: ["sh", "-c", "wget -qO- http://127.0.0.1:8080/healthz >/dev/null"]
            periodSeconds: 30
          readinessProbe:
            exec:
              command: ["sh", "-c", "wget -qO- http://127.0.0.1:8080/readyz >/dev/null"]
            periodSeconds: 10
        - name: cloudflared
          image: cloudflare/cloudflared:latest
          args: ["tunnel", "--no-autoupdate", "--config", "/etc/cloudflared/config.yml", "run"]
          volumeMounts:
            - { name: cloudflared, mountPath: /etc/cloudflared, readOnly: true }
      volumes:
        - name: data
          persistentVolumeClaim: { claimName: mcpproxy-data }
        - name: cloudflared
          secret: { secretName: cloudflared-tunnel }   # config.yml + credentials.json
```

Administer it from inside the pod or over a port-forward — both are local requests:

```bash
# -c/-d point the CLI at the core's config and data directory (its socket lives there)
kubectl exec deploy/mcpproxy -c mcpproxy -- mcpproxy -c /data/mcp_config.json -d /data oauth requests list
kubectl exec deploy/mcpproxy -c mcpproxy -- mcpproxy -c /data/mcp_config.json -d /data oauth requests approve --code K7QM-2XFD
kubectl port-forward deploy/mcpproxy 8080:8080   # then open http://localhost:8080/ui/?apikey=<api_key from the config>
```

Do not create a Kubernetes `Service` or `Ingress` for port 8080: the tunnel is the only way in.

## Setup check

Run this every time you set up or change the tunnel, from a machine **outside** it:

```bash
curl -s -o /dev/null -w '%{http_code}\n' https://mcp.example.com/api/v1/status   # must print 404
curl -s -o /dev/null -w '%{http_code}\n' https://mcp.example.com/mcp             # must print 404
curl -s https://mcp.example.com/.well-known/oauth-authorization-server | grep -o '"issuer":"[^"]*"'   # must print your public_origin
```

The third command must print `"issuer":"https://mcp.example.com"`. If it prints nothing, remote mode
is not on (`mcpproxy doctor` says so), MCPProxy refused the request (see its log), or the
request did not reach MCPProxy (check the tunnel's hostname). Do not add the connector until
it prints the issuer. Any answer other than `404` on the
first two means the tunnel's traffic is classified
**local**. Stop the tunnel and fix it (check the service is `http://localhost:8080`, no
`httpHostHeader`, no header-removing rules) before going further.

`mcpproxy doctor` shows a **Remote Sign-in** section with the requests classified remote in
the last 24 hours. If it warns that remote mode has been on for an hour with no remote request
at all, the tunnel may be making its traffic look local: run the setup check.

## Add the connector

**ChatGPT** (custom MCP connectors depend on the plan — at the time of writing Business,
Enterprise and Edu; web only):

1. Follow OpenAI's current help page for adding a custom MCP connector (the menus and whether
   developer mode is needed change over time).
2. Create a connector with the URL `https://mcp.example.com/mcp/oauth/chatgpt` and OAuth
   authentication.
3. ChatGPT opens a sign-in window on your public origin, which shows **Waiting for approval**
   and a code such as `K7QM-2XFD`.

**claude.ai**: add a custom connector with the URL
`https://mcp.example.com/mcp/oauth/claude` (a client added as `claude`). The same waiting page
opens.

## Approve the sign-in

The code is shown only in the browser that started the sign-in — never by the Web UI, CLI or
REST — so typing it proves you approve the request you are looking at.

- **Web UI** (on the MCPProxy computer or through a port-forward): **Clients → Remote**, find
  the pending sign-in, type the code, **Approve**. Or **Deny**.
- **CLI**:

  ```bash
  mcpproxy oauth requests list
  mcpproxy oauth requests approve --code K7QM-2XFD
  mcpproxy oauth requests deny <request-id>
  ```

- **macOS tray**: a notification "Remote sign-in request for ChatGPT — code shown in the
  requesting browser". Open the Web UI to type the code.

Five different wrong codes within ten minutes cancel every pending remote request (the same
wrong code typed again is counted once). A request expires after ten minutes; at most five are
pending (two per client). A login expires 90 days after its first token exchange, whatever the
refreshes.

## Revoke, switch off, reset

```bash
mcpproxy oauth remote clients list
mcpproxy oauth remote clients revoke chatgpt   # every login of the client ends, client stays
mcpproxy oauth remote clients remove chatgpt   # logins end, client removed
mcpproxy profile update chatgpt-ro --allow-remote off   # client stops at once, tokens kept
```

The Web UI **Clients → Remote** list has the same actions (Revoke, and Forget = remove) and shows why a
client is blocked (profile not open for remote, remote mode off, …).

**Switching off**: set `remote_oauth.enabled` to `false`. Pending requests and codes are
cancelled. Once remote mode has been used, MCPProxy keeps refusing tunnel traffic (`404` on
every path) even while it is off, so a tunnel left running reaches nothing. `mcpproxy doctor`
says so. To go back to the never-used behaviour — removing every remote client, registration
and login — run, with remote mode off:

```bash
mcpproxy oauth remote reset
```

## Audit and activity

Remote calls appear in the activity log with `origin: remote` and the caller
`remote:<client-id>`. Audit lines caused by a remote token use caller kind `oauth` with the
login's `grant_id` (see [audit log](audit-log.md)).

## Auditing refused requests

Every refused remote request and every failed remote sign-in writes one `WARN` line to the
main log (`main.log`, written at the default `info` level and at `warn`), so you can see who
is knocking and feed a ban tool such as fail2ban or CrowdSec. The same refusals are counted in
`mcpproxy doctor` and `mcpproxy oauth remote status` ("refused (reason/signal)"); the counter
and the line are written in one place, so they always agree.

```text
2026-12-13T08:14:04.250+02:00 | WARN | server/remote_refusal_log.go:115 | remote request refused | {"reason": "not_allowed", "signal": "authority", "status": 404, "method": "GET", "path": "/.env", "client_ip": "198.51.100.23", "peer": "127.0.0.1"}
2026-12-13T08:14:04.276+02:00 | WARN | server/remote_refusal_log.go:115 | remote request refused | {"reason": "unauthorized", "signal": "authority", "status": 401, "method": "POST", "path": "/mcp/oauth/chatgpt", "client_ip": "198.51.100.23", "peer": "127.0.0.1", "client_id": "chatgpt"}
2026-12-13T08:14:04.283+02:00 | WARN | server/remote_refusal_log.go:115 | remote request refused | {"reason": "token_failed", "signal": "authority", "status": 400, "method": "POST", "path": "/oauth/token", "client_ip": "198.51.100.23", "peer": "127.0.0.1", "oauth_error": "invalid_grant"}
2026-12-13T08:15:05.300+02:00 | WARN | server/remote_refusal_log.go:327 | remote requests refused (repeats suppressed) | {"client_ip": "198.51.100.23", "reason": "not_allowed", "suppressed": 12, "since": "2026-12-13T08:14:04.250+02:00"}
```

Fields:

- `reason` — `not_allowed` (outside the remote allow-list), `body` (a body where none is
  allowed), `busy` (too many remote requests at once), `mode_off` (remote mode off after use),
  `marker_unwritable`, `remote_credential` (a remote token sent to a local address);
  failed sign-ins: `unauthorized` (no or a rejected token on `/mcp/oauth/<client-id>`),
  `forbidden`, `register_failed`, `authorize_failed`, `wait_failed`, `token_failed` (any
  `4xx` from that endpoint, rate limits included), `unavailable`.
- `signal` — the rule that classified the request remote (`authority`, `target`, `peer`,
  `header`; `local` for `remote_credential`).
- `path` — the request target **without its query**, at most 200 bytes (`path_truncated`
  when cut), with every byte outside printable ASCII, `"` and `\` percent-encoded, so a
  probe cannot forge or split a log line.
- `client_ip` — the address in `client_ip_header`, when the request carries exactly one
  parseable address there; otherwise `unknown` (no header configured, header absent,
  repeated, or not an address). It is what the tunnel reports: trust it only while the port
  is reachable through the tunnel alone (the default loopback `listen`).
- `peer` — the TCP peer address (the tunnel connector, usually `127.0.0.1`).
- `client_id` — the remote client named in the MCP address; `oauth_error` — the OAuth error
  code MCPProxy answered with.

Never logged: tokens, authorization codes, code verifiers, cookies, query strings, request
bodies.

**Volume is bounded.** Per client IP and reason, the first 5 refusals of a minute are written
at once and the rest are folded into one `repeats suppressed` line when the minute ends.
Requests without a client IP are grouped by `peer`; their summary says `client_ip: "unknown"`
and names the `peer`, so a ban filter never matches the tunnel connector. On shutdown,
whatever is still held back is written at once. All lines share a
budget of 240 a minute, and at most 1,024 client/reason pairs are tracked; anything past
either is reported in one `remote requests refused (log budget exceeded)` line a minute.
The counters are never folded.

A fail2ban filter (`/etc/fail2ban/filter.d/mcpproxy-remote.conf`):

```ini
[Definition]
failregex = \| WARN \| \S+ \| remote requests? refused[^|]*\| \{.*"client_ip": ?"<HOST>"
ignoreregex =
```

and a jail that bans an address after 5 refusals in 10 minutes:

```ini
[mcpproxy-remote]
enabled  = true
filter   = mcpproxy-remote
logpath  = /home/mcpproxy/.mcpproxy/logs/main.log
maxretry = 5
findtime = 10m
bantime  = 1h
```

Ban at the tunnel (a Cloudflare WAF rule or a CrowdSec bouncer for Cloudflare), not with the
local firewall: every tunnel request reaches MCPProxy from the connector on `127.0.0.1`. The
same refusals are not written to the activity log.
