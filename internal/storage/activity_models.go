package storage

import (
	"encoding/json"
	"strings"
	"time"
)

// ActivityRecordsBucket is the BBolt bucket name for activity records
const ActivityRecordsBucket = "activity_records"

// ActivityType represents the type of activity being recorded
type ActivityType string

const (
	// MetadataKeyBlockReason is the typed cause of a profile policy refusal.
	MetadataKeyBlockReason = "block_reason"

	// ActivityTypeToolCall represents a tool execution event
	ActivityTypeToolCall ActivityType = "tool_call"
	// ActivityTypePolicyDecision represents a policy blocking a tool call
	ActivityTypePolicyDecision ActivityType = "policy_decision"
	// ActivityTypeQuarantineChange represents a server quarantine state change
	ActivityTypeQuarantineChange ActivityType = "quarantine_change"
	// ActivityTypeServerChange represents a server configuration change
	ActivityTypeServerChange ActivityType = "server_change"
	// ActivityTypeSystemStart represents MCPProxy server startup (Spec 024)
	ActivityTypeSystemStart ActivityType = "system_start"
	// ActivityTypeSystemStop represents MCPProxy server shutdown (Spec 024)
	ActivityTypeSystemStop ActivityType = "system_stop"
	// ActivityTypeInternalToolCall represents internal MCP tool calls like retrieve_tools, call_tool_* (Spec 024)
	ActivityTypeInternalToolCall ActivityType = "internal_tool_call"
	// ActivityTypeConfigChange represents configuration changes like server add/remove/update (Spec 024)
	ActivityTypeConfigChange ActivityType = "config_change"
	// ActivityTypeToolQuarantineChange represents a tool-level quarantine state change (Spec 032)
	ActivityTypeToolQuarantineChange ActivityType = "tool_quarantine_change"
	// ActivityTypeSkillQuarantineChange represents a skill approval state change
	// (Spec 125). Metadata: action, skill, skill_uri, previous_hash,
	// current_hash, reason, approved_by, actor_kind, actor_name, surface.
	// Administrator-only: it names skills that may not be approved.
	ActivityTypeSkillQuarantineChange ActivityType = "skill_quarantine_change"
	// ActivityTypeInstructionsChange records a change of a server's reviewed
	// upstream instructions (Spec 146 FR-014). Metadata: action,
	// previous_hash, current_hash, reason, approved_by and the actor; never
	// the text. Administrator-only.
	ActivityTypeInstructionsChange ActivityType = "instructions_change"
	// ActivityTypeToolTitleApproved / ActivityTypeToolTitleWithheld record a
	// tool title decision (Spec 137 FR-010a). They carry the raw title
	// text, which may be unreviewed, so both are administrator-only.
	ActivityTypeToolTitleApproved ActivityType = "tool_title_approved"
	ActivityTypeToolTitleWithheld ActivityType = "tool_title_withheld"
	// ActivityTypeSkillAccess represents one agent search, load or file read of
	// a skill (Spec 125 FR-024). Metadata: action (search|load|read), tool,
	// outcome (success|not_found|binary|damaged|stale_version), skill, skill_id,
	// file, hash, offset, bytes, total_bytes, results, matches. The skill text is
	// never stored. Administrator-only: a row names the id a caller asked for,
	// which may be a skill that is held now or was held then, even on a server
	// a scoped reader may see (FR-019a).
	ActivityTypeSkillAccess ActivityType = "skill_access"
	// ActivityTypeSecurityScan represents a security scan event (Spec 039)
	ActivityTypeSecurityScan ActivityType = "security_scan"
	// ActivityTypeCredentialBroker represents a per-user credential brokering
	// event: acquisition, refresh, injection, or connect (Spec 074 T10). It
	// carries attribution (UserID, ServerName) and never any token/secret value.
	ActivityTypeCredentialBroker ActivityType = "credential_broker"
	// ActivityTypePreflight represents one executed required-tools preflight
	// (Spec 098 FR-014). The record is written SYNCHRONOUSLY before the
	// preflight is answered — see runtime.ActivityService.RecordPreflight — so a
	// caller that got a verdict can always find the run that produced it.
	//
	// A preflight is set-scoped, not server-scoped: ServerName and ToolName stay
	// empty and the per-tool detail lives in Metadata under the MetadataKeyPreflight*
	// keys. RequestID is the correlation handle (`activity list --request-id`).
	ActivityTypePreflight ActivityType = "preflight"

	// ActivityTypePromptGet represents an upstream prompts/get fetch (Finding F10).
	// Mirrors the tool-call path: ServerName is the upstream server, ToolName is
	// the prompt name, Arguments are the prompt arguments (scanned for sensitive
	// data like tool args), RequestID is the correlation handle.
	ActivityTypePromptGet ActivityType = "prompt_get"
	// ActivityTypeResourceRead represents an upstream resources/read made
	// through mcpproxy's aggregated resources (Spec 139). ServerName is the
	// upstream server; Metadata carries uri (original), proxied_uri,
	// content_bytes, content_count and mime_types. Not a work-session attempt.
	ActivityTypeResourceRead ActivityType = "resource_read"
	// ActivityTypeProfileChange represents a Profiles v3 change: a client
	// binding, credential rotation or forget (Spec 108, FR-030). Metadata:
	// actor_kind, actor_name, surface, change, profile, previous_profile,
	// client_id, token_name, diff.
	ActivityTypeProfileChange ActivityType = "profile_change"
	// ActivityTypeUpstreamEvent records a change in an upstream server's
	// availability: connection lost or restored, process exited, OAuth refresh
	// failed, login required (Spec 124 FR-020). It carries the server, the
	// kind, the diagnostic code and its fixed message, never a raw error.
	ActivityTypeUpstreamEvent ActivityType = "upstream_event"
	// ActivityTypeClientRequest represents a request an upstream server sent to
	// the calling MCP client: elicitation, sampling or roots (#1964). ServerName
	// is the upstream, ToolName the method (elicitation/create,
	// sampling/createMessage, roots/list), Arguments what it asked (capped and
	// scanned for sensitive data). What it got back is never stored: Metadata
	// carries the outcome (forwarded | unanswered | failed) and the shape of
	// the answer (action, field names and sizes, response_bytes, root_count).
	ActivityTypeClientRequest ActivityType = "client_request"
	// ActivityTypePolicyChange records one attempt to change the policy
	// document (Spec 149 FR-024): an applied write, a hand edit, the
	// migration, a rollback, a proposal created, approved, rejected or gone
	// stale, a rejected write or an invalid file. Administrator-only.
	ActivityTypePolicyChange ActivityType = "policy_change"
)

