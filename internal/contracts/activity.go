package contracts

import (
	"encoding/json"
	"time"
)

// ActivityType represents the type of activity being recorded
type ActivityType string

const (
	// ActivityTypeToolCall represents a tool execution event
	ActivityTypeToolCall ActivityType = "tool_call"
	// ActivityTypePolicyDecision represents a policy blocking a tool call
	ActivityTypePolicyDecision ActivityType = "policy_decision"
	// ActivityTypeQuarantineChange represents a server quarantine state change
	ActivityTypeQuarantineChange ActivityType = "quarantine_change"
	// ActivityTypeServerChange represents a server configuration change
	ActivityTypeServerChange ActivityType = "server_change"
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
)

// ActivityRecord represents an activity record in API responses
type ActivityRecord struct {
	ID                string                 `json:"id"`                                       // Unique identifier (ULID format)
	Type              ActivityType           `json:"type"`                                     // Type of activity
	Source            ActivitySource         `json:"source,omitempty"`                         // How activity was triggered: "mcp", "cli", "api"
	ServerName        string                 `json:"server_name,omitempty"`                    // Name of upstream MCP server
	ToolName          string                 `json:"tool_name,omitempty"`                      // Name of tool called
	Arguments         map[string]interface{} `json:"arguments,omitempty" swaggertype:"object"` // Tool call arguments
	Response          string                 `json:"response,omitempty"`                       // Tool response (potentially truncated)
	ResponseTruncated bool                   `json:"response_truncated,omitempty"`             // True if response was truncated
	Status            string                 `json:"status"`                                   // Result status: "success", "error", "blocked", "rejected"
	ErrorMessage      string                 `json:"error_message,omitempty"`                  // Error details if status is "error"
	DurationMs        int64                  `json:"duration_ms,omitempty"`                    // Execution duration in milliseconds
	// DurationUs is the measured run time in microseconds, present only when
	// the call was measured: a call that took under a millisecond has no
	// duration_ms but a duration_us (0 or more). Absent on rows with no run
	// time (refused before dispatch, not a call) and on rows stored before it.
	DurationUs    *int64    `json:"duration_us,omitempty"`
	Timestamp     time.Time `json:"timestamp"`                 // When activity occurred
	SessionID     string    `json:"session_id,omitempty"`      // MCP transport session ID (regenerated on every reconnect)
	WorkSessionID string    `json:"work_session_id,omitempty"` // Spec 082: one client, one project, across reconnects
	// PolicyChange is set on a policy_change row (Spec 149 FR-024): which
	// door, what happened and which revision. Administrator-only rows.
	PolicyChange *ActivityPolicyChange `json:"policy_change,omitempty"`
	// PolicyRule is set on a refusal a policy rule decided (Spec 149
	// FR-021): the row id is the refusal's decision_id. A scoped caller sees
	// it only on its own rows under its own profile; on other rows it is
	// absent and block_reason reads blocked_by_policy.
	PolicyRule *ActivityPolicyRule `json:"policy_rule,omitempty"`
	// PolicyAdmission is set on a call the policy let through (Spec 149
	// FR-021b): the rule or the tier cap that admitted it. A scoped caller
	// sees it only on its own rows under its own profile. Absent when no
	// profile was in effect and on rows stored before it was recorded.
	PolicyAdmission    *ActivityPolicyAdmission `json:"policy_admission,omitempty"`
	RequestID          string                   `json:"request_id,omitempty"`                    // Correlation id: for a call_tool_* dispatch the attempt id MCPProxy mints; some REST-written rows (skill access, config change) use the X-Request-Id here
	TransportRequestID string                   `json:"transport_request_id,omitempty"`          // X-Request-Id of the REST request that caused the row (empty for /mcp); differs from request_id on call_tool_* rows
	ParentID           string                   `json:"parent_id,omitempty"`                     // Correlation id of the parent call (the code_execution whose sandbox issued this sub-call)
	Metadata           map[string]interface{}   `json:"metadata,omitempty" swaggertype:"object"` // Additional context-specific data

	// Caller identity (Spec 028), lifted out of the internal `_auth_*` argument
	// keys that the REST boundary strips. Only these two filterable fields are
	// surfaced; the token prefix and server-edition user identity stay internal.
	// A scoped (non-admin) caller sees them only on rows it made itself.

	AuthType  string `json:"auth_type,omitempty"`  // "admin", "agent", "user" or "admin_user"; empty without an auth context or on another caller's row for a scoped caller
	AgentName string `json:"agent_name,omitempty"` // Agent token name when auth_type is "agent"

	// Scope attribution (Spec 108 FR-029): the profile, client and token in
	// effect when the call ran. Stamped at write time, never rewritten. For a
	// scoped (non-admin) caller the profile/profile_source/client_id/token_name
	// of a row it did not make are blanked (binding disclosure is admin-only);
	// client_name is self-reported and stays. Absent on records written before
	// Spec 108 and on records with no MCP/REST request context.
	Profile       string `json:"profile,omitempty"`        // Effective profile name (profile_change: the new profile)
	ProfileSource string `json:"profile_source,omitempty"` // pin|binding|url|session|anonymous|none
	ClientID      string `json:"client_id,omitempty"`      // Client id from the client-credential binding
	ClientName    string `json:"client_name,omitempty"`    // Self-reported clientInfo.name (advisory)
	TokenName     string `json:"token_name,omitempty"`     // Agent/client token name
	BlockReason   string `json:"block_reason,omitempty"`   // Typed cause of a profile policy refusal

	// Companion marks a blocking policy_decision that is not an attempt of its
	// own: a tool_call row records the same attempt (Spec 124 D2). The Tool
	// calls view (attempts=true) lists one row per attempt and leaves it out.
	Companion bool `json:"companion,omitempty"`

	// Call-error taxonomy (Spec 113-c FR-045): what failed and whose fault it
	// is. Absent on success and on records written before Spec 113.
	ErrorClass         string `json:"error_class,omitempty"`          // network|timeout|http|jsonrpc|tool_error|session_terminated|auth|proxy_policy|proxy_internal|cancelled
	FaultDomain        string `json:"fault_domain,omitempty"`         // upstream|proxy|client
	UpstreamHTTPStatus int    `json:"upstream_http_status,omitempty"` // Upstream HTTP status when known

	// Byte sizes measured pre-truncation, mirroring storage.ActivityRecord
	// (Spec 069 A1). They are the only cost signal a bodies-off export carries:
	// with payloads suppressed there is no text left to measure, so a consumer
	// accounting for a record it cannot read has nothing else to go on. They are
	// byte LENGTHS, not token counts — the basis for an explicit estimate, never
	// a measured figure (spec 103, contracts/replay-input.md).
	//
	// Zero means UNKNOWN, not free: legacy records predate the measurement and
	// code-execution sub-calls record both as zero. Hence omitempty — an absent
	// key tells a consumer to fall to exclusion accounting, whereas a present
	// zero would read as a costless call and silently understate the workload.
	RequestBytes  int `json:"request_bytes,omitempty"`  // JSON-serialized request arguments size in bytes
	ResponseBytes int `json:"response_bytes,omitempty"` // Raw upstream response size in bytes before truncation

	// Sensitive data detection fields (Spec 026)
	HasSensitiveData bool     `json:"has_sensitive_data"`        // Whether sensitive data was detected
	DetectionTypes   []string `json:"detection_types,omitempty"` // List of detection types found
	MaxSeverity      string   `json:"max_severity,omitempty"`    // Highest severity level detected (critical, high, medium, low)
}

