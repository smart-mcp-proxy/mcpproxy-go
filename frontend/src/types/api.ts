// Re-export common types from contracts (generated from Go constants)
export type { APIResponse, HealthStatus, HealthLevel, AdminState, HealthAction, Tier } from './contracts'
export {
  HealthLevelHealthy,
  HealthLevelDegraded,
  HealthLevelUnhealthy,
  AdminStateEnabled,
  AdminStateDisabled,
  AdminStateQuarantined,
  HealthActionNone,
  HealthActionLogin,
  HealthActionRestart,
  HealthActionEnable,
  HealthActionApprove,
  HealthActionViewLogs,
  HealthActionSetSecret,
  HealthActionConfigure,
} from './contracts'

// Import HealthStatus/Tier for use in this file
import type {
  APIResponse,
  CredentialState, HealthStatus, Tier, ProfileSource, ProfileBlockReason,
  ProfileView, ProfileList, ProfileWriteResult, ProfileUsedBy, ProfileToolCounts, ProfileToolRules,
  EffectiveTool, EffectiveToolsResult, AccessExplanation, ClientWarning, ClientView, ClientAddress,
  ExplainStep, ExplainStepStatus, ExplainVerdict, FixAction, RotationState,
} from './contracts'

// Spec 108-i: the Profiles v3 wire shapes are generated with the rest of the
// enums (cmd/generate-types reads internal/runtime). This file re-exports them
// so the views import from one place, and adds the request bodies and the
// handful of responses that only the Web UI consumes.
export type {
  ProfileView, ProfileList, ProfileWriteResult, ProfileUsedBy, ProfileToolCounts, ProfileToolRules,
  EffectiveTool, EffectiveToolsResult, AccessExplanation, ClientWarning, ClientView, ClientAddress,
  ExplainStep, ExplainStepStatus, ExplainVerdict, FixAction, RotationState, CredentialState,
  ProfileSource, ProfileBlockReason,
}

// Quarantine stats for tool-level quarantine (Spec 032)
export interface QuarantineStats {
  pending_count: number
  changed_count: number
  blocked_count: number
  blocked_count_stale?: boolean
}

// Security scan summary (Spec 039)
export type SecurityScanStatus = 'clean' | 'warnings' | 'dangerous' | 'failed' | 'not_scanned' | 'scanning'

export interface SecurityScanFindingCounts {
  dangerous: number
  warning: number
  info: number
  total: number
}

export interface SecurityScanSummary {
  last_scan_at?: string
  risk_score: number
  status: SecurityScanStatus
  finding_counts?: SecurityScanFindingCounts
  // Scanner coverage for the primary (baseline) scan pass — informational only.
  // Spec 077 US3 (FR-008/FR-014): status derives SOLELY from baseline findings;
  // a failed Docker deep scanner never downgrades the verdict.
  scanners_run?: number
  scanners_failed?: number
  scanners_total?: number
  // Opt-in deep-scan layer status (Spec 077 US3), always emitted on a computed
  // summary (enabled=false when off). Informational — never influences status.
  deep_scan?: DeepScanDescriptor
}

// Security scan finding (Spec 039)
// Mirrors internal/security/scanner.Threat* plus detect.ThreatExfiltration.
export type ThreatType = 'tool_poisoning' | 'prompt_injection' | 'exfiltration' | 'rug_pull' | 'supply_chain' | 'malicious_code' | 'uncategorized'
export type ThreatLevel = 'dangerous' | 'warning' | 'info'

// FindingSpan locates ONE check's match inside ONE raw (un-normalized) tool text
// field — the backend mirror is `detect.Span` (internal/security/detect/span.go).
//
// `start`/`end` are half-open [start, end) offsets in UTF-16 code units, i.e.
// plain JavaScript string indices, so `description.slice(start, end)` is exactly
// the matched text including across surrogate pairs. The backend converts its
// byte offsets before emitting them.
//
// `snippet` is the backend's CapSpanSnippet() of the matched text (control and
// Cf runes escaped to a visible \uXXXX form, a literal backslash doubled, capped
// at 200 runes). It is a STALENESS CHECKSUM only: the UI renders the tool's own
// LIVE description sliced by the offsets and never renders `snippet` itself. The
// escaping is injective on purpose — see utils/spanSnippet.ts.
//
// `truncated` says the snippet stopped short of the matched text, so it is
// compared as a prefix rather than exactly. It is a declared field and not an
// inference from a trailing ellipsis, because a description can legitimately end
// a matched passage with one. See utils/highlightSpans.ts.
//
// `check_id`/`tier` are per-span because `aggregate()` emits exactly one Finding
// per tool with the PRIMARY signal's rule_id/threat_level — a mark must be
// labelled from its own span, never from the finding-level fields.
//
// `path` (#2197) names the exact string the offsets index: `description`, or a
// schema field as `input_schema:/properties/x/description` (a JSON pointer).
// For a schema span `start`/`end` index the string VALUE at that pointer in the
// parsed schema object. A schema span without `path` predates #2197, carries
// raw-JSON offsets, and is never rendered.
//
// `masked` (#2197) says the match is a credential: `snippet` is
// `maskSpanSnippet()` of it (visible prefix + one `*` per remaining code
// point), and the UI renders that mask in place of the matched text.
export interface FindingSpan {
  field: 'description' | 'input_schema' | 'output_schema'
  path?: string
  start: number
  end: number
  check_id: string
  tier: 'hard' | 'soft'
  snippet?: string
  truncated?: boolean
  masked?: boolean
}

export interface SecurityScanFinding {
  rule_id?: string
  severity?: string             // critical, high, medium, low, info
  category?: string
  threat_type: ThreatType
  threat_level: ThreatLevel
  title: string
  description: string
  location?: string
  scanner?: string              // Scanner that found this
  help_uri?: string             // Link to CVE/advisory
  cvss_score?: number           // CVSS score (0-10)
  package_name?: string
  installed_version?: string
  fixed_version?: string        // Version with fix
  scan_pass?: number            // 1 = security scan, 2 = supply chain audit
  evidence?: string             // Text/content that triggered the finding
  supply_chain_audit?: boolean  // True for real CVE/package findings — routes to the Supply Chain (CVEs) section regardless of scan_pass
  // Spec 077 unified report — additive fields.
  sources?: string[]            // Contributing scanner ids; ≥2 means scanners agreed (consensus)
  tier?: string                 // "hard" (gates approval) | "soft" (review-only)
  confidence?: number           // 0.0–1.0; raised when independent sources agree
  signals?: string[]            // Deterministic detect check ids that fired
  // Exact text ranges inside the tool's raw description that triggered this
  // finding, unioned across every contributing signal. Absent for checks that
  // match normalized text, and for external/Docker scanners.
  spans?: FindingSpan[]
  sarif_kind?: string           // SARIF result.kind as the external scanner sent it
  informational?: boolean       // Scanner says not a problem (level none, kind pass/notApplicable/informational, or review/open with no level); never scored
}

export interface SecurityScanReport {
  job_id?: string
  server_name: string
  status: SecurityScanStatus
  risk_score: number
  findings: SecurityScanFinding[]
  // Tier-driven, baseline-only verdict (Spec 077 FR-014): 'dangerous' only for
  // hard-tier baseline findings; tierless deep-scan/external findings never
  // move it. Verdict-bearing UI must read this, NOT summary (raw counts).
  verdict?: 'clean' | 'warnings' | 'dangerous'
  // Tier-driven buckets matching SecurityScanSummary.finding_counts (a tierless
  // 'dangerous' finding buckets as warning — informs, never gates).
  finding_counts?: SecurityScanFindingCounts
  // Raw threat-level/severity counts across ALL findings — transparency only.
  summary: SecurityScanReportSummary
  scanned_at: string
  duration_ms?: number
  scanners_used?: string[]
  // Scan completion tracking
  scanners_run?: number     // How many scanners actually produced results
  scanners_failed?: number  // How many scanners failed
  scanners_total?: number   // Total scanners attempted
  scan_complete?: boolean   // True only if at least one scanner succeeded
  empty_scan?: boolean      // True when scanners ran but had no files to analyze
  // Two-pass scan tracking
  pass1_complete?: boolean  // Security scan (fast) done
  pass2_complete?: boolean  // Supply chain audit done
  pass2_running?: boolean   // Supply chain audit in progress
  // Opt-in deep-scan availability (Spec 077 US3). Informational only — a failed
  // or unavailable deep scanner never changes the baseline verdict/status.
  deep_scan?: DeepScanDescriptor
}

// DeepScanDescriptor reports the informational status of the opt-in "deep scan"
// layer (Docker-based scanners + source extraction) separately from the
// baseline verdict (Spec 077 US3). Rendered as a quiet info note, never an error.
export interface DeepScanDescriptor {
  enabled: boolean
  ran: boolean
  available: boolean
  scanners_failed?: { id: string; reason: string }[]
  // Docker scanners the user enabled that are skipped because deep scan is off.
  // Only populated when enabled=false (the descriptor is always emitted).
  skipped_scanners?: string[]
}

// Scan job summary for history listing
export interface ScanJobSummary {
  id: string
  server_name: string
  status: string
  scan_pass: number
  started_at: string
  completed_at?: string
  findings_count: number
  risk_score: number
  scanners: string[]
  dry_run?: boolean // history only: never affects the verdict or approval
}

// Summary from the aggregated report API (matches Go ReportSummary)
export interface SecurityScanReportSummary {
  critical: number
  high: number
  medium: number
  low: number
  info: number
  total: number
  dangerous: number   // Threat level counts
  warnings: number
  info_level: number
}