// ValidActivityTypes is the list of all valid activity types for filtering (Spec 024)
var ValidActivityTypes = []string{
	string(ActivityTypeToolCall),
	string(ActivityTypePolicyDecision),
	string(ActivityTypeQuarantineChange),
	string(ActivityTypeServerChange),
	string(ActivityTypeSystemStart),
	string(ActivityTypeSystemStop),
	string(ActivityTypeInternalToolCall),
	string(ActivityTypeConfigChange),
	string(ActivityTypeToolQuarantineChange),
	string(ActivityTypeSkillQuarantineChange),
	string(ActivityTypeInstructionsChange),
	string(ActivityTypeSkillAccess),
	string(ActivityTypeSecurityScan),
	string(ActivityTypeCredentialBroker),
	string(ActivityTypePreflight),
	string(ActivityTypePromptGet),
	string(ActivityTypeResourceRead),
	string(ActivityTypeProfileChange),
	string(ActivityTypeUpstreamEvent),
	string(ActivityTypeClientRequest),
	string(ActivityTypePolicyChange),
	string(ActivityTypeToolTitleApproved),
	string(ActivityTypeToolTitleWithheld),
}

// IsAdminOnlyActivityType reports whether rows of the type may be read by
// administrators only. A skill approval row names a skill that may be
// unapproved, even on a server a scoped caller may see, and a skill access row
// names whatever id its caller asked for (Spec 125 FR-019a). A client request
// row describes an exchange between a server and another caller's client
// (#1964). A tool title row carries title text that may be unreviewed (Spec
// 137 FR-010a).
func IsAdminOnlyActivityType(t ActivityType) bool {
	return t == ActivityTypePolicyChange || t == ActivityTypeSkillQuarantineChange || t == ActivityTypeInstructionsChange || t == ActivityTypeSkillAccess || t == ActivityTypeClientRequest ||
		t == ActivityTypeToolTitleApproved || t == ActivityTypeToolTitleWithheld
}

// Activity status vocabulary. Activity status is a CLOSED vocabulary: every
// consumer (filters, summaries, usage aggregation, exports, Web UI badges)
// switches on these values, so a new status has to be threaded through all of
// them — see spec 093 FR-012.
const (
	// ActivityStatusSuccess is a call the upstream answered normally.
	ActivityStatusSuccess = "success"
	// ActivityStatusError is a call that failed (transport, upstream error, or
	// an isError:true answer).
	ActivityStatusError = "error"
	// ActivityStatusBlocked is a call a policy prevented from running.
	ActivityStatusBlocked = "blocked"
	// ActivityStatusRejected is a call shed by a concurrency limiter before it
	// ever reached the upstream (spec 093). Distinct from "error" on purpose:
	// nothing went wrong upstream, the proxy applied backpressure. The record's
	// metadata carries rejection_reason (queue_full | queue_timeout |
	// rate_limited) and rejection_scope (server | global | token).
	ActivityStatusRejected = "rejected"
)

// ValidActivityStatuses is the closed status vocabulary, for filter validation
// and API documentation.
var ValidActivityStatuses = []string{
	ActivityStatusSuccess,
	ActivityStatusError,
	ActivityStatusBlocked,
	ActivityStatusRejected,
}

// InternalCallToolPrefix marks the internal_tool_call records that MIRROR a
// direct upstream dispatch (call_tool_read / _write / _destructive). Every one
// of them is paired with a tool_call record for the same dispatch, which is why
// both the list filter and the usage aggregate key off this prefix to avoid
// counting one call twice. Internal records WITHOUT it (retrieve_tools,
// describe_tool, code_execution, upstream_servers, quarantine_security …) are
// mcpproxy's own work and have no paired record.
const InternalCallToolPrefix = "call_tool_"

// Metadata keys carried by an ActivityStatusRejected record (spec 093 FR-012).
const (
	// MetadataKeyRejectionReason is "queue_full", "queue_timeout" or
	// "rate_limited" (an agent token over its call budget).
	MetadataKeyRejectionReason = "rejection_reason"
	// MetadataKeyRejectionScope is "server", "global" or "token".
	MetadataKeyRejectionScope = "rejection_scope"
	// MetadataKeyRejectionLimit is the cap that was in force in that scope.
	MetadataKeyRejectionLimit = "rejection_limit"
	// MetadataKeyRejectionRetryAfterMs is the Retry-After hint in milliseconds.
	MetadataKeyRejectionRetryAfterMs = "rejection_retry_after_ms"
)

// Metadata keys carried by an ActivityTypePreflight record (spec 098 FR-014,
// data-model.md "Activity record"). The payload is deliberately small and
// enum-only: reason CODES and counts, never tool descriptions or arguments.
const (
	// MetadataKeyPreflightVerdict is the set-level verdict
	// (ready|degraded_retryable|blocked|unknown_ids).
	MetadataKeyPreflightVerdict = "verdict"
	// MetadataKeyPreflightIDsCount is the number of unique tool ids evaluated.
	MetadataKeyPreflightIDsCount = "ids_count"
	// MetadataKeyPreflightReasons is a {reason_code: count} rollup over the
	// unavailable results — the shape a dashboard or CLI summary reads.
	MetadataKeyPreflightReasons = "reasons"
	// MetadataKeyPreflightPerTool is the ordered per-tool detail:
	// [{id, status, reason?}] using the PreflightPerTool* keys below.
	MetadataKeyPreflightPerTool = "per_tool"
	// MetadataKeyPreflightSurface names the surface that ran the preflight when
	// it is not the REST endpoint — currently only "mcp-check", the in-band
	// describe_tool check mode (spec 099 FR-013). It is OMITTED for the REST
	// surface, whose records predate it and stay byte-identical.
	MetadataKeyPreflightSurface = "surface"

	// MetadataKeyPreflightArguments records the in-band caller's request AS
	// SENT, so the raw requested-id count stays recoverable from the record
	// even though MetadataKeyPreflightIDsCount is the UNIQUE count both
	// surfaces agree on (spec 099 FR-013). It carries the PreflightArgumentsKey*
	// members below: still ids and enum-valued filter names, never descriptions
	// or upstream arguments. OMITTED for the REST surface, whose records
	// predate it and stay byte-identical.
	MetadataKeyPreflightArguments = "arguments"

	// Keys inside MetadataKeyPreflightArguments.
	//
	// PreflightArgumentsKeyToolIDs is the raw tool_ids array: request order,
	// untrimmed, duplicates intact — len() is the raw requested count.
	PreflightArgumentsKeyToolIDs = "tool_ids"
	// PreflightArgumentsKeyFilters lists the annotation filters that were in
	// effect, in the order describe_tool declares them. Absent when none were.
	PreflightArgumentsKeyFilters = "filters"

	// PreflightSurfaceMCPCheck marks a record written by describe_tool check
	// mode. It matches the `surface` value the spec-099 sabotage-matrix rows
	// carry, so a matrix row and an activity record name the surface the same
	// way.
	PreflightSurfaceMCPCheck = "mcp-check"

	// Keys inside one MetadataKeyPreflightPerTool entry.
	PreflightPerToolKeyID     = "id"
	PreflightPerToolKeyStatus = "status"
	PreflightPerToolKeyReason = "reason"
)