// ActivityPolicyRule is the rule reference of a policy refusal row (Spec 149
// data-model §5). Never the argument values.
type ActivityPolicyRule struct {
	Profile  string `json:"profile"`
	RuleID   string `json:"rule_id"`
	Effect   string `json:"effect"`
	Step     string `json:"step"`
	Reason   string `json:"reason"`
	Revision uint64 `json:"revision"`
	// ArgPath and MatcherKind name the argument and matcher that decided
	// (empty for a CEL condition or an unconditional rule).
	ArgPath     string `json:"arg_path,omitempty"`
	MatcherKind string `json:"matcher_kind,omitempty"`
	// ArgsComplete is false when the stored arguments are not the whole
	// call (masked, capped or stripped of internal keys).
	ArgsComplete bool   `json:"args_complete"`
	Door         string `json:"door,omitempty"`
}

// ActivityPolicyAdmission says what let an admitted call through (Spec 149
// FR-021b). Never an argument value.
type ActivityPolicyAdmission struct {
	Profile string `json:"profile"`
	// RuleID and Effect name the rule (allow, or ask when a person
	// approved); empty when the profile's tier cap decided.
	RuleID string `json:"rule_id,omitempty"`
	Effect string `json:"effect,omitempty"`
	Step   string `json:"step"`
	// Reason is allowed_by_rule, within_max_tier or approved.
	Reason      string `json:"reason"`
	Revision    uint64 `json:"revision"`
	ArgPath     string `json:"arg_path,omitempty"`
	MatcherKind string `json:"matcher_kind,omitempty"`
	// Tier is the tool's tier under the profile; MaxTier the profile's cap
	// (absent when it has none).
	Tier    string `json:"tier,omitempty"`
	MaxTier string `json:"max_tier,omitempty"`
	Door    string `json:"door,omitempty"`
}