// Server types
export interface ServerIsolationConfig {
  // EFFECTIVE isolation state, after global + per-server + structural
  // resolution. NOT the raw per-server override — read enabled_override for
  // that. Always present on stdio servers.
  enabled: boolean
  // RAW per-server override. Absent = inherit the global setting, which is a
  // distinct state from an explicit false.
  enabled_override?: boolean
  // RAW per-server mode override. Absent = inherit.
  mode_override?: string
  image?: string
  network_mode?: string
  extra_args?: string[]
  memory_limit?: string
  cpu_limit?: string
  working_dir?: string
  timeout?: string
}

// IsolationDefaults reports the resolved baseline Docker isolation
// values the backend will apply when no per-server override is set.
// Used as placeholders so "empty = inherit" is discoverable in the UI.
// IsolationEffective reports the resolved isolation state of a server and the
// rule that produced it, so the UI can explain "inherits global: docker"
// instead of rendering an ambiguous toggle. Read-only; never sent on PATCH.
export interface ServerIsolationEffective {
  mode: string // 'docker' | 'sandbox' | 'mxc' | 'none' — what the spawn path branches on
  isolated: boolean // actually CONFINED; not simply mode !== 'none' (see 'sandbox-unavailable')
  global_mode?: string
  inherited: boolean
  // 'global' | 'server-mode' | 'server-opt-out' | 'server-opt-in-ignored' |
  // 'not-stdio' | 'already-docker' | 'sandbox-unavailable' | 'mxc-not-running' |
  // 'unsupported-mode'.
  // Treat unknown values as 'global'.
  source?: string
}

export interface ServerIsolationDefaults {
  runtime_type?: string
  image?: string
  network_mode?: string
  extra_args?: string[]
  working_dir?: string
}

// The per-server `oauth` block as GET /api/v1/servers returns it. PATCH takes
// the same shape and replaces the stored block with it; echoing the masked
// client_secret back keeps the stored secret.
export interface ServerOAuthConfig {
  client_id?: string
  client_secret?: string
  redirect_uri?: string
  callback_base_url?: string
  scopes?: string[]
  extra_params?: Record<string, string>
  pkce_enabled?: boolean
  refresh_replay_enabled?: boolean
  skip_issuer_validation?: boolean
  authorization_endpoint?: string
  token_endpoint?: string
  registration_endpoint?: string
  auth_server_metadata_url?: string
  token_expires_at?: string
  token_valid?: boolean
  // True when the server has no oauth block and this object only reports
  // OAuth detected at runtime. A configured block, even an empty one, is not.
  autodiscovery?: boolean
  // Read-only runtime state; a write ignores it. Discovery is what the last
  // connection or sign-in found in this process.
  discovery?: {
    metadata_url?: string
    issuer?: string
    authorization_endpoint?: string
    token_endpoint?: string
    registration_endpoint?: string
  }
  // The client a dynamic registration stored (never its secret).
  registered_client_id?: string
  registered_redirect_uri?: string
  has_refresh_token?: boolean
}

export interface Server {
  name: string
  /**
   * Committed config generation and incarnation (Spec 116 FR-017). The
   * incarnation changes only when the name is removed and created again; the
   * approval calls echo it back as `expected_incarnation`.
   */
  generation?: number
  incarnation?: number
  /** Spec 137 FR-021: moves when the served tool listing changes; part of the tool views' reload key. */
  listing_revision?: number
  /** Catalog provenance, used only to resolve an already-added catalog card. */
  source_registry_id?: string
  // Human-friendly display label from the source registry (MCP-1112). When
  // present it is preferred over `name` for display; `name` stays the stable
  // identifier used for routing and API calls (it may be a reverse-DNS id such
  // as "io.github.owner/repo").
  title?: string
  url?: string
  /** Services (config "services") this server waits for before it connects. */
  depends_on?: string[]
  command?: string
  args?: string[]
  working_dir?: string
  env?: Record<string, string>
  // Static headers sent with every request to HTTP / streamable-http
  // servers. Server-side redaction replaces sensitive values with
  // `***REDACTED***` unless `reveal_secret_headers: true` is set on the
  // loaded config (see internal/httpapi/server.go:redactServerHeaders).
  headers?: Record<string, string>
  protocol: 'http' | 'stdio' | 'streamable-http'
  enabled: boolean
  quarantined: boolean
  // Per-server intent to auto-approve tool changes/additions (MCP-2930).
  // When true, rug-pull protection is disabled for this server: changed and
  // newly-added tools are trusted automatically instead of held for review.
  // Optional because the REST status payload only includes it once the
  // backend exposes the flag; absent/undefined is treated as OFF (protected).
  auto_approve_tool_changes?: boolean
  // Spec 146 FR-013: review state of the server's upstream instructions
  // (none|checking|pending|approved|changed|unusable|absent|blocked|off).
  // Administrators only; absent for a scoped caller and on an older core.
  instructions_status?: string
  // Per-server approval trust mode (spec 086: 'auto' | 'scan' | 'manual').
  // Raw configured value exactly as delivered — absent when unset, possibly a
  // value migrated from the legacy flags above, possibly an unrecognized
  // hand-edited string. Resolve with utils/trustMode.ts (fail-closed to
  // 'manual') before making any UI decision (spec 088 FR-001).
  trust_mode?: string
  connected: boolean
  connecting: boolean
  authenticated?: boolean
  tool_count: number
  last_error?: string
  tool_list_token_size?: number
  connected_at?: string // ISO 8601 timestamp of last successful connect
  last_reconnect_at?: string // ISO 8601 timestamp of last reconnect attempt
  reconnect_count?: number
  isolation?: ServerIsolationConfig // Per-server Docker isolation override
  isolation_defaults?: ServerIsolationDefaults // Resolved baseline values (read-only)
  isolation_effective?: ServerIsolationEffective // Resolved isolation state + why (read-only)
  oauth?: ServerOAuthConfig // Configured OAuth block (client_secret arrives masked)
  oauth_status?: 'authenticated' | 'expired' | 'error' | 'none'
  token_expires_at?: string
  user_logged_out?: boolean // True if user explicitly logged out (prevents auto-reconnection)
  health?: HealthStatus // Unified health status calculated by the backend
  quarantine?: QuarantineStats // Tool-level quarantine stats (Spec 032)
  security_scan?: SecurityScanSummary // Security scan summary (Spec 039)
  // Spec 044: structured diagnostic error + stable error code
  error_code?: string
  diagnostic?: Diagnostic | null
}

// Spec 044 — diagnostics & error taxonomy types.
export type DiagnosticSeverity = 'info' | 'warn' | 'error'
export type DiagnosticFixStepType = 'link' | 'command' | 'button'

export interface DiagnosticFixStep {
  type: DiagnosticFixStepType
  label: string
  command?: string
  url?: string
  fixer_key?: string
  destructive?: boolean
}

export interface Diagnostic {
  code: string
  severity: DiagnosticSeverity
  cause?: string
  detected_at?: string
  user_message?: string
  fix_steps?: DiagnosticFixStep[]
  docs_url?: string
}

export interface DiagnosticFixResponse {
  outcome: 'success' | 'failed' | 'blocked'
  duration_ms: number
  mode: 'dry_run' | 'execute'
  preview?: string
  failure_msg?: string
}

// Global Tools response types (Spec 050)
/** Spec 137 FR-003: a validated tool icon (https or an embedded image). */
export interface ToolIconData { src: string; mime_type?: string; sizes?: string[]; theme?: string }

/** Spec 137: listing fields of a tool row. Titles are the emitted (approved) ones. */
export interface ToolListingFields {
  title?: string
  title_pending?: boolean
  icons?: ToolIconData[]
  defer_loading?: boolean
  /** forbidden | optional | required | unknown */
  task_support?: string
}

export interface GlobalTool extends ToolListingFields {
  name: string
  server_name: string
  description: string
  approval_status: string  // "pending" | "changed" | "approved" | ""
  disabled: boolean        // per-tool user toggle
  config_denied: boolean   // layered config (read-only)
  usage: number
  last_used?: string       // ISO 8601; omitted if never used in window
  annotations?: ToolAnnotation
  // Spec 109 FR-028: computed by contracts.AnnotationTier — never derive this
  // from `annotations` on the frontend (X11).
  tier?: Tier
  // Hold evidence (Spec 086 FR-018, surfaced by Spec 088 FR-008): present only
  // on tools the trust gate refused to auto-approve. GET /api/v1/tools emits
  // these alongside the approval status (internal/httpapi/server.go); records
  // predating Spec 086 omit them entirely, which must render unchanged.
  held_reason?: string     // "scan_findings" (threat) | "scan_coverage" (precaution) | "awaiting_review" (clean, held for review)
  held_verdict?: string    // "dangerous" | "warnings" | "clean"
  held_signals?: string[]  // matched deterministic check ids, producer order, ≤16
  // Spec 116 FR-017: the incarnation of the server this row was read for; a
  // per-tool decision echoes it as expected_incarnation. Omitted when unknown.
  server_incarnation?: number
  // Spec 108 FR-032: present only in a view-as listing (`GET /tools?client=|profile=`).
  // `tier` stays the intrinsic tier; `profile_tier` is the tier under the viewed
  // subject's profile and `access` is the subject's verdict for the tool.
  profile_tier?: Tier
  access?: ToolAccess
  // derived locally: enabled = !disabled && !config_denied
}

// Spec 108 FR-032: a view-as verdict for one tool. `reason` is empty when the
// tool is callable, otherwise one of profile.AccessReasons (see
// utils/profiles.ts reasonText for the words).
export interface ToolAccess {
  visible: boolean
  callable: boolean
  reason?: string
}

// Spec 108 FR-032: the row accounting of a NON-administrator profile view-as.
export interface ViewAsCounts {
  visible: number
  hidden: number
}

