# Contract: configuration (Spec 149)

```json
{
  "web_ui_base_path": "/mcpproxy",
  "web_ui_trust_forwarded_prefix": false,
  "web_ui_frame_ancestors": ["'self'"],
  "trusted_proxies": ["172.30.32.2"]
}
```

- Exposed through `GET/PATCH /api/v1/config` like every top-level field (`make swagger` regenerates `oas/swagger.yaml`).
- `PATCH` with an invalid value → `400` with `{"error": "...", "field": "web_ui_base_path", "rule": "..."}`; nothing written.
- Applied without restart; the `PATCH` response reports `applied_immediately: true`.
- Doctor check id: `web_ui_exposure` — `warning` when framing or a prefix (or header trust) is on; `error` for invalid on-disk values. REST diagnostics carry the same entry, so the Web UI's doctor panel shows it.

## Home Assistant add-on example

```json
{ "trusted_proxies": ["172.30.32.2"], "web_ui_trust_forwarded_prefix": true, "web_ui_frame_ancestors": ["'self'"] }
```

## nginx example (prefix stripped)

```nginx
location /mcpproxy/ {
  proxy_pass http://127.0.0.1:8080/;
  proxy_set_header X-Forwarded-Prefix /mcpproxy;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_buffering off;   # /events is SSE
}
```
with either `web_ui_base_path: "/mcpproxy"` (simplest) or header trust plus `trusted_proxies: ["127.0.0.1"]`.
