# Data model: Spec 149

No storage changes. Three new top-level config fields (both editions). Two are read per request from the live config; `web_ui_ingress` is read at startup.

| Field (JSON) | Go (`config.Config`) | Type | Default | Hot reload | Env override |
|---|---|---|---|---|---|
| `web_ui_base_path` | `WebUIBasePath` | string | `""` (off) | yes | `MCPPROXY_WEB_UI_BASE_PATH` |
| `web_ui_ingress` | `WebUIIngress` (`*WebUIIngressConfig`) | object | absent (off) | no — restart-gated (`requires_restart`) | `MCPPROXY_WEB_UI_INGRESS_LISTEN`, `MCPPROXY_WEB_UI_INGRESS_SOCKET`, `MCPPROXY_WEB_UI_INGRESS_ALLOWED_PEERS` (comma-separated), `MCPPROXY_WEB_UI_INGRESS_SOCKET_GROUP` |
| `web_ui_frame_ancestors` | `WebUIFrameAncestors` | []string | empty (deny) | yes | `MCPPROXY_WEB_UI_FRAME_ANCESTORS` (comma-separated) |

## Validation

`web_ui_base_path` / prefix header value (one function, `webprefix.Validate`, used by both paths):
- config: empty → off. Header: absent → no prefix.
- `^/[A-Za-z0-9._~-]+(/[A-Za-z0-9._~-]+)*$`, ≤ 256 bytes, ≤ 16 segments, no segment equal to `.` or `..`.
- Static `web_ui_base_path` only: must not overlap a registered route or UI deep-link prefix (spec FR-003a). Header values are not subject to this.
- A present header that is empty or `/` is invalid (400).
- Anything else is an error naming the rule; never trimmed or cleaned.

`web_ui_ingress` (one function, `webprefix.ValidateIngress`, used at write time, startup and by doctor; spec FR-030, FR-035):

| Sub-field (JSON) | Type | Rule |
|---|---|---|
| `listen` | string | `<IP literal>:<port>`; not a hostname; not `0.0.0.0`, `::` or an empty host; port ≠ main listener's; loopback host refused while remote mode is on or not reset |
| `allowed_peers` | []string | required and non-empty with `listen`, forbidden with `socket`; each an IP literal or a `/32` / `/128` CIDR; not `*`, `0.0.0.0`, `::`; ≤ 8, no duplicates; IPv4-mapped IPv6 normalised to IPv4; loopback entry refused while remote mode is on or not reset |
| `socket` | string | absolute path; not the tray socket path; parent directory not writable by other users; created `0600`; not on Windows |
| `socket_group` | string | optional with `socket` only; existing group; socket becomes `0660` with that group; peer GID checked |

Exactly one of `listen` / `socket`. A missing object means off; `{}` is invalid.

`web_ui_frame_ancestors` entries:
- exactly `'self'`, or an origin `https://<host>[:<port>]` that round-trips through URL parsing unchanged: lower-case host (DNS name or IP literal), port 1–65535 if present, empty path, no query, fragment, userinfo or `*`.
- ≤ 8 entries, no duplicates.

## Validation tiers (per the config-field rules: a bad value must not brick boot)

- Write time (`ValidateDetailed`, REST `PATCH /api/v1/config`, CLI config writes): any invalid value refused with 400 / exit 4 and the rule broken.
- Load time (`Validate` / boot): a well-typed but invalid value is NOT fatal (a wrong JSON type is a malformed file and follows the loader's existing behaviour). Effective state: invalid `web_ui_base_path` → UI and alias answer 503 (fail closed, FR-004); invalid `web_ui_frame_ancestors` → treated as empty (deny); invalid `web_ui_ingress` → the ingress listener does not open (FR-035). All reported by doctor as errors.
- Per connection (ingress listener only): unlisted peer, wrong socket credentials, or a loopback match while remote mode is on → connection closed before HTTP, counted.

## Effective state (derived per request, not stored)

| Listener | Input | Effective prefix |
|---|---|---|
| any | `web_ui_base_path` valid, non-empty | that value (alias active); header ignored |
| main (TCP, tray socket, pipe) | base path empty | none (`/ui/`); `X-Forwarded-Prefix` never read |
| ingress | base path empty, `X-Forwarded-Prefix` present and valid | header value (URL generation only) |
| ingress | base path empty, header invalid / empty / `/` / repeated / comma list | request refused 400 |
| ingress | base path empty, header absent | none (`/ui/`) |

The effective prefix is attached to the request context by one middleware (`webprefix.FromContext`) so every consumer — index rewrite, redirects, server-edition cookie path, swagger — reads the same value.

## UI session (personal edition, in memory only)

| Field | Meaning |
|---|---|
| token hash | SHA-256 of the 256-bit cookie value; the value itself is not kept |
| prefix | effective prefix at sign-in; gives the cookie `Path` |
| origin | `Origin` of the sign-in request |
| key fingerprint | hash of the API key at sign-in; a different current key ends the session |
| created, last used | 30 days absolute, 7 days idle |

At most 32; the least recently used is evicted. Nothing is written to `config.db`; a restart ends all sessions.

## Activity

`config_change` rows (existing type, `internal/runtime/activity_service.go`) with `metadata.changed_fields` including the field name and `previous_values` / `new_values` holding the old and new values; actor from context (`ContextWithActor`). No new activity type.