export interface GlobalToolsStats {
  total: number
  enabled: number
  disabled: number
  pending_approval: number
}

export interface GlobalToolsResponse {
  tools: GlobalTool[]
  stats: GlobalToolsStats
  partial: boolean
  failed_servers: string[]
  // Only for a non-administrator `profile=` view-as: the response lists the
  // visible rows and this is the only trace of the rest.
  counts?: ViewAsCounts
}

// Tool Annotation types
export interface ToolAnnotation {
  title?: string
  readOnlyHint?: boolean
  destructiveHint?: boolean
  idempotentHint?: boolean
  openWorldHint?: boolean
}

// MCP Session types
export interface MCPSession {
  id: string
  client_name?: string
  client_version?: string
  status: 'active' | 'closed'
  start_time: string  // ISO 8601
  end_time?: string   // ISO 8601
  last_activity: string  // ISO 8601
  tool_call_count: number
  total_tokens: number
  // MCP Client Capabilities
  has_roots?: boolean
  has_sampling?: boolean
  experimental?: string[]
  // Spec 082: the project the client is working in (basename only — the full
  // local path never leaves the machine), and the work session this connection
  // belongs to.
  workspace_name?: string
  work_session_id?: string
  // Spec 108 FR-033: the credential the session initialized with and the latest
  // profile resolution. Absent on sessions recorded before Spec 108.
  client_id?: string
  token_name?: string
  profile?: string
  profile_source?: ProfileSource
  // Spec 145 FR-050: where the connection came from. Absent on older sessions.
  from?: ClientAddress
}

// Tool types
export interface Tool extends ToolListingFields {
  name: string
  description: string
  server: string
  server_name?: string
  /** Spec 116 FR-017: incarnation of the server this row was read for. */
  server_incarnation?: number
  input_schema?: Record<string, any>
  schema?: Record<string, any>
  annotations?: ToolAnnotation
  usage?: number
  last_used?: string
  approval_status?: string
  disabled?: boolean
  config_denied?: boolean
}

// Tool approval types (Spec 032)
export interface ToolApproval {
  server_name: string
  tool_name: string
  status: 'pending' | 'approved' | 'changed'
  hash: string
  description: string
  schema?: string
  approved_hash?: string
  current_hash?: string
  previous_description?: string
  current_description?: string
  previous_schema?: string
  current_schema?: string
  // Output schema diff fields (MCP-2096 / PR #638): exposed by
  // GET /api/v1/servers/{id}/tools/{tool}/diff so the approval UI can render
  // an Output-Schema diff section, not just description/input-schema.
  previous_output_schema?: string
  current_output_schema?: string
  enabled?: boolean
  disabled?: boolean
  // Scan-gate hold evidence (spec 086 FR-018, surfaced by spec 088). The
  // durable export payload does NOT carry these — api.getToolApprovals joins
  // them on from GET /api/v1/servers/{id}/tools; the diff endpoint returns them
  // directly. Absent on records that are not currently held by the scan gate
  // and on every record written before spec 086, which must render unchanged.
  //   held_reason:  'scan_findings' | 'scan_coverage' | 'awaiting_review'
  //   held_verdict: 'dangerous' | 'warnings' | 'clean'
  //   held_signals: matched check ids, e.g. 'tpa.TPA-2026-0001.hidden_instruction'
  held_reason?: string
  held_verdict?: string
  held_signals?: string[]
}

// Search result types
export interface SearchResult {
  tool: {
    name: string
    description: string
    server_name: string
    input_schema?: Record<string, any>
    usage?: number
    last_used?: string
  }
  score: number
  snippet?: string
  matches: number
}

// Status types
export interface StatusUpdate {
  running: boolean
  // Spec 109 FR-056: the SSE `status` stream (both the initial frame and every
  // subsequent one) carries the same `edition` GET /api/v1/status reports, so
  // the Web UI can gate edition-only UI (Settings' "Server Edition" tab) on
  // the resolved runtime edition rather than on config content.
  edition?: string
  listen_addr: string
  routing_mode?: string
  upstream_stats: {
    connected_servers: number
    total_servers: number
    total_tools: number
  }
  status: Record<string, any>
  timestamp: number
  // Unix seconds at which the core process started. Absent on older cores and
  // on SSE status frames that don't carry it — treat it as optional.
  started_at?: number
}

// Routing mode types
export interface RoutingInfo {
  /** The mode /mcp is ACTUALLY serving (in-memory config), not the configured intent. */
  routing_mode: string
  description: string
  endpoints: {
    default: string
    direct: string
    code_execution: string
    retrieve_tools: string
  }
  available_modes: string[]
  /** Spec 085 serialization of retrieve_tools results — resolved, never empty. */
  tool_response_mode?: string
  /** Spec 102 serialization of direct-surface listings — resolved, never empty. */
  direct_tool_response_mode?: string
  /**
   * Routing mode persisted on disk when it differs from the served one, i.e.
   * the mode a restart would adopt. Empty when there is nothing pending.
   */
  pending_routing_mode?: string
  /** True when pending_routing_mode is set — a restart is needed to apply it. */
  restart_required?: boolean
  /**
   * Whether the code_execution tool is enabled. The code-execution surface has
   * no other tool-calling path, so this gates whether that routing mode can
   * work at all. Absent on daemons that predate the field.
   */
  code_execution_enabled?: boolean
  /** Spec 104: present only while routing_mode is "auto". */
  auto_routing?: AutoRoutingStatus
}

/** One tool list that `auto` measured. */
export interface AutoRoutingCandidate {
  rung: string
  /** null when it was not measured. */
  tokens: number | null
}

export interface AutoRoutingDecision {
  rung: string
  reason: string
  candidates?: AutoRoutingCandidate[]
  budget_tokens: number
  scope?: { category: string; profile?: string }
  historical?: boolean
}

/** `auto_routing` of GET /api/v1/routing. */
export interface AutoRoutingStatus {
  state: string
  /** The budget in force now; a decision carries the one it was made with. */
  budget_tokens: number
  decision?: AutoRoutingDecision
  other_scopes?: number
  overridden_by_environment?: boolean
}

// Dashboard stats
export interface DashboardStats {
  servers: {
    total: number
    connected: number
    enabled: number
    quarantined: number
  }
  tools: {
    total: number
    available: number
  }
  system: {
    uptime: string
    version: string
    memory_usage?: string
  }
}

// Secret management types
export interface SecretRef {
  type: string      // "env", "keyring", etc.
  name: string      // The secret name/key
  original: string  // Original reference string like "${env:API_KEY}"
}

export interface MigrationCandidate {
  field: string      // Field path in configuration
  value: string      // Masked value for display
  suggested: string  // Suggested secret reference
  confidence: number // Confidence score (0.0 to 1.0)
  migrating?: boolean // UI state for migration in progress
}

export interface MigrationAnalysis {
  candidates: MigrationCandidate[]
  total_found: number
}

export interface EnvVarStatus {
  secret_ref: SecretRef
  is_set: boolean
}

export type KeyringSecretState = 'set' | 'missing' | 'unknown'

export interface KeyringSecretStatus {
  secret_ref: SecretRef
  // Wire compatibility: false covers both missing and unknown on old servers.
  // New servers also send state so clients can distinguish the two.
  is_set: boolean
  state?: KeyringSecretState
}

export interface ConfigSecretsResponse {
  secrets: KeyringSecretStatus[]
  environment_vars: EnvVarStatus[]
  total_secrets: number
  total_env_vars: number
  // FR-065: deterministic write-gate availability and reason for Add/Store
  // surfaces (headless or macOS write opt-in).
  keyring_available: boolean
  keyring_reason?: string
  // Prompt-free read availability used to explain unknown per-entry state.
  keyring_read_available?: boolean
  keyring_read_reason?: string
}

// Tool Call History types
export interface TokenMetrics {
  input_tokens: number        // Tokens in the request
  output_tokens: number       // Tokens in the response
  total_tokens: number        // Total tokens (input + output)
  model: string               // Model used for tokenization
  encoding: string            // Encoding used (e.g., cl100k_base)
  estimated_cost?: number     // Optional cost estimate
  truncated_tokens?: number   // Tokens removed by truncation
  was_truncated: boolean      // Whether response was truncated
}

// GET /api/v1/status (partial — only the fields the Web UI currently reads).
// `features` (Spec 109-k / url-filter-contract.md FR-080a): which of
// "profile"/"client"/"token" this build accepts as scope-filter query
// parameters. Absent (or `scope_filters` absent/empty) means none yet — the
// Spec 108 rows of useScopeQuery's parameter table stay hidden until this
// lists them.
/**
 * Effective telemetry state served on GET /api/v1/status (Spec 109 FR-044a).
 * `source` is where the state came from: an environment variable, the config
 * file, or the unset default (on). `disabled_by` is present only for `env`.
 */
export interface TelemetryState {
  enabled: boolean
  source: 'env' | 'config' | 'default'
  disabled_by?: string
}

export interface StatusResponse {
  edition: string
  running: boolean
  routing_mode: string
  default_instructions?: string
  activation?: { first_real_tool_call_ever?: boolean }
  // Spec 109 FR-044a: omitted for scoped callers and by cores that predate it.
  telemetry?: TelemetryState
  features?: { scope_filters?: string[] }
}

export interface ServerTokenMetrics {
  total_server_tool_list_size: number
  average_query_result_size: number
  saved_tokens: number
  saved_tokens_percentage: number
  per_server_tool_list_sizes: Record<string, number>
  // Spec 109-k: true while average_query_result_size/saved_tokens are a
  // synthetic simulation rather than derived from a real retrieve_tools call.
  estimated: boolean
}

