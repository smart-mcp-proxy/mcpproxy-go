// Spec 060 — declarative settings field catalogue.
// Drives the form-based Settings page. Each entry maps a dot-path into the
// mcpproxy config to a labelled control. Keeping this declarative makes the
// page auditable ("every non-deprecated option reachable") and gives every
// control a systematic data-test id.
import type { InjectionKey, Ref } from 'vue'

import { i18n } from '@/i18n'

// Catalogue metadata is rendered by templates, so it is translated on access
// (getters below) instead of at module load: the locale can change at runtime
// without a reload.
const t = (key: string, params?: Record<string, unknown>): string =>
  params ? i18n.global.t(key, params) : i18n.global.t(key)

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
  // FR-036: short label shown beside the field value indicating the
  // configuration source (e.g. "default" / "global"). Only rendered when the
  // field is not dirty; a dirty field shows the unsaved-change badge instead.
  effectiveLabel?: string
}

export interface SettingsAccordion {
  id: string
  title: string
  description?: string
  fields: SettingField[]
  docs?: string // doc page path on docs.mcpproxy.app
}

// The label of the per-section save button. The Settings header copy
// interpolates the same source, so the instruction and the button cannot drift.
// A function, not a module-level constant: `t()` resolves against the active
// locale on every call, so a runtime locale switch re-renders the label
// (FR-002). A top-level `const` would freeze the import-time locale.
export function saveChangesLabel(): string {
  return t('settings.fields.saveChanges')
}

// Back-compat name used by the Settings header on origin/main; same value,
// kept as a module-level const so the non-i18n Settings.vue can import it.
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
  if (s === '') return optional ? null : t('settings.fields.validation.durationRequired')
  if (!DURATION_RE.test(s)) return t('settings.fields.validation.durationFormat')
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
    if (close === -1) return t('settings.fields.validation.ipv6Unclosed')
    host = s.slice(1, close)
    const rest = s.slice(close + 1)
    if (!rest.startsWith(':')) return t('settings.fields.validation.ipv6Expected')
    portStr = rest.slice(1)
  } else {
    const i = s.lastIndexOf(':')
    if (i === -1) return t('settings.fields.validation.portMissing')
    host = s.slice(0, i)
    portStr = s.slice(i + 1)
  }
  if (!/^\d+$/.test(portStr)) return t('settings.fields.validation.portNumber')
  const port = Number(portStr)
  if (port < 1 || port > 65535) return t('settings.fields.validation.portRange')
  if (host && !/^[A-Za-z0-9.\-:]+$/.test(host)) return t('settings.fields.validation.hostInvalid')
  return null
}

// validateField returns a human-readable error string for an invalid value,
// or null when the value is acceptable. Shared by the field control (to show
// the error) and the section (to block Save).
export function validateField(field: SettingField, value: unknown): string | null {
  if (field.control === 'number') {
    if (value === '' || value == null) return t('settings.fields.validation.numberRequired')
    const n = Number(value)
    if (Number.isNaN(n)) return t('settings.fields.validation.numberInvalid')
    if (field.min != null && n < field.min) return t('settings.fields.validation.min', { min: field.min })
    if (field.max != null && n > field.max) return t('settings.fields.validation.max', { max: field.max })
  }
  if (field.control === 'duration') return validateDurationInput(value, field.optional === true)
  if (field.valueKind && (field.control === 'text' || field.control === 'secret')) {
    const s = String(value ?? '').trim()
    if (s === '') return field.optional ? null : t('settings.fields.validation.required')
    switch (field.valueKind) {
      case 'hostport':
        return validateHostPort(s)
      case 'bytesize':
        // Docker-style size: 512m, 1g, 256k, 1073741824 (bytes), optional unit
        return /^\d+(\.\d+)?\s*([bkmgtBKMGT]i?b?)?$/.test(s) ? null : t('settings.fields.validation.bytesize')
      case 'cpu':
        return /^\d+(\.\d+)?$/.test(s) && Number(s) > 0 ? null : t('settings.fields.validation.cpu')
      case 'hostname':
        return /^[A-Za-z0-9.\-]+(:\d+)?(\/[^\s]*)?$/.test(s) ? null : t('settings.fields.validation.hostname')
      case 'url':
        return /^https?:\/\/[^\s]+$/.test(s) ? null : t('settings.fields.validation.url')
      case 'secretkey':
        // A non-empty key must be reasonably strong. Empty is handled above
        // (api_key uses optional:true → blank keeps the current key).
        return s.length >= 16 ? null : t('settings.fields.validation.secretKey')
    }
  }
  return null
}

