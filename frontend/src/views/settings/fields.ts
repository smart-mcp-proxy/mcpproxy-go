// Spec 060 — declarative settings field catalogue.
// Drives the form-based Settings page. Each entry maps a dot-path into the
// mcpproxy config to a labelled control. Keeping this declarative makes the
// page auditable ("every non-deprecated option reachable") and gives every
// control a systematic data-test id.
import type { InjectionKey, Ref } from 'vue'

export type ControlType =
  | 'toggle'
  | 'select'
  | 'number'
  | 'text'
  | 'textarea'
  | 'secret'
  | 'duration'
  | 'multiselect'

export interface SelectOption {
  value: string
  label: string
}

export interface DangerSpec {
  // Confirm before applying. For toggles/selects, only when the new value
  // equals confirmValue (omit to always confirm on change).
  message: string
  confirmValue?: unknown
  // 'danger' (default) = security-risky change, shown red + "sensitive" badge.
  // 'info' = a gentle "are you sure?" (e.g. opting out of telemetry) — neutral
  // styling, no sensitive badge.
  tone?: 'danger' | 'info'
}

// Extra validation applied to text/secret fields (beyond number/duration,
// which are validated from the control type). Centralised in validateField.
export type ValueKind = 'hostport' | 'bytesize' | 'cpu' | 'hostname' | 'url' | 'secretkey'

// A `[]string` config key edited through a textarea. The form shows a joined
// string ('comma' = "a, b", 'lines' = one entry per line) and the PATCH
// partial carries the split, trimmed array — see listToText / textToList.
// Without this the textarea would PATCH a plain string into a []string key.
export type ListKind = 'comma' | 'lines'

export interface DefaultContext {
  // 'server' for the server-edition build; anything else (including unknown,
  // while /status is still loading) reads as the personal edition.
  edition?: string
}

export interface SettingField {
  key: string // dot-path, e.g. "docker_isolation.enabled"
  label: string
  help?: string
  // Optional subheading rendered above this row, so related controls form a
  // named group inside a section without a second Save button (e.g. "Idle
  // sleep" between Tool call timeout and Log verbosity on the General tab).
  heading?: string
  control: ControlType
  options?: SelectOption[]
  min?: number
  max?: number
  step?: number
  restart?: boolean // requires server restart to take effect
  danger?: DangerSpec
  placeholder?: string
  docs?: string // doc page path on docs.mcpproxy.app, e.g. "/features/docker-isolation"
  valueKind?: ValueKind // extra format validation for text/secret fields
  optional?: boolean // when true, an empty value is valid (skips kind validation)
  // For a nullable (*Duration) key: an empty box means "clear the override",
  // sent as JSON null so the backend keeps its default instead of trying to
  // parse "" as a Go duration.
  clearWhenBlank?: boolean
  resetDefault?: string // when set, render an inline "Reset to default" button that emits this value
  // Value an absent/blank key actually resolves to on the Go side. Only needed
  // for `omitempty` fields whose zero value is meaningful (the serialization
  // modes: "" means "full") and for nullable (*bool) keys whose nil resolves to
  // true (quarantine_enabled, telemetry.enabled, ...). See normalizeFieldDefaults
  // below for why. The shared fixture internal/config/testdata/
  // settings_nullable_defaults.json pins the boolean ones to the Go resolvers.
  defaultValue?: string | boolean
  // Default that depends on the rest of the config or on the edition (the
  // audit_log.* keys: an absent block resolves per edition, an explicit block
  // resolves differently). Receives an UNTOUCHED snapshot of the config, so
  // materialising one default never changes the answer for another.
  defaultFor?: (cfg: any, ctx: DefaultContext) => unknown
  // Set for a textarea that edits a []string key (see ListKind).
  listKind?: ListKind
  // Short label shown beside the field name (e.g. "Experimental").
  badge?: string
}

export interface SettingsAccordion {
  id: string
  title: string
  description?: string
  fields: SettingField[]
  docs?: string // doc page path on docs.mcpproxy.app
}

// The label of the per-section save button. The Settings header copy
// interpolates the same constant, so the instruction and the button cannot drift.
export const SAVE_CHANGES_LABEL = 'Save changes'

// Provided by Settings.vue: the dotted keys the config file sets.
export const CONFIG_FILE_KEYS: InjectionKey<Ref<Set<string>>> = Symbol('configFileKeys')

// Base URL for the hosted documentation; field/accordion `docs` are paths under it.
export const DOCS_BASE = 'https://docs.mcpproxy.app'

export function docsUrl(path?: string): string | undefined {
  if (!path) return undefined
  return path.startsWith('http') ? path : DOCS_BASE + path
}