// Usage statistics aggregate — GET /api/v1/activity/usage (Spec 069).
// Mirrors contracts.UsageAggregateResponse. Per-tool metrics are
// lifetime-cumulative; `window` scopes the timeline + the tool-list membership.
export interface UsageToolStat {
  server: string
  tool: string
  calls: number
  errors: number
  error_rate: number
  blocked: number
  rejected: number                // Spec 093: shed by a concurrency limit; never executed
  total_resp_bytes: number
  avg_resp_bytes: number | null   // null when only legacy 0-byte calls exist
  total_req_bytes: number
  avg_req_bytes: number | null
  sized_calls: number
  // Bucket BOUNDS, not measurements: the true percentile is at or below the
  // value, except in the unbounded overflow bucket, where *_exceeds flips it to
  // a floor. Render through formatLatencyBound (audit finding F22, #1046).
  p50_ms: number
  p50_exceeds: boolean
  p95_ms: number
  p95_exceeds: boolean
  last_used: string
}

export interface UsageOtherBucket {
  tools_folded: number
  calls: number
  total_resp_bytes: number
}

export interface UsageTimeBucket {
  start: string
  calls: number
  errors: number
  total_resp_bytes: number
}

export interface UsageAggregateResponse {
  window: string
  generated_at: string
  freshness_ms: number
  token_source: string              // "bytes" — size-based proxy (FR-006)
  tokens_saved: number              // echoed from ServerTokenMetrics (FR-007)
  tokens_saved_percentage: number
  // Spec 109-k: true while tokens_saved is a synthetic simulation (no real
  // retrieve_tools call observed yet) rather than derived from real usage.
  tokens_saved_estimated: boolean
  tools: UsageToolStat[]
  other?: UsageOtherBucket | null   // present only when list truncated to top-N
  timeline: UsageTimeBucket[]
  // Headline counts for the window, computed server-side as the sum of the
  // timeline above. NOT a sum of `tools`: that list is lifetime-cumulative,
  // upstream-only and truncated to top-N. Same population as
  // ActivitySummaryResponse.call_count (audit finding F1, #1046).
  total_calls: number
  total_errors: number
}

export type UsageWindow = '24h' | '7d' | 'all'
export type UsageSort = 'calls' | 'resp_bytes' | 'error_rate' | 'p95'
export type UsageStatus = 'success' | 'error' | 'blocked' | 'rejected'

export interface ToolCallRecord {
  id: string
  server_id: string
  server_name: string
  tool_name: string
  arguments: Record<string, any>
  response?: any
  error?: string
  duration: number  // nanoseconds
  timestamp: string  // ISO 8601 date string
  config_path: string
  request_id?: string
  metrics?: TokenMetrics  // Token usage metrics (optional for older records)
  parent_call_id?: string  // Links nested calls to parent code_execution
  execution_type?: string  // "direct" or "code_execution"
  mcp_session_id?: string  // MCP session identifier
  mcp_client_name?: string  // MCP client name from InitializeRequest
  mcp_client_version?: string  // MCP client version
  annotations?: ToolAnnotation  // Tool behavior hints snapshot
}

export interface GetToolCallsResponse {
  tool_calls: ToolCallRecord[]
  total: number
  limit: number
  offset: number
}

export interface GetToolCallDetailResponse {
  tool_call: ToolCallRecord
}

export interface GetServerToolCallsResponse {
  server_name: string
  tool_calls: ToolCallRecord[]
  total: number
}

// Session response types
export interface GetSessionsResponse {
  sessions: MCPSession[]
  total: number
  limit: number
  offset: number
}

export interface GetSessionDetailResponse {
  session: MCPSession
}

// Spec 124: work sessions and their failure timeline. Field for field the
// shapes of internal/contracts/work_sessions.go.

/** The last failure of a work session. */
export interface WorkSessionFailure {
  at: string  // RFC 3339
  error_class?: string
  error_code?: string
  server?: string
  tool?: string
  /** At most 200 characters; never argument or response bodies. */
  reason?: string
  /** True when the failure was a refusal by MCPProxy itself. */
  policy_block?: boolean
}

/** One agent's run of work, as the caller is allowed to see it. */
export interface WorkSession {
  id: string
  token_name?: string
  client_id?: string
  client_name?: string
  /** Basename of the client's workspace, when it disclosed one. */
  project_name?: string
  surface?: string
  run_name?: string
  /** Administrators only. */
  profile?: string
  profile_source?: ProfileSource
  status: 'active' | 'ended'
  started_at: string
  last_activity_at: string
  ended_at?: string
  duration_ms: number
  /** Lifetime counts. `policy_blocks` are included in `failures`. */
  attempts: number
  failures: number
  policy_blocks: number
  /** Failures whose rows are still in the log: what the timeline can navigate. */
  stored_failures: number
  first_failure_at?: string
  last_failure?: WorkSessionFailure
  /** Administrators only. */
  connection_count?: number
  truncated_start_at?: string
  rebuilt?: boolean
  ownerless?: boolean
}

export interface WorkSessionListResponse {
  sessions: WorkSession[]
  total: number
  limit: number
  offset: number
}

export type WorkSessionTimelineKind =
  | 'call'
  | 'internal_call'
  | 'policy_decision'
  | 'prompt'
  | 'upstream_event'
  // Synthetic rows derived from the session: they carry `at` and no activity.
  | 'session_start'
  | 'session_end'
  | 'other'

export interface WorkSessionTimelineRow {
  /** Position in the caller's view of the timeline. */
  index: number
  kind: WorkSessionTimelineKind
  at: string
  /** The counted row of a failed attempt. */
  failed?: boolean
  /** A refusal by MCPProxy itself. */
  policy_block?: boolean
  /** Retention removed the argument and response bodies to keep the row. */
  bodies_removed?: boolean
  /** An upstream event from before the session started, still unresolved then. */
  precedes_session?: boolean
  /** The stored row; absent on a session_start or session_end row. */
  activity?: ActivityRecord
  /**
   * On a call made through call_tool_read / _write / _destructive: the row
   * stored for that built-in call, folded into this one (the timeline shows the
   * call once). Its duration is the time the whole call took; with bodies, its
   * response is what the variant recorded.
   */
  call_tool?: ActivityRecord
  /** Retention removed the bodies of the call_tool row to keep it. */
  call_tool_bodies_removed?: boolean
}

export interface WorkSessionTimelineResponse {
  session: WorkSession
  rows: WorkSessionTimelineRow[]
  /** Index of the row the page is positioned at. */
  position: number
  total_rows: number
  /** 1-based number of the failure at or before the position (0 when none). */
  failure_index: number
  failure_total: number
  lifetime_failures: number
  earlier_failures_not_stored?: boolean
  has_before: boolean
  has_after: boolean
}

/** Query of GET /api/v1/work-sessions. */
export interface WorkSessionListParams {
  failed?: boolean
  include_blocked?: boolean
  token?: string
  client?: string
  profile?: string
  run?: string
  error_class?: string
  since?: string
  until?: string
  sort?: 'last_activity' | 'last_failure'
  limit?: number
  offset?: number
}

/** Query of GET /api/v1/work-sessions/{id}/timeline. */
export interface WorkSessionTimelineParams {
  /** `first_failure` (default), `failure:<n>`, `row:<activity id>` or `end`. */
  at?: string
  before?: number
  after?: number
  include_bodies?: boolean
}

// Configuration management types
export interface ValidationError {
  field: string
  message: string
}

export interface ConfigApplyResult {
  success: boolean
  applied_immediately: boolean
  requires_restart: boolean
  restart_reason?: string
  validation_errors?: ValidationError[]
  changed_fields?: string[]
  /** Saved fields the environment overrides, with the value still in effect. */
  overridden_by_environment?: Record<string, number>
}

export interface GetConfigResponse {
  config: any  // The full configuration object
  config_path: string
  // Dotted paths of the settings the config file itself sets; every other
  // setting is at its default.
  file_keys?: string[]
}

export interface ValidateConfigRequest {
  config: any
}

export interface ValidateConfigResponse {
  valid: boolean
  errors?: ValidationError[]
}

export interface ApplyConfigRequest {
  config: any
}

// Registry browsing types (Phase 7)

export interface Registry {
  id: string
  name: string
  description: string
  url: string
  servers_url?: string
  tags?: string[]
  protocol?: string
  count?: number | string
  // MCP-866: trust tag — "official/trusted" for built-in defaults,
  // "custom/unverified" for user-added sources. Derived server-side from
  // membership in the default set, never from self-assertion in config.
  provenance?: string
  // Convenience boolean mirror of provenance === "official/trusted".
  trusted?: boolean
}

// MCP-866 trust-tag constants (mirror config.RegistryProvenance*).
export const REGISTRY_PROVENANCE_OFFICIAL = 'official/trusted'
export const REGISTRY_PROVENANCE_CUSTOM = 'custom/unverified'

// RegistrySummary is the slim projection returned by POST /api/v1/registries
// (add-source). Mirrors contracts.RegistrySummary.
export interface RegistrySummary {
  id: string
  name: string
  url?: string
  servers_url?: string
  protocol?: string
  provenance?: string
  trusted?: boolean
}

export interface NPMPackageInfo {
  exists: boolean
  install_cmd: string
}

export interface RepositoryInfo {
  npm?: NPMPackageInfo
  // Future: pypi, docker_hub, etc.
}

// RequiredInput declares an env var / key a server needs before it can run.
// Spec 070: detected server-side (explicit registry fields + ${VAR} heuristic)
// and used by the Web UI to prompt the user before adding. Mirrors
// registries.RequiredInput.
export interface RequiredInput {
  name: string
  description?: string
  secret?: boolean
}