// ---- Section 1: Security & Access (prioritised, security-first) ----
export const SECURITY_FIELDS: SettingField[] = [
  {
    key: 'api_key',
    get label() { return t('settings.fields.apiKey.label') },
    get help() { return t('settings.fields.apiKey.help') },
    control: 'secret',
    valueKind: 'secretkey',
    optional: true,
    restart: true,
    get placeholder() { return t('settings.fields.apiKey.placeholder') },
  },
  {
    key: 'require_mcp_auth',
    get label() { return t('settings.fields.requireMcpAuth.label') },
    get help() { return t('settings.fields.requireMcpAuth.help') },
    control: 'toggle',
  },
  {
    key: 'mcp_oauth_enabled',
    get badge() { return t('settings.fields.mcpOauthEnabled.badge') },
    get label() { return t('settings.fields.mcpOauthEnabled.label') },
    get help() { return t('settings.fields.mcpOauthEnabled.help') },
    control: 'toggle',
  },
  {
    key: 'quarantine_enabled',
    defaultValue: true, // *bool, nil = on (Config.IsQuarantineEnabled)
    docs: '/features/security-quarantine',
    get label() { return t('settings.fields.quarantineEnabled.label') },
    get help() { return t('settings.fields.quarantineEnabled.help') },
    control: 'toggle',
    danger: {
      confirmValue: false,
      get message() { return t('settings.fields.quarantineEnabled.danger') },
    },
  },
  {
    // Spec 088 US4 / FR-018 — the deep-scan layer used to be reachable only by
    // hand-editing this key. It is hot-reloadable (the `security` block is
    // deep-compared in DetectConfigChanges), so no restart flag.
    key: 'security.deep_scan.enabled',
    docs: '/features/security-scanner-plugins',
    get label() { return t('settings.fields.deepScan.label') },
    get help() { return t('settings.fields.deepScan.help') },
    control: 'toggle',
  },
  {
    key: 'docker_isolation.enabled',
    docs: '/features/docker-isolation',
    get label() { return t('settings.fields.dockerIsolation.label') },
    get help() { return t('settings.fields.dockerIsolation.help') },
    control: 'toggle',
  },
  {
    key: 'enable_code_execution',
    docs: '/features/code-execution',
    get label() { return t('settings.fields.enableCodeExecution.label') },
    get help() { return t('settings.fields.enableCodeExecution.help') },
    control: 'toggle',
  },
  {
    key: 'read_only_mode',
    get label() { return t('settings.fields.readOnlyMode.label') },
    get help() { return t('settings.fields.readOnlyMode.help') },
    control: 'toggle',
  },
  {
    key: 'sensitive_data_detection.enabled',
    docs: '/features/sensitive-data-detection',
    get label() { return t('settings.fields.sensitiveDataDetection.label') },
    get help() { return t('settings.fields.sensitiveDataDetection.help') },
    control: 'toggle',
  },
  {
    key: 'reveal_secret_headers',
    get label() { return t('settings.fields.revealSecretHeaders.label') },
    get help() { return t('settings.fields.revealSecretHeaders.help') },
    control: 'toggle',
    danger: {
      confirmValue: true,
      get message() { return t('settings.fields.revealSecretHeaders.danger') },
    },
  },
  {
    key: 'listen',
    get label() { return t('settings.fields.listen.label') },
    get help() { return t('settings.fields.listen.help') },
    control: 'text',
    valueKind: 'hostport',
    restart: true,
    placeholder: '127.0.0.1:8080', // i18n-ignore: example address
    danger: {
      get message() { return t('settings.fields.listen.danger') },
    },
  },
  {
    // Spec 107 FR-027 (edition-neutral, hot-reloaded): X-Forwarded-For /
    // X-Forwarded-Proto / X-Forwarded-Host / X-Real-IP are honoured only when
    // the direct peer is in this list. Empty = trust nobody.
    key: 'trusted_proxies',
    get label() { return t('settings.fields.trustedProxies.label') },
    get help() { return t('settings.fields.trustedProxies.help') },
    control: 'textarea',
    listKind: 'lines',
    optional: true,
    placeholder: '10.0.0.0/8',
  },
]