// ActivitySource indicates how the activity was triggered
type ActivitySource string

const (
	// ActivitySourceMCP indicates the activity was triggered via MCP protocol (AI agent)
	ActivitySourceMCP ActivitySource = "mcp"
	// ActivitySourceCLI indicates the activity was triggered via CLI command
	ActivitySourceCLI ActivitySource = "cli"
	// ActivitySourceAPI indicates the activity was triggered via REST API
	ActivitySourceAPI ActivitySource = "api"
	// ActivitySourceInternal indicates the activity was triggered by an internal subsystem (Spec 039)
	ActivitySourceInternal ActivitySource = "internal"
)

// ActivityRecord represents a single activity log entry stored in BBolt
type ActivityRecord struct {
	ID                string                 `json:"id"`                           // Unique identifier (ULID format)
	Type              ActivityType           `json:"type"`                         // Type of activity
	Source            ActivitySource         `json:"source,omitempty"`             // How activity was triggered: "mcp", "cli", "api"
	ServerName        string                 `json:"server_name,omitempty"`        // Name of upstream MCP server
	ToolName          string                 `json:"tool_name,omitempty"`          // Name of tool called
	Arguments         map[string]interface{} `json:"arguments,omitempty"`          // Tool call arguments
	Response          string                 `json:"response,omitempty"`           // Tool response (potentially truncated)
	ResponseTruncated bool                   `json:"response_truncated,omitempty"` // True if response was truncated
	Status            string                 `json:"status"`                       // Result status: "success", "error", "blocked", "rejected"
	ErrorMessage      string                 `json:"error_message,omitempty"`      // Error details if status is "error"
	DurationMs        int64                  `json:"duration_ms,omitempty"`        // Execution duration in milliseconds
	// DurationUs is the measured run time in microseconds; nil when the call
	// was never measured (refused before dispatch, not a call, or stored
	// before this field existed). It is what tells a call that took under a
	// millisecond (DurationMs 0, DurationUs set) from one with no run time.
	DurationUs *int64    `json:"duration_us,omitempty"`
	Timestamp  time.Time `json:"timestamp"`            // When activity occurred
	SessionID  string    `json:"session_id,omitempty"` // MCP transport session ID (regenerated on every reconnect)
	// RequestID is the correlation id of one attempt: every row the attempt
	// wrote carries it (Spec 124 D2). For a tool call it is minted by the
	// dispatch, so it is NOT the HTTP X-Request-Id; that one is
	// TransportRequestID.
	RequestID string `json:"request_id,omitempty"`
	// TransportRequestID is the X-Request-Id of the REST request that caused
	// the row (empty for /mcp, whose chain installs none). The request_id
	// filter matches it too, so `activity list --request-id <X-Request-Id>`
	// finds what a REST call did. Several attempts of one request share it.
	TransportRequestID string                 `json:"transport_request_id,omitempty"`
	Metadata           map[string]interface{} `json:"metadata,omitempty"` // Additional context-specific data

	// Call-error taxonomy (Spec 113-c FR-043): what failed and whose fault it
	// is, stamped by internal/callerr at the dispatch site. All omitempty: a
	// success record, and every record written before Spec 113, carries none
	// of them and round-trips byte-identical. Display/filter only; Status is
	// unchanged (an isError result keeps status "error" and is told apart by
	// ErrorClass "tool_error", FR-048).
	ErrorClass         string `json:"error_class,omitempty"`          // network|timeout|http|jsonrpc|tool_error|session_terminated|auth|proxy_policy|proxy_internal|cancelled
	FaultDomain        string `json:"fault_domain,omitempty"`         // upstream|proxy|client
	UpstreamHTTPStatus int    `json:"upstream_http_status,omitempty"` // upstream HTTP status when known

	// ParentID is the correlation id of the record that CAUSED this one: today
	// the code_execution call whose sandbox issued this sub-call. It equals the
	// parent record's RequestID, so the two directions are one query each:
	//   parent → children:  /api/v1/activity?parent_id=<parent request_id>
	//   child  → parent:    /api/v1/activity?request_id=<child parent_id>
	//
	// First-class rather than metadata for the same reason as WorkSessionID:
	// ActivityFilter.Matches compares struct fields, so a value tucked into
	// Metadata would be stored but not filterable. Empty for every top-level
	// call and for every record written before this field existed.
	ParentID string `json:"parent_id,omitempty"`

	// WorkSessionID groups records into one unit of USER WORK (Spec 082): one
	// client, in one project, under one principal, across reconnects. Unlike
	// SessionID it survives the client re-initializing, which real clients do
	// every few minutes.
	//
	// First-class rather than metadata on purpose: activity filtering compares
	// struct fields (see ActivityFilter.Matches), so a value tucked into
	// Metadata would be stored but not filterable.
	//
	// Empty on records written before Spec 082 — those stay viewable, just
	// unattributed.
	WorkSessionID string `json:"work_session_id,omitempty"`

	// RunName is the validated X-MCPProxy-Run label the caller sent with the
	// request (Spec 124 FR-003). A label only, never a credential.
	RunName string `json:"run_name,omitempty"`
	// Surface is the REST client surface of a request that had no MCP
	// connection (webui, tray, cli, rest). It names the session's origin in
	// the work-session summary; Source stays the coarse "api".
	Surface string `json:"surface,omitempty"`

	// ProjectName is the display name of the project the client works in (the
	// basename of its workspace root), when the client disclosed one. Never
	// the path (Spec 124 FR-040).
	ProjectName string `json:"project_name,omitempty"`

	// Companion marks a blocking policy_decision that is NOT the counted row
	// of its attempt, because a tool_call row records the same attempt
	// (Spec 124 D2). Set by the emit site.
	Companion bool `json:"companion,omitempty"`

	// PolicyChange is set on a policy_change row (Spec 149 FR-024).
	PolicyChange *PolicyChangeRef `json:"policy_change,omitempty"`

	// PolicyRule is set on a policy_decision row that a policy rule decided
	// (Spec 149 FR-021): the rule, its revision and the door. The row's
	// Arguments are then the upstream arguments as checked, masked and
	// capped (PolicyRule.ArgsComplete says whether they are whole).
	PolicyRule *PolicyRuleRef `json:"policy_rule,omitempty"`

	// PolicyAdmission is set on the tool_call row of a call the policy
	// admitted and MCPProxy dispatched (Spec 149 FR-021b): the rule or the
	// tier cap that let it through, and the revision it was decided at. nil
	// when no policy document decided the call (no profile in effect) and on
	// rows written before it was recorded. It is never a refusal: PolicyRule
	// carries that.
	PolicyAdmission *PolicyAdmissionRef `json:"policy_admission,omitempty"`

	// BodiesRemoved is set when retention stripped Arguments and Response from
	// this row to stay under the size cap while keeping the row (Spec 124
	// FR-032).
	BodiesRemoved bool `json:"bodies_removed,omitempty"`

	// Scope attribution (Spec 108 FR-029): the profile, client and token IN
	// EFFECT when the call ran, stamped once at write time and never rewritten
	// (a later reassignment does not touch history). First-class rather than
	// metadata because ActivityFilter.Matches compares struct fields.
	//
	// All omitempty: a record written before Spec 108, or one with no MCP/REST
	// request context (system_*, config_change, limiter sheds), carries none of
	// them and round-trips byte-identical. Legacy records keep matching the
	// profile/client_name/token filters through the fallbacks on the effective*
	// helpers below.
	Profile       string `json:"profile,omitempty"`        // Effective profile name (profile_change: the NEW profile)
	ProfileSource string `json:"profile_source,omitempty"` // pin|binding|url|session|anonymous|none
	ClientID      string `json:"client_id,omitempty"`      // Client id from the client-credential binding
	ClientName    string `json:"client_name,omitempty"`    // Self-reported clientInfo.name (advisory, never authoritative)
	TokenName     string `json:"token_name,omitempty"`     // Agent/client token name
	// TokenPrefix is the calling token's 12-char display prefix, persisted as
	// the INTERNAL ownership proof (FR-029/FR-031): a policy_decision or
	// prompt_get row carries no _auth_token_prefix argument, so this is how a
	// scoped caller recognises its own rows. It is never projected: no REST,
	// export or SSE shape maps it. Empty on records written before it existed
	// (those fall back to the _auth_token_prefix argument, else read as foreign).
	TokenPrefix string `json:"token_prefix,omitempty"`
	// BlockReason is the typed cause of a profile policy refusal. It is also
	// written to Metadata[MetadataKeyBlockReason] for one release so existing
	// readers keep working. Display only: no filter reads it.
	BlockReason string `json:"block_reason,omitempty"`

	// Byte sizes measured pre-truncation (Spec 069 A1). Zero means unknown (legacy records).
	RequestBytes  int `json:"request_bytes,omitempty"`  // JSON-serialized request arguments size in bytes
	ResponseBytes int `json:"response_bytes,omitempty"` // Raw upstream response size in bytes before truncation

	// Multi-user identity fields (server edition). Empty/omitted for personal edition.
	UserID    string `json:"user_id,omitempty"`    // User's unique identifier (set when server auth is active)
	UserEmail string `json:"user_email,omitempty"` // User's email address (set when server auth is active)
}

