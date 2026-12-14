# Data model: Spec 149

No storage changes. Three new top-level config fields (both editions), read per request from the live config.

| Field (JSON) | Go (`config.Config`) | Type | Default | Hot reload | Env override |
|---|---|---|---|---|---|
| `web_ui_base_path` | `WebUIBasePath` | string | `""` (off) | yes | `MCPPROXY_WEB_UI_BASE_PATH` |
| `web_ui_trust_forwarded_prefix` | `WebUITrustForwardedPrefix` | bool | `false` | yes | `MCPPROXY_WEB_UI_TRUST_FORWARDED_PREFIX` |
| `web_ui_frame_ancestors` | `WebUIFrameAncestors` | []string | empty (deny) | yes | `MCPPROXY_WEB_UI_FRAME_ANCESTORS` (comma-separated) |

## Validation

`web_ui_base_path` / prefix header value (one function, `webprefix.Validate`, used by both paths):
- config: empty → off. Header: absent → no prefix.
- `^/[A-Za-z0-9._~-]+(/[A-Za-z0-9._~-]+)*$`, ≤ 256 bytes, ≤ 16 segments, no segment equal to `.` or `..`.
- Static `web_ui_base_path` only: must not overlap a registered route or UI deep-link prefix (spec FR-003a). Header values are not subject to this.
- A present header that is empty or `/` is invalid (400).
- Anything else is an error naming the rule; never trimmed or cleaned.

`web_ui_frame_ancestors` entries:
- exactly `'self'`, or an origin `https://<host>[:<port>]` that round-trips through URL parsing unchanged: lower-case host (DNS name or IP literal), port 1–65535 if present, empty path, no query, fragment, userinfo or `*`.
- ≤ 8 entries, no duplicates.

## Validation tiers (per the config-field rules: a bad value must not brick boot)

- Write time (`ValidateDetailed`, REST `PATCH /api/v1/config`, CLI config writes): any invalid value refused with 400 / exit 4 and the rule broken.
- Load time (`Validate` / boot): a well-typed but invalid value is NOT fatal (a wrong JSON type is a malformed file and follows the loader's existing behaviour). Effective state: invalid `web_ui_base_path` → UI and alias answer 503 (fail closed, FR-004); invalid `web_ui_frame_ancestors` → treated as empty (deny). Both reported by doctor as errors.

## Effective state (derived per request, not stored)

| Input | Effective prefix |
|---|---|
| `web_ui_base_path` valid, non-empty | that value (alias active); headers ignored |
| base path empty, flag on, peer trusted, header present and valid | header value (URL generation only) |
| base path empty, flag on, peer trusted, header invalid / repeated / conflicting | request refused 400 |
| otherwise | none (`/ui/`) |

The effective prefix is attached to the request context by one middleware (`webprefix.FromContext`) so every consumer — index rewrite, redirects, server-edition cookie path, swagger — reads the same value.

## Activity

`config_change` rows (existing type, `internal/runtime/activity_service.go`) with `metadata.changed_fields` including the field name and `previous_values` / `new_values` holding the old and new values; actor from context (`ContextWithActor`). No new activity type.