// ActivityListResponse is the response for GET /api/v1/activity
type ActivityListResponse struct {
	Activities []ActivityRecord `json:"activities"`
	Total      int              `json:"total"`
	Limit      int              `json:"limit"`
	Offset     int              `json:"offset"`
}

// ActivityDetailResponse is the response for GET /api/v1/activity/{id}
type ActivityDetailResponse struct {
	Activity ActivityRecord `json:"activity"`
}

// ActivityExportFormat represents the format for exporting activities
type ActivityExportFormat string

const (
	// ActivityExportFormatJSON exports as JSON Lines (JSONL)
	ActivityExportFormatJSON ActivityExportFormat = "json"
	// ActivityExportFormatCSV exports as CSV
	ActivityExportFormatCSV ActivityExportFormat = "csv"
)

// ActivitySSEEvent represents an activity event for SSE streaming
type ActivitySSEEvent struct {
	EventType  string                 `json:"event_type"`                   // SSE event name
	ActivityID string                 `json:"activity_id"`                  // Reference to ActivityRecord
	Timestamp  int64                  `json:"timestamp"`                    // Unix timestamp
	Payload    map[string]interface{} `json:"payload" swaggertype:"object"` // Event-specific data
}

// ActivitySummaryResponse is the response for GET /api/v1/activity/summary
type ActivitySummaryResponse struct {
	Period       string `json:"period"`        // Time period (1h, 24h, 7d, 30d)
	TotalCount   int    `json:"total_count"`   // Total activity count
	SuccessCount int    `json:"success_count"` // Count of successful activities
	ErrorCount   int    `json:"error_count"`   // Count of error activities
	BlockedCount int    `json:"blocked_count"` // Count of blocked activities
	// RejectedCount is the number of calls shed by a concurrency limiter, or
	// refused because an agent token was over its call budget, before they
	// reached an upstream (spec 093, issue #1699). Counted separately from
	// errors: it is proxy backpressure, not an upstream fault, and it is the
	// signal an operator right-sizes max_concurrent_requests and the rate
	// limits against.
	RejectedCount int `json:"rejected_count"`
	// OtherCount is every record whose status is outside the four-value
	// vocabulary above, so that
	//
	//	success + error + blocked + rejected + other == total
	//
	// holds by construction. The status field is a CLOSED vocabulary for tool
	// calls, but the activity log is wider than tool calls: a quarantine change
	// stores its ACTION there ("approved", "auto_approved"), a policy decision
	// stores its DECISION ("allow"). Those rows were counted in the total and in
	// none of the four buckets, so the Activity Log's own status tiles summed to
	// less than the denominator printed beside them — 15+4+0+0 under a "42"
	// (audit finding F2, #1046). The residual now has a name and a tile.
	OtherCount int `json:"other_count"`
	// CallCount is how many of those records are CALLS THE USER MADE, as
	// defined once in storage.CountsAsCall and shared with the usage aggregate
	// behind the Usage tab (audit finding F1, #1046). TotalCount answers "how
	// many rows does the Activity Log have"; CallCount answers "how many calls
	// were there". They are different questions — quarantine auto-approvals,
	// system start, security scans and management chatter are events, not calls
	// — and printing either one under the other's label is how the same instance
	// came to report 51 calls on one screen and 19 on another.
	CallCount int `json:"call_count"`
	// CallErrorCount is the failures within CallCount, so an error RATE computed
	// from this response has one denominator. It is not ErrorCount: a policy
	// block is a failed call but carries status "blocked", and a shed call is an
	// error in neither sense because it never ran.
	CallErrorCount int                 `json:"call_error_count"`
	TopServers     []ActivityTopServer `json:"top_servers,omitempty"` // Top servers by activity count
	TopTools       []ActivityTopTool   `json:"top_tools,omitempty"`   // Top tools by activity count
	// PerServer covers EVERY server with at least one call in the period
	// (unlike TopServers, which is capped at 5 and carries no error counts).
	// Spec 109 FR-013: the server-card stats line and the macOS Servers rows
	// read this — one `GET /activity/summary` response per page load — rather
	// than issuing a per-server activity query each. Computed in the same
	// counting pass as the totals above, from the same CountsAsCall/
	// IsManagementBuiltin definitions TopServers already uses.
	PerServer []ActivityPerServer `json:"per_server,omitempty"`
	StartTime string              `json:"start_time"` // Start of the period (RFC3339)
	EndTime   string              `json:"end_time"`   // End of the period (RFC3339)
}