// MarshalBinary implements encoding.BinaryMarshaler for BBolt storage
func (a *ActivityRecord) MarshalBinary() ([]byte, error) {
	return json.Marshal(a)
}

// UnmarshalBinary implements encoding.BinaryUnmarshaler for BBolt storage
func (a *ActivityRecord) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, a)
}

// ScopeFilterUnattributed is the sentinel filter value ("-") that selects
// records or sessions whose profile, client or token is EMPTY (Spec 108 FR-031,
// url-filter-contract.md). It is never a valid stored value.
const ScopeFilterUnattributed = "-"

// authArgTokenPrefix and authArgAgentName are the Spec 028 internal arguments
// that identify the calling agent token on a record.
const (
	authArgTokenPrefix = "_auth_token_prefix"
	authArgAgentName   = "_auth_agent_name"
)

// ActivityIdentityOwner is the caller identity of a SCOPED (non-admin) reader.
// When set on an ActivityFilter, Matches evaluates the profile/client/token
// filters against the view that caller is allowed to see: a record the caller
// did not make reads as unattributed. Without it a scoped caller could probe
// "?token=<someone else>" and use total/the row set as an oracle for another
// token's activity (Spec 108 FR-031 disclosure rule).
//
// "Own" needs the stored token prefix AND name to match (names are unique per
// owner only; the 12-char prefix carries few random bits), the same rule as
// httpapi.redactForeignIdentity.
type ActivityIdentityOwner struct {
	TokenName   string
	TokenPrefix string
}

// ActivityEventViewer restricts OWNED upstream events (Spec 124 FR-025) to
// their owner. A nil viewer on a filter means no restriction (an
// administrator, or an internal reader).
type ActivityEventViewer struct {
	// UserID is the caller's own user id; empty for a caller that is no user
	// (an agent token in the personal edition), who then sees no owned event.
	UserID string
}