export interface RepositoryServer {
  id: string
  name: string
  description: string
  url?: string  // MCP endpoint for remote servers only
  source_code_url?: string  // Source repository URL
  install_cmd?: string  // Installation command (matches backend contracts.RepositoryServer)
  connect_url?: string  // Alternative connection URL (matches backend contracts.RepositoryServer)
  updatedAt?: string
  createdAt?: string
  registry?: string  // Which registry this came from
  repository_info?: RepositoryInfo  // Detected package info
  required_inputs?: RequiredInput[]  // Spec 070: env/keys the user must supply before add
}

export interface GetRegistriesResponse {
  registries: Registry[]
  total: number
}

export interface SearchRegistryServersResponse {
  registry_id: string
  servers: RepositoryServer[]
  total: number
  query?: string
  tag?: string
}

// Catalog (Spec 109 FR-060/061), GET /api/v1/catalog/search. Mirrors
// registries.CatalogResult — a DTO distinct from RepositoryServer/ServerEntry;
// see contracts/rest-api.md#catalog.
export interface CatalogPopularity {
  stars?: number
  installs?: number
}

export interface CatalogInstall {
  url?: string
  command?: string
  args?: string[]
}

export interface CatalogInput {
  name: string
  description?: string
  secret_like: boolean
}

export interface CatalogResult {
  source: string
  id: string
  title: string
  publisher?: string
  verified: boolean
  official: boolean
  popularity?: CatalogPopularity
  description: string
  transport: 'http' | 'stdio'
  install: CatalogInstall
  required_inputs?: CatalogInput[]
  source_code_url?: string
  added: boolean
  /** Unique visible installed server selected by the backend before redaction. */
  added_server_name?: string
  /**
   * True when this hit came from the source's cached listing because its live
   * search failed (Spec 109 D35). The source is then also in `unavailable`.
   */
  from_cache?: boolean
  /** Helper processes adding this entry also adds and starts (built-in recipes only). */
  services?: ServiceConfig[]
}

export interface CatalogSourceError {
  source: string
  reason: string
  /** "cached_listing" when the hits for this source came from its cached listing. */
  fallback?: 'cached_listing'
  /** RFC 3339: when that cached listing was last refreshed. */
  cached_at?: string
}

export interface CatalogSections {
  official: CatalogResult[]
  popular: CatalogResult[]
}

export interface CatalogSearchResponse {
  query: string
  results: CatalogResult[]
  sections: CatalogSections | null
  unavailable: CatalogSourceError[]
}

// Activity Log types (RFC-003)

// Every value ACTIVITY_TYPE_LABELS (utils/activity.ts) knows a label for —
// that map's own comment (#1065) already flags the drift risk of hand-copying
// this list a second time; this union had fallen behind it (missing five
// backend types), which is what let `row.activity.type === 'tool_quarantine_change'`
// (Spec 109-k's quarantine-batch fold) fail as "no overlap" at compile time.
export type ActivityType =
  | 'tool_call'
  | 'internal_tool_call'
  | 'system_start'
  | 'system_stop'
  | 'config_change'
  | 'policy_decision'
  | 'quarantine_change'
  | 'server_change'
  /**
   * Spec 098: one executed required-tools preflight. Set-scoped, not
   * server-scoped — server_name/tool_name are empty and the verdict,
   * requested-id count and per-tool reason codes live in `metadata`
   * ({verdict, ids_count, reasons{code:count}, per_tool[{id,status,reason?}]}).
   */
  | 'preflight'
  /** Spec 032, tool-level quarantine state change. */
  | 'tool_quarantine_change'
  /** Spec 077. */
  | 'security_scan'
  /** Spec 074, server edition only. */
  | 'credential_broker'
  | 'prompt_get'
  /** Spec 139: an aggregated upstream resources/read. */
  | 'resource_read'
  /** Spec 108: a client binding, credential rotation or forget. */
  | 'profile_change'
  /** Spec 124: an upstream server's connection was lost or restored, its process exited, its OAuth refresh failed or it needs a new login. */
  | 'upstream_event'
  /** Spec 125: a skill's approval state change (administrator-only). */
  | 'skill_quarantine_change'
  | 'instructions_change'
  /** Spec 125: an agent searched, loaded or read a skill (never carries the skill text). */
  | 'skill_access'
  /** #1964: an upstream server asked the calling client for elicitation, sampling or roots. */
  | 'client_request'
  /** Spec 137: a tool title was approved (administrator-only; carries the title text). */
  | 'tool_title_approved'
  /** Spec 137: a tool title is withheld until reviewed (administrator-only; carries the title text). */
  | 'tool_title_withheld'
  /** Spec 149: one attempt to change the policy document (administrator-only). */
  | 'policy_change'

export type ActivitySource = 'mcp' | 'cli' | 'api'

/**
 * Closed activity-status vocabulary. 'rejected' (Spec 093) means the call was
 * shed by a concurrency limit before it reached the upstream — proxy
 * backpressure, not an upstream failure.
 */
export type ActivityStatus = 'success' | 'error' | 'blocked' | 'rejected'

/** Spec 093: machine-readable cause of a rejection (activity metadata). */
export type RejectionReason = 'queue_full' | 'queue_timeout'
/** Spec 093: which limiter tier shed the call (activity metadata). */
export type RejectionScope = 'server' | 'global'

/** Spec 149 FR-024: one policy write attempt. */
export interface ActivityPolicyChange {
  door: string
  outcome: string
  actor_kind?: string
  actor_name?: string
  base?: number
  revision?: number
  label?: string
  summary?: Record<string, unknown>
  proposal_id?: string
  error?: string
}

/**
 * Spec 149 FR-021: the rule that refused a call (policy_decision rows). The row
 * id is the decision id. Absent for a scoped reader that may not see the rule:
 * that reader gets only block_reason `blocked_by_policy`.
 */
export interface ActivityPolicyRule {
  profile: string
  rule_id: string
  effect: string
  step: string
  reason: string
  revision: number
  arg_path?: string
  matcher_kind?: string
  /** False when the stored arguments were masked, capped or stripped. */
  args_complete: boolean
  door?: string
}

/**
 * Spec 149 FR-021b: what let a call through (tool_call rows of calls that were
 * sent). `rule_id` is absent when no allow rule decided and the tool's tier
 * did. Absent as a whole when no profile applied, on older rows, and for a
 * reader that may not see the rule.
 */
export interface ActivityPolicyAdmission {
  profile: string
  rule_id?: string
  effect?: string
  step: string
  /** allowed_by_rule, within_max_tier or approved. */
  reason: string
  revision: number
  arg_path?: string
  matcher_kind?: string
  /** The tool's tier under the profile, and the profile's cap when it has one. */
  tier?: string
  max_tier?: string
  door?: string
}

export interface ActivityRecord {
  id: string
  type: ActivityType
  source?: ActivitySource
  server_name?: string
  tool_name?: string
  arguments?: Record<string, any>
  response?: string
  response_truncated?: boolean
  status: ActivityStatus
  error_message?: string
  duration_ms?: number
  /** Measured run time in microseconds; present only when the call was measured (0 allowed). */
  duration_us?: number
  timestamp: string
  session_id?: string
  /** Spec 082: one client, one project, across reconnects. Absent on pre-082 records. */
  work_session_id?: string
  /** Attempt id: every row of one tool-call attempt carries it (Spec 124 D2). */
  request_id?: string
  /** X-Request-Id of the REST request that wrote the row; absent for /mcp. `?request_id=` matches it too. */
  transport_request_id?: string
  /** Spec 149: present on policy_change rows (administrators only). */
  policy_change?: ActivityPolicyChange
  /** Spec 149: present on a refusal a policy rule decided, when the reader may see the rule. */
  policy_rule?: ActivityPolicyRule
  /** Spec 149 FR-021b: what let the call through, when the reader may see it. */
  policy_admission?: ActivityPolicyAdmission
  /**
   * Correlation id of the parent `code_execution` call this record was
   * dispatched from — equal to the parent record's `request_id`. Present only on
   * sandboxed sub-calls; a top-level call omits it. Navigate parent → children
   * with `?parent_id=<parent request_id>`, child → parent with
   * `?request_id=<child parent_id>`.
   */
  parent_id?: string
  metadata?: Record<string, any>
  /**
   * Spec 028: caller identity — 'admin' | 'agent', plus 'user' | 'admin_user' on
   * the server edition. Absent on records written without an auth context, and
   * blanked for a scoped caller on rows it did not make.
   */
  auth_type?: 'admin' | 'agent' | 'user' | 'admin_user'
  /** Spec 028: agent token name when auth_type is "agent". */
  agent_name?: string
  // Spec 108 FR-029: the profile, client and token IN EFFECT when the call ran,
  // stamped at emit time. All absent on records that predate Spec 108.
  profile?: string
  profile_source?: ProfileSource
  client_id?: string
  /** The self-reported clientInfo.name: advisory, never authoritative. */
  client_name?: string
  token_name?: string
  /** Why a profile refused the call (activity of status "blocked"). */
  block_reason?: ProfileBlockReason
  /** A blocking policy_decision recorded next to the tool_call row of the same attempt (Spec 124 D2): not an attempt of its own. */
  companion?: boolean
  /** Spec 113-c: what failed on an errored tool call. Absent on success and on pre-113 records. */
  error_class?:
    | 'network'
    | 'timeout'
    | 'http'
    | 'jsonrpc'
    | 'tool_error'
    | 'session_terminated'
    | 'auth'
    | 'proxy_policy'
    | 'proxy_internal'
    | 'cancelled'
  /** Spec 113-c: whose fault the failure is. */
  fault_domain?: 'upstream' | 'proxy' | 'client'
  /** Spec 113-c: upstream HTTP status when known (non-2xx). */
  upstream_http_status?: number
  // Spec 026: Sensitive data detection fields
  has_sensitive_data?: boolean
  detection_types?: string[]
  max_severity?: 'critical' | 'high' | 'medium' | 'low'
}

