# Ingress vs remote tunnel on one listener: research and recommendation (Spec 149 / issue #2254)

Date: 2026-12-14

This is research only. It is not a decision. No code, spec or issue was changed.

**Outcome (2026-12-14):** the maintainer chose option O3 ("Yes, spec it"). Spec 149 now specifies it (spec.md FR-030..FR-039).

**CVE status (added when this report joined the Spec 149 PR).** Only these IDs were confirmed by the verification pass (section 7a): CVE-2024-45410, CVE-2024-45806, CVE-2026-39858, CVE-2025-49596, CVE-2025-66416. Every other CVE or GHSA ID in this report is **unconfirmed** (search snippet, aggregator, or not checked on NVD) and is marked so where it appears outside section 6. The spec, plan and contracts do not cite any of them as fact; the decision rests on the code facts in section 7 and on fail-closed reasoning, not on these IDs.

## Recommendation

Do not try to tell ingress from a tunnel on the main listener. Give the trusted ingress its own listener with its own role (option O3). The main listener and the Spec 145 classifier (FR-005) stay as they are. The ingress listener is opt-in, is never the tunnel target, and fails closed. It starts only with an explicit, exact peer allow-list (for example `172.30.32.2`) or as a Unix socket with strict file permissions. It refuses an empty list, any wildcard or CIDR wider than a single address, and any loopback entry or loopback TCP bind while remote mode is on. It serves only `/ui`, `/api/v1` and `/events`. It never serves `/mcp` or the Spec 145 remote OAuth routes. The API key stays required on every request. `X-Forwarded-Prefix` is honoured only on this listener. For the Home Assistant (HA) case, the app sets `ingress_port` to the ingress listener, and the tunnel keeps pointing at the main listener. If felipecrs keeps his own proxy in front, the proxy does the `allow 172.30.32.2; deny all` check and forwards to the Unix socket. This is the same shape most HA apps already use: a dedicated ingress port pinned to `172.30.32.2` ([Node-RED app template](https://github.com/hassio-addons/addon-node-red/blob/main/node-red/rootfs/etc/nginx/templates/ingress.gtpl), [Zigbee2MQTT proxy](https://github.com/zigbee2mqtt/hassio-zigbee2mqtt/blob/master/zigbee2mqtt-proxy/nginx.conf.gtpl)). Second choice is O4 (an exact trusted peer on the shared listener): smaller change, but it breaks when his proxy sits in front. O5 (shared secret header) is a useful add-on, not a base. O1 (no code change) works today for him but depends on the "residual case" already accepted in Spec 145. Reject O7, O8 and O9.

## Ranking

| Rank | Option | One-line reason |
|---|---|---|
| 1 | O3 separate ingress listener (Unix socket or exact-peer TCP) | The listener, not a header, carries the trust. Main listener unchanged. |
| 2 | O4 exact trusted ingress peer on the shared listener | Same peer check, no second port. Breaks behind his own proxy. |
| 3 | O5 shared secret header (add-on to O3/O4) | Adds a second proof. Alone it is only a secret in a header. |
| 4 | O1 static base path plus stripping proxy | Works today. Relies on the residual case. Inconvenient. |
| 5 | O6 PROXY protocol on a dedicated listener | A variant of O3 with more code. Supervisor cannot send it. |
| 6 | O2 narrow header exemption | Weakens the "any proxy sign = remote" rule. Does not fix HA alone. |
| 7 | O7 mTLS | Strong. Supervisor cannot do it. Heavy for integrators. |
| 8 | O8 Host-based split | Host is client-controlled. Reject. |
| 9 | O9 dedicated remote listener (inverse of O3) | Not fail closed. Reject. |

## Comparison table

"HA ok?" means: does the Home Assistant case work end to end. "Change" means the change to `internal/remoteingress/classify.go` and Spec 145 FR-005.

| Option | How it tells ingress from tunnel | HA ok? | Integrator config | Classifier / FR-005 change | Misconfig failure mode | Residual risk | Rank |
|---|---|---|---|---|---|---|---|
| O1 static path, stripping proxy | It does not. The proxy removes every sign of forwarding and sends `Host: localhost`. The request looks local. | Yes, if his proxy strips all headers. Not verified that the ingress token in the prefix is stable. | Static `web_ui_base_path`; proxy strips `X-Forwarded-*`, `X-Hass-Source`, `X-Ingress-Path`, `X-Remote-User-*`; sets Host. | None. | Proxy forgets one `X-Forwarded-*` header: request is remote, UI refused. Fails closed. | A tunnel that also strips headers and sets Host looks local (the spec's residual case). | 4 |
| O2 header exemption | Ignore `X-Forwarded-Prefix` in the classifier under a condition. | No, not alone. `X-Forwarded-For/Host/Proto` and a non-loopback Host still make it remote. | Proxy still strips the other headers. | Edit the header rules in classify.go; amend FR-005 (d). | If the condition is wrong, a prefix header makes a request local. Fails open. | A loopback proxy that forwards internet traffic and sets only the prefix header becomes local. | 6 |
| O3 ingress listener | Which listener accepted the connection. Plus exact peer allow-list or socket permissions. | Yes. | `ingress_port` in HA config; ingress listener address and exact allow-list. | None to FR-005 on the main listener. New requirement for the ingress role (Spec 149). | Refuses to start on empty list, wildcard, CIDR wider than one address, loopback with remote mode on. Fails closed. | Tunnel pointed at the ingress listener by an operator; auth-skipping bind too wide. API key stays required. | 1 |
| O4 exact peer on shared listener | TCP peer equals an exact non-loopback address from a dedicated setting. | Yes if the peer is `172.30.32.2` directly. No behind his own proxy (peer becomes loopback). | One setting with exact addresses. | New "ingress" class in classify.go for that peer; amend FR-005. | Wrong or too wide address: wrong class. Can be made to refuse start on CIDR. Fails closed if validated. | Peer addresses can change (Docker/HA networks); same listener as the tunnel. | 2 |
| O5 shared secret header | A secret the ingress proxy adds. | Only with his own proxy (Supervisor cannot add headers). | Same secret in proxy and MCPProxy config. | New check next to the classifier. Amend FR-005. | Missing or wrong secret: request stays remote. Fails closed. | Tunnel passes client headers through, so only secrecy protects it. Duplicates the API key. | 3 (add-on) |
| O6 PROXY protocol | The PROXY header on a dedicated listener. | Only with his own proxy. Supervisor cannot send it. | Proxy sends PROXY header; listener accepts it. | None on main. Parser and dependency on the ingress listener. | Per spec, a missing header aborts the connection. Fails closed. | Extra parsing code; same listener trust issue as O3. | 5 |
| O7 mTLS | A client certificate. | Only with his own proxy. | Certificates on both sides. | New listener role. | Bad cert: connection refused. Fails closed. | Operational burden. | 7 |
| O8 Host split | The Host header. | n/a | n/a | n/a | Host is client-controlled. Fails open. | cloudflared can rewrite Host (`httpHostHeader`). | 8 |
| O9 remote listener | Everything on it is remote. | No. | Tunnel must target the remote listener. | Main could relax. | Tunnel pointed at the main listener hits the relaxed listener. Fails open. | UI exposed through the tunnel. | 9 |

## Why headers cannot do the job on one listener

Three facts from the notes drive the result.

First, the classifier is strict on purpose. A request is local only if the authority is strict loopback, the target is origin-form, the TCP peer is loopback, and no forwarding or tunnel header is present. Header presence alone forces remote, whatever the value (`internal/remoteingress/classify.go:6-9, 51-65, 115-158`). Any `X-Forwarded-*` header and any `CF-*` header count. So `X-Forwarded-Prefix` is a tunnel sign to the classifier today.

Second, the HA ingress request is not clean. HA core sets `X-Ingress-Path` and `X-Forwarded-Prefix` to the same value, overwrites `X-Hass-Source: core.ingress`, and sets `X-Forwarded-For`, `X-Forwarded-Host` and `X-Forwarded-Proto`, copying a client value for Host and Proto if present ([core ingress.py](https://github.com/home-assistant/core/blob/dev/homeassistant/components/hassio/ingress.py)). Supervisor adds `X-Remote-User-*` and appends to `X-Forwarded-For`, but does not filter the prefix headers ([Supervisor ingress.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/api/ingress.py)). The app sees the peer `172.30.32.2` ([Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/)). So the peer rule and the header rule both fire, and exempting one header (O2) does not make the request local.

Third, a header is only a header. The only transport-level proof that a request came through Supervisor is the peer address. Everything else can be forged by another container on the same network (inference in the HA notes; see [Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/) for "Only accept connections from 172.30.32.2"). A tunnel client can send the same headers. On one listener, headers alone cannot separate the two. Industry practice agrees: trust by exact peer address or by listener, never by a header alone (see section 5).

A note on the coordinator's list of headers. The classifier does not look at `X-Hass-Source`, `X-Ingress-Path` or `X-Remote-User-*`. Only the `X-Forwarded-*` family (and `CF-*` and the other named headers) count. For O1, his proxy must strip the `X-Forwarded-*` headers to get a local result. It should strip the others for hygiene, not because the classifier needs it.

---

## O1. No classifier change: static path, stripping proxy

### How it works for the HA case end to end
The browser calls the HA ingress URL. HA core and Supervisor add their headers and send the request to the app at `172.30.32.2 -> app:ingress_port` ([core ingress.py](https://github.com/home-assistant/core/blob/dev/homeassistant/components/hassio/ingress.py), [Supervisor ingress.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/api/ingress.py)). The app's own small proxy removes every forwarding header, sets `Host: localhost:<port>`, and forwards over loopback. Classify sees a strict loopback authority, a loopback peer and no forwarding header, so the request is local and reaches `/ui`. The prefix comes from a static `web_ui_base_path` (Spec 149 FR-001). It is not verified whether the ingress token inside the prefix is stable enough for a static value. The issue shows the prefix as `/api/hassio_ingress/TOKEN` (issue #2254, repro).

### What the integrator configures
A static `web_ui_base_path`. A proxy that deletes all `X-Forwarded-*`, `Forwarded`, `Via`, `X-Real-IP`, `CF-*` and the other headers the classifier lists. It should also delete `X-Hass-Source`, `X-Ingress-Path` and `X-Remote-User-*`. It must set Host to a strict loopback value. nginx passes unlisted client headers through unless told otherwise, and `proxy_set_header` is inherited only if the current level sets none, so one added directive can silently drop a sanitising directive ([nginx proxy module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html)).

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
Nothing. Spec 149 FR-006 (header prefix) would not be used. The Spec 149 edge case "remote mode and ingress-mounted UI do not mix on one listener" stays true for the header path.

### Failure mode when misconfigured
Fails closed for the ingress path. If one forwarding header slips through, the request is remote and the UI is refused (404). It does not fail closed in the other direction: it depends on the residual case below.

### Remaining risk
The request looks local only because it hides every sign of the proxy. A tunnel configured the same way is also served as local. Spec 145 names this residual case: a proxy or tunnel that rewrites Host to loopback and sends none of the FR-005 headers, from a loopback peer (spec 145 spec.md:131). Spec 145 defends it with a setup `curl` check, doctor warnings and a recommendation for `require_mcp_auth` (spec.md:274). Tunnels make this easy: ngrok can remove the three forwarding headers and set Host ([ngrok blog](https://ngrok.com/blog-post/api-gateway-policy-headers), [ngrok add-headers](https://ngrok.com/docs/traffic-policy/actions/add-headers/)), cloudflared can rewrite Host with `httpHostHeader` ([origin_proxy.go](https://github.com/cloudflare/cloudflared/blob/master/ingress/origin_proxy.go)). TCP-level tunnels (SSH `-R`, frp tcp) add no headers at all ([frp](https://gofrp.org/en/docs/features/common/realip/); inference). With `require_mcp_auth` off, a local-looking tunnel request gets unauthenticated `/mcp` (spec 145 spec.md:274; code facts section 7).

### Evidence
Spec 145 residual case (spec.md:131, :274); cloudflared Host rewrite ([origin_proxy.go](https://github.com/cloudflare/cloudflared/blob/master/ingress/origin_proxy.go)); ngrok header removal ([ngrok blog](https://ngrok.com/blog-post/api-gateway-policy-headers), snippet only, unverified).

---

## O2. Narrow header exemption in the classifier

### How it works for the HA case end to end
The classifier ignores `X-Forwarded-Prefix` when some condition holds (for example the peer is in `trusted_proxies` and the flag `web_ui_trust_forwarded_prefix` is on). This is what felipecrs asked for (issue #2254, comment 4). But the HA request still carries `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, and a non-loopback peer and Host. All of those still force remote. So the exemption alone does not make HA work. His proxy would still have to strip them, and then O2 adds nothing over O1 except letting the prefix survive.

### What the integrator configures
`trusted_proxies` with the ingress address, and the prefix flag. The proxy still strips the other headers.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
classify.go: the `x-forwarded-` prefix rule gets an exception for one name, with a condition. FR-005 (d) must say "except X-Forwarded-Prefix when ...". Spec 149 FR-013 ("a prefix MUST NOT change the local/remote decision") and its non-goal "ingress peers can be local" (149 spec.md:205) would be reversed. Note that `trusted_proxies` does not feed the classifier today, and FR-005 says it "does not make such a request local" (spec 145 spec.md:163; `internal/config/trusted_proxies.go:10-15`).

### Failure mode when misconfigured
Not fail closed. If the condition is too wide, a request that carries only a prefix header from a loopback proxy becomes local. A loopback proxy that forwards internet traffic and sets only the prefix header becomes a local path to the UI.

### Remaining risk
It weakens the invariant "any proxy sign means remote". Prefix headers are the most attacked forwarded header: Traefik had an open redirect from an unvalidated prefix ([GHSA-6qq8-5wq3-86rp](https://github.com/advisories/GHSA-6qq8-5wq3-86rp)), a ForwardAuth prefix spoof ([GHSA-6384-m2mw-rf54](https://github.com/advisories/GHSA-6384-m2mw-rf54)), and a prefix sent in an HTTP trailer ([GHSA-v67p-phpq-fc8x](https://github.com/advisories/GHSA-v67p-phpq-fc8x)). Frameworks treat the prefix as opt-in: Spring and Werkzeug default to ignoring it ([Spring](https://docs.spring.io/spring-framework/reference/web/webmvc/filters.html#filters-forwarded-headers), [Werkzeug ProxyFix](https://werkzeug.palletsprojects.com/en/stable/middleware/proxy_fix/)). Also `trusted_proxies` is a poor key: the HA Cloudflared app tells users to trust `172.30.33.0/24` ([Cloudflared DOCS](https://github.com/brenner-tobias/addon-cloudflared/blob/main/cloudflared/DOCS.md)), which would put a tunnel app inside the list.

### Evidence
Traefik advisories above; Spring and Werkzeug opt-in; Cloudflared app docs. Code facts: classify.go:115-158, trusted_proxies.go.

---

## O3. Separate ingress listener (recommended)

### How it works for the HA case end to end
The app's `config.yaml` sets `ingress_port` to the port of a second MCPProxy listener with role "ingress". Supervisor sends ingress traffic to `http://<app ip>:<ingress_port>/<path>` ([Supervisor ingress.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/api/ingress.py)). The ingress listener accepts a connection only if the TCP peer is in its own exact allow-list (`172.30.32.2`). It reads `X-Forwarded-Prefix` (once, strictly validated, per Spec 149 FR-006/FR-007), serves `/ui`, `/api/v1` and `/events`, and still demands the API key. The tunnel keeps pointing at the main listener, where FR-005 classifies it remote and gives it only the OAuth allow-list. A tunnel running as a separate HA app arrives from `172.30.33.x` (inferred from [Cloudflared DOCS](https://github.com/brenner-tobias/addon-cloudflared/blob/main/cloudflared/DOCS.md) and [Supervisor const.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/const.py)), and a tunnel in the same container comes from loopback. Neither is `172.30.32.2`.

If his own proxy sits in front, there are two shapes. (a) Proxy runs in the container and does `allow 172.30.32.2; deny all;`, then forwards to a Unix socket owned by the app user. The ingress listener is the socket, and file permissions are the trust. (b) The proxy is removed and Supervisor talks to the TCP ingress listener directly.

This is the HA app norm. Community apps use a dedicated ingress listener with `allow 172.30.32.2; deny all;` ([Node-RED template](https://github.com/hassio-addons/addon-node-red/blob/main/node-red/rootfs/etc/nginx/templates/ingress.gtpl); same template across many apps per [code search](https://github.com/search?q=org%3Ahassio-addons+%22172.30.32.2%22&type=code)). Zigbee2MQTT listens on 8099 with the same rule ([nginx.conf.gtpl](https://github.com/zigbee2mqtt/hassio-zigbee2mqtt/blob/master/zigbee2mqtt-proxy/nginx.conf.gtpl)). The developer guide says "Only accept connections from 172.30.32.2. Deny everything else." ([Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/)).

### What the integrator configures
A new config block, for example `ingress_listener: { address or socket path, allowed_peers: ["172.30.32.2"] }`. In the HA app, `ingress_port` set to that port. For the socket variant, the path and permissions (0600 or a shared group). The tunnel config does not change.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
classify.go: no change. FR-005: no change. The main listener, the choke point and the allow-list of remote routes stay as they are. The new listener must not be wrapped by the Spec 145 choke point as if it were the main one; it gets its own handler chain and its own mux with only `/ui`, `/api/v1` and `/events` (not `/mcp*`, not the OAuth routes, not `/swagger/` or `/debug/pprof/`). Today `remoteChokePoint` wraps one http.Server whose mux serves all of those routes (`internal/server/server.go:4063-4103, 4172-4175`; `internal/server/remote_ingress.go:28-41`). The new chain must be a different mux, not a filter on the same one, so a routing mistake cannot expose `/mcp`.

Spec 149 changes: FR-006 reads the prefix header only on the ingress listener and uses the listener's own allow-list, not `trusted_proxies`. The edge case "remote mode and ingress-mounted UI do not mix on one listener" becomes "they work when ingress uses the ingress listener". The non-goal "changing Spec 145 classification so ingress peers can be local" (149 spec.md:205) still holds for the main listener.

Two points are specific to the code today:
- The Unix socket gets admin without a key (`ConnectionSourceTray`, `internal/httpapi/server.go:617-628`). The ingress socket must not use that source. It needs its own connection source that keeps the API key rule. Otherwise the HA socket would give admin to anything that can open it.
- Host validation (`trusted_hosts`) is skipped when the local address is not loopback or is a socket (`internal/server/host_validation.go:38-47`). The ingress listener does not rely on Host, so this is fine, but it must not serve `/mcp`.

### Failure mode when misconfigured
Fail closed, by design. The listener refuses to start when: the allow-list is empty; an entry is a wildcard or a CIDR wider than one address; an entry is loopback or the bind is loopback while remote mode is on (a loopback TCP ingress listener cannot be told from a local tunnel agent); the bind is `0.0.0.0` without an allow-list. A connection from any other peer is closed before any HTTP is read. If the operator points the tunnel at the ingress listener from a non-listed address, it is refused. If from a listed address, see Residual risk.

### Remaining risk
- An operator places the tunnel app's address in the allow-list, or points a tunnel at the ingress listener from a listed address. Then tunnel traffic gets `/ui` and `/api/v1`, still behind the API key. `/mcp` is not served on this listener.
- ESPHome shows the cost of a listener that skips auth and is bound too wide: before 1.0.10 its trusted ingress site bound `0.0.0.0` under host networking, and any LAN device got the unauthenticated dashboard (CVE-2026-59177 (unconfirmed), CVSS 8.8 per OSV) ([OSV](https://osv.dev/vulnerability/CVE-2026-59177)). Here the API key is still required, and wildcard binds and peers are refused.
- The peer address of HA ingress for `host_network: true` apps is not verified (see section 8).
- Reverses nothing in OQ-1 as written. OQ-1 decided against "a second listener for remote traffic" (spec 145 spec.md:321, :333). That is the inverse of this option (see O9). The stated reason (spec 145 spec.md, "Relation to Spec 089") is that "the tunnel connects to `localhost`", so the operator configures only the public origin. That reason is about where the tunnel points; it does not cover a listener the tunnel never targets. O3 puts the trusted role on the new listener and leaves remote traffic on the one listener, so it is a different case; but the maintainer may read OQ-1 more broadly ("one listener"), so this needs his ruling.

### Evidence
- HAProxy PROXY protocol spec: the receiver must be configured to accept only the PROXY protocol, must not guess, and should accept it only from known sources; the spec says this "explicitly prevents port sharing between public and private access" ([proxy-protocol.txt](https://www.haproxy.org/download/3.1/doc/proxy-protocol.txt)). The spec is about PROXY headers. Applying it to the ingress case is our inference, and the verification pass rejected that wider reading (1-2).
- Envoy admin interface: access via a secure network, ideally localhost only, on a separate address ([Envoy admin docs](https://www.envoyproxy.io/docs/envoy/latest/operations/admin)).
- Frigate: authenticated port 8971 for reverse proxies, unauthenticated 5000 "should be limited" ([Frigate auth docs](https://docs.frigate.video/configuration/authentication)); the HA app lists the ports separately ([config.yaml](https://github.com/blakeblackshear/frigate-hass-addons/blob/main/frigate/config.yaml)).
- n8n: webhook host must differ from the editor host; a different port on the same host is not enough ([n8n docs](https://docs.n8n.io/hosting/configuration/configuration-examples/webhook-url/)).
- Syncthing GUI can be a Unix socket with permissions ([Syncthing config](https://docs.syncthing.net/users/config.html)); Gitea supports `http+unix` ([app.example.ini](https://raw.githubusercontent.com/go-gitea/gitea/main/custom/conf/app.example.ini)).
- MCP best practices: local HTTP servers should require a token or use Unix sockets or other restricted IPC ([MCP security best practices](https://modelcontextprotocol.io/docs/tutorials/security/security_best_practices)).
- The notes found no MCP or LLM gateway that offers a separate admin or UI listener, so this would go beyond that group ([MCP/LLM gateway notes](https://raw.githubusercontent.com/IBM/mcp-context-forge/main/README.md) for the single-listener pattern in ContextForge).

---

## O4. Trusted ingress peer on the shared listener

### How it works for the HA case end to end
One listener. A request whose TCP peer equals an exact non-loopback address from a dedicated setting (for example `ingress_peers: ["172.30.32.2"]`) gets class "ingress". It is served `/ui`, `/api/v1` and `/events` with the API key, and `X-Forwarded-Prefix` is read. Any other request goes through FR-005 unchanged. Supervisor connects from `172.30.32.2` to the app ([Supervisor ingress.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/api/ingress.py), [Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/)), so the check matches. If felipecrs's proxy is in the container, MCPProxy sees loopback, not `172.30.32.2`, and the class does not match. A loopback entry is not allowed while remote mode is on, so he would have to remove the proxy or use O3's socket.

### What the integrator configures
One setting with exact addresses. No second port.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
classify.go gets a new fourth result: ingress (peer-based). The peer rule moves from "non-loopback peer is remote" to "non-loopback peer is remote unless it matches the exact ingress list". FR-005 (c) is amended, and the "ingress peers stay remote" non-goal of Spec 149 is reversed. The choke point must still send ingress-class requests only to the UI/API/events routes, never to `/mcp`. That means a route allow-list inside the main mux, the same pattern as the remote allow-list (`remoteRoute`, remote_ingress.go:504-547). The setting must be separate from `trusted_proxies`: that list is read by audit, Swagger and server-edition code (`internal/config/trusted_proxies.go`), and the HA Cloudflared docs make users trust `172.30.33.0/24` ([DOCS](https://github.com/brenner-tobias/addon-cloudflared/blob/main/cloudflared/DOCS.md)). Spec 149 gives the same reason for two opt-ins: honouring a new header via `trusted_proxies` "would change existing deployments silently" (149 plan.md:175).

### Failure mode when misconfigured
Fail closed if validated like O3: refuse to start on empty, wildcard, loopback or CIDR entries. If an entry is too wide (for example `172.30.32.0/23`), other containers and a tunnel app become ingress. The validator must refuse that. A missed peer match means the request stays remote and the UI is refused.

### Remaining risk
The tunnel shares the listener. A single bug in the route allow-list or the class rule exposes the UI to a request class that should not have it. Peer addresses in Docker and HA networks can change; with `host_network` the peer may be the bridge gateway (not verified). Envoy's CVE-2024-45806 shows the danger of treating private-range peers as trusted by default ([NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45806); Envoy since 1.33.0 treats no address as internal unless configured, [headers docs](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_conn_man/headers)).

### Evidence
Same as O3 for the HA peer. Envoy and Grafana show the risk of broad lists: Grafana's IPv6 allow-list entries without a mask defaulted to `/32` (CVE-2026-33376 (unconfirmed), [advisory](https://grafana.com/security/security-advisories/cve-2026-33376)).

---

## O5. Shared secret header (add-on)

### How it works for the HA case end to end
The HA app generates a random value at start. It writes the value into his proxy config and into MCPProxy config. His proxy adds `X-<Name>-Secret: <value>` to every ingress request. MCPProxy treats a request with a matching value, on top of another proof (O3 or O4), as ingress. Supervisor cannot add custom headers, so this needs his own proxy.

### What the integrator configures
A generated secret in two places. The proxy must also strip any client copy of the header before adding its own.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
A new check next to the classifier. FR-005 gains a clause. The notes found no existing shared-secret header mechanism in the code (code facts section 6; absence of a grep hit only). The comparison must be constant-time. The secret must never be logged or echoed.

### Failure mode when misconfigured
Fail closed: a missing or wrong value leaves the request remote (or refused on the ingress listener).

### Remaining risk
Cloudflared forwards client headers, and the spec itself relies on that ("passes all HTTP request headers to your origin", spec 145 spec.md:313). So a tunnel client can send any header it knows; only the secrecy of the value protects it. It duplicates the API key, which already proves the caller. It is useful as a second factor on top of O3 or O4, not alone.

### Evidence
Frigate has an optional shared secret `proxy.auth_secret`, sent as `X-Proxy-Secret`, for proxy auth ([Frigate auth docs](https://raw.githubusercontent.com/blakeblackshear/frigate/dev/docs/docs/configuration/authentication.md)). The notes found no other product with a real shared secret (self-hosted notes, inference). Open WebUI trusted-header auth shows what happens without one: clients that reach the backend directly can set the headers ([Open WebUI SSO docs](https://docs.openwebui.com/features/authentication-access/auth/sso.md)).

---

## O6. PROXY protocol on a dedicated listener

### How it works for the HA case end to end
His proxy (nginx or HAProxy) sends a PROXY protocol header to a dedicated MCPProxy listener. MCPProxy reads the original address from it and accepts only listed proxies. Supervisor cannot send PROXY protocol, so it works only through his proxy.

### What the integrator configures
Proxy side `proxy_protocol` or `send-proxy`; MCPProxy side an accept-PROXY listener and the allowed proxy addresses.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
No change on the main listener. New parser and a listener option. The notes found no PROXY protocol code in the repo (code facts section 6). It needs its own listener anyway: the receiver "MUST be configured to only receive the protocol" and "MUST not try to guess whether the protocol header is present" ([proxy-protocol.txt](https://www.haproxy.org/download/2.9/doc/proxy-protocol.txt)). So this is a variant of O3.

### Failure mode when misconfigured
Fail closed: a connection without a valid header is aborted ([proxy-protocol.txt](https://www.haproxy.org/download/2.9/doc/proxy-protocol.txt); [Apache mod_remoteip](https://httpd.apache.org/docs/trunk/mod/mod_remoteip.html) behaves the same).

### Remaining risk
More code and a new dependency or parser. It still needs a trusted-proxy filter on the listener. nginx and Traefik can also send it ([nginx core](https://nginx.org/en/docs/http/ngx_http_core_module.html), [Traefik entrypoints](https://doc.traefik.io/traefik/reference/install-configuration/entrypoints/)). Traefik warns that trusting all PROXY senders enables request forgery.

### Evidence
HAProxy spec; nginx `listen ... proxy_protocol`; Apache `RemoteIPProxyProtocol`; Traefik `proxyProtocol.trustedIPs`.

---

## O7. mTLS between ingress proxy and MCPProxy

### How it works for the HA case end to end
His proxy presents a client certificate to a TLS ingress listener. Supervisor cannot do this. So it only works through his proxy.

### What the integrator configures
A CA, a client certificate, and a TLS listener. This is heavy for an HA app.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
A new listener role with client-certificate checks. No change to FR-005 on the main listener.

### Failure mode when misconfigured
Fail closed: a bad or missing certificate refuses the connection.

### Remaining risk
Operational burden and certificate rotation. The research notes found no product-doc finding for mTLS between a proxy and an app (reverse proxy notes, cross-product summary). RFC 7239 notes that an unsecured link between proxy and endpoint allows tampering ([RFC 7239 section 8](https://www.rfc-editor.org/rfc/rfc7239#section-8)). Cloudflare itself tells origins to authenticate the edge-to-origin link by mTLS or Tunnel ([Cloudflare headers reference](https://developers.cloudflare.com/fundamentals/reference/http-headers/)).

### Evidence
RFC 7239; Cloudflare docs above.

---

## O8. Host-based split

### How it works for the HA case end to end
Treat `Host: <ingress name>` as ingress and others as remote.

### What the integrator configures
A host name.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
Would turn the strict-loopback authority rule into a list. Rejected.

### Failure mode when misconfigured
Not fail closed. Host is client-controlled. cloudflared can rewrite it (`httpHostHeader`, [origin_proxy.go](https://github.com/cloudflare/cloudflared/blob/master/ingress/origin_proxy.go)); ngrok `add-headers` overrides `host` ([ngrok](https://ngrok.com/docs/traffic-policy/actions/add-headers/)).

### Remaining risk
A Host-based "is local" check stops browsers (DNS rebinding) but not a non-browser client that sets any Host. A follow-up report on jupyter-mcp-server suggests "check the actual peer address instead" (GHSA-f8rf-rcrx-h6r9, aggregator-only: [Corgea](https://corgea.com/advisories/vulnerabilities/CVE-2026-137189)). LiteLLM's Host-header auth bypass shows the same class ([LiteLLM blog](https://docs.litellm.ai/blog/host-header-auth-bypass)).

### Evidence
As above; Jupyter and Syncthing use Host checks only against browsers ([Jupyter config](https://jupyter-server.readthedocs.io/en/latest/other/full-config.html), [Syncthing config](https://docs.syncthing.net/users/config.html)).

---

## O9. Dedicated remote listener for the tunnel (inverse of O3)

### How it works for the HA case end to end
The tunnel targets a "remote" listener where everything is remote whatever the headers. The main listener then relaxes the header rules, so HA ingress works there.

### What the integrator configures
The tunnel must point at the remote listener.

### What changes in classify.go and Spec 145 FR-005 (and Spec 149)
Main listener rules relax (FR-005 (c), (d)). This is the second listener for remote traffic that OQ-1 decided against (spec 145 spec.md:321, :333); the stated reason (spec 145 spec.md, "Relation to Spec 089") is that "the tunnel connects to `localhost`", so the operator configures only the public origin.

### Failure mode when misconfigured
Not fail closed. If the operator points the tunnel at the main listener, the relaxed main listener exposes the UI and API to the tunnel. Default and mistake paths both lead to exposure.

### Remaining risk
It is acceptable only if the main listener keeps FR-005. Then it does not solve the HA case. Rejected. This is the shape ESPHome had when its auth-skipping site was bound too wide ([OSV](https://osv.dev/vulnerability/CVE-2026-59177 (unconfirmed))).

### Evidence
Spec 145 OQ-1; ESPHome advisory.

---

## 5. Evidence by product

All rows carry a source from the notes. Claims without a source in the notes were dropped.

### 5.1 Reverse proxies and frameworks

| Product | Fact | Source |
|---|---|---|
| nginx | Trust by peer (`set_real_ip_from`, CIDR or `unix:`) or PROXY protocol on a `listen`. Client forwarding headers pass through unless overridden. `proxy_set_header` inherits only if the level defines none. | [realip](https://nginx.org/en/docs/http/ngx_http_realip_module.html), [proxy module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html) |
| nginx | `listen ... proxy_protocol`: all connections on that port must use it. | [core module](https://nginx.org/en/docs/http/ngx_http_core_module.html) |
| Apache | `mod_remoteip` walks the header right to left and stops at the first untrusted hop. PROXY protocol, when on, aborts connections without it unless excepted. Warns to enable it only from trusted hosts. | [mod_remoteip](https://httpd.apache.org/docs/trunk/mod/mod_remoteip.html) |
| HAProxy | PROXY protocol spec: must be configured, must not guess, prevents port sharing between public and private access, receiver should filter to trusted proxies. | [proxy-protocol.txt](https://www.haproxy.org/download/2.9/doc/proxy-protocol.txt) |
| Envoy | Since 1.33.0 no address is internal unless `internal_address_config` is set. CVE-2024-45806 treated private-IP external clients as internal, so `x-envoy-*` headers were not sanitised. Admin interface should be local only. | [headers docs](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_conn_man/headers), [NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45806), [admin docs](https://www.envoyproxy.io/docs/envoy/latest/operations/admin) |
| Traefik | Deletes `X-Forwarded-*` (including `X-Forwarded-Prefix`) from requests whose peer is not in `trustedIPs`; with none, every request is untrusted. | [forwarded_header.go](https://raw.githubusercontent.com/traefik/traefik/v3.7/pkg/middlewares/forwardedheaders/forwarded_header.go), [entrypoints reference](https://doc.traefik.io/traefik/reference/install-configuration/entrypoints/) |
| Caddy | By default no proxies are trusted. `private_ranges` would include loopback. `trusted_proxies_unix` trusts all Unix socket peers, off by default. | [Caddyfile options](https://caddyserver.com/docs/caddyfile/options), [reverse_proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy) |
| ingress-nginx | `use-forwarded-headers` default false; when on, `proxy-real-ip-cidr` default is `0.0.0.0/0`. Annotation adds `X-Forwarded-Prefix`. Project retired March 2026. | [ConfigMap](https://kubernetes.github.io/ingress-nginx/user-guide/nginx-configuration/configmap/), [annotations](https://kubernetes.github.io/ingress-nginx/user-guide/nginx-configuration/annotations/), [retirement](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/) |
| Go `httputil.ReverseProxy` | With `Rewrite`, client forwarding headers are removed first. It does not touch `X-Forwarded-Prefix`. | [pkg.go.dev](https://pkg.go.dev/net/http/httputil#ProxyRequest.SetXForwarded) |
| Spring, Werkzeug | Prefix is opt-in. Spring says forwarded headers are never allowed in from outside; Werkzeug defaults `x_prefix=0`. | [Spring](https://docs.spring.io/spring-framework/reference/web/webmvc/filters.html#filters-forwarded-headers), [Werkzeug](https://werkzeug.palletsprojects.com/en/stable/middleware/proxy_fix/) |
| RFC 7239 | The header cannot be relied on; a trusted-proxy list cannot verify the chain before the proxy. | [RFC 7239 s8](https://www.rfc-editor.org/rfc/rfc7239#section-8) |

### 5.2 Tunnels

| Product | Fact | Source |
|---|---|---|
| cloudflared | Adds only `Cf-Warp-Tag-*` and, when `httpHostHeader` is set, `X-Forwarded-Host`. Replaces Host when `httpHostHeader` is set. The `X-Forwarded-For`, `CF-Connecting-IP`, `CF-Ray` headers come from the Cloudflare edge, not cloudflared. Accepts `unix:` origins. No option found to strip request headers (negative not exhaustive). | [origin_proxy.go](https://github.com/cloudflare/cloudflared/blob/master/ingress/origin_proxy.go), [proxy.go](https://github.com/cloudflare/cloudflared/blob/master/proxy/proxy.go), [ingress.go](https://github.com/cloudflare/cloudflared/blob/master/ingress/ingress.go) |
| Cloudflare edge | `X-Forwarded-For`, `CF-Connecting-IP`, `CF-Ray`, `CF-Visitor` are described, but no doc promises they are always present. A Managed Transform can remove visitor IP headers. | [HTTP headers reference](https://developers.cloudflare.com/fundamentals/reference/http-headers/) |
| Tailscale Serve/Funnel | Proxies from the local node (loopback or socket). Sets `X-Forwarded-For/Host/Proto`. Deletes client copies of `Tailscale-*` identity headers. Funnel traffic carries `Tailscale-Funnel-Request: ?1`. Docs advise a localhost-only backend. | [serve.go](https://raw.githubusercontent.com/tailscale/tailscale/main/ipn/ipnlocal/serve.go), [Serve docs](https://tailscale.com/kb/1312/serve) |
| ngrok | Forwarding headers can be removed and Host overridden by policy. Defaults partly unverified. | [ngrok blog](https://ngrok.com/blog-post/api-gateway-policy-headers) (snippet), [add-headers](https://ngrok.com/docs/traffic-policy/actions/add-headers/) |
| frp | `X-Forwarded-For` on by default for HTTP proxies. TCP proxies add nothing. | [frp realip](https://gofrp.org/en/docs/features/common/realip/) |
| Pinggy | HTTP tunnel adds `X-Forwarded-For`; `x:noreverseproxy` disables headers. | [Pinggy options](https://pinggy.io/docs/advanced/advanced_options/) |

### 5.3 Home Assistant

| Item | Fact | Source |
|---|---|---|
| Core ingress view | Sets `X-Ingress-Path` and `X-Forwarded-Prefix` (same value), `X-Hass-Source: core.ingress`, `X-Forwarded-For/Host/Proto`. Copies other client headers. | [core ingress.py](https://github.com/home-assistant/core/blob/dev/homeassistant/components/hassio/ingress.py) |
| Supervisor | Needs the `ingress_session` cookie. Strips and re-adds `X-Remote-User-*`. Does not filter prefix headers. Target is `http://{app ip}:{ingress_port}/{path}`. | [Supervisor ingress.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/api/ingress.py) |
| App guide | "Only accept connections from 172.30.32.2"; `X-Forwarded-Prefix` added in HA 2026.12; `X-Ingress-Path` deprecated, removed 2027.12; releases before 2026.12 pass a client copy of the prefix. | [Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/) |
| Network | Docker network `172.30.32.0/23`. | [Supervisor const.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/const.py) |
| host_network apps | The app's `ip_address` is the bridge gateway. Source IP seen by the app: not verified. | [Supervisor docker/app.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/docker/app.py) |
| Community apps | Dedicated ingress listener with `allow 172.30.32.2; deny all;` (Node-RED and many more). | [Node-RED template](https://github.com/hassio-addons/addon-node-red/blob/main/node-red/rootfs/etc/nginx/templates/ingress.gtpl), [code search](https://github.com/search?q=org%3Ahassio-addons+%22172.30.32.2%22&type=code) |
| Zigbee2MQTT | Port 8099 with the same rule. | [nginx.conf.gtpl](https://github.com/zigbee2mqtt/hassio-zigbee2mqtt/blob/master/zigbee2mqtt-proxy/nginx.conf.gtpl) |
| Frigate app | Ingress on port 5000, the unauthenticated port. Weakest pattern: any container on the network reaches it as admin (inference). | [config.yaml](https://github.com/blakeblackshear/frigate-hass-addons/blob/main/frigate/config.yaml), [auth docs](https://docs.frigate.video/configuration/authentication) |
| Cloudflared app | Tells users to trust `172.30.33.0/24` in HA `trusted_proxies`. | [DOCS.md](https://github.com/brenner-tobias/addon-cloudflared/blob/main/cloudflared/DOCS.md) |
| HA core http | Rejects (400) a request with `X-Forwarded-For` if not set up for proxies or peer not trusted. Users add `0.0.0.0/0` to make tunnels work. | [forwarded.py](https://github.com/home-assistant/core/blob/dev/homeassistant/components/http/forwarded.py), [HA forum](https://community.home-assistant.io/t/cloudflare-400-bad-request-error/326047) |

### 5.4 Self-hosted apps

| Product | Fact | Source |
|---|---|---|
| Gitea | Trusted proxies default `127.0.0.0/8,::1/128`. The official Docker template hard-coded `*` (CVE-2026-20896 (unconfirmed)). | [app.example.ini](https://raw.githubusercontent.com/go-gitea/gitea/main/custom/conf/app.example.ini), [GitLab advisory](https://advisories.gitlab.com/golang/code.gitea.io/gitea/CVE-2026-20896/) |
| Grafana | Auth proxy with optional IP `whitelist`. | [docs](https://grafana.com/docs/grafana/latest/setup-grafana/configure-security/configure-authentication/auth-proxy/) |
| Vaultwarden | `IP_HEADER` honoured only from `IP_HEADER_TRUSTED_PROXIES`. | [.env.template](https://raw.githubusercontent.com/dani-garcia/vaultwarden/main/.env.template) |
| Nextcloud | `trusted_proxies` list; "Any host in a trusted range can spoof X-Forwarded-For". | [docs](https://docs.nextcloud.com/server/latest/admin_manual/configuration_server/reverse_proxy_configuration.html) |
| Jupyter | `trust_xheaders` default False; locality is by Host, not by peer. | [config](https://jupyter-server.readthedocs.io/en/latest/other/full-config.html) |
| Syncthing | Localhost-bound GUI enforces a localhost-looking Host; GUI can be a Unix socket. | [config](https://docs.syncthing.net/users/config.html) |
| Frigate | Ports split: 8971 authenticated, 5000 unauthenticated. Optional `X-Proxy-Secret`. | [auth docs](https://raw.githubusercontent.com/blakeblackshear/frigate/dev/docs/docs/configuration/authentication.md) |
| ESPHome | Separate trusted ingress site; bound `0.0.0.0` before 1.0.10 (CVE-2026-59177 (unconfirmed)). | [OSV](https://osv.dev/vulnerability/CVE-2026-59177) |
| n8n | Hop-count trust (`N8N_PROXY_HOPS`); separate webhook hostname. | [deployment env](https://docs.n8n.io/hosting/configuration/environment-variables/deployment/), [webhook URL](https://docs.n8n.io/hosting/configuration/configuration-examples/webhook-url/) |
| Sub-path norm | Static config: Grafana `root_url`, Gitea `ROOT_URL`, Pi-hole `webserver.paths.prefix`, Jupyter `base_url`, Vaultwarden `DOMAIN`. No product read honours a per-request prefix header. | [Grafana](https://grafana.com/tutorials/run-grafana-behind-a-proxy/), [Gitea](https://raw.githubusercontent.com/go-gitea/gitea/main/custom/conf/app.example.ini), [FTL](https://raw.githubusercontent.com/pi-hole/FTL/master/src/config/config.c), [Jupyter](https://jupyter-server.readthedocs.io/en/latest/other/full-config.html), [Vaultwarden](https://raw.githubusercontent.com/dani-garcia/vaultwarden/main/.env.template) |

### 5.5 MCP and LLM gateways

| Product | Fact | Source |
|---|---|---|
| uvicorn | Applies forwarded headers only from trusted peers; default trusts `127.0.0.1`. Never reads `X-Forwarded-Prefix`. | [proxy_headers.py](https://raw.githubusercontent.com/encode/uvicorn/master/uvicorn/middleware/proxy_headers.py) |
| Open WebUI | Trusted-header auth: backend must be reachable only by the proxy. Warns about a Tailscale path that bypasses Serve. `FORWARDED_ALLOW_IPS` default `*`. | [SSO docs](https://docs.openwebui.com/features/authentication-access/auth/sso.md), [env config](https://docs.openwebui.com/reference/env-configuration) |
| ContextForge | Proxy auth needs explicit `TRUST_PROXY_AUTH`; network policy so only the proxy reaches the gateway. | [proxy-auth](https://ibm.github.io/mcp-context-forge/latest/deployment/proxy-auth/) |
| LiteLLM | Sub-path via `SERVER_ROOT_PATH`. Host-header auth bypass. | [custom root UI](https://docs.litellm.ai/docs/proxy/custom_root_ui), [blog](https://docs.litellm.ai/blog/host-header-auth-bypass) |
| MCP spec | Servers MUST validate Origin; SHOULD bind to localhost; local servers should use a token or Unix sockets. | [transports](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports), [best practices](https://modelcontextprotocol.io/docs/tutorials/security/security_best_practices) |
| Split listener | No surveyed gateway offers a separate admin or UI listener. | [ContextForge README](https://raw.githubusercontent.com/IBM/mcp-context-forge/main/README.md) |

Cross-product reading: peer allow-list (exact or CIDR) plus a header is the common model. A real second proof (Frigate secret) or a listener split (Frigate ports, ESPHome site, n8n host, HAProxy spec) appears only in a few products. No surveyed product separates "trusted ingress" from "untrusted loopback tunnel agent" on one listener by peer address alone (Open WebUI and uvicorn notes above show the loopback footgun).

---

## 6. Known attacks and CVEs by pattern

CVE and GHSA IDs below come from the notes. Where the notes say the ID rests on a search snippet or an aggregator, it is marked "not verified on NVD". IDs with very large numbers are always marked.

| Pattern | Case | Lesson for MCPProxy | Verification |
|---|---|---|---|
| Header spoofing | Gitea CVE-2026-20896: shipped template trusted `*`, so `X-WEBAUTH-USER` from anyone worked. | Never ship a wildcard peer. | GitLab advisory read ([link](https://advisories.gitlab.com/golang/code.gitea.io/gitea/CVE-2026-20896/)). Not verified on NVD. |
| Header spoofing | Rails Web Console CVE-2015-3224: `X-Forwarded-For` bypassed a local-only check. | Local checks by header are old, known bugs. | [NVD](https://nvd.nist.gov/vuln/detail/CVE-2015-3224), snippet. |
| Header spoofing | Rails CVE-2026-126083: client `Forwarded` header gave a chosen `remote_ip`. | Walk right to left; read one value. | Large number; from Red Hat and Mend listings ([link](https://access.redhat.com/security/cve/CVE-2026-126083)). Not verified on NVD. |
| Header spoofing | Spring Cloud Gateway CVE-2025-41235, CVE-2026-47825; Spring HATEOAS CVE-2023-34036. | Drop client forwarding headers at the edge. | [Spring advisories](https://spring.io/security/cve-2025-41235). Not verified on NVD. |
| Prefix header abuse | Traefik CVE-2020-15129 (open redirect from `X-Forwarded-Prefix`); incomplete fix GHSA-h924-8g65-j9wg. | Validate the prefix strictly; reject, do not sanitise (Spec 149 FR-003). | [GHSA-6qq8](https://github.com/advisories/GHSA-6qq8-5wq3-86rp), [OSV](https://osv.dev/vulnerability/GHSA-h924-8g65-j9wg). |
| Prefix header abuse | Traefik CVE-2026-35051: ForwardAuth did not rebuild the prefix; StripPrefix appended and left the attacker value first. | Read exactly one value; many values are an error (Spec 149 FR-007). | [GHSA-6384](https://github.com/advisories/GHSA-6384-m2mw-rf54). Not verified on NVD. |
| Prefix header abuse | Traefik CVE-2026-88004: `X-Forwarded-Prefix` sent as an HTTP trailer reached backends. | Header sanitising can miss trailers. | [GHSA-v67p](https://github.com/advisories/GHSA-v67p-phpq-fc8x). Large number; not verified on NVD. |
| Prefix header abuse | Traefik CVE-2024-45410: `Connection:` hop-by-hop trick removes Traefik-added headers. | Aliases and side channels defeat naive stripping. | [NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45410). Severity differs by aggregator. |
| Prefix header abuse | ingress-nginx class: Wiz lists CVE-2026-94197 for client `X-Forwarded-Prefix` reaching an auth subrequest; probably the F5 controller, not kubernetes/ingress-nginx. | Prefix is used in auth decisions in practice. | [Wiz](https://www.wiz.io/vulnerability-database/cve/cve-2026-94197). Large number; not verified on NVD. |
| Loopback confusion | Envoy CVE-2024-45806: private-IP sources treated as internal. | Private or loopback source is not trust. | [NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45806), [Istio](https://istio.io/latest/news/security/istio-security-2024-006). |
| Loopback confusion | 0.0.0.0 Day: public pages reach localhost services. | Require a credential even on loopback. | [Oligo](https://oligo.security/blog/0-0-0-0-day-exploiting-localhost-apis-from-the-browser), [The Register](https://www.theregister.com/2024/08/09/0000_day_bug/); search summaries. |
| Loopback confusion | MCP Inspector CVE-2025-49596 (no auth on a local proxy). MCP Python SDK CVE-2025-66416 (no DNS-rebinding protection by default). | Local MCP servers need auth and Host checks. | [GHSA-7f8r-222p-6f5g](https://github.com/modelcontextprotocol/inspector/security/advisories/GHSA-7f8r-222p-6f5g); [NVD](https://nvd.nist.gov/vuln/detail/cve-2025-66416) (search summaries). |
| Trusted-proxy wildcard / broad CIDR | Grafana CVE-2026-33376 (IPv6 entries without a mask became `/32`). | Validate that entries are exact. | [Grafana advisory](https://grafana.com/security/security-advisories/cve-2026-33376). |
| Trusted-proxy wildcard / broad CIDR | Nextcloud CVE-2023-49792 (wrong remote address, brute-force bypass). HA users adding `0.0.0.0/0` for tunnels. | Misread peer defeats rate limits and trust. | [NVD](https://nvd.nist.gov/vuln/detail/CVE-2023-49792) (snippet); [HA forum](https://community.home-assistant.io/t/home-assistant-400-bad-request-docker-proxy-solution/322163). |
| Auth-skipping ingress bound too wide | ESPHome CVE-2026-59177 (ingress site on `0.0.0.0`, CVSS 8.8 per OSV, fixed 1.0.10). | Refuse wildcard binds for an ingress role. | [OSV](https://osv.dev/vulnerability/CVE-2026-59177). Not verified on NVD. |
| Host header | LiteLLM CVE-2026-48710 / GHSA-4xpc-pv4p-pm3w (another result lists CVE-2026-49468 for the same GHSA; mismatch not resolved). | Derive routes from the raw path, not from a Host-built URL. | [LiteLLM blog](https://docs.litellm.ai/blog/host-header-auth-bypass). Not verified on NVD. |
| Host header | PortSwigger Host header attack classes. Coder CVE-2026-55430 (`X-Forwarded-Host` over Host). jupyter-mcp-server follow-up (Host spoof). | Host cannot authenticate a non-browser caller. | [PortSwigger](https://portswigger.net/web-security/host-header); [GitLab](https://advisories.gitlab.com/golang/github.com/coder/coder/v2/CVE-2026-55430/) (snippet); [Corgea](https://corgea.com/advisories/vulnerabilities/CVE-2026-137189) (aggregator; large number; not verified on NVD). |

Other IDs in the notes (Grafana CVE-2026-14199, Frigate CVE-2026-33124, CVE-2026-75607, CVE-2026-75608, Traefik CVE-2026-54764, LiteLLM CVE-2026-84377, CVE-2026-59823, CVE-2026-35030, jupyter-mcp-server CVE-2026-77359, ESPHome CVE-2026-59178) are not needed for the decision and were not checked on NVD. Do not cite them without checking.

---

## 7. What the code on origin/main does

All from `mcpproxy_code_facts.md`. Conventions there: `main:` is `origin/main`; `149:` is the Spec 149 draft branch. Nothing was executed.

### Classifier
- `Classify(r, ipc, extraHeaders)` is pure and fail closed. Rule order: authority, target, peer, header (`internal/remoteingress/classify.go:51-65`). Package doc at :6-9.
- Strict loopback Host: `localhost`, dotted-decimal `127/8` without leading zeros, or `[::1]` (:164-203, :220-245). Empty Host is remote even on the socket (:77-82).
- Peer rule: on TCP, a non-loopback peer is remote (:58, :107-113). So HA's `172.30.32.2` is remote on this rule alone.
- Header rule: exact names `forwarded, via, x-real-ip, true-client-ip, cdn-loop, x-forwarded, x-client-ip, x-cluster-client-ip, fastly-client-ip, x-original-forwarded-for, x-envoy-external-address, x-original-host`; prefixes `x-forwarded-` and `cf-`; plus the configured `client_ip_header` (:115-158). Presence counts, whatever the value. `X-Hass-Source`, `X-Ingress-Path` and `X-Remote-User-*` are not in the list.
- `trusted_proxies` is not an input to `Classify`.

### Where it is applied
- `remoteChokePoint` is the outermost handler of the main listener, for TCP, Unix socket and named pipe (`internal/server/remote_ingress.go:28-41, 422-424`; mounted at `internal/server/server.go:4172-4175`, TLS case :4260). It wraps the whole mux, including `/ui/`, `/api/v1`, `/events`, `/mcp*`, `/swagger/` and `/debug/pprof/` (server.go:4063-4103).
- It classifies only while remote mode is on, or was ever on and not reset (`decide`, remote_ingress.go:179-205). With remote mode never used, no request is classified (Spec 145 FR-003, spec.md:154). So today, with remote mode off, an HA-style ingress already reaches `/ui` and `/api/v1`. Issue #2254's curl output fits this (inference; the UI answers, only asset paths are wrong).
- A remote request gets a tiny OAuth-only allow-list; everything else is 404 (`remoteRoute`, :504-547). `/ui`, `/api`, `/events`, `/healthz`, `/mcp*` are explicitly not served remotely (spec 145 FR-007, spec.md:173).

### Auth
- `/ui/` static files are served without authentication (`createSelectiveWebUIProtectedHandler`, server.go:873-893; mounted :4086-4087), with `frame-ancestors 'none'` and `X-Frame-Options: DENY`.
- `/api/v1` and `/events` need the API key on every TCP request, whatever the peer. `apiKeyAuthMiddleware` has no peer condition (`internal/httpapi/server.go:611-697`, `/events` at :1451-1453). The "no peer exemption" reading is inferred from the code, not run.
- The Unix socket gets admin without a key: `ConnectionSourceTray` skips the key and grants `auth.AdminContext()` (httpapi/server.go:617-628; MCP: server.go:735-752, 842-848). The socket is 0600 with UID verified (`internal/server/listener_unix.go:33-51, 60-64`). This matters for a socket-based ingress role (see O3).
- `/mcp` without a token is anonymous admin when `require_mcp_auth` is off (server.go:754-765).

### Host validation
- `trusted_hosts` Host/Origin validation applies only to MCP endpoints, not to `/ui/` or `/api/v1`, and only when the local address is loopback (`internal/server/host_validation.go:41-72`; mounted at server.go:3763-4106). REST uses CORS by Origin only (`internal/httpapi/server.go:991-1033`).

### trusted_proxies
- A list of CIDRs/IPs whose `X-Forwarded-For/-Proto/-Host` and `X-Real-IP` are believed. It feeds audit client IP, Swagger URL, and server-edition OAuth/session code (`internal/config/trusted_proxies.go:10-15, 90-148`; callers listed in code facts section 4). It does not feed rate limiting, API key auth, host validation or the classifier. It does not read `X-Forwarded-Prefix` or `X-Ingress-Path` today.
- So `trusted_proxies: ["172.30.32.2"]` (Spec 149's example) has no effect on classification.

### Listeners
- One TCP listener plus an optional Unix socket or named pipe, muxed into one `http.Server` (server.go:4145-4185). No second TCP or ingress listener exists. No PROXY protocol code and no shared-secret header mechanism were found (grep only; code facts section 6).

### Corrections to the background summary
- OQ-14 in Spec 145 is about `require_mcp_auth` (the maintainer chose a doctor warning, spec.md:274, :347). It is not about loopback Host rewriting. The Host-rewrite case is the spec's "residual case" (spec.md:131, :270, :274).
- OQ-15 already accepts that LAN users and a local reverse proxy lose the Web UI and REST while remote mode is on, and the doctor warns (spec.md:135, :268, :349; implemented in `internal/runtime/remote_oauth_report.go:168-185`). It rejected "treating `trusted_hosts` + `trusted_proxies` as local".
- OQ-1 decided on one listener and against "a second listener for remote traffic" (spec.md:321, :333). The stated reason (spec 145 spec.md, "Relation to Spec 089") is that "the tunnel connects to `localhost`", so the operator configures only the public origin. That decision is about remote traffic, not about an ingress role.
- Spec 145 FR-005 says a missing Host on the socket is local (spec.md:164). The code treats empty Host as remote everywhere (classify.go:77-82). The code is stricter.
- Spec 149 (draft, PR #2262) reuses `trusted_proxies` for the header-prefix peer check (FR-006), keeps the choke point outermost (FR-013), and lists "ingress peers can be local" as a non-goal (spec.md:205). Its edge case cites FR-012 where FR-013 seems meant (editorial; inferred).
- Spec 149 adds `web_ui_base_path`, `web_ui_trust_forwarded_prefix` and `web_ui_frame_ancestors`. The personal edition refuses the base-path settings until OQ-1 of Spec 149 (where the API key lives under a prefix) is decided (issue #2254, comment 2).

---

## 7a. Verification pass (2026-12-14)

A second, independent pass (5 search angles, 15 sources, 3-vote adversarial check per claim) re-checked the weakest facts.

Confirmed:
- Traefik CVE-2024-45410 (GHSA-62c8-mh53-4cqv): a client can strip `X-Forwarded-*` (not `X-Forwarded-For`) through the `Connection` header; fixed in 2.11.9 and 3.1.3 ([NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45410)).
- Envoy CVE-2024-45806: all RFC 1918 ranges counted as internal by default; CVSS 6.5; fixed in 1.31.2, 1.30.6, 1.29.9, 1.28.7 ([NVD](https://nvd.nist.gov/vuln/detail/CVE-2024-45806), [Istio advisory](https://istio.io/latest/news/security/istio-security-2024-006)).
- New, adjacent: Traefik CVE-2026-39858 (GHSA-5m6w-wvh7-57vm): ForwardAuth header sanitising missed underscore variants; affects below 2.11.43, below 3.6.14 ([NVD](https://nvd.nist.gov/vuln/detail/CVE-2026-39858)).
- MCP Inspector CVE-2025-49596 (GHSA-7f8r-222p-6f5g): missing authentication (CWE-306), CVSS v4 9.4, fixed in 0.14.1. MCP Python SDK CVE-2025-66416 (GHSA-9h52-p55h-vw2f): no DNS-rebinding protection by default on HTTP transports, CVSS v4 7.6, fixed in 1.23.0 ([NVD 49596](https://nvd.nist.gov/vuln/detail/CVE-2025-49596), [NVD 66416](https://nvd.nist.gov/vuln/detail/CVE-2025-66416)).
- Cloudflare: `X-Forwarded-For` is appended to a client-supplied chain, and the "Remove visitor IP headers" managed transform strips `cf-connecting-ip`, `x-forwarded-for` and `true-client-ip` before the origin ([HTTP headers](https://developers.cloudflare.com/fundamentals/reference/http-headers/), [managed transforms](https://developers.cloudflare.com/rules/transform/managed-transforms/reference)). Edge headers are therefore not guaranteed at the origin.
- ngrok Traffic Policy can remove request headers (`remove-headers`) and override `Host` (`add-headers` with `host`) ([remove-headers](https://ngrok.com/docs/traffic-policy/actions/remove-headers.md), [add-headers](https://ngrok.com/docs/traffic-policy/actions/add-headers.md)). A tunnel can be made to look header-free.
- Tailscale Funnel: the relay is a TCP proxy and the local client terminates TLS; the docs say nothing about forwarded headers on Funnel ([Funnel docs](https://tailscale.com/docs/features/tailscale-funnel)).
- Frigate splits trust by port, but the roles are the reverse of O3: 8971 (for proxies) is authenticated, 5000 (internal) is unauthenticated ([Frigate auth](https://docs.frigate.video/configuration/authentication)). It supports per-listener trust, not a peer-pinned ingress listener. HA's 2019 ingress post advises not exposing an app's direct port by default ([HA blog](https://www.home-assistant.io/blog/2019/04/15/hassio-ingress/)).

Not confirmed by the second pass (do not cite without checking): Traefik CVE-2026-35051 and CVE-2026-88004, ESPHome CVE-2026-59177, Gitea CVE-2026-20896, Rails CVE-2026-126083, LiteLLM CVE-2026-48710; cloudflared's own headers (`Cf-Warp-Tag-Id`); ngrok's default upstream headers.

Home Assistant: the HA docs pages it checked do not document `172.30.32.2`, `host_network` behaviour or the 2026.12 `X-Forwarded-Prefix` change. Those facts in this report come from the Supervisor/core source code and the contributor docs page read in the first pass ([ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/)) and from app repos (Node-RED, Zigbee2MQTT templates). Treat them as source-code facts, to be confirmed by the contributor (section 9).

Rejected inferences: "Cf-Connecting-Ip always arrives and cannot identify a peer" (0-3); "Envoy's RFC 1918 bug is the same class as trusting a loopback peer" (1-2); "the PROXY spec forbids one port for trusted and untrusted peers" (1-2). The recommendation does not rest on any of them; it rests on the HA app norm, the code facts in section 7, and fail-closed reasoning.

## 8. What we could not verify

- What peer address MCPProxy sees for ingress with `host_network: true`. Supervisor connects to the bridge gateway; ESPHome-style apps still use `allow 172.30.32.2`, which suggests the peer stays `172.30.32.2` ([Supervisor docker/app.py](https://github.com/home-assistant/supervisor/blob/main/supervisor/docker/app.py); community templates). Not confirmed at runtime.
- Which of the four classifier rules fire for felipecrs, and what exact headers his proxy adds. The issue states only the prefix pair (issue #2254, comment 4). His peer address and tunnel are not stated.
- That cloudflared always passes `CF-Ray` and other edge headers to the origin, and that a customer cannot remove them. Spec 145 calls this inferred and pending its manual check (spec.md:313, :280-284). Cloudflare docs promise no header, and a Managed Transform can remove IP headers ([headers reference](https://developers.cloudflare.com/fundamentals/reference/http-headers/)).
- Whether the HA ingress token in the prefix is stable across restarts (matters for a static `web_ui_base_path`).
- ngrok default headers and `--host-header` semantics; dev tunnels and localtunnel headers.
- No test or classifier run. `classify_test.go` and `remote_ingress_*_test.go` were not read. Docs pages for remote OAuth and reverse proxy were not read.
- Many CVE details come from search snippets or aggregators (section 6). Large IDs are marked.
- Coverage gaps in the notes: Pomerium, agentgateway admin address, Docker MCP Gateway listen address, Open WebUI CVEs, Express `trust proxy`, Caddy prefix handling, ESPHome's own ingress source.

## 9. Open questions for the contributor (felipecrs)

1. Which peer address does MCPProxy see for ingress requests in your setup: `172.30.32.2` directly, or loopback from your own proxy? Is the app `host_network`?
2. Why does your own proxy exist (prefix handling, adding the key, TLS)? Can it do `allow 172.30.32.2; deny all;` itself, and can it forward to a Unix socket instead of a TCP port?
3. Where does your tunnel run: in the same container (loopback), or in a separate HA app such as the Cloudflared app (peer from `172.30.33.x`)? What does "Public URL" point at: the MCPProxy port or your proxy?
4. Which headers does your proxy add or pass today (all `X-Forwarded-*`, `X-Hass-Source`, `X-Remote-User-*`)? Please send one real request dump with secrets removed.
5. Which HA version do you target? The prefix header exists from HA 2026.12, and `X-Ingress-Path` goes away in 2027.12 ([Ingress guide](https://contributors.home-assistant.io/apps/guides/ingress/)). You already said you do not want `X-Ingress-Path` read (issue #2254, comment 3).
6. Would a separate ingress port in `config.yaml` (`ingress_port`) be acceptable? It is the norm for HA apps. It means a second listener setting in MCPProxy, with an exact peer allow-list or a Unix socket.
7. Is the ingress token in the prefix stable across restarts, or must MCPProxy read the prefix per request?
8. Do you need `/mcp` through ingress at all? The recommended design does not serve it there.