// ---- Section 2: General ----
export const GENERAL_FIELDS: SettingField[] = [
  {
    key: 'routing_mode',
    docs: '/features/routing-modes',
    get label() { return t('settings.fields.routingMode.label') },
    get help() { return t('settings.fields.routingMode.help') },
    control: 'select',
    options: [
      { value: 'retrieve_tools', get label() { return t('settings.fields.routingMode.options.retrieve') } },
      { value: 'direct', get label() { return t('settings.fields.routingMode.options.direct') } },
      { value: 'code_execution', get label() { return t('settings.fields.routingMode.options.codeExecution') } },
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
    get label() { return t('settings.fields.toolResponseMode.label') },
    get help() { return t('settings.fields.toolResponseMode.help') },
    control: 'select',
    defaultValue: 'full',
    options: [
      { value: 'full', get label() { return t('settings.fields.toolResponseMode.options.full') } },
      { value: 'compact', get label() { return t('settings.fields.toolResponseMode.options.compact') } },
    ],
  },
  {
    key: 'direct_tool_response_mode',
    docs: '/features/schema-deferred-direct-mode',
    get label() { return t('settings.fields.directToolResponseMode.label') },
    get help() { return t('settings.fields.directToolResponseMode.help') },
    control: 'select',
    defaultValue: 'full',
    options: [
      { value: 'full', get label() { return t('settings.fields.directToolResponseMode.options.full') } },
      { value: 'deferred', get label() { return t('settings.fields.directToolResponseMode.options.deferred') } },
    ],
  },
  { key: 'tools_limit', get label() { return t('settings.fields.toolsLimit.label') }, get help() { return t('settings.fields.toolsLimit.help') }, control: 'number', min: 1, max: 1000 },
  { key: 'tool_response_limit', get label() { return t('settings.fields.toolResponseLimit.label') }, get help() { return t('settings.fields.toolResponseLimit.help') }, control: 'number', min: 0 },
  { key: 'call_tool_timeout', get label() { return t('settings.fields.callToolTimeout.label') }, get help() { return t('settings.fields.callToolTimeout.help') }, control: 'duration', placeholder: '2m' // i18n-ignore: example duration
  },
  {
    key: 'logging.level',
    get label() { return t('settings.fields.loggingLevel.label') },
    get help() { return t('settings.fields.loggingLevel.help') },
    control: 'select',
    options: ['trace', 'debug', 'info', 'warn', 'error'].map((v) => ({ value: v, label: v })),
  },
  {
    key: 'telemetry.enabled',
    defaultValue: true, // *bool, nil = on (Config.IsTelemetryEnabled)
    docs: '/features/telemetry',
    get label() { return t('settings.fields.telemetry.label') },
    get help() { return t('settings.fields.telemetry.help') },
    control: 'toggle',
    danger: {
      confirmValue: false,
      tone: 'info',
      get message() { return t('settings.fields.telemetry.danger') },
    },
  },
  { key: 'enable_prompts', get label() { return t('settings.fields.enablePrompts.label') }, get help() { return t('settings.fields.enablePrompts.help') }, control: 'toggle' },
  {
    key: 'enable_skills',
    docs: '/features/skills',
    get label() { return t('settings.fields.enableSkills.label') },
    get help() { return t('settings.fields.enableSkills.help') },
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
export const SERVER_EDITION_TAB_LABEL = t('settings.fields.serverEdition.tabLabel')
export const SERVER_EDITION_SECTION_TITLE = t('settings.fields.serverEdition.sectionTitle')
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
  { key: 'server_edition.enabled', get label() { return t('settings.fields.serverEdition.enabled.label') }, control: 'toggle', restart: true },
  {
    key: 'server_edition.oauth.provider',
    get label() { return t('settings.fields.serverEdition.provider.label') },
    get help() { return t('settings.fields.serverEdition.provider.help') },
    control: 'select',
    options: ['', 'google', 'github', 'microsoft', 'oidc'].map((v) => ({ value: v, get label() { return v || t('settings.fields.serverEdition.provider.options.none') } })),
    restart: true,
  },
  {
    key: 'server_edition.oauth.display_name',
    get label() { return t('settings.fields.serverEdition.displayName.label') },
    get help() { return t('settings.fields.serverEdition.displayName.help') },
    control: 'text',
    optional: true,
    placeholder: 'Acme SSO', // i18n-ignore: example name
    restart: true,
  },
  {
    key: 'server_edition.oauth.issuer_url',
    get label() { return t('settings.fields.serverEdition.issuerUrl.label') },
    get help() { return t('settings.fields.serverEdition.issuerUrl.help') },
    control: 'text',
    valueKind: 'url',
    optional: true,
    placeholder: 'https://login.example.com/realms/acme', // i18n-ignore: example URL
    restart: true,
  },
  {
    key: 'server_edition.oauth.scopes',
    get label() { return t('settings.fields.serverEdition.scopes.label') },
    get help() { return t('settings.fields.serverEdition.scopes.help') },
    control: 'textarea',
    listKind: 'comma',
    optional: true,
    placeholder: 'openid, profile, email', // i18n-ignore: example scopes
    restart: true,
  },
  {
    key: 'server_edition.oauth.groups_claim',
    get label() { return t('settings.fields.serverEdition.groupsClaim.label') },
    get help() { return t('settings.fields.serverEdition.groupsClaim.help') },
    control: 'text',
    optional: true,
    placeholder: 'groups', // i18n-ignore: claim name
    restart: true,
  },
  {
    key: 'server_edition.oauth.email_verified_policy',
    get label() { return t('settings.fields.serverEdition.emailPolicy.label') },
    get help() { return t('settings.fields.serverEdition.emailPolicy.help') },
    control: 'select',
    options: [
      { value: 'refuse_false', get label() { return t('settings.fields.serverEdition.emailPolicy.options.refuseFalse') } },
      { value: 'require_true', get label() { return t('settings.fields.serverEdition.emailPolicy.options.requireTrue') } },
      { value: 'ignore', get label() { return t('settings.fields.serverEdition.emailPolicy.options.ignore') } },
    ],
    restart: true,
  },
  {
    key: 'server_edition.public_url',
    get label() { return t('settings.fields.serverEdition.publicUrl.label') },
    get help() { return t('settings.fields.serverEdition.publicUrl.help') },
    control: 'text',
    valueKind: 'url',
    optional: true,
    placeholder: 'https://mcp.example.com', // i18n-ignore: example URL
    restart: true,
  },
  {
    key: 'server_edition.session_cookie_secure',
    get label() { return t('settings.fields.serverEdition.cookieSecure.label') },
    get help() { return t('settings.fields.serverEdition.cookieSecure.help') },
    control: 'select',
    defaultValue: 'auto',
    options: [
      { value: 'auto', get label() { return t('settings.fields.serverEdition.cookieSecure.options.auto') } },
      { value: 'true', get label() { return t('settings.fields.serverEdition.cookieSecure.options.true') } },
      { value: 'false', get label() { return t('settings.fields.serverEdition.cookieSecure.options.false') } },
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
  { key: 'audit_log.enabled', get label() { return t('settings.fields.auditLog.enabled.label') }, get help() { return t('settings.fields.auditLog.enabled.help') }, control: 'toggle', restart: true, defaultFor: auditLogEnabledDefault },
  { key: 'audit_log.stdout', get label() { return t('settings.fields.auditLog.stdout.label') }, get help() { return t('settings.fields.auditLog.stdout.help') }, control: 'toggle', restart: true, defaultFor: auditLogStdoutDefault },
  { key: 'audit_log.path', get label() { return t('settings.fields.auditLog.path.label') }, get help() { return t('settings.fields.auditLog.path.help') }, control: 'text', optional: true, placeholder: '/var/log/mcpproxy/audit.jsonl', // i18n-ignore: example path
    restart: true },
  { key: 'audit_log.max_size_mb', get label() { return t('settings.fields.auditLog.maxSizeMb.label') }, control: 'number', min: 1, restart: true },
  { key: 'audit_log.max_backups', get label() { return t('settings.fields.auditLog.maxBackups.label') }, control: 'number', min: 1, restart: true },
  { key: 'audit_log.max_age_days', get label() { return t('settings.fields.auditLog.maxAgeDays.label') }, control: 'number', min: 1, restart: true },
  { key: 'audit_log.compress', get label() { return t('settings.fields.auditLog.compress.label') }, control: 'toggle', restart: true, defaultValue: true },
]

// ---- Section 3: Advanced (subsystem accordions) ----
export const ADVANCED_ACCORDIONS: SettingsAccordion[] = [
  {
    id: 'mcp',
    get title() { return t('settings.fields.accordions.mcp.title') },
    get description() { return t('settings.fields.accordions.mcp.description') },
    fields: [
      {
        key: 'instructions',
        get label() { return t('settings.fields.instructions.label') },
        // Empty saves "" — Go maps that back to the built-in default, which is
        // shown here as the placeholder (fetched live so it never drifts from
        // the backend). Applied at startup / on the next client connect; it
        // does not hot-reload into already-connected MCP sessions.
        get help() { return t('settings.fields.instructions.help') },
        control: 'textarea',
        optional: true,
        get placeholder() { return t('settings.fields.instructions.placeholder') },
      },
    ],
  },
  {
    id: 'code-execution',
    docs: '/features/code-execution',
    get title() { return t('settings.fields.accordions.codeExecution.title') },
    get description() { return t('settings.fields.accordions.codeExecution.description') },
    fields: [
      { key: 'code_execution_timeout_ms', get label() { return t('settings.fields.codeExecution.timeout.label') }, control: 'number', min: 1, max: 600000 },
      { key: 'code_execution_max_tool_calls', get label() { return t('settings.fields.codeExecution.maxToolCalls.label') }, get help() { return t('settings.fields.codeExecution.maxToolCalls.help') }, control: 'number', min: 0 },
      // UX audit F16: the Go detector forces a restart for this one (the JS
      // runtime pool is sized at server construction and never resized), so it
      // must carry the badge — its siblings above genuinely apply hot.
      { key: 'code_execution_pool_size', get label() { return t('settings.fields.codeExecution.poolSize.label') }, get help() { return t('settings.fields.codeExecution.poolSize.help') }, control: 'number', min: 1, max: 100, restart: true },
      { key: 'code_execution_max_parallel', get label() { return t('settings.fields.codeExecution.maxParallel.label') }, get help() { return t('settings.fields.codeExecution.maxParallel.help') }, control: 'number', min: 1, max: 32 },
    ],
  },
  {
    id: 'docker-isolation',
    docs: '/features/docker-isolation',
    get title() { return t('settings.fields.accordions.dockerIsolation.title') },
    get description() { return t('settings.fields.accordions.dockerIsolation.description') },
    fields: [
      { key: 'docker_isolation.network_mode', get label() { return t('settings.fields.dockerIsolation.networkMode.label') }, get help() { return t('settings.fields.dockerIsolation.networkMode.help') }, control: 'select', options: ['bridge', 'none', 'host'].map((v) => ({ value: v, label: v })) },
      { key: 'docker_isolation.memory_limit', get label() { return t('settings.fields.dockerIsolation.memoryLimit.label') }, control: 'text', placeholder: '512m', // i18n-ignore: example size
        valueKind: 'bytesize', optional: true },
      { key: 'docker_isolation.cpu_limit', get label() { return t('settings.fields.dockerIsolation.cpuLimit.label') }, control: 'text', placeholder: '1.0', valueKind: 'cpu', optional: true },
      { key: 'docker_isolation.registry', get label() { return t('settings.fields.dockerIsolation.registry.label') }, control: 'text', placeholder: 'docker.io', // i18n-ignore: example registry
        valueKind: 'hostname', optional: true },
      { key: 'docker_isolation.enable_cache_volume', get label() { return t('settings.fields.dockerIsolation.cacheVolume.label') }, get help() { return t('settings.fields.dockerIsolation.cacheVolume.help') }, control: 'toggle' },
    ],
  },
  {
    id: 'sensitive-data',
    docs: '/features/sensitive-data-detection',
    get title() { return t('settings.fields.accordions.sensitiveData.title') },
    get description() { return t('settings.fields.accordions.sensitiveData.description') },
    fields: [
      { key: 'sensitive_data_detection.scan_requests', get label() { return t('settings.fields.sensitiveData.scanRequests.label') }, control: 'toggle' },
      { key: 'sensitive_data_detection.scan_responses', get label() { return t('settings.fields.sensitiveData.scanResponses.label') }, control: 'toggle' },
      { key: 'sensitive_data_detection.max_payload_size_kb', get label() { return t('settings.fields.sensitiveData.maxPayload.label') }, get help() { return t('settings.fields.sensitiveData.maxPayload.help') }, control: 'number', min: 1 },
      { key: 'sensitive_data_detection.entropy_threshold', get label() { return t('settings.fields.sensitiveData.entropyThreshold.label') }, get help() { return t('settings.fields.sensitiveData.entropyThreshold.help') }, control: 'number', min: 0, max: 8, step: 0.1 },
    ],
  },
  {
    id: 'output-validation',
    docs: '/features/output-schema-validation',
    get title() { return t('settings.fields.accordions.outputValidation.title') },
    get description() { return t('settings.fields.accordions.outputValidation.description') },
    fields: [
      { key: 'output_validation.mode', get label() { return t('settings.fields.outputValidation.mode.label') }, get help() { return t('settings.fields.outputValidation.mode.help') }, control: 'select', options: ['off', 'warn', 'strict'].map((v) => ({ value: v, label: v })) },
      { key: 'output_validation.missing_structured_content', get label() { return t('settings.fields.outputValidation.missingStructuredContent.label') }, get help() { return t('settings.fields.outputValidation.missingStructuredContent.help') }, control: 'select', options: ['allow', 'block'].map((v) => ({ value: v, label: v })) },
    ],
  },
  {
    id: 'output-sanitisation',
    docs: '/features/output-sanitisation',
    get title() { return t('settings.fields.accordions.outputSanitisation.title') },
    get description() { return t('settings.fields.accordions.outputSanitisation.description') },
    fields: [
      { key: 'output_sanitisation.spotlight_untrusted', get label() { return t('settings.fields.outputSanitisation.spotlightUntrusted.label') }, get help() { return t('settings.fields.outputSanitisation.spotlightUntrusted.help') }, control: 'toggle' },
      { key: 'output_sanitisation.response_action', get label() { return t('settings.fields.outputSanitisation.responseAction.label') }, get help() { return t('settings.fields.outputSanitisation.responseAction.help') }, control: 'select', options: ['spotlight', 'redact', 'block'].map((v) => ({ value: v, label: v })) },
      { key: 'output_sanitisation.strip_control_chars', get label() { return t('settings.fields.outputSanitisation.stripControlChars.label') }, get help() { return t('settings.fields.outputSanitisation.stripControlChars.help') }, control: 'toggle' },
      { key: 'output_sanitisation.strip_classes', get label() { return t('settings.fields.outputSanitisation.stripClasses.label') }, control: 'multiselect', options: ['ansi', 'c0c1', 'bidi', 'zero_width'].map((v) => ({ value: v, label: v })) },
      { key: 'output_sanitisation.max_redactions', get label() { return t('settings.fields.outputSanitisation.maxRedactions.label') }, control: 'number', min: 0 },
    ],
  },
  {
    id: 'activity',
    docs: '/features/activity-log',
    get title() { return t('settings.fields.accordions.activity.title') },
    get description() { return t('settings.fields.accordions.activity.description') },
    fields: [
      { key: 'activity_retention_days', get label() { return t('settings.fields.activity.retentionDays.label') }, get help() { return t('settings.fields.activity.retentionDays.help') }, control: 'number', min: 0 },
      { key: 'activity_max_records', get label() { return t('settings.fields.activity.maxRecords.label') }, control: 'number', min: 0 },
      { key: 'session_retention_days', get label() { return t('settings.fields.activity.sessionRetentionDays.label') }, get help() { return t('settings.fields.activity.sessionRetentionDays.help') }, control: 'number', min: 1, restart: true },
      { key: 'activity_cleanup_interval_min', get label() { return t('settings.fields.activity.cleanupInterval.label') }, control: 'number', min: 1 },
    ],
  },
  {
    id: 'audit-log',
    docs: '/features/audit-log',
    get title() { return t('settings.fields.accordions.auditLog.title') },
    get description() { return t('settings.fields.accordions.auditLog.description') },
    fields: AUDIT_LOG_FIELDS,
  },
  {
    id: 'discovery',
    get title() { return t('settings.fields.accordions.discovery.title') },
    get description() { return t('settings.fields.accordions.discovery.description') },
    fields: [
      { key: 'health_check_interval', get label() { return t('settings.fields.discovery.healthCheck.label') }, get help() { return t('settings.fields.discovery.healthCheck.help') }, control: 'duration', placeholder: '30s', // i18n-ignore: example duration
        optional: true },
      { key: 'tool_discovery_interval', get label() { return t('settings.fields.discovery.toolDiscovery.label') }, get help() { return t('settings.fields.discovery.toolDiscovery.help') }, control: 'duration', placeholder: '5m', // i18n-ignore: example duration
        optional: true },
    ],
  },
  {
    id: 'logging',
    get title() { return t('settings.fields.accordions.logging.title') },
    fields: [
      { key: 'logging.enable_file', get label() { return t('settings.fields.logging.enableFile.label') }, control: 'toggle' },
      { key: 'logging.enable_console', get label() { return t('settings.fields.logging.enableConsole.label') }, control: 'toggle' },
      { key: 'logging.json_format', get label() { return t('settings.fields.logging.jsonFormat.label') }, control: 'toggle' },
      { key: 'logging.max_size', get label() { return t('settings.fields.logging.maxSize.label') }, control: 'number', min: 1 },
      { key: 'logging.max_backups', get label() { return t('settings.fields.logging.maxBackups.label') }, control: 'number', min: 0 },
      { key: 'logging.max_age', get label() { return t('settings.fields.logging.maxAge.label') }, control: 'number', min: 0 },
    ],
  },
  {
    id: 'tls',
    get title() { return t('settings.fields.accordions.tls.title') },
    get description() { return t('settings.fields.accordions.tls.description') },
    fields: [
      { key: 'tls.enabled', get label() { return t('settings.fields.tls.enabled.label') }, control: 'toggle', restart: true },
      { key: 'tls.require_client_cert', get label() { return t('settings.fields.tls.requireClientCert.label') }, control: 'toggle', restart: true },
      { key: 'tls.hsts', get label() { return t('settings.fields.tls.hsts.label') }, get help() { return t('settings.fields.tls.hsts.help') }, control: 'toggle', restart: true },
    ],
  },
  {
    id: 'misc',
    get title() { return t('settings.fields.accordions.misc.title') },
    fields: [
      { key: 'max_result_size_chars', get label() { return t('settings.fields.misc.maxResultSize.label') }, get help() { return t('settings.fields.misc.maxResultSize.help') }, control: 'number', min: 0 },
      { key: 'oauth_expiry_warning_hours', get label() { return t('settings.fields.misc.oauthExpiryWarning.label') }, get help() { return t('settings.fields.misc.oauthExpiryWarning.help') }, control: 'number', min: 0, step: 0.5 },
      { key: 'disable_management', get label() { return t('settings.fields.misc.disableManagement.label') }, get help() { return t('settings.fields.misc.disableManagement.help') }, control: 'toggle', danger: { confirmValue: true, get message() { return t('settings.fields.misc.disableManagement.danger') } } },
      { key: 'allow_server_add', get label() { return t('settings.fields.misc.allowServerAdd.label') }, control: 'toggle' },
      { key: 'allow_server_remove', get label() { return t('settings.fields.misc.allowServerRemove.label') }, control: 'toggle' },
      { key: 'debug_search', get label() { return t('settings.fields.misc.debugSearch.label') }, control: 'toggle' },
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