export interface ActivityListResponse {
  activities: ActivityRecord[]
  total: number
  limit: number
  offset: number
}

export interface ActivityDetailResponse {
  activity: ActivityRecord
}

export interface ActivityTopServer {
  name: string
  count: number
}

export interface ActivityTopTool {
  server: string
  tool: string
  count: number
}

// Spec 109 FR-013: every server with a call in the period (unlike
// top_servers, which is capped at 5 and carries no error counts). Used by the
// server card's 24h stats line and the macOS Servers rows.
export interface ActivityPerServer {
  name: string
  calls: number
  // Failed calls, policy blocks excepted.
  errors: number
  // Calls MCPProxy's own policy refused (quarantine, a profile, a token, a
  // limit). Absent from cores older than v0.76.0.
  blocked?: number
  last_call_at: string
}

export interface ActivitySummaryResponse {
  period: string
  total_count: number
  success_count: number
  error_count: number
  blocked_count: number
  rejected_count: number
  // Rows whose status is outside the tool-call vocabulary — a quarantine
  // change's action, a policy decision's verdict. Present so that
  // success + error + blocked + rejected + other == total_count, which is what
  // makes the status tiles a partition instead of four numbers that add up to
  // less than the denominator printed beside them (audit finding F2, #1046).
  other_count: number
  // total_count is how many ROWS the log has in the period; call_count is how
  // many of them are calls the user made (the rest — system starts, security
  // scans, quarantine auto-approvals, management chatter — are events). The
  // Usage tab counts the second population, so the header must label the two
  // apart or the same instance reports different totals on two screens
  // (audit finding F1/F24, #1046).
  call_count: number
  call_error_count: number
  top_servers?: ActivityTopServer[]
  top_tools?: ActivityTopTool[]
  per_server?: ActivityPerServer[]
  start_time: string
  end_time: string
}

// Agent Token types (Spec 028)

export interface AgentTokenInfo {
  name: string
  token_prefix: string
  allowed_servers: string[]
  permissions: string[]
  expires_at: string
  created_at: string
  last_used_at: string | null
  revoked: boolean
  // Spec 108-f: a pinned token's profile, the token kind ("agent" or a
  // per-client credential), the owning client for "client" rows, the binding
  // mode for client rows and whether the scope is the legacy allowed_servers /
  // permissions pair rather than a profile.
  profile_pin?: string
  kind?: 'agent' | 'client'
  client_id?: string
  profile_mode?: 'locked' | 'switchable'
  legacy_scope?: boolean
  // Spec 115 lifecycle fields: when the token was revoked, who issued it, its
  // stated (unenforced) purpose, whether it is a task lease (<= 24 h at issue)
  // and whether its profile still exists.
  revoked_at?: string | null
  issuer?: CredentialIssuer | null
  purpose?: string
  lease?: boolean
  profile_state?: 'ok' | 'dangling' | 'none'
}

// Who issued a credential (Spec 115): the actor kind and the surface.
export interface CredentialIssuer {
  actor_kind: string
  actor_name?: string
  surface: string
}

export interface CreateAgentTokenRequest {
  name: string
  // Spec 108-i: with a profile the body is {name, profile, expires_in} and the
  // server defaults the scope; the legacy body keeps the two scope fields.
  profile?: string
  allowed_servers?: string[]
  permissions?: string[]
  expires_in?: string
}

export interface CreateAgentTokenResponse {
  name: string
  token: string
  allowed_servers: string[]
  permissions: string[]
  expires_at: string
  created_at: string
}

// Import server configuration types

export interface ImportSummary {
  total: number
  imported: number
  skipped: number
  failed: number
}

// ImportFieldPreview types mirror httpapi.EnvFieldPreview / HeaderFieldPreview
// (Spec 109 FR-064/065): never the raw value, only presence + two booleans a
// surface uses to default the Value/Secret toggle.
export interface ImportEnvFieldPreview {
  name: string
  value_present: boolean
  secret_like: boolean
  empty_or_placeholder: boolean
}

export interface ImportHeaderFieldPreview {
  name: string
  value_present: boolean
  secret_like: boolean
  empty_or_placeholder: boolean
}

export interface ImportedServer {
  name: string
  protocol: string
  url?: string
  command?: string
  args?: string[]
  source_format: string
  original_name: string
  fields_skipped?: string[]
  warnings?: string[]
  // FR-064 preview enrichment (contracts/rest-api.md "Import preview").
  summary?: string
  tags?: string[]
  env?: ImportEnvFieldPreview[]
  headers?: ImportHeaderFieldPreview[]
}

export interface SkippedServer {
  name: string
  reason: string
}

export interface FailedServer {
  name: string
  error: string
}

export interface ImportResponse {
  format: string
  format_name: string
  summary: ImportSummary
  imported: ImportedServer[]
  skipped: SkippedServer[]
  failed: FailedServer[]
  warnings: string[]
}

// Connect feature types (client registration)

// API returns a flat array of ClientStatus objects in the data field
export type ConnectStatusResponse = ClientStatus[]

export interface ClientSessionPresence { id: string; work_session_id?: string; started_at: string; last_activity: string; from?: ClientAddress }
// Spec 108-f: a Clients row is Spec 109's presence fields plus the credential
// and binding fields. The 108 fields are optional here so code written against
// the 109 shape (and its fixtures) keeps compiling.
// Spec 132: one credential of a client. A browser login carries what the client
// reported about itself, so every string in it is untrusted text.
export interface ClientCredential {
  kind: 'api_key' | 'browser_login'
  prefix?: string
  grant_id?: string
  state: string // api_key: active|expired|revoked; browser_login: active|lapsed|revoked
  expires_at?: string | null
  approved_at?: string | null
  last_used_at?: string | null
  reported_name?: string
  redirect_host?: string
  observed_name?: string
  name_mismatch?: boolean
}
export interface RevokeCredentialResponse { changed: boolean }

export type ClientPresence = Omit<ClientView, 'credential_state' | 'blocked_24h' | 'last_seen'> & {
  // Spec 132: present only once browser login was used on this install.
  credentials?: ClientCredential[]
  browser_login_disabled?: boolean
  last_seen?: string | null
  credential_state?: CredentialState
  blocked_24h?: number
  // Spec 115 lifecycle fields of the client's credential record.
  revoked_at?: string | null
  issuer?: CredentialIssuer | null
  purpose?: string
  lease?: boolean
  profile_state?: 'ok' | 'dangling' | 'none'
}
export interface ClientsResponse { clients: ClientPresence[]; routing?: RoutingInfo; warnings?: ClientWarning[] }

// AccessState classifies a per-client config content access (Spec 075). The
// stat-only overall listing leaves it 'unknown' (no eager read); the on-demand
// per-client GET / connect / disconnect paths resolve it to one of the others.
export type AccessState = 'unknown' | 'accessible' | 'absent' | 'denied' | 'malformed'

export interface ClientStatus {
  id: string
  name: string
  config_path: string
  // Spec 109-b FR-037: the presentation-safe version of config_path.
  display_path?: string
  exists: boolean
  connected: boolean
  supported: boolean
  reason?: string
  note?: string
  bridge?: boolean
  icon: string
  server_name?: string
  // Spec 075 (additive): per-client content access classification and, when
  // access_state === 'denied', actionable remediation text (the macOS App-Data
  // privacy fix including the exact tccutil reset command).
  access_state?: AccessState
  remediation?: string
  // Spec 108 FR-025: what the client's entry carries — client | admin_key |
  // none | revoked | expired — or 'unknown' in the stat-only listing, which
  // never reads a config. Absent when the client is not connected.
  // Administrator-only, like the rest of the connect reads.
  credential_state?: CredentialState
  // Every config location the existence check consults, highest precedence
  // first (e.g. OpenCode's opencode.jsonc then opencode.json).
  checked_paths?: string[]
  // This instance's own MCP endpoint. Config-derived, so it is present on both
  // the stat-only listing and the on-demand per-client read.
  proxy_url?: string
  // Spec 132: the client passed a real-client check of the browser login flow
  // (registry property), and whether Connect would accept auth=oauth right now
  // (supported AND mcp_oauth_enabled on AND personal edition). A UI offers the
  // choice only for `browser_login_available`. `auth` is 'oauth' when the
  // client's existing entry holds the sign-in address.
  supports_browser_login?: boolean
  browser_login_available?: boolean
  auth?: 'oauth'
  // The endpoint the client's existing entry actually points at, projected
  // through the same sanitizer as a connect preview's entry summary: scheme,
  // host and path only (query — the ?apikey= carrier — userinfo and fragment
  // are dropped). Resolved only by the on-demand read.
  registered_url?: string
  // How registered_url relates to proxy_url. `connected` only ever meant "an
  // mcpproxy-shaped entry exists", and an entry merely NAMED mcpproxy counts —
  // so a row can be connected to a different instance entirely (audit F18).
  endpoint_match?: EndpointMatch
  // The client-specific action needed after a Connect write.
  reload_hint?: string
}

// How a client's registered endpoint relates to this instance (audit F18).
export type EndpointMatch = 'this' | 'other' | 'unknown'

// Spec 108-c2: what a connect or a connect preview may ask for.
export interface ConnectOptions {
  profile?: string
  mode?: 'locked' | 'switchable'
  keyless?: boolean
  // Spec 132: 'oauth' writes only the client's browser sign-in address. Omitted
  // (never 'key') for the default, so an API-key connect sends what it always sent.
  auth?: 'oauth'
  precondition_token?: string
}

