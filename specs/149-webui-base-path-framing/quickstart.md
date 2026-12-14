# Quickstart: verify Spec 149 locally

```bash
go build -o mcpproxy ./cmd/mcpproxy
./mcpproxy serve --listen 127.0.0.1:18080 --data-dir "$TMPDIR/s149" &
```

## Static base path, stripping proxy

```bash
# config: "web_ui_base_path": "/mcpproxy"
curl -s 127.0.0.1:18080/ui/servers/x | grep -o '<base href="[^"]*">'
# → <base href="/mcpproxy/ui/">
curl -si 127.0.0.1:18080/ui/ | grep -iE '^(content-security-policy|x-frame-options|cache-control)'
# → frame-ancestors 'none'; base-uri 'self' / DENY / no-store
curl -si 127.0.0.1:18080/ | grep -i '^location'          # → /mcpproxy/ui/
curl -s 127.0.0.1:18080/mcpproxy/ui/ | grep -c '<base'    # alias: → 1
```

Then run the Playwright sweep through the test proxy (`e2e/web-ui-sweep`, `BASE_PATH=/mcpproxy PROXY_MODE=strip|keep`).

## Header mode

```bash
# config: "trusted_proxies": ["127.0.0.1"], "web_ui_trust_forwarded_prefix": true
curl -s 127.0.0.1:18080/ui/ -H 'X-Forwarded-Prefix: /api/hassio_ingress/abc' | grep -o '<base href="[^"]*">'
curl -si 127.0.0.1:18080/ui/ -H 'X-Forwarded-Prefix: //evil.example' | head -1   # → 400
```
Repeat from a non-loopback, untrusted address: the header is ignored.

## Framing

```bash
# config: "web_ui_frame_ancestors": ["'self'"]
curl -si 127.0.0.1:18080/ui/ | grep -iE '^(content-security-policy|x-frame-options)'
# → frame-ancestors 'self'; base-uri 'self'   (no X-Frame-Options)
curl -si 127.0.0.1:18080/ui/authorize | grep -i '^content-security-policy'  # → 'none'
curl -si 127.0.0.1:18080/ui/authorize -H 'Sec-Fetch-Dest: iframe' | head -1 # → 403
./mcpproxy doctor | grep -A3 web_ui_exposure
./mcpproxy activity list --type config_change --limit 3
```