// Matches Go time.Duration syntax: one or more <number><unit> segments,
// e.g. "2m", "90s", "1h30m", "500ms". Used to validate duration fields.
const DURATION_RE = /^(0|(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+)$/

// validateDurationInput is shared by the declarative Settings fields and the
// per-server idle-sleep editor. An empty optional value means "inherit"; a
// literal `0` is a valid Go duration (never) alongside `0s`, `2m`, `1h30m`, …
export function validateDurationInput(value: unknown, optional = true): string | null {
  const s = String(value ?? '').trim()
  if (s === '') return optional ? null : 'Enter a duration, e.g. 2m'
  if (!DURATION_RE.test(s)) return 'Use a duration like 2m, 90s, 1h30m, or 0'
  return null
}

// validateHostPort checks a Go-style listen address: "[host]:port" where the
// host part may be empty (all interfaces), an IPv4/hostname, or a bracketed
// IPv6 literal. Port must be 1–65535.
function validateHostPort(s: string): string | null {
  let host: string
  let portStr: string
  if (s.startsWith('[')) {
    const close = s.indexOf(']')
    if (close === -1) return 'Unclosed “[” in IPv6 address'
    host = s.slice(1, close)
    const rest = s.slice(close + 1)
    if (!rest.startsWith(':')) return 'Expected [ipv6]:port, e.g. [::1]:8080'
    portStr = rest.slice(1)
  } else {
    const i = s.lastIndexOf(':')
    if (i === -1) return 'Must include a port, e.g. 127.0.0.1:8080'
    host = s.slice(0, i)
    portStr = s.slice(i + 1)
  }
  if (!/^\d+$/.test(portStr)) return 'Port must be a number, e.g. 8080'
  const port = Number(portStr)
  if (port < 1 || port > 65535) return 'Port must be between 1 and 65535'
  if (host && !/^[A-Za-z0-9.\-:]+$/.test(host)) return 'Invalid host in address'
  return null
}

// validateField returns a human-readable error string for an invalid value,
// or null when the value is acceptable. Shared by the field control (to show
// the error) and the section (to block Save).
export function validateField(field: SettingField, value: unknown): string | null {
  if (field.control === 'number') {
    if (value === '' || value == null) return 'Enter a number'
    const n = Number(value)
    if (Number.isNaN(n)) return 'Must be a number'
    if (field.min != null && n < field.min) return `Must be ≥ ${field.min}`
    if (field.max != null && n > field.max) return `Must be ≤ ${field.max}`
  }
  if (field.control === 'duration') return validateDurationInput(value, field.optional === true)
  if (field.valueKind && (field.control === 'text' || field.control === 'secret')) {
    const s = String(value ?? '').trim()
    if (s === '') return field.optional ? null : 'This field is required'
    switch (field.valueKind) {
      case 'hostport':
        return validateHostPort(s)
      case 'bytesize':
        // Docker-style size: 512m, 1g, 256k, 1073741824 (bytes), optional unit
        return /^\d+(\.\d+)?\s*([bkmgtBKMGT]i?b?)?$/.test(s) ? null : 'Use a size like 512m, 1g, or 256k'
      case 'cpu':
        return /^\d+(\.\d+)?$/.test(s) && Number(s) > 0 ? null : 'Use a positive number of CPUs, e.g. 1.0 or 0.5'
      case 'hostname':
        return /^[A-Za-z0-9.\-]+(:\d+)?(\/[^\s]*)?$/.test(s) ? null : 'Use a registry host like docker.io or ghcr.io'
      case 'url':
        return /^https?:\/\/[^\s]+$/.test(s) ? null : 'Use a URL starting with http:// or https://'
      case 'secretkey':
        // A non-empty key must be reasonably strong. Empty is handled above
        // (api_key uses optional:true → blank keeps the current key).
        return s.length >= 16 ? null : 'API key must be at least 16 characters'
    }
  }
  return null
}

// ---- Section 1: Security & Access (prioritised, security-first) ----
export const SECURITY_FIELDS: SettingField[] = [
  {
    key: 'api_key',
    label: 'API key',
    help: 'Secret that authenticates clients to the REST API and Web UI (sent as the "X-API-Key" header or "?apikey=" in the URL). Leave blank to keep the current key; ↻ generates a new one. Changing it requires a restart and re-connecting clients.',
    control: 'secret',
    valueKind: 'secretkey',
    optional: true,
    restart: true,
    placeholder: '•••••••• (unchanged — type to replace)',
  },
  {
    key: 'require_mcp_auth',
    label: 'Require API key for MCP clients',
    help: 'When on, AI clients connecting to the /mcp endpoint must send the API key above (as an "Authorization: Bearer <key>" header). Use “Connect a client” to configure this automatically. When off, any local client can connect without a key.',
    control: 'toggle',
  },
  {
    key: 'mcp_oauth_enabled',
    badge: 'Experimental',
    label: 'Browser login for MCP clients',
    help: 'Lets an MCP client that supports it sign in through your browser: you approve each request on a consent page in this UI, and the approval can be revoked later. Off by default; turning it on or off needs no restart, and existing logins stay listed either way.',
    control: 'toggle',
  },
  {
    key: 'quarantine_enabled',
    defaultValue: true, // *bool, nil = on (Config.IsQuarantineEnabled)
    docs: '/features/security-quarantine',
    label: 'Quarantine new servers & changed tools',
    help: 'Holds newly added servers and tools whose description/schema changed for your approval before agents can call them — protects against Tool Poisoning Attacks. Recommended ON.',
    control: 'toggle',
    danger: {
      confirmValue: false,
      message:
        'Disabling quarantine removes Tool Poisoning Attack protection — new servers and changed tools will run without your approval. Continue?',
    },
  },
  {
    // Spec 088 US4 / FR-018 — the deep-scan layer used to be reachable only by
    // hand-editing this key. It is hot-reloadable (the `security` block is
    // deep-compared in DetectConfigChanges), so no restart flag.
    key: 'security.deep_scan.enabled',
    docs: '/features/security-scanner-plugins',
    label: 'Deep scan (Docker scanners)',
    help: 'The deterministic offline baseline scan is always on and needs no setup. Turning this on adds the opt-in Docker-based deep scanners (source-level analysis of the server’s published package) on top of it. Requires Docker; a deep-scan failure is informational and never changes the baseline verdict.',
    control: 'toggle',
  },
  {
    key: 'docker_isolation.enabled',
    docs: '/features/docker-isolation',
    label: 'Run stdio servers in Docker',
    help: 'Runs command-based (stdio) MCP servers inside isolated Docker containers instead of directly on your machine. Requires Docker to be installed and running.',
    control: 'toggle',
  },
  {
    key: 'enable_code_execution',
    docs: '/features/code-execution',
    label: 'Enable code execution tool',
    help: 'Adds a sandboxed JavaScript tool agents can use to orchestrate several tool calls in one request. On by default; the sandbox respects quarantine and server restrictions.',
    control: 'toggle',
  },
  {
    key: 'read_only_mode',
    label: 'Read-only mode',
    help: 'Blocks every write and destructive tool call across all servers — agents can only read. Useful for safe exploration.',
    control: 'toggle',
  },
  {
    key: 'sensitive_data_detection.enabled',
    docs: '/features/sensitive-data-detection',
    label: 'Scan for secrets in tool traffic',
    help: 'Inspects tool arguments and responses for credentials (API keys, tokens, private keys, …) and flags them in the Activity log.',
    control: 'toggle',
  },
  {
    key: 'reveal_secret_headers',
    label: 'Show secret headers (debug)',
    help: 'Normally mcpproxy redacts Authorization / API-Key header values in responses and logs. Turning this on shows them in clear text to an authenticated ADMIN only — agent tokens stay masked, and the /events stream and upstream_stats are always masked. Debugging only.',
    control: 'toggle',
    danger: {
      confirmValue: true,
      message:
        'Revealing secret headers will expose credentials in tool responses, logs and the Activity view. Only enable temporarily for debugging. Continue?',
    },
  },
  {
    key: 'listen',
    label: 'Listen address',
    help: 'Where the server accepts connections. Keep 127.0.0.1:8080 for local-only use. To reach mcpproxy from other machines use 0.0.0.0:8080 — turn on “Require API key for MCP clients” first. Takes effect after restart.',
    control: 'text',
    valueKind: 'hostport',
    restart: true,
    placeholder: '127.0.0.1:8080',
    danger: {
      message:
        'Binding to a non-loopback address (e.g. 0.0.0.0) exposes mcpproxy to your network. Make sure “Require API key for MCP clients” is enabled. Continue?',
    },
  },
  {
    // Spec 107 FR-027 (edition-neutral, hot-reloaded): X-Forwarded-For /
    // X-Forwarded-Proto / X-Forwarded-Host / X-Real-IP are honoured only when
    // the direct peer is in this list. Empty = trust nobody.
    key: 'trusted_proxies',
    label: 'Trusted reverse proxies',
    help: 'One CIDR or IP address per line (e.g. 10.0.0.0/8). Forwarded headers (X-Forwarded-For, X-Forwarded-Proto, X-Forwarded-Host, X-Real-IP) are honoured only from these peers; leave empty when mcpproxy is not behind a proxy. Applies without a restart.',
    control: 'textarea',
    listKind: 'lines',
    optional: true,
    placeholder: '10.0.0.0/8',
  },
]

// ---- Idle sleep (General tab subheading) ----
// Blank = inherit the current server default. `0` / `0s` explicitly disables
// a sleep timer. Valid non-zero range is 1m–24h; wake_timeout is the exception:
// it uses the 60s default when blank or 0 and accepts 1s–5m.
export const IDLE_SLEEP_FIELDS: SettingField[] = [
  {
    key: 'idle_sleep_timeout',
    heading: 'Idle sleep',
    label: 'Idle timeout',
    control: 'duration',
    optional: true,
    clearWhenBlank: true,
    placeholder: '15m',
    help: 'Stop an idle server after this long; its tools stay listed and the next call wakes it. Leave blank to inherit the current default. 0 or 0s = never sleep. A timeout set on a server overrides this value and forces fixed mode.',
  },
  {
    key: 'wake_timeout',
    label: 'Wake timeout',
    control: 'duration',
    optional: true,
    clearWhenBlank: true,
    placeholder: '60s',
    help: 'Default 60s (1s–5m). The first call waits this long while a sleeping server starts, then fails with a wake-specific error. Leave blank or enter 0 to use the default.',
  },
  {
    key: 'max_lifetime',
    label: 'Maximum lifetime',
    control: 'duration',
    optional: true,
    clearWhenBlank: true,
    placeholder: '0 (never)',
    help: 'Recycle a server after this much uptime even if it is never idle. Independent of the idle timer, and OFF by default. Leave blank to inherit the current default; 0 or 0s = never recycle.',
  },
  {
    key: 'idle_sleep_mode',
    label: 'Timing mode',
    control: 'select',
    help: 'Fixed uses the configured timeout. Adaptive derives a bounded timeout from short deterministic activity counters (no machine learning), clamped to the bounds below. An explicit per-server timeout always uses fixed behaviour.',
    options: [
      { value: '', label: 'Use current default' },
      { value: 'fixed', label: 'Fixed — configured timeout' },
      { value: 'adaptive', label: 'Adaptive — bounded counters (no ML)' },
    ],
  },
  {
    key: 'idle_sleep_min',
    label: 'Adaptive minimum',
    control: 'duration',
    optional: true,
    clearWhenBlank: true,
    placeholder: '15m',
    help: 'Lower clamp for adaptive timing. Leave blank to use the current default (15m).',
  },
  {
    key: 'idle_sleep_max',
    label: 'Adaptive maximum',
    control: 'duration',
    optional: true,
    clearWhenBlank: true,
    placeholder: '2h',
    help: 'Upper clamp for adaptive timing. Leave blank to use the current default (2h).',
  },
]

// ---- Section 2: General ----
export const GENERAL_FIELDS: SettingField[] = [
  {
    key: 'routing_mode',
    docs: '/features/routing-modes',
    label: 'How agents find tools',
    help: 'Retrieve = agents search for tools first (best when you have many servers); Direct = every tool is listed to the agent; Code execution = agents call tools from JavaScript.',
    control: 'select',
    options: [
      { value: 'retrieve_tools', label: 'Retrieve — search tools first (recommended)' },
      { value: 'direct', label: 'Direct — list all tools' },
      { value: 'code_execution', label: 'Code execution' },
    ],
    // /mcp binds its routing mode once at startup and http.ServeMux cannot
    // re-register, so this genuinely needs a restart. Without the flag the
    // operator got a green "Configuration applied" toast while /mcp kept
    // serving the old surface.
    restart: true,
  },
  // Spec 085 / Spec 102 — the two SERIALIZATION axes. Neither is a routing
  // mode: `routing_mode` picks the tool SURFACE, these two pick how each entry
  // on that surface is rendered. Both hot-reload (the Go change detector sets
  // requires_restart for neither), so no restart badge. Until this landed they
  // were reachable only via the config file, an env var, a serve flag or the
  // REST API — a tray-only user could not set them at all.
  {
    key: 'tool_response_mode',
    docs: '/features/search-discovery#tool-response-mode',
    label: 'Detail in tool-search results',
    help: 'Applies to Retrieve mode. Full = every result carries its complete input schema. Compact = a one-line signature plus a first-sentence description, and the agent fetches a full schema on demand with describe_tool. Saves tokens; never changes which tools are found.',
    control: 'select',
    defaultValue: 'full',
    options: [
      { value: 'full', label: 'Full — complete schemas (default)' },
      { value: 'compact', label: 'Compact — signatures, schema on demand' },
    ],
  },
  {
    key: 'direct_tool_response_mode',
    docs: '/features/schema-deferred-direct-mode',
    label: 'Detail in Direct-mode listings',
    help: 'Applies to Direct mode, and to /mcp/all in any mode. Full = every tool is listed with its complete input schema. Deferred = name, description and a compact signature only, with schemas fetched on demand via describe_tool; a call whose arguments do not fit is rejected before it reaches the server, with the schema attached so the agent can correct itself.',
    control: 'select',
    defaultValue: 'full',
    options: [
      { value: 'full', label: 'Full — complete schemas (default)' },
      { value: 'deferred', label: 'Deferred — signatures, schema on demand' },
    ],
  },
  { key: 'tools_limit', label: 'Search results limit', help: 'How many tools a single tool-search returns to the agent.', control: 'number', min: 1, max: 1000 },
  { key: 'tool_response_limit', label: 'Max tool response size (characters)', help: 'Responses larger than this are truncated and cached so the agent can page through them. 0 = never truncate.', control: 'number', min: 0 },
  { key: 'call_tool_timeout', label: 'Tool call timeout', help: 'How long to wait for a single tool call before giving up. e.g. 2m, 90s, 30s.', control: 'duration', placeholder: '2m' },
  // Idle sleep: operational timers, grouped under their own subheading between
  // the existing timeout and logging controls. Blank = inherit the current
  // server default (no stale default is hardcoded here); `0` disables a timer.
  ...IDLE_SLEEP_FIELDS,
  {
    key: 'logging.level',
    label: 'Log verbosity',
    help: 'How much detail mcpproxy writes to its logs. Use debug/trace when troubleshooting.',
    control: 'select',
    options: ['trace', 'debug', 'info', 'warn', 'error'].map((v) => ({ value: v, label: v })),
  },
  {
    key: 'telemetry.enabled',
    defaultValue: true, // *bool, nil = on (Config.IsTelemetryEnabled)
    docs: '/features/telemetry',
    label: 'Anonymous usage telemetry',
    help: 'Sends anonymous usage counts (never tool arguments, content, or identities). Opt-out at any time. Disabling sends a single anonymous opt-out signal, then stops all telemetry.',
    control: 'toggle',
    danger: {
      confirmValue: false,
      tone: 'info',
      message:
        'Anonymous telemetry is how we see which features matter and catch problems — it never includes your tool arguments, content, or any identifying info. Turning it off removes that signal, and sends a single anonymous opt-out signal before all telemetry stops. Turn it off anyway?',
    },
  },
  { key: 'enable_prompts', label: 'Expose MCP prompts to clients', help: 'Advertises mcpproxy’s built-in guided prompts to connected AI clients: “setup-new-mcp-server” (add a server) and “troubleshoot-mcp-server” (diagnose connection issues).', control: 'toggle' },
  {
    key: 'enable_skills',
    docs: '/features/skills',
    label: 'Skills over MCP',
    help: 'Reads the skills that upstream servers publish and offers the approved ones to AI clients (retrieve_skills, load_skill, read_skill_file). Whether a new or changed skill waits for your review depends on the server’s trust mode and the quarantine setting; held skills are listed on the server’s Skills tab. Turn it off to stop reading skills and withdraw the skill tools; a server can opt out on its own with expose_skills: false.',
    control: 'toggle',
  },
]

// ---- Server edition (multi-user) section ----
// User-facing wording is "Server Edition" (MCP-1087). The backend rename of the
// top-level config key (`teams` -> `server_edition`, MCP-1086) has landed, so
// these dot-paths write/read the canonical `server_edition.*` key. Legacy
// `teams`-keyed configs still populate the form: the backend loader normalizes
// `teams` -> `server_edition` on load, and Settings.vue aliases it defensively
// so old configs hydrate the form while edits always save under `server_edition`.
export const SERVER_EDITION_TAB_LABEL = 'Server Edition'
export const SERVER_EDITION_SECTION_TITLE = 'Server Edition'
//
// Spec 107 PR-B (T054): this row set is asserted EXACTLY by
// `tests/unit/settings-server-edition-wording.spec.ts`. The `Settings`
// disposition paragraph of `specs/107-server-edition-sso-hardening/contracts/
// config-keys.md` is the authority. Every row is restart-pinned (bound at
// login-handler construction). Deliberately absent, Raw-JSON-only:
// `access.*` (no map control), `oauth.allow_insecure_issuer` (a loopback-only
// development toggle that must not look like a normal setting), and the
// retained keys with no row today (`admin_emails`, `session_ttl`,
// `bearer_token_ttl`, `oauth.client_id`, `oauth.tenant_id`,
// `oauth.allowed_domains` — SC-007, no UI widening). NEVER a row:
// `oauth.client_secret` and `credential_encryption_key` (secrets; `${env:}` /
// `MCPPROXY_CRED_KEY`) and `store_idp_tokens` (deprecated no-op).
export const SERVER_EDITION_FIELDS: SettingField[] = [
  { key: 'server_edition.enabled', label: 'Enable multi-user mode', control: 'toggle', restart: true },
  {
    key: 'server_edition.oauth.provider',
    label: 'OAuth provider',
    help: 'Identity provider family. Choose "oidc" for any OpenID Connect provider (Keycloak, Okta, Entra, Authentik, …) and set the issuer URL below. Client id and secret are set in the config file (use ${env:…} for the secret).',
    control: 'select',
    options: ['', 'google', 'github', 'microsoft', 'oidc'].map((v) => ({ value: v, label: v || '(none)' })),
    restart: true,
  },
  {
    key: 'server_edition.oauth.display_name',
    label: 'Login button label',
    help: 'Shown on the sign-in page as "Sign in with …". Defaults to the provider family name. Up to 64 characters.',
    control: 'text',
    optional: true,
    placeholder: 'Acme SSO',
    restart: true,
  },
  {
    key: 'server_edition.oauth.issuer_url',
    label: 'OIDC issuer URL',
    help: 'Required when the provider is "oidc". Must be https (plain http is accepted only for a loopback host with allow_insecure_issuer set in the config file). Discovery runs at <issuer>/.well-known/openid-configuration and the discovered issuer must match byte-for-byte.',
    control: 'text',
    valueKind: 'url',
    optional: true,
    placeholder: 'https://login.example.com/realms/acme',
    restart: true,
  },
  {
    key: 'server_edition.oauth.scopes',
    label: 'OIDC scopes',
    help: 'Comma-separated scopes requested at login. "openid" is always added. Default: openid, profile, email.',
    control: 'textarea',
    listKind: 'comma',
    optional: true,
    placeholder: 'openid, profile, email',
    restart: true,
  },
  {
    key: 'server_edition.oauth.groups_claim',
    label: 'Groups claim',
    help: 'Name of the ID-token / userinfo claim that carries the user’s groups (used by the access map). Default: groups.',
    control: 'text',
    optional: true,
    placeholder: 'groups',
    restart: true,
  },
  {
    key: 'server_edition.oauth.email_verified_policy',
    label: 'Email verification policy',
    help: 'refuse_false = reject a login whose ID token says email_verified: false (default); require_true = also reject when the claim is missing; ignore = never check.',
    control: 'select',
    options: [
      { value: 'refuse_false', label: 'refuse_false — reject unverified (default)' },
      { value: 'require_true', label: 'require_true — require the claim to be true' },
      { value: 'ignore', label: 'ignore — never check' },
    ],
    restart: true,
  },
  {
    key: 'server_edition.public_url',
    label: 'Public URL',
    help: 'The absolute origin users reach mcpproxy at behind a reverse proxy (scheme://host[:port], no path). Used to build the OAuth callback and to decide whether the session cookie is Secure. MCPPROXY_PUBLIC_URL overrides it.',
    control: 'text',
    valueKind: 'url',
    optional: true,
    placeholder: 'https://mcp.example.com',
    restart: true,
  },
  {
    key: 'server_edition.session_cookie_secure',
    label: 'Session cookie Secure attribute',
    help: 'auto = Secure when the public URL is https or TLS is on (default). "false" cannot be combined with an https public URL or TLS.',
    control: 'select',
    defaultValue: 'auto',
    options: [
      { value: 'auto', label: 'auto — follow the public URL / TLS (default)' },
      { value: 'true', label: 'true — always Secure' },
      { value: 'false', label: 'false — never Secure (plain-http development only)' },
    ],
    restart: true,
  },
]

// isBlankInstructions returns true when a saved instructions value is empty /
// whitespace-only / null / undefined — i.e. eligible for prefill from the built-in default.
export function isBlankInstructions(v: string | null | undefined): boolean {
  return !v || v.trim() === ''
}

// Spec 107 PR-D (T110): `audit_log.*` rows from `contracts/config-keys.md`.
// `audit_log` is `RequiresRestart=true` ("audit_log is bound at sink
// construction" — DetectConfigChanges), so every row carries the restart
// badge. There is no secret key under `audit_log`, so no row uses the
// `secret` control.
// An absent audit_log block resolves per edition (EffectiveAuditLog): the server
// edition runs enabled with a stdout sink, the personal edition leaves audit
// logging off. Once the block exists, `enabled` defaults on and `stdout` off
// (an explicit block never defaults to stdout; it needs a path).
function auditLogEnabledDefault(cfg: any, ctx: DefaultContext): boolean {
  return cfg?.audit_log == null ? ctx.edition === 'server' : true
}
function auditLogStdoutDefault(cfg: any, ctx: DefaultContext): boolean {
  return cfg?.audit_log == null ? ctx.edition === 'server' : false
}

export const AUDIT_LOG_FIELDS: SettingField[] = [
  { key: 'audit_log.enabled', label: 'Enable audit logging', help: 'Writes one JSONL line per authorization decision and tool call. On by default under the server edition; the personal edition defaults to off.', control: 'toggle', restart: true, defaultFor: auditLogEnabledDefault },
  { key: 'audit_log.stdout', label: 'Write to stdout', help: 'Server edition default when no path is set — not used under the native stdio transport (stdout carries JSON-RPC there); set a path instead.', control: 'toggle', restart: true, defaultFor: auditLogStdoutDefault },
  { key: 'audit_log.path', label: 'File path', help: 'Where to write the rotating audit log file. Leave blank to use stdout instead.', control: 'text', optional: true, placeholder: '/var/log/mcpproxy/audit.jsonl', restart: true },
  { key: 'audit_log.max_size_mb', label: 'Rotate after (MB)', control: 'number', min: 1, restart: true },
  { key: 'audit_log.max_backups', label: 'Rotated files to keep', control: 'number', min: 1, restart: true },
  { key: 'audit_log.max_age_days', label: 'Delete rotated logs after (days)', control: 'number', min: 1, restart: true },
  { key: 'audit_log.compress', label: 'Compress rotated files', control: 'toggle', restart: true, defaultValue: true },
]

// ---- Section 3: Advanced (subsystem accordions) ----
export const ADVANCED_ACCORDIONS: SettingsAccordion[] = [
  {
    id: 'mcp',
    title: 'MCP server instructions',
    description:
      'Text sent to AI clients in the MCP initialize response, guiding how to use the proxy. Power-user, set-once option.',
    fields: [
      {
        key: 'instructions',
        label: 'Server instructions',
        // Empty saves "" — Go maps that back to the built-in default, which is
        // shown here as the placeholder (fetched live so it never drifts from
        // the backend). Applied at startup / on the next client connect; it
        // does not hot-reload into already-connected MCP sessions.
        help: 'Leave blank to use the built-in default (shown greyed-out below). Applied on the next client connect, not to already-connected sessions.',
        control: 'textarea',
        optional: true,
        placeholder: 'Loading built-in default…',
      },
    ],
  },
  {
    id: 'code-execution',
    docs: '/features/code-execution',
    title: 'Code execution',
    description: 'Limits for the sandboxed JavaScript tool (enable it in Access and keys).',
    fields: [
      { key: 'code_execution_timeout_ms', label: 'Max run time per execution (ms)', control: 'number', min: 1, max: 600000 },
      { key: 'code_execution_max_tool_calls', label: 'Max tool calls per execution', help: '0 = unlimited.', control: 'number', min: 0 },
      // UX audit F16: the Go detector forces a restart for this one (the JS
      // runtime pool is sized at server construction and never resized), so it
      // must carry the badge — its siblings above genuinely apply hot.
      { key: 'code_execution_pool_size', label: 'JavaScript runtime pool size', help: 'How many sandboxes run concurrently.', control: 'number', min: 1, max: 100, restart: true },
      { key: 'code_execution_max_parallel', label: 'Parallel calls per call_tools() batch', help: 'Default concurrency for batched tool calls; a script can override it per call (1-32).', control: 'number', min: 1, max: 32 },
    ],
  },
  {
    id: 'docker-isolation',
    docs: '/features/docker-isolation',
    title: 'Docker isolation',
    description: 'Defaults for containerised stdio servers (turn isolation on in Access and keys). The per-runtime image map and extra docker args are edited in the Edit as JSON section.',
    fields: [
      { key: 'docker_isolation.network_mode', label: 'Container network', help: 'none = no network (most secure), bridge = NAT, host = share host network.', control: 'select', options: ['bridge', 'none', 'host'].map((v) => ({ value: v, label: v })) },
      { key: 'docker_isolation.memory_limit', label: 'Memory limit per container', control: 'text', placeholder: '512m', valueKind: 'bytesize', optional: true },
      { key: 'docker_isolation.cpu_limit', label: 'CPU limit per container', control: 'text', placeholder: '1.0', valueKind: 'cpu', optional: true },
      { key: 'docker_isolation.registry', label: 'Container image registry', control: 'text', placeholder: 'docker.io', valueKind: 'hostname', optional: true },
      { key: 'docker_isolation.enable_cache_volume', label: 'Share a package cache volume', help: 'Speeds up repeated npm/uvx installs by caching across containers.', control: 'toggle' },
    ],
  },
  {
    id: 'sensitive-data',
    docs: '/features/sensitive-data-detection',
    title: 'Secret detection',
    description: 'Tuning for the secret scanner (turn it on in Access and keys). Per-category toggles and custom patterns are edited in the Edit as JSON section.',
    fields: [
      { key: 'sensitive_data_detection.scan_requests', label: 'Scan tool arguments', control: 'toggle' },
      { key: 'sensitive_data_detection.scan_responses', label: 'Scan tool responses', control: 'toggle' },
      { key: 'sensitive_data_detection.max_payload_size_kb', label: 'Max payload scanned (KB)', help: 'Larger payloads are scanned only up to this size.', control: 'number', min: 1 },
      { key: 'sensitive_data_detection.entropy_threshold', label: 'Randomness threshold', help: 'Higher = fewer false positives when flagging random-looking strings (default 4.5).', control: 'number', min: 0, max: 8, step: 0.1 },
    ],
  },
  {
    id: 'output-validation',
    docs: '/features/output-schema-validation',
    title: 'Output-schema validation',
    description: 'Checks a tool’s structured response against its declared schema before it reaches the agent (Spec 054 Track A).',
    fields: [
      { key: 'output_validation.mode', label: 'Validation mode', help: 'off = no checks; warn = log mismatches; strict = block non-conforming responses.', control: 'select', options: ['off', 'warn', 'strict'].map((v) => ({ value: v, label: v })) },
      { key: 'output_validation.missing_structured_content', label: 'When structured content is missing', help: 'Whether to allow or block a response that declares a schema but returns none.', control: 'select', options: ['allow', 'block'].map((v) => ({ value: v, label: v })) },
    ],
  },
  {
    id: 'output-sanitisation',
    docs: '/features/output-sanitisation',
    title: 'Output sanitisation',
    description: 'Contains untrusted tool output before it reaches the agent (Spec 054 Track B). All opt-in.',
    fields: [
      { key: 'output_sanitisation.spotlight_untrusted', label: 'Wrap untrusted output in markers', help: 'Surrounds output from open-world tools with «untrusted» delimiters so the agent can tell data from instructions.', control: 'toggle' },
      { key: 'output_sanitisation.response_action', label: 'On detected secrets', help: 'spotlight = only wrap; redact = mask secrets; block = drop the whole response on a critical detection.', control: 'select', options: ['spotlight', 'redact', 'block'].map((v) => ({ value: v, label: v })) },
      { key: 'output_sanitisation.strip_control_chars', label: 'Strip control characters', help: 'Remove ANSI/zero-width/bidi sequences that can hide instructions in untrusted text.', control: 'toggle' },
      { key: 'output_sanitisation.strip_classes', label: 'Which characters to strip', control: 'multiselect', options: ['ansi', 'c0c1', 'bidi', 'zero_width'].map((v) => ({ value: v, label: v })) },
      { key: 'output_sanitisation.max_redactions', label: 'Max redactions per response', control: 'number', min: 0 },
    ],
  },
  {
    id: 'activity',
    docs: '/features/activity-log',
    title: 'Activity log retention',
    description: 'How long the audit log of tool calls is kept.',
    fields: [
      { key: 'activity_retention_days', label: 'Keep records for (days)', help: '0 = keep until the record cap is hit.', control: 'number', min: 0 },
      { key: 'activity_max_records', label: 'Maximum records kept', control: 'number', min: 0 },
      { key: 'session_retention_days', label: 'Keep work sessions whole for (days)', help: 'Sessions inside this window are listed and pruned whole.', control: 'number', min: 1, restart: true },
      { key: 'activity_cleanup_interval_min', label: 'Cleanup runs every (minutes)', control: 'number', min: 1 },
    ],
  },
  {
    id: 'audit-log',
    docs: '/features/audit-log',
    title: 'Audit log',
    description: 'Edition-neutral JSONL record of authorization decisions and tool calls. Changes take effect after a restart (the sink is bound at startup).',
    fields: AUDIT_LOG_FIELDS,
  },
  {
    id: 'discovery',
    title: 'Tool discovery & health checks',
    description: 'How often mcpproxy probes upstream servers for liveness and re-discovers their tools. Lower these to reduce background traffic to chatty servers.',
    fields: [
      { key: 'health_check_interval', label: 'Health-check interval', help: 'How often to send a lightweight liveness ping to each connected server. "0s" disables the periodic probe (a dead server is then detected lazily on the next tool call). Range: 5s–1h. Default 30s. Does not apply to Docker-isolated servers — their liveness is monitored at the container level.', control: 'duration', placeholder: '30s', optional: true },
      { key: 'tool_discovery_interval', label: 'Tool-discovery interval', help: 'How often to re-list every server’s tools to rebuild the search index. "0s" disables the periodic sweep — tool changes are then picked up only at connect time and via tools/list_changed push notifications. Range: 30s–24h. Default 5m.', control: 'duration', placeholder: '5m', optional: true },
    ],
  },
  {
    id: 'logging',
    title: 'Logging',
    fields: [
      { key: 'logging.enable_file', label: 'Write logs to a file', control: 'toggle' },
      { key: 'logging.enable_console', label: 'Write logs to the console', control: 'toggle' },
      { key: 'logging.json_format', label: 'Structured (JSON) log format', control: 'toggle' },
      { key: 'logging.max_size', label: 'Rotate log after (MB)', control: 'number', min: 1 },
      { key: 'logging.max_backups', label: 'Rotated files to keep', control: 'number', min: 0 },
      { key: 'logging.max_age', label: 'Delete rotated logs after (days)', control: 'number', min: 0 },
    ],
  },
  {
    id: 'tls',
    title: 'TLS / HTTPS',
    description: 'Serve the API and Web UI over HTTPS. Changes take effect after a restart.',
    fields: [
      { key: 'tls.enabled', label: 'Serve over HTTPS', control: 'toggle', restart: true },
      { key: 'tls.require_client_cert', label: 'Require client certificate (mTLS)', control: 'toggle', restart: true },
      { key: 'tls.hsts', label: 'Send HSTS header', help: 'Tells browsers to always use HTTPS for this host.', control: 'toggle', restart: true },
    ],
  },
  {
    id: 'misc',
    title: 'Other',
    fields: [
      { key: 'max_result_size_chars', label: 'Max inline response to the client (characters)', help: 'Hard ceiling on a single response sent inline. 0 = no ceiling.', control: 'number', min: 0 },
      { key: 'oauth_expiry_warning_hours', label: 'Warn before OAuth token expires (hours)', help: 'How early a server is shown as “degraded” before its OAuth token expires.', control: 'number', min: 0, step: 0.5 },
      { key: 'disable_management', label: 'Block agents from managing servers', help: 'Prevents agents from using the upstream_servers management tool.', control: 'toggle', danger: { confirmValue: true, message: 'This prevents agents from adding or removing servers via the management tool. Continue?' } },
      { key: 'allow_server_add', label: 'Let agents add servers', control: 'toggle' },
      { key: 'allow_server_remove', label: 'Let agents remove servers', control: 'toggle' },
      { key: 'debug_search', label: 'Verbose tool-search debugging', control: 'toggle' },
    ],
  },
]

// ---- path helpers ----
// setPath guards every key against prototype-polluting names (__proto__,
// prototype, constructor) so a crafted dot-path can never reach Object.prototype.
// Settings keys come from the static catalogue above, but the generic helper is
// guarded regardless.

/**
 * Labels of every field that carries the "restart" badge, derived from the
 * catalogue itself.
 *
 * UX audit F16: the Settings hints panel used to hardcode this list in prose,
 * which drifted from the badges (it named "Data directory", which has no field
 * at all, and missed the code-execution pool size). Deriving it means the two
 * surfaces cannot disagree — a field gains or loses the badge and the hint
 * follows.
 */
export function restartRequiredLabels(): string[] {
  const labels: string[] = []
  for (const f of allCatalogFields()) {
    if (f.restart && !labels.includes(f.label)) labels.push(f.label)
  }
  return labels
}

/** Every field in the catalogue, across all sections and accordions. */
export function allCatalogFields(): SettingField[] {
  return [
    ...GENERAL_FIELDS,
    ...SECURITY_FIELDS,
    ...SERVER_EDITION_FIELDS,
    ...ADVANCED_ACCORDIONS.flatMap((a) => a.fields),
  ]
}

/**
 * Fill in the resolved default for every catalogue field that declares a
 * `defaultValue` and is currently blank in `cfg`. Mutates and returns cfg.
 *
 * The serialization-mode keys are `omitempty` on the Go side, where an absent
 * value means "full" — so the config the API returns simply omits them until
 * someone sets one. A native <select> whose value matches no <option> renders
 * an empty box, which would make the default read as "unset" rather than as
 * "full". Applied to BOTH the working copy and the last-saved snapshot so a
 * field nobody touched never counts as an unsaved change.
 */
/**
 * Back-compat for the teams -> server_edition rename (MCP-1086): if a config
 * only carries the legacy `teams` key, mirror it onto `server_edition` so the
 * form (which binds to `server_edition.*`) hydrates. Mutates and returns cfg.
 */
export function aliasServerEdition(cfg: any): any {
  if (cfg && cfg.server_edition == null && cfg.teams != null) {
    cfg.server_edition = cfg.teams
  }
  return cfg
}

/**
 * Build the Settings form state from a raw `GET /api/v1/config` response.
 *
 * Extracted from Settings.vue so the hydration invariant is testable directly
 * rather than by matching source text. That invariant:
 *
 *  - `working` and `original` BOTH get the resolved defaults, so a field nobody
 *    touched never counts as an unsaved change.
 *  - `raw` is the untouched response. The Edit as JSON section must show server truth,
 *    and both helpers above MUTATE their argument, so the clones matter.
 */
export function hydrateConfigState(
  cfg: any,
  ctx: DefaultContext = {}
): { working: any; original: any; raw: any } {
  const clone = (v: any) => (v == null ? v : JSON.parse(JSON.stringify(v)))
  return {
    working: normalizeListFields(normalizeFieldDefaults(aliasServerEdition(clone(cfg)), ctx)),
    original: normalizeListFields(normalizeFieldDefaults(aliasServerEdition(clone(cfg)), ctx)),
    raw: clone(cfg),
  }
}

export function normalizeFieldDefaults(cfg: any, ctx: DefaultContext = {}): any {
  if (cfg == null || typeof cfg !== 'object') return cfg
  // Resolve every default against an untouched snapshot FIRST, then write them.
  // Writing as we go would let `audit_log.enabled` create the audit_log block
  // and flip the answer `audit_log.stdout` gives for "is the block absent".
  const snapshot = JSON.parse(JSON.stringify(cfg))
  const resolved: Array<[string, unknown]> = []
  for (const f of allCatalogFields()) {
    const dv = f.defaultFor ? f.defaultFor(snapshot, ctx) : f.defaultValue
    if (dv == null) continue
    const cur = getPath(snapshot, f.key)
    if (cur == null || cur === '') resolved.push([f.key, dv])
  }
  for (const [key, value] of resolved) setPath(cfg, key, value)
  return cfg
}

/**
 * Re-resolve the edition-dependent defaults (the `defaultFor` fields) once the
 * edition is known, for a form that was hydrated before /status arrived. Only
 * keys the user has not touched (working equals original) are rewritten, and
 * both copies get the same value, so nothing becomes an unsaved change.
 */
export function refreshEditionDefaults(
  state: { working: any; original: any },
  raw: any,
  ctx: DefaultContext
): void {
  const fresh = hydrateConfigState(raw, ctx).working
  for (const f of allCatalogFields()) {
    if (!f.defaultFor) continue
    const w = getPath(state.working, f.key)
    const o = getPath(state.original, f.key)
    if (JSON.stringify(w) !== JSON.stringify(o)) continue
    const next = getPath(fresh, f.key)
    if (next === undefined) continue
    setPath(state.working, f.key, next)
    setPath(state.original, f.key, next)
  }
}

/**
 * Effective boolean for a catalogue toggle: the config value when present,
 * otherwise the field's declared default (nil *bool keys resolve to true).
 * The one place the "absent means X" rule lives, so the posture chip and the
 * toggle cannot disagree.
 */
export function effectiveBool(cfg: any, key: string, ctx: DefaultContext = {}): boolean {
  const cur = getPath(cfg, key)
  if (cur != null && cur !== '') return !!cur
  const f = allCatalogFields().find((x) => x.key === key)
  const dv = f?.defaultFor ? f.defaultFor(cfg, ctx) : f?.defaultValue
  return !!dv
}

/**
 * Render a []string value as the textarea text of a list-kind field. Anything
 * that is not an array (already text, null) is returned unchanged.
 */
export function listToText(kind: ListKind, value: unknown): unknown {
  if (!Array.isArray(value)) return value
  const items = value.map((v) => String(v))
  return kind === 'lines' ? items.join('\n') : items.join(', ')
}

/**
 * Parse the textarea text of a list-kind field back into a trimmed []string.
 * Commas and newlines both separate entries for either kind (an operator who
 * pastes "a,b" into a one-per-line box still gets two entries); blank entries
 * are dropped, so a cleared textarea is an empty list, never a string. An
 * array is returned as-is.
 */
export function textToList(_kind: ListKind, value: unknown): string[] {
  if (Array.isArray(value)) return value.map((v) => String(v))
  if (value == null) return []
  return String(value)
    .split(/[\n,]/)
    .map((v) => v.trim())
    .filter((v) => v !== '')
}

/**
 * Turn every list-kind field's array into its textarea text. Applied to BOTH
 * the working copy and the last-saved snapshot (see hydrateConfigState) so the
 * dirty comparison stays string-vs-string. Mutates and returns cfg.
 */
export function normalizeListFields(cfg: any): any {
  if (cfg == null || typeof cfg !== 'object') return cfg
  for (const f of allCatalogFields()) {
    if (!f.listKind) continue
    const cur = getPath(cfg, f.key)
    if (Array.isArray(cur)) setPath(cfg, f.key, listToText(f.listKind, cur))
  }
  return cfg
}

export function getPath(obj: any, path: string): any {
  return path.split('.').reduce((o, k) => (o == null ? undefined : o[k]), obj)
}

export function setPath(obj: any, path: string, value: any): void {
  const keys = path.split('.')
  let cur = obj
  for (let i = 0; i < keys.length - 1; i++) {
    const k = keys[i]
    // Guard every traversal key against prototype pollution. The explicit
    // per-key comparison (rather than a Set lookup) is what CodeQL recognises
    // as a sanitising barrier for js/prototype-pollution-utility.
    if (k === '__proto__' || k === 'prototype' || k === 'constructor') return
    if (cur[k] == null || typeof cur[k] !== 'object') cur[k] = {}
    cur = cur[k]
  }
  const last = keys[keys.length - 1]
  if (last === '__proto__' || last === 'prototype' || last === 'constructor') return
  cur[last] = value
}

// buildPartial assembles a nested object containing ONLY the given dot-path
// keys, read from `source`. This is the partial payload sent to PATCH /config.
// A list-kind field (see ListKind) is converted from its textarea text back
// into the []string the Go side expects.
export function buildPartial(source: any, dirtyKeys: string[]): Record<string, any> {
  const out: Record<string, any> = {}
  const fields = allCatalogFields()
  for (const key of dirtyKeys) {
    const f = fields.find((x) => x.key === key)
    const val = getPath(source, key)
    // A cleared pointer-duration override must be a JSON null (delete), not
    // "" — Go's Duration.UnmarshalJSON rejects an empty string.
    if (f?.clearWhenBlank && (val === '' || val == null)) {
      setPath(out, key, null)
    } else {
      setPath(out, key, f?.listKind ? textToList(f.listKind, val) : val)
    }
  }
  // audit_log is validated as a whole block: a block carrying neither
  // `stdout` nor `path` while enabled is refused (MsgAuditLogNoSink). When the
  // block is absent on disk the backend merge creates it from this partial
  // alone, so a rotation-only edit would arrive without the sink toggles the
  // form is displaying. Ship the displayed enable/sink state with any audit_log
  // edit so what is saved matches what the form shows.
  if (dirtyKeys.some((k) => k.startsWith('audit_log.'))) {
    for (const k of ['audit_log.enabled', 'audit_log.stdout']) {
      if (!dirtyKeys.includes(k)) {
        const v = getPath(source, k)
        if (v !== undefined) setPath(out, k, v)
      }
    }
  }
  return out
}