export interface ConnectResult {
  success: boolean
  client: string
  config_path: string
  backup_path?: string
  server_name: string
  action: string
  message: string
  error?: string
  display_path?: string
  reload_hint?: string
  // Spec 108 FR-024: the masked per-client credential the write embedded
  // (`mcp_cli_••••`, never the secret), its token name and binding. Empty for a
  // keyless entry. `rotation` is 'finalized' when a reconnect replaced an
  // active credential's secret; `credential_revoked` names the credential an
  // undo or a disconnect revoked; `credential_revoke_error` is set when a
  // disconnect removed the entry but the revoke failed.
  credential?: string
  token_name?: string
  profile?: string
  mode?: 'locked' | 'switchable'
  keyless?: boolean
  auth?: 'oauth'
  auth_note?: string
  rotation?: string
  credential_revoked?: string
  credential_revoke_error?: string
}

// Spec 078 US1: the exact change a connect would make, returned WITHOUT writing
// the file or creating a backup. entry/entry_text carry a MASKED apikey;
// contains_api_key flags that a credential is written; entry_exists marks the
// overwrite (force) case; access_state degrades per Spec 075.
export interface ConnectPreview {
  client: string
  config_path: string
  display_path?: string
  format: 'json' | 'toml'
  server_key: string
  server_name: string
  entry: Record<string, unknown>
  entry_text: string
  entry_exists: boolean
  // Always false since Spec 108: connect never writes the admin API key.
  contains_api_key: boolean
  // Spec 108: the masked per-client credential the write would embed
  // (`mcp_cli_••••`) and the requested binding (profile '' = All servers).
  credential?: string
  profile?: string
  mode?: 'locked' | 'switchable' | ''
  keyless?: boolean
  // Spec 108-c2: the connect TOCTOU guard; a write sends it back.
  precondition_token?: string
  bridge?: boolean
  access_state?: AccessState
  // Spec 132: 'oauth' when this preview shows the browser sign-in address (no
  // credential); `auth_note` says what the write leaves alone (an existing API key).
  auth?: 'oauth'
  auth_note?: string
  browser_login_available?: boolean
}

// Onboarding wizard types (Spec 046)
export interface OnboardingState {
  engaged: boolean
  first_shown_at?: string
  engaged_at?: string
  connect_step_status?: '' | 'completed' | 'skipped'
  server_step_status?: '' | 'completed' | 'skipped'
  client_connected_at?: Record<string, string>
}

export interface OnboardingStateResponse {
  has_connected_client: boolean
  has_configured_server: boolean
  connected_client_count: number
  connected_client_ids: string[]
  configured_server_count: number
  state: OnboardingState
  should_show_wizard: boolean
  // Spec 046 v2 — passive Verify tab + sidebar badge
  first_mcp_client_ever: boolean
  mcp_clients_seen_ever: string[]
  incomplete_tab_count: number
  has_usable_server: boolean
  usable_servers: string[]
}

export interface OnboardingMarkRequest {
  engaged?: boolean
  connect_step_status?: '' | 'completed' | 'skipped'
  server_step_status?: '' | 'completed' | 'skipped'
  mark_shown?: boolean
}

// Spec 109-g: the review API is intentionally separate from the ordinary
// tools list.  Definitions come from an untrusted upstream and must be
// rendered as text by every caller.
export interface ReviewScan {
  verdict: 'dangerous' | 'warnings' | 'clean' | 'not_scanned' | string
  risk_score?: number
  report_id?: string
  scanned_at?: string
  /** Whether the verdict describes the definitions on screen (Spec 109 fix-review-screen). */
  coverage?: 'current' | 'stale' | 'not_captured' | 'tools_not_scanned' | 'scanning' | 'none' | string
  tools_scanned?: number
  /** Captured tools whose current definition the scan did not cover (coverage `stale`). */
  unscanned_tools?: string[]
}

export interface ReviewQueueRow {
  server: string
  /** skill_review (Spec 125): the server's only owed review is held skills. instructions_review (Spec 146): a row the Web UI adds for held instructions alone. */
  kind: 'server_review' | 'tool_review' | 'skill_review' | 'instructions_review' | string
  quarantined: boolean
  /** Configured enabled state; absent on an older core (treat as enabled). */
  enabled?: boolean
  tools_captured?: number
  tier_counts?: Record<string, number>
  pending?: number
  changed?: number
  /** Held skills (Spec 125). Administrator-only: absent for a scoped caller. */
  skills_pending?: number
  skills_changed?: number
  /** Tools whose title waits for review (Spec 137). */
  titles_pending?: number
  /** Spec 146: set by the Web UI (never sent by the core) when the server has an instructions_review attention item. */
  instructions_review?: boolean
  scan?: ReviewScan
  since?: string
}

export interface ReviewQueueResponse { count: number; servers: ReviewQueueRow[] }

export interface ReviewToolPrevious {
  description: string
  input_schema?: unknown
  output_schema?: unknown
  annotations?: Record<string, unknown> | null
}

export interface ReviewToolDiff {
  description?: string
  input_schema?: string
  output_schema?: string
  annotations?: string
}

export interface ReviewTitleInvalid { reason: string; preview: string }
export interface ReviewTitleEvidence { reason: string; verdict?: string; signals?: string[] }

export interface ReviewTool {
  name: string
  description: string
  input_schema?: unknown
  output_schema?: unknown
  annotations?: Record<string, unknown> | null
  tier: 'read' | 'write' | 'destructive' | 'unannotated' | 'unknown' | string
  approval_status: 'approved' | 'pending' | 'changed' | string
  disabled: boolean
  scan_verdict: string
  held_reason?: string
  held_signals?: string[]
  /** Fail-closed default selection computed by the core (D43); absent on an older core, which reads as false. */
  default_allowed?: boolean
  previous?: ReviewToolPrevious | null
  diff?: ReviewToolDiff | null
  /** Review fingerprint (Spec 117 PR-2): sent back in expected_hashes to bind an approval to this review. Absent on an older core. */
  current_hash?: string
  /** Spec 137: emitted title, and the administrator-only review state of both titles. */
  title?: string
  title_pending?: boolean
  title_approvable?: boolean
  title_approvable_with_server?: boolean
  approved_title?: string
  pending_title?: string
  title_invalid?: ReviewTitleInvalid
  title_evidence?: ReviewTitleEvidence
  approved_annotations_title?: string
  pending_annotations_title?: string
  annotations_title_invalid?: ReviewTitleInvalid
  annotations_title_evidence?: ReviewTitleEvidence
}

export interface ServerReviewResponse {
  server: {
    name: string; transport: string; command?: string; url?: string
    /** Launch identity, already redacted by the core (UX-10); never read from the raw server config. */
    args?: string[]; working_dir?: string
    quarantined: boolean; enabled?: boolean; connected?: boolean; readiness?: 'disabled' | 'quarantined' | 'connecting' | 'connected' | 'disconnected' | 'auth_required' | 'error'; trust_mode?: string; source_registry_id?: string; source_registry_provenance?: string; scan?: ReviewScan
    definitions_captured: boolean
    /** Spec 116 FR-017: the reviewed server's identity; sent back as expected_incarnation. */
    generation?: number; incarnation?: number
  }
  tools: ReviewTool[]
}

// ---------------------------------------------------------------------------
// Profiles v3 (Spec 108-i). Response shapes come from contracts.ts.
// ---------------------------------------------------------------------------

/** The editable profile document (PUT /profiles/{name}, POST /profiles, try). */
export interface ProfileConfig {
  name: string
  servers: string[]
  title?: string
  description?: string
  max_tier?: '' | 'read' | 'write' | 'destructive'
  unannotated?: '' | 'deny' | 'as_write' | 'as_read'
  tools?: ProfileToolRules
  code_execution?: boolean
  management_tools?: boolean
  switchable_to?: string[]
  /** Response limit in characters for calls under the profile; absent = inherit the global limit, 0 = no limit. */
  tool_response_limit?: number
  /** Spec 145 FR-020a: send ONLY when the user changed the checkbox (an omitted value leaves the stored switch alone). */
  allow_remote?: boolean
  /** The value the editor loaded (false for a new profile); required next to allow_remote, a stale base is refused with 409 allow_remote_conflict. */
  allow_remote_base?: boolean
}

// ---- Spec 145: remote browser sign-in through the user's own tunnel ----
export interface RemoteOAuthWarning { code: string; message: string; informational?: boolean }
export interface RemoteOAuthStatus {
  enabled: boolean
  public_origin?: string
  marker_present: boolean
  classified_last_24h: Record<string, number>
  refused_last_24h: Record<string, number>
  pending_requests: number
  remote_clients: number
  active_logins: number
  allow_remote_profiles: string[]
  warnings: RemoteOAuthWarning[]
}
export interface RemoteClient {
  client_id: string
  display_name?: string
  profile: string
  created_at: string
  updated_at?: string
  usable: boolean
  /** no_binding | profile_missing | allow_remote_off | not_remote_client | remote_disabled */
  blocked_by?: string
  logins: number
  last_used_at?: string
  resource_path: string
  /** The address to paste into the client (public origin + resource_path); absent while remote mode is off or has no public origin. */
  mcp_url?: string
  /** A desktop app: its sign-in returns to a loopback address on its own computer. */
  native: boolean
}
export interface RemoteSignInRequest {
  request_id: string
  client_id: string
  display_name?: string
  profile?: string
  profile_max_tier?: string
  eligible: boolean
  blocked_by?: string
  redirect_host: string
  reported_name?: string
  requester_address: string
  created_at: string
  expires_at: string
  existing_logins: number
  status: string
  /** The client is a desktop app; redirect_host is a loopback address on its computer. */
  native?: boolean
}
export interface RemoteClientCreate { client_id: string; display_name?: string; profile: string; native?: boolean }