// MaySee reports whether the viewer may read the record. Every record that is
// not an owned upstream event passes.
func (v *ActivityEventViewer) MaySee(r *ActivityRecord) bool {
	if v == nil || r == nil || !r.OwnedUpstreamEvent() {
		return true
	}
	return v.UserID != "" && r.UserID == v.UserID
}

// OwnedUpstreamEvent reports whether the record is an upstream event about
// one user's upstream credential.
func (r *ActivityRecord) OwnedUpstreamEvent() bool {
	return r.Type == ActivityTypeUpstreamEvent && r.UserID != ""
}

// Owns reports whether the record was made by this caller.
func (o *ActivityIdentityOwner) Owns(r *ActivityRecord) bool {
	if o == nil || o.TokenPrefix == "" {
		return false
	}
	prefix := r.TokenPrefix
	if prefix == "" {
		prefix = extractAuthMetadataField(r, authArgTokenPrefix) // legacy rows
	}
	return prefix == o.TokenPrefix &&
		r.EffectiveTokenName() == o.TokenName
}

// OwnsTransportRequestID is Owns without the legacy `_auth_*` argument
// fallback: only the token fields the proxy recorded on the row count. Those
// arguments are part of what a caller sent (a code_execution script can pass
// them to a tool), so they cannot hand another caller's X-Request-Id to a
// token; rows that carry transport_request_id always record the token fields.
func (o *ActivityIdentityOwner) OwnsTransportRequestID(r *ActivityRecord) bool {
	if o == nil || o.TokenPrefix == "" || r.TokenPrefix == "" {
		return false
	}
	return r.TokenPrefix == o.TokenPrefix && r.TokenName == o.TokenName
}

// EffectiveProfile is the first-class profile, else the legacy metadata.profile
// (Spec 057) that every record with a resolved profile has carried.
func (a *ActivityRecord) EffectiveProfile() string {
	if a.Profile != "" {
		return a.Profile
	}
	if s, ok := a.Metadata["profile"].(string); ok {
		return s
	}
	return ""
}

// EffectiveClientName is the first-class client name, else metadata.client_name.
func (a *ActivityRecord) EffectiveClientName() string {
	if a.ClientName != "" {
		return a.ClientName
	}
	if s, ok := a.Metadata["client_name"].(string); ok {
		return s
	}
	return ""
}

// EffectiveTokenName is the first-class token name, else the Spec 028
// _auth_agent_name argument older records carry.
func (a *ActivityRecord) EffectiveTokenName() string {
	if a.TokenName != "" {
		return a.TokenName
	}
	return extractAuthMetadataField(a, authArgAgentName)
}

// EffectiveBlockReason is the first-class block reason, else the metadata key
// 108-d wrote before the field existed.
func (a *ActivityRecord) EffectiveBlockReason() string {
	if a.BlockReason != "" {
		return a.BlockReason
	}
	if s, ok := a.Metadata[MetadataKeyBlockReason].(string); ok {
		return s
	}
	return ""
}

// scopeValueMatches applies one profile/client/token filter to an effective
// value: "" is no filter, "-" matches only the empty value, anything else is
// an exact match.
func scopeValueMatches(want, have string) bool {
	if want == "" {
		return true
	}
	if want == ScopeFilterUnattributed {
		return have == ""
	}
	return have == want
}

// matchesScopeAttribution evaluates the Spec 108 profile/client/client_name/
// token filters. Foreign rows read as empty for a scoped IdentityOwner.
func (f *ActivityFilter) matchesScopeAttribution(r *ActivityRecord) bool {
	if f.Profile == "" && f.ClientID == "" && f.ClientName == "" && f.TokenName == "" {
		return true
	}
	profile, clientID, tokenName := r.EffectiveProfile(), r.ClientID, r.EffectiveTokenName()
	if f.IdentityOwner != nil && !f.IdentityOwner.Owns(r) {
		profile, clientID, tokenName = "", "", ""
	}
	return scopeValueMatches(f.Profile, profile) &&
		scopeValueMatches(f.ClientID, clientID) &&
		scopeValueMatches(f.ClientName, r.EffectiveClientName()) &&
		scopeValueMatches(f.TokenName, tokenName)
}

// matchesTransportRequestID reports whether the request_id filter names the
// X-Request-Id of the REST request that wrote the record. A scoped reader
// matches it only on its own rows: on another caller's row the header is
// withheld (redactForeignIdentity), and a match would let the reader confirm
// a guess of it.
func (f *ActivityFilter) matchesTransportRequestID(record *ActivityRecord) bool {
	if record.TransportRequestID == "" || record.TransportRequestID != f.RequestID {
		return false
	}
	return f.IdentityOwner == nil || f.IdentityOwner.OwnsTransportRequestID(record)
}

