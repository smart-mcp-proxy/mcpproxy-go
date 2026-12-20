# Contract: configuration (Spec 149)

```json
{
  "web_ui_base_path": "/mcpproxy",
  "web_ui_ingress": { "listen": "172.30.33.5:8099", "allowed_peers": ["172.30.32.2"] },
  "web_ui_frame_ancestors": ["'self'"]
}
```

- Exposed through `GET/PATCH /api/v1/config` like every top-level field (`make swagger` regenerates `oas/swagger.yaml`).
- `PATCH` with an invalid value → `400` with `{"error": "...", "field": "web_ui_base_path" | "web_ui_ingress" | "web_ui_frame_ancestors", "rule": "..."}`; nothing written.
- `web_ui_base_path` and `web_ui_frame_ancestors` apply without restart (`applied_immediately: true`). `web_ui_ingress` is saved and reported with `requires_restart: true`; it opens or closes at the next start.
- Doctor check id: `web_ui_exposure` — `warning` when framing, a static prefix or the ingress listener is on (the ingress warning names the bind address or socket, the allowed peers or socket owner/group, and "no tunnel may point at this listener"); `error` for invalid on-disk values, a refused ingress listener (FR-035), a saved ingress change waiting for a restart, an ingress listener suspended because remote mode turned on with a loopback block, and (server edition) an open ingress listener without a static base path or without `public_url` while a login provider or credential connect is configured. REST diagnostics carry the same entry, so the Web UI's doctor panel shows it.
- `trusted_proxies` is not part of this feature and is not read by the ingress listener.

## Home Assistant app example (remote mode may stay on)

MCPProxy config (the app's start script writes its own container address; a wildcard bind is refused):

```json
{
  "web_ui_ingress": { "listen": "172.30.33.5:8099", "allowed_peers": ["172.30.32.2"] },
  "web_ui_frame_ancestors": ["'self'"]
}
```

HA app `config.yaml`: `ingress: true`, `ingress_port: 8099`. A tunnel (Spec 145) keeps pointing at the main listener. Requires HA 2026.12+ (`X-Forwarded-Prefix`).

Socket form, when the app keeps its own proxy in front (the proxy does `allow 172.30.32.2; deny all;` and forwards to the socket):

```json
{ "web_ui_ingress": { "socket": "/run/mcpproxy/ingress.sock" } }
```

## nginx example (prefix stripped, main listener, remote mode off)

```nginx
location /mcpproxy/ {
  proxy_pass http://127.0.0.1:8080/;
  proxy_buffering off;   # /events is SSE
}
```
with `web_ui_base_path: "/mcpproxy"`. With remote mode on, a proxy in front of the main listener is classed remote (Spec 145); point the proxy at the ingress listener instead and let it send `proxy_set_header X-Forwarded-Prefix /mcpproxy;` (overwriting any client value).