// ActivityTopServer represents a server's activity count in the summary
type ActivityTopServer struct {
	Name  string `json:"name"`  // Server name
	Count int    `json:"count"` // Activity count
}

// ActivityPerServer is one server's call/error/recency counters within the
// summary period (Spec 109 FR-013, additive to ActivitySummaryResponse).
type ActivityPerServer struct {
	Name  string `json:"name"`  // Server name
	Calls int    `json:"calls"` // Calls counted per storage.CountsAsCall
	// Errors is how many of those calls failed, policy blocks excepted.
	Errors int `json:"errors"`
	// Blocked is how many of those calls MCPProxy's own policy refused
	// (quarantine, a profile, a token, a limit, an output policy), by the rule
	// the work sessions use (storage.IsPolicyBlock). Errors + Blocked is every
	// failed call. A call whose arguments failed validation is an error.
	Blocked int `json:"blocked"`
	// LastCallAt is RFC3339, or "" if the server had no call in the period
	// (PerServer only lists servers that did, so this is always set).
	LastCallAt string `json:"last_call_at"`
}

// ActivityTopTool represents a tool's activity count in the summary
type ActivityTopTool struct {
	Server string `json:"server"` // Server name
	Tool   string `json:"tool"`   // Tool name
	Count  int    `json:"count"`  // Activity count
}

// ActivityPolicyChange is the policy part of a policy_change activity row
// (Spec 149 FR-024). Outcome is one of applied, proposed, approved,
// rejected_proposal, stale, rejected, invalid_file, conflict_file.
type ActivityPolicyChange struct {
	Door       string          `json:"door"`
	Outcome    string          `json:"outcome"`
	ActorKind  string          `json:"actor_kind,omitempty"`
	ActorName  string          `json:"actor_name,omitempty"`
	Base       uint64          `json:"base,omitempty"`
	Revision   uint64          `json:"revision,omitempty"`
	Label      string          `json:"label,omitempty"`
	Summary    json.RawMessage `json:"summary,omitempty" swaggertype:"object"`
	ProposalID string          `json:"proposal_id,omitempty"`
	Error      string          `json:"error,omitempty"`
}