// ActivityFilter represents query parameters for filtering activity records
type ActivityFilter struct {
	Types      []string  // Filter by activity types (Spec 024: supports multiple types with OR logic)
	Server     string    // Filter by server name
	Tool       string    // Filter by tool name
	SessionID  string    // Filter by MCP transport session
	Status     string    // Filter by status (success/error/blocked/rejected)
	StartTime  time.Time // Activities after this time
	EndTime    time.Time // Activities before this time
	Limit      int       // Max records to return (default 50, max 100)
	Offset     int       // Pagination offset
	IntentType string    // Filter by intent operation type: read, write, destructive (Spec 018)
	RequestID  string    // Filter by attempt id or HTTP X-Request-Id (Spec 021; matches RequestID or TransportRequestID)

	// ParentID selects the CHILDREN of one parent call (exact match on
	// ActivityRecord.ParentID) — the sub-calls a code_execution script issued.
	ParentID string

	// ErrorClass and FaultDomain filter by the call-error taxonomy (Spec 113-c
	// FR-046): exact match on ActivityRecord.ErrorClass / FaultDomain. Records
	// written before Spec 113 carry neither and never match a set filter.
	ErrorClass  string
	FaultDomain string

	// WorkSessionID filters by a unit of user work (Spec 082) — one client, one
	// project, across reconnects. This is what the UI's "Session" filter means;
	// SessionID above is the raw transport connection.
	WorkSessionID string

	// EventViewer limits owned upstream events to their owner (Spec 124
	// FR-025). nil = no restriction.
	EventViewer *ActivityEventViewer

	// Sensitive data detection filters (Spec 026)
	SensitiveData *bool  // Filter by sensitive data detection (nil=no filter, true=has detections, false=no detections)
	DetectionType string // Filter by specific detection type (e.g., "aws_access_key", "credit_card")
	Severity      string // Filter by severity level (critical, high, medium, low)

	// Agent token identity filters (Spec 028)
	AgentName string // Filter by agent token name in metadata
	AuthType  string // Filter by auth type: "admin" or "agent"

	// Scope attribution filters (Spec 108 FR-031). Each is exact-match, or "-"
	// (ScopeFilterUnattributed) for "no value". Profile, TokenName and
	// ClientName fall back to the legacy record shapes (see the effective*
	// helpers); ClientID reads the first-class field only.
	Profile    string // Effective profile name
	ClientID   string // Client id (the binding), NOT the self-reported name
	ClientName string // Advisory clientInfo.name; only /activity and /activity/export expose it
	TokenName  string // Token name (REST "agent" is an alias)

	// IdentityOwner is set for scoped (non-admin) callers: a row the owner did
	// not make reads as unattributed to the Profile/ClientID/TokenName filters.
	IdentityOwner *ActivityIdentityOwner

	// AllowedServers is an AUTHORIZATION filter, not a user-facing one (#1166
	// follow-up): nil means unrestricted, a non-nil slice restricts matches to
	// records attributable to one of these server names ("*" is a wildcard, as
	// in auth.AuthContext.AllowedServers).
	//
	// It lives HERE, in the predicate ListActivities and StreamActivities both
	// run, rather than as a post-filter over a returned page. A post-filter
	// shrinks the page while `total` keeps counting the records it removed —
	// which is its own count oracle for exactly what was hidden, and breaks
	// pagination for the caller besides.
	//
	// An empty non-nil slice matches NOTHING, deliberately: it is the shape a
	// token allowed no servers produces, and treating it as unrestricted would
	// open the door it exists to close. A record with no ServerName (system
	// start/stop, config change) is likewise not matched — those are
	// operator-plane events with no server to be entitled to.
	AllowedServers []string

	// ExcludeAdminOnlyTypes drops the record types only an administrator may
	// read (AdminOnlyActivityTypes). Like AllowedServers it is an authorization
	// term inside the predicate, so a page and its `total` agree.
	ExcludeAdminOnlyTypes bool

	// UserID is an AUTHORIZATION filter (Spec 107 FR-002, T086), evaluated
	// beside AllowedServers: empty means unrestricted (every existing caller
	// of ListActivities/StreamActivities), a non-empty value restricts
	// matches to records whose UserID equals this exactly. It exists so
	// GET /api/v1/user/activity can select "my own records on servers I am
	// entitled to" inside ONE storage query, rather than fetching a page and
	// post-filtering it — which shrinks the returned page while `total` keeps
	// counting the records that were dropped.
	UserID string

	// ExcludeCallToolSuccess filters out call_tool_* internal tool calls, which
	// are always paired with a canonical record carrying the same request_id:
	// successful and failed ones with the upstream tool_call record
	// (mcp.go emits both on every dispatched outcome), rejected ones with the
	// concurrency limiter's shed record (spec 093). Pre-dispatch failures
	// (arg validation, server not found) emit ONLY a tool_call record, so no
	// call_tool_* row is ever the sole witness of a call.
	// Default: true (to avoid duplicate entries in UI/CLI)
	ExcludeCallToolSuccess bool

	// RuleID and PolicyRevision select rows by the rule that decided them:
	// refusals (Spec 149 FR-021) and admitted calls (FR-021b). For a scoped
	// reader they match
	// only rows whose rule the reader may see (PolicyRuleViewer), so a
	// filter on another profile's rule id yields zero rows and a zero count.
	RuleID         string
	PolicyRevision uint64
	// PolicyRuleViewer, when set (scoped readers), decides whether the
	// reader may see a row's rule reference (policyRuleVisible). nil means
	// every rule is visible (administrators).
	PolicyRuleViewer func(*ActivityRecord) bool

	// Attempts selects one row per call attempt: tool_call and
	// internal_tool_call rows, and a blocking policy_decision only when it is
	// the counted row of its attempt (a call a profile, token or policy refused
	// before any tool_call row was written). An allow verdict and a companion
	// decision next to a tool_call row are not attempts of their own (Spec 124
	// D2, AttemptRoleOf); nor is any other row type. It is the Web UI's Tool
	// calls view and the CLI's --view calls. ANDed with Types when both are set.
	// ExcludeCallToolSuccess still governs the call_tool_* mirrors.
	Attempts bool
}

// DefaultActivityFilter returns an ActivityFilter with sensible defaults
func DefaultActivityFilter() ActivityFilter {
	return ActivityFilter{
		Limit:                  50,
		Offset:                 0,
		ExcludeCallToolSuccess: true, // Exclude successful call_tool_* to avoid duplicates
	}
}