export type ProfileMoved = { clients: string[]; tokens: string[] }
export interface ProfileRenameResult { profile: ProfileView; moved: ProfileMoved }
// ServerRenameResult is the data of POST /api/v1/servers/{id}/rename: per store,
// what moved to the new name and what was purged with the old one.
export interface ServerRenameResult { from: string; to: string; moved: Record<string, number>; purged: Record<string, number>; profiles: string[] }
export interface ProfileDeleteResult { deleted: string; moved: ProfileMoved; anonymous_profile_moved_to?: string }

/** One retrieve_tools hit as POST /profiles/try returns it (consumers read the nested `tool`). */
export interface TryProfileHit {
  score?: number
  tool?: { name?: string; server_name?: string; description?: string; annotations?: unknown } | string
  [key: string]: unknown
}

export interface TryProfileResponse {
  results: Array<TryProfileHit>
  hidden_by_profile: number
  hidden: Array<{ server: string; tool: string; reason: string }>
  hidden_truncated?: boolean
}

/** A client bound to, or a token pinned to, a profile named in a refusal. */
export interface BindingRef { client_id: string; token_name: string; profile: string; mode: string }
/** One fix of a binding-guard refusal (`require_mcp_auth` | `set_anonymous_profile`). */
export interface GuardFix { kind: string; target?: string }

// --- Spec 132: browser login for MCP clients (consent page) ----------------------
// Everything named by the app (`reported_name`, `suggested_new_client`) is
// untrusted text: render it with mustaches, never as HTML.

export interface OAuthBindingView { profile: string; mode: string; revision: string }

export interface OAuthAuthorizationClient {
  id: string
  display_name: string
  exists: boolean
  has_api_key: boolean
  logins: number
  binding?: OAuthBindingView
}

/** `builtin`: a supported built-in client with no API key or login yet; its record is created when the login is exchanged. */
export interface OAuthExistingClient { id: string; display_name: string; binding?: OAuthBindingView; builtin?: boolean }

export interface OAuthGuardVerdict { code: string; bindings: BindingRef[]; fixes: GuardFix[] }

export interface OAuthAuthorization {
  id: string
  status: string
  expires_at: string
  reported_name: string
  redirect_uri: string
  resource: string
  address_kind: 'client' | 'generic'
  client?: OAuthAuthorizationClient
  existing_clients?: OAuthExistingClient[]
  suggested_new_client?: { id: string; display_name: string }
  /** Advice only; present on the generic address when the reported name matches one client (a tie between known client names is broken by recent presence, then the registry's preferred client). */
  suggested_client?: { id: string; matched: 'id' | 'display_name' | 'known_name' }
  profiles: Array<{ name: string }>
  profile_required: boolean
  previous_login?: { grant_id: string; client_id: string; approved_at: string }
  /** The newest live login of this registration under each client. */
  previous_logins?: Array<{ grant_id: string; client_id: string; approved_at: string }>
  guard: OAuthGuardVerdict | null
}

export interface OAuthApprovalBody {
  client?: { id?: string; new?: { id: string; display_name?: string } }
  /** Omitted = not chosen; '' = All servers. */
  profile?: string
  mode?: 'locked' | 'switchable'
  binding_revision?: string
  replace_grant?: string
}

export interface OAuthPreview {
  complete: boolean
  access?: { client: string; profile: string; mode: string; same_access_as_existing_client: boolean }
  guard: OAuthGuardVerdict | null
}

export interface OAuthDecision { redirect_url: string }

export interface BulkAssignResponse {
  moved: string[]
  skipped: Array<{ client_id: string; code: string; error?: string }>
}

export interface CustomClientResponse {
  client: ClientView
  credential: string
  snippet: { generic_http: string; header_name: string }
}

export interface RotateResponse {
  client: ClientView
  connect?: ConnectResult
  credential?: string
  snippet?: { generic_http: string; header_name: string }
  rotation: { state: RotationState }
}

export interface UpgradeRow {
  client_id: string
  display_name: string
  display_path?: string
  diff: Record<string, unknown>
  credential: string
  profile: string
  mode: string
  precondition_token: string
  error?: string
}
export interface UpgradePreview {
  preview: UpgradeRow[]
  precondition_token: string
  guard?: { code: string; bindings: BindingRef[]; fixes: GuardFix[] }
  next_step?: string
}
export interface UpgradeApplyResult {
  upgraded: string[]
  failed: Array<{ client_id: string; error: string }>
  next_step?: string
}

export interface ForgetClientResponse { revoked: string; disconnected: boolean; disconnect_error?: string }

export interface ExplainSubjectQuery {
  tool: string
  client?: string
  token?: string
  profile?: string
  anonymous?: boolean
}

// Spec 125 (skills over MCP, PR-4a): hand-written mirrors of
// internal/contracts/skills.go. The routes are administrator-only. Every text
// field below was written by an upstream server and is shown as inert text.
export interface SkillFileInfo {
  path: string
  size: number
  digest: string
  text: boolean
}

export interface SkillScanFinding {
  file: string
  offset: number
  rule: string
  severity: string
  evidence: string
}

export interface SkillScanInfo {
  verdict: string
  complete: boolean
  incomplete: string
  scanned_at?: string
  findings_truncated: boolean
  findings: SkillScanFinding[]
}

export type SkillStatus = 'pending' | 'approved' | 'changed' | 'unusable'

export interface SkillEntry {
  id: string
  uri: string
  path: string
  name: string
  description: string
  status: SkillStatus | string
  blocked: boolean
  listed: boolean
  available: boolean
  unusable_reason: string
  current_hash: string
  approved_hash: string
  approved_at?: string
  approved_by: string
  approved_files?: SkillFileInfo[]
  files: SkillFileInfo[]
  total_size: number
  scan: SkillScanInfo
}

export interface SkillsListResponse {
  enabled: boolean
  incarnation: number
  server?: string
  supported: boolean
  expose_skills: boolean | null
  last_refresh: string | null
  error: string
  truncated: boolean
  skills: SkillEntry[]
}

export interface SkillContentResponse {
  text: string
  offset: number
  next_offset?: number
  size: number
  digest: string
}

export type SkillCopy = 'current' | 'approved'

/** A response of the skills routes: a failure also carries the body's stable error_code. */
export type SkillsResponse<T> = APIResponse<T> & { errorCode?: string }

/** A service: a long-running helper process mcpproxy keeps running for the servers whose depends_on names it (config "services"). */
export interface ServiceConfig {
  name: string
  /** Program to run; empty when image is set. */
  command?: string
  /** Arguments for command; with image, the container's command. */
  args?: string[]
  env?: Record<string, string>
  working_dir?: string
  /** Run this container image with docker instead of command. */
  image?: string
  /** Published ports: "8080", "8888:8080" or "0.0.0.0:8888:8080" (127.0.0.1 when no address). */
  ports?: string[]
  /** Volumes as docker run -v takes them. */
  volumes?: string[]
  /** Command run in the container to tell it is ready. */
  health_cmd?: string
  ready_url?: string
  enabled?: boolean
  /** Keep it running while enabled, even when no enabled server depends on it. */
  always_on?: boolean
  /** Services that must be running before this one starts. */
  depends_on?: string[]
}

export type ServiceState = 'disabled' | 'idle' | 'starting' | 'running' | 'restarting'

/** What a container image declares, for the service form. */
export interface ServiceImageInfo {
  /** Exposed ports, such as "6333/tcp". */
  ports: string[]
  /** The image's own health check command; empty when it has none. */
  health_check?: string
  /** False when read from the registry, which does not tell the health check. */
  health_check_known: boolean
}

export interface ServiceStatus {
  name: string
  state: ServiceState
  pid?: number
  started_at?: string
  ready_at?: string
  restarts: number
  last_error?: string
  next_start_at?: string
  /** The service in depends_on this one waits for before it starts. */
  waiting_for?: string
}

export interface ServiceView extends ServiceConfig {
  enabled: boolean
  status: ServiceStatus
  /** The servers whose depends_on names this service. Read-only: set on each server. */
  used_by: string[]
  /** The services whose depends_on names this service. */
  needed_by?: string[]
}
// Spec 146: reviewed upstream server instructions (administrator-only REST,
// GET /api/v1/servers/{id}/instructions). Every text here was written by an
// upstream server: render it as plain text only.
export interface InstructionsCopy {
  text: string
  hash: string
  approved_at?: string
  approved_by?: string
}

export interface InstructionsCurrent {
  /** Empty for an unusable (oversize) text; hash and bytes are always kept. */
  text: string
  hash: string
  bytes: number
}

export interface InstructionsFinding {
  rule: string
  severity: string
  evidence?: string
  signals?: string[]
}

export interface InstructionsScanView {
  hash: string
  bundle_digest?: string
  verdict?: string
  complete: boolean
  hold_reason?: string
  signals: string[] | null
  findings: InstructionsFinding[] | null
  scanned_at?: string
}

export interface InstructionsResponse {
  server: string
  incarnation: number
  /** none|checking|pending|approved|changed|unusable|absent|blocked|off */
  status: string
  record_status?: string
  blocked: boolean
  approved: InstructionsCopy | null
  previous_approved: InstructionsCopy | null
  approved_history: InstructionsCopy[] | null
  current: InstructionsCurrent | null
  unusable_reason: string | null
  operator_review_required: boolean
  scan: InstructionsScanView | null
  served_check: InstructionsScanView | null
  /** Whether agents receive the approved copy now. */
  served: boolean
}

export interface InstructionsDecisionResponse { status: string; changed: boolean }
