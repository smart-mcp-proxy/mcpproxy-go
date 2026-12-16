# Quickstart: verify Spec 149 locally

```bash
go build -o mcpproxy ./cmd/mcpproxy
mkdir -p "$TMPDIR/s149"; export MCPPROXY_API_KEY=local-test-key
echo '{"mcpServers":[]}' > "$TMPDIR/s149/mcp_config.json"   # never your real config; edit this file below
./mcpproxy serve --config "$TMPDIR/s149/mcp_config.json" --listen 127.0.0.1:18080 --data-dir "$TMPDIR/s149" &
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

## Ingress listener (header prefix)

```bash
# config: remove "web_ui_base_path" from the previous section (a static base wins over the header), then add
# "web_ui_ingress": {"listen": "127.0.0.1:18099", "allowed_peers": ["127.0.0.1"]}   (remote mode off: loopback allowed)
# restart the core after adding it
curl -s 127.0.0.1:18099/ui/ -H 'X-Forwarded-Prefix: /api/hassio_ingress/abc' | grep -o '<base href="[^"]*">'
# → <base href="/api/hassio_ingress/abc/ui/">
curl -si 127.0.0.1:18099/ui/ -H 'X-Forwarded-Prefix: //evil.example' | head -1   # → 400
curl -si 127.0.0.1:18099/mcp | head -1                                            # → 404
curl -si 127.0.0.1:18099/api/v1/servers | head -1                                 # → 401 (key still required)
curl -s 127.0.0.1:18080/ui/ -H 'X-Forwarded-Prefix: /x' | grep -o '<base href="[^"]*">'  # main listener → <base href="/ui/">
```
Turn remote mode on: the loopback ingress listener stops accepting (connections closed) and doctor reports an error. With a non-loopback `listen`, a connection from an unlisted address is closed before any response.

## UI session (personal edition, with the ingress listener above)

```bash
KEY=$MCPPROXY_API_KEY
P='X-Forwarded-Prefix: /api/hassio_ingress/abc'; O='Origin: http://ha.test:8123'; U=127.0.0.1:18099/api/v1
curl -si -X POST $U/ui-session -H "$P" -H "$O" -H "X-API-Key: $KEY" -c jar | grep -i '^set-cookie'
# → mcpproxy_ui_session=…; Path=/api/hassio_ingress/abc/; Max-Age=2592000; HttpOnly; SameSite=Strict
C="Cookie: mcpproxy_ui_session=$(awk '/mcpproxy_ui_session/{print $NF}' jar)"
curl -si $U/servers -H "$P" -H "$C" | head -1                                # → 200
curl -s $U/info -H "$P" -H "$C" | grep -c apikey                             # → 0
curl -si -X DELETE $U/ui-session -H "$P" -H "$C" | head -1                   # → 403 (no Origin, no X-MCPProxy-UI)
curl -si -X DELETE $U/ui-session -H "$P" -H "$C" -H "$O" -H 'X-MCPProxy-UI: 1' | head -1  # → 204
curl -si $U/servers -H "$P" -H "$C" | head -1                                # → 401
```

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