// Validate validates and normalizes the filter for regular list queries.
func (f *ActivityFilter) Validate() {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 100 {
		f.Limit = 100
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
}

// ValidateForExport validates and normalizes the filter for export queries.
// Export allows larger limits than regular list queries.
// Default: 10000, Max: 50000.
func (f *ActivityFilter) ValidateForExport() {
	if f.Limit <= 0 {
		f.Limit = 10000
	}
	if f.Limit > 50000 {
		f.Limit = 50000
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
}

// serverAllowed applies the AllowedServers authorization filter. nil means
// unrestricted; see the field comment for why empty-but-non-nil matches nothing
// and why an unattributed record is not matched.
func (f *ActivityFilter) serverAllowed(serverName string) bool {
	if f.AllowedServers == nil {
		return true
	}
	if serverName == "" {
		return false
	}
	for _, allowed := range f.AllowedServers {
		if allowed == "*" || allowed == serverName {
			return true
		}
	}
	return false
}

// Matches checks if an activity record matches the filter criteria.
func (f *ActivityFilter) Matches(record *ActivityRecord) bool {
	// Check types filter (Spec 024: OR logic for multiple types)
	if len(f.Types) > 0 {
		typeMatches := false
		for _, t := range f.Types {
			if string(record.Type) == t {
				typeMatches = true
				break
			}
		}
		if !typeMatches {
			return false
		}
	}

	if f.Attempts && !IsAttemptRow(record) {
		return false
	}

	// Authorization filter first: a caller must never be able to widen its own
	// visibility with any of the query-string filters below it.
	if !f.serverAllowed(record.ServerName) {
		return false
	}
	if f.ExcludeAdminOnlyTypes && IsAdminOnlyActivityType(record.Type) {
		return false
	}
	if f.UserID != "" && record.UserID != f.UserID {
		return false
	}
	// Spec 124 FR-025: an upstream event about one user's credential is
	// visible only to that user and to administrators. Part of the
	// authorization block, so it applies before counting and paging.
	if f.EventViewer != nil && !f.EventViewer.MaySee(record) {
		return false
	}

	// Check server filter
	if f.Server != "" && record.ServerName != f.Server {
		return false
	}

	// Check tool filter
	if f.Tool != "" && record.ToolName != f.Tool {
		return false
	}

	// Check session filter
	if f.SessionID != "" && record.SessionID != f.SessionID {
		return false
	}

	// Check work-session filter (Spec 082)
	if f.WorkSessionID != "" && record.WorkSessionID != f.WorkSessionID {
		return false
	}

	// Check status filter
	if f.Status != "" && record.Status != f.Status {
		return false
	}

	// Check call-error taxonomy filters (Spec 113-c FR-046)
	if f.ErrorClass != "" && record.ErrorClass != f.ErrorClass {
		return false
	}
	if f.FaultDomain != "" && record.FaultDomain != f.FaultDomain {
		return false
	}

	// Check time range
	if !f.StartTime.IsZero() && record.Timestamp.Before(f.StartTime) {
		return false
	}
	if !f.EndTime.IsZero() && record.Timestamp.After(f.EndTime) {
		return false
	}

	// Check intent_type filter (Spec 018)
	if f.IntentType != "" {
		recordIntentType := extractIntentType(record)
		if recordIntentType != f.IntentType {
			return false
		}
	}

	// Check request_id filter (Spec 021). It matches the attempt id and the
	// HTTP X-Request-Id of the REST request that caused the row, so the id a
	// REST response carries finds every row that request wrote.
	if f.RequestID != "" && record.RequestID != f.RequestID && !f.matchesTransportRequestID(record) {
		return false
	}

	// Check parent_id filter: the sub-calls one code_execution issued.
	if f.ParentID != "" && record.ParentID != f.ParentID {
		return false
	}

	// Exclude call_tool_* internal tool calls that are already represented by a
	// canonical tool_call entry, so one dispatch is never counted twice.
	//
	// A SUCCESSFUL or FAILED call_tool_* has the upstream's own tool_call
	// record (mcp.go emits both on every dispatched outcome, sharing one
	// request_id); a REJECTED one has the record the concurrency limiter wrote
	// at the shed (spec 093 FR-012), which every origin produces — the variant
	// handler merely adds a second, MCP-flavoured row on top of it. So every
	// call_tool_* row duplicates a canonical record and is hidden by default.
	if f.ExcludeCallToolSuccess {
		if record.Type == ActivityTypeInternalToolCall &&
			strings.HasPrefix(record.ToolName, InternalCallToolPrefix) {
			return false
		}
	}

	// Check sensitive data detection filters (Spec 026)
	if f.SensitiveData != nil || f.DetectionType != "" || f.Severity != "" {
		detected, detectionTypes, maxSeverity := extractSensitiveDataInfo(record)

		// Filter by has_sensitive_data
		if f.SensitiveData != nil {
			if *f.SensitiveData && !detected {
				return false
			}
			if !*f.SensitiveData && detected {
				return false
			}
		}

		// Filter by detection type
		if f.DetectionType != "" {
			found := false
			for _, dt := range detectionTypes {
				if dt == f.DetectionType {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}

		// Filter by severity
		if f.Severity != "" {
			if maxSeverity != f.Severity {
				return false
			}
		}
	}

	// Check agent identity filters (Spec 028)
	if f.AgentName != "" {
		recordAgentName := extractAuthMetadataField(record, "_auth_agent_name")
		if recordAgentName != f.AgentName {
			return false
		}
	}
	if f.AuthType != "" {
		recordAuthType := extractAuthMetadataField(record, "_auth_auth_type")
		if recordAuthType != f.AuthType {
			return false
		}
	}

	// Spec 149 FR-021: rule filters match only rows whose rule the reader
	// may see.
	if f.RuleID != "" || f.PolicyRevision != 0 {
		var ruleID string
		var revision uint64
		switch {
		case record.PolicyRule != nil:
			ruleID, revision = record.PolicyRule.RuleID, record.PolicyRule.Revision
		case record.PolicyAdmission != nil:
			ruleID, revision = record.PolicyAdmission.RuleID, record.PolicyAdmission.Revision
		default:
			return false
		}
		if f.PolicyRuleViewer != nil && !f.PolicyRuleViewer(record) {
			return false
		}
		if f.RuleID != "" && ruleID != f.RuleID {
			return false
		}
		if f.PolicyRevision != 0 && revision != f.PolicyRevision {
			return false
		}
	}

	// Scope attribution (Spec 108 FR-031). After the authorization block above,
	// so a scope filter can never widen what the caller may see.
	return f.matchesScopeAttribution(record)
}

// extractAuthMetadataField extracts an auth metadata field from the activity record's arguments.
// Auth metadata fields are stored with "_auth_" prefix in the Arguments map (Spec 028).
func extractAuthMetadataField(record *ActivityRecord, key string) string {
	if record.Arguments == nil {
		return ""
	}
	if val, ok := record.Arguments[key]; ok {
		if s, ok := val.(string); ok {
			return s
		}
	}
	return ""
}

// extractSensitiveDataInfo extracts sensitive data detection info from activity metadata.
// Returns (detected bool, detectionTypes []string, maxSeverity string).
func extractSensitiveDataInfo(record *ActivityRecord) (bool, []string, string) {
	if record.Metadata == nil {
		return false, nil, ""
	}

	detection, ok := record.Metadata["sensitive_data_detection"].(map[string]interface{})
	if !ok {
		return false, nil, ""
	}

	detected, _ := detection["detected"].(bool)
	if !detected {
		return false, nil, ""
	}

	// Extract detection types
	var detectionTypes []string
	typeSet := make(map[string]struct{})

	if detections, ok := detection["detections"].([]interface{}); ok {
		for _, d := range detections {
			if det, ok := d.(map[string]interface{}); ok {
				if dtype, ok := det["type"].(string); ok {
					if _, exists := typeSet[dtype]; !exists {
						typeSet[dtype] = struct{}{}
						detectionTypes = append(detectionTypes, dtype)
					}
				}
			}
		}
	}

	// Calculate max severity
	maxSeverity := calculateMaxSeverity(detection)

	return detected, detectionTypes, maxSeverity
}

// calculateMaxSeverity determines the highest severity from detection results.
// Severity order: critical > high > medium > low
func calculateMaxSeverity(detection map[string]interface{}) string {
	severityOrder := map[string]int{
		"critical": 4,
		"high":     3,
		"medium":   2,
		"low":      1,
	}

	maxLevel := 0
	maxSeverity := ""

	if detections, ok := detection["detections"].([]interface{}); ok {
		for _, d := range detections {
			if det, ok := d.(map[string]interface{}); ok {
				if sev, ok := det["severity"].(string); ok {
					if level, exists := severityOrder[sev]; exists && level > maxLevel {
						maxLevel = level
						maxSeverity = sev
					}
				}
			}
		}
	}

	return maxSeverity
}

// extractIntentType extracts the operation type from activity metadata.
// It checks both intent.operation_type and derives from tool_variant as fallback.
func extractIntentType(record *ActivityRecord) string {
	if record.Metadata == nil {
		return ""
	}

	// Try to get intent.operation_type first
	if intent, ok := record.Metadata["intent"].(map[string]interface{}); ok {
		if opType, ok := intent["operation_type"].(string); ok {
			return opType
		}
	}

	// Fall back to deriving from tool_variant
	if toolVariant, ok := record.Metadata["tool_variant"].(string); ok {
		switch toolVariant {
		case "call_tool_read":
			return "read"
		case "call_tool_write":
			return "write"
		case "call_tool_destructive":
			return "destructive"
		}
	}

	return ""
}

// Outcomes of a policy_change row (Spec 149 data-model §5).
const (
	PolicyChangeApplied          = "applied"
	PolicyChangeNoChange         = "no_change"
	PolicyChangeProposed         = "proposed"
	PolicyChangeApproved         = "approved"
	PolicyChangeRejectedProposal = "rejected_proposal"
	PolicyChangeStale            = "stale"
	PolicyChangeRejected         = "rejected"
	PolicyChangeInvalidFile      = "invalid_file"
	PolicyChangeConflictFile     = "conflict_file"
)

// PolicyChangeRef is what a policy_change row records (Spec 149 FR-024).
// The full diff is read from the revision history by Revision, or from the
// proposal by ProposalID.
type PolicyChangeRef struct {
	// Door is where the attempt came from: rest, cli, mcp, ui, file,
	// migration, rollback, proposal, credential or config.
	Door    string `json:"door"`
	Outcome string `json:"outcome"`
	// Actor is the caller (kind and name), or kind "file" for a hand edit.
	ActorKind string `json:"actor_kind,omitempty"`
	ActorName string `json:"actor_name,omitempty"`
	Base      uint64 `json:"base,omitempty"`
	Revision  uint64 `json:"revision,omitempty"`
	// Label is narrowing, widening or initial.
	Label      string          `json:"label,omitempty"`
	Summary    json.RawMessage `json:"summary,omitempty"`
	ProposalID string          `json:"proposal_id,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// Doors a policy rule refusal can come from (Spec 149 data-model §5).
const (
	PolicyDoorCallTool      = "call_tool"
	PolicyDoorDirect        = "direct"
	PolicyDoorSingleServer  = "single_server"
	PolicyDoorCodeExecution = "code_execution"
	PolicyDoorRESTReplay    = "rest_replay"
)

// PolicyRuleRef names the rule that decided a policy_decision row (Spec 149
// data-model §5): never an argument value.
type PolicyRuleRef struct {
	Profile     string `json:"profile"`
	RuleID      string `json:"rule_id"`
	Effect      string `json:"effect"`
	Step        string `json:"step"`
	Reason      string `json:"reason"`
	Revision    uint64 `json:"revision"`
	ArgPath     string `json:"arg_path,omitempty"`
	MatcherKind string `json:"matcher_kind,omitempty"`
	// ArgsComplete is false when the stored arguments were masked or cut.
	ArgsComplete bool   `json:"args_complete"`
	Door         string `json:"door"`
	// CallerKind is the kind of the caller identity the call was decided
	// for (admin, anonymous, token, client, user): the budget a limit rule
	// charged. Stored only; suggestions verify a raise against that budget.
	CallerKind string `json:"caller_kind,omitempty"`
}

// Reasons a PolicyAdmissionRef gives for an admitted call (Spec 149 FR-021b).
const (
	// PolicyAdmittedByRule: an allow rule matched and its conditions held.
	PolicyAdmittedByRule = "allowed_by_rule"
	// PolicyAdmittedByTier: no allow rule decided; the tool's tier is within
	// the profile's max_tier.
	PolicyAdmittedByTier = "within_max_tier"
	// PolicyAdmittedByApproval: an ask rule applied and a person approved.
	PolicyAdmittedByApproval = "approved"
)

// PolicyAdmissionRef says what let an admitted call through (Spec 149
// FR-021b): never an argument value. RuleID and Effect are empty when the
// profile's tier cap decided. When a person approved the call, the ask rule
// is named, because it decided last.
type PolicyAdmissionRef struct {
	Profile     string `json:"profile"`
	RuleID      string `json:"rule_id,omitempty"`
	Effect      string `json:"effect,omitempty"`
	Step        string `json:"step"`
	Reason      string `json:"reason"`
	Revision    uint64 `json:"revision"`
	ArgPath     string `json:"arg_path,omitempty"`
	MatcherKind string `json:"matcher_kind,omitempty"`
	// Tier is the tool's tier under the profile; MaxTier the profile's cap
	// ("" when it has none).
	Tier    string `json:"tier,omitempty"`
	MaxTier string `json:"max_tier,omitempty"`
	Door    string `json:"door,omitempty"`
}
