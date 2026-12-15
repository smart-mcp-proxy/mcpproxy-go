package runtime

import "time"

// EventType represents a runtime event category broadcast to subscribers.
type EventType string

const (
	// EventTypeServersChanged is emitted whenever the set of servers or their state changes.
	EventTypeServersChanged EventType = "servers.changed"
	// EventTypeConfigReloaded is emitted after configuration reload completes.
	EventTypeConfigReloaded EventType = "config.reloaded"
	// EventTypeConfigSaved is emitted after configuration is successfully saved to disk.
	EventTypeConfigSaved EventType = "config.saved"
	// EventTypeSecretsChanged is emitted when secrets are added, updated, or deleted.
	EventTypeSecretsChanged EventType = "secrets.changed"
	// EventTypeActiveProfileChanged is emitted when the server-level default
	// active profile changes (Profiles v2). UI surfaces (Web UI, tray) refetch
	// GET /api/v1/profiles/active to reflect a switch made by another client.
	EventTypeActiveProfileChanged EventType = "active_profile.changed"
	// EventTypeOAuthTokenRefreshed is emitted when proactive token refresh succeeds.
	EventTypeOAuthTokenRefreshed EventType = "oauth.token_refreshed"
	// EventTypeOAuthRefreshFailed is emitted when proactive token refresh fails after retries.
	EventTypeOAuthRefreshFailed EventType = "oauth.refresh_failed"
	// EventTypeAttentionChanged is emitted (debounced) whenever the set of
	// needs-attention item ids changes (Spec 109 FR-001/FR-002). The payload
	// carries the structured item list (`items: [{id, subject_type,
	// subject_id}]`); internal/httpapi renders it per subscriber as
	// `{count, ids}` (FR-006).
	EventTypeAttentionChanged EventType = "attention.changed"
	// EventTypeReviewChanged signals that the review queue or a server's
	// composed review payload changed. Its server field is scope-bearing.
	EventTypeReviewChanged EventType = "review.changed"
	// EventTypeClientPresenceChanged invalidates the derived client presence
	// and attention inputs after an MCP initialise observation.
	EventTypeClientPresenceChanged EventType = "clients.presence.changed"
	// EventTypeClientBindingChanged is emitted when a client credential's
	// profile binding is assigned, locked, unlocked or first minted (Spec 108
	// FR-026). Payload: {client_id, token_name, profile, previous_profile,
	// mode}. It discloses bindings, so it is administrator-only on SSE.
	EventTypeClientBindingChanged EventType = "client.binding_changed"
	// EventTypeProfilesChanged is emitted (Spec 108-f F9) once per changed
	// profile after a config snapshot that changed it is published: payload
	// {name, change: create|update|delete|anonymous, previous_name?}. It is an
	// INVALIDATION, not a log: a consumer refetches GET /profiles. It names
	// profiles a scoped caller may not reach, so it is administrator-only on
	// SSE. One emitter (the server's snapshot observer) covers service writes
	// and hand edits alike.
	EventTypeProfilesChanged EventType = "profiles.changed"
	// EventTypeServicesChanged is emitted when a configured service (config
	// "services") changes state. Administrator-only.
	EventTypeServicesChanged EventType = "services.changed"
	// EventTypeCredentialsChanged is emitted (Spec 115 FR-024) after a client
	// credential or agent token is issued or revoked through the credentials
	// service, and after a client is forgotten. Payload: {kind, id,
	// token_name, change, profile}. It is an INVALIDATION carrying no secret,
	// prefix, purpose or expiry: subscribers refetch. It names identities and
	// profiles, so it is administrator-only on SSE.
	EventTypeCredentialsChanged EventType = "credentials.changed"
	// EventTypeOAuthAuthorizationPending is emitted (Spec 132) when a browser
	// sign-in request waits for an administrator. Payload: {request_id,
	// client_id, client_label}; the label is the sanitised, unverified name the
	// client reported. It names a client, so it is administrator-only on SSE.
	EventTypeOAuthAuthorizationPending EventType = "oauth.authorization_pending"
	// EventTypeOAuthAuthorizationDecided is emitted (Spec 132) when a sign-in
	// request leaves the pending state. Payload: {request_id, status} with
	// status approved, denied or cancelled. Administrator-only on SSE.
	EventTypeOAuthAuthorizationDecided EventType = "oauth.authorization_decided"

	// Activity logging events (RFC-003)
	// EventTypeActivityToolCallStarted is emitted when a tool execution begins.
	EventTypeActivityToolCallStarted EventType = "activity.tool_call.started"
	// EventTypeActivityToolCallCompleted is emitted when a tool execution finishes.
	EventTypeActivityToolCallCompleted EventType = "activity.tool_call.completed"
	// EventTypeActivityToolCallRejected is emitted when a concurrency limiter
	// sheds a tool call before it reaches the upstream (spec 093 FR-012). It is
	// published from the limiter's origin-independent seam, so it also covers
	// the dispatch paths that never pass through the MCP layer (sandboxed code
	// execution, activity replay).
	EventTypeActivityToolCallRejected EventType = "activity.tool_call.rejected"
	// EventTypeActivityPolicyDecision is emitted when a policy blocks a tool call.
	EventTypeActivityPolicyDecision EventType = "activity.policy_decision"
	// EventTypeActivityQuarantineChange is emitted when a server's quarantine state changes.
	EventTypeActivityQuarantineChange EventType = "activity.quarantine_change"

	// Spec 024: Expanded Activity Log events
	// EventTypeActivitySystemStart is emitted when MCPProxy server starts.
	EventTypeActivitySystemStart EventType = "activity.system.start"
	// EventTypeActivitySystemStop is emitted when MCPProxy server stops.
	EventTypeActivitySystemStop EventType = "activity.system.stop"
	// EventTypeActivityInternalToolCall is emitted when an internal tool (retrieve_tools, call_tool_*, etc.) completes.
	EventTypeActivityInternalToolCall EventType = "activity.internal_tool_call.completed"
	// EventTypeActivityConfigChange is emitted when configuration changes (server add/remove/update).
	EventTypeActivityConfigChange EventType = "activity.config_change"
	// EventTypeActivityPromptGet is emitted when an upstream prompts/get completes (Finding F10).
	EventTypeActivityPromptGet EventType = "activity.prompt_get.completed"
	// EventTypeActivityResourceRead is emitted when an aggregated upstream
	// resources/read completes (Spec 139).
	EventTypeActivityResourceRead EventType = "activity.resource_read.completed"
	// EventTypeActivityClientRequest is emitted when an upstream's request to a
	// client (elicitation, sampling, roots) has been answered (#1964).
	EventTypeActivityClientRequest EventType = "activity.client_request.completed"
	// EventTypeUpstreamPromptsChanged is emitted (debounced) when a connected
	// upstream sends notifications/prompts/list_changed, so the aggregated prompt
	// set is rebuilt without waiting for an unrelated servers.changed (F13).
	// Carries no payload — RefreshPrompts re-aggregates from live state.
	EventTypeUpstreamPromptsChanged EventType = "upstream.prompts_changed"
	// EventTypeUpstreamResourcesChanged is emitted when an upstream's session
	// was re-initialized in place, so the aggregated resources (bound to the
	// session they were listed on) are rebuilt (Spec 139). No payload.
	EventTypeUpstreamResourcesChanged EventType = "upstream.resources_changed"

	// EventTypeSkillsChanged is emitted when a skills refresh (or a damaged
	// stored copy) changes a server's skill records. Payload:
	// {server, counts{available, pending, changed, unusable, blocked}} (Spec 125).
	// A commit that changes whether skills are read (enable_skills, a server's
	// enabled, quarantine or expose_skills) sends ONE event for all affected
	// servers instead: {servers: [sorted names]}, no server key.
	// Administrator-only on SSE.
	EventTypeSkillsChanged EventType = "skills.changed"

	// EventTypeInstructionsChanged is emitted when a server's upstream
	// instructions record changes status, current hash, blocked, served state
	// or evidence (Spec 146 FR-015). Payload {server, status}.
	// Administrator-only on SSE.
	EventTypeInstructionsChanged EventType = "instructions.changed"

	// EventTypeActivityInstructionsChange is emitted for one
	// instructions_change activity row (Spec 146 FR-014). Administrator-only.
	EventTypeActivityInstructionsChange EventType = "activity.instructions_change"

	// EventTypePolicyChanged is emitted when a policy revision is put in
	// force (Spec 149): {revision, source, label}. Administrator-only.
	EventTypePolicyChanged EventType = "policy.changed"
	// EventTypePolicyProposal is emitted when a policy proposal is created or
	// changes state: {id, state}. Administrator-only.
	EventTypePolicyProposal EventType = "policy.proposal"
	// EventTypeActivityPolicyChange is emitted for one policy_change row,
	// already persisted (Spec 149 FR-024). Administrator-only.
	EventTypeActivityPolicyChange EventType = "activity.policy_change"

	// Spec 026: Sensitive data detection event
	// EventTypeSensitiveDataDetected is emitted when sensitive data is detected in a tool call.
	EventTypeSensitiveDataDetected EventType = "sensitive_data.detected"

	// Spec 032: Tool-level quarantine events
	// EventTypeActivityToolQuarantineChange is emitted when a tool's quarantine status changes.
	EventTypeActivityToolQuarantineChange EventType = "activity.tool_quarantine_change"

	// Spec 125: skills over MCP
	// EventTypeActivitySkillQuarantineChange is emitted when a skill's approval
	// state changes (an automatic transition of a refresh, or a person's
	// approve / block / unblock). It names a skill that may be unapproved, so it
	// is administrator-only (FR-019a).
	EventTypeActivitySkillQuarantineChange EventType = "activity.skill_quarantine_change"

	// EventTypeActivityToolTitleChange is emitted when a tool title is
	// approved or withheld (Spec 137 FR-010a). Administrator-only: it carries
	// title text that may be unreviewed.
	EventTypeActivityToolTitleChange EventType = "activity.tool_title_change"

	// EventTypeActivitySkillAccess is emitted for every agent search, load or
	// file read of a skill (Spec 125 FR-024). server_name is the skill's origin
	// server (empty for a search), so the identity-bearing scoping rule of the
	// SSE door applies: a scoped subscriber sees only rows of servers it reaches.
	EventTypeActivitySkillAccess EventType = "activity.skill_access"

	// Spec 039: Security scanner events
	// EventTypeSecurityScanStarted is emitted when a security scan begins.
	EventTypeSecurityScanStarted EventType = "security.scan_started"
	// EventTypeSecurityScanProgress is emitted for scanner progress updates.
	EventTypeSecurityScanProgress EventType = "security.scan_progress"
	// EventTypeSecurityScanCompleted is emitted when a security scan completes.
	EventTypeSecurityScanCompleted EventType = "security.scan_completed"
	// EventTypeSecurityScanFailed is emitted when a scanner fails.
	EventTypeSecurityScanFailed EventType = "security.scan_failed"
	// EventTypeSecurityScanSettled is the single, debounced terminal event that
	// Spec 077 US4 (MCP-2207) emits per server per scan. It collapses the
	// per-scanner scan_started/progress/completed/failed storm — including
	// repeats from reconnect storms — into one settled result.
	EventTypeSecurityScanSettled EventType = "security.scan_settled"
	// EventTypeSecurityIntegrityAlert is emitted for integrity violations.
	EventTypeSecurityIntegrityAlert EventType = "security.integrity_alert"
	// EventTypeSecurityScannerChanged is emitted when a scanner plugin's state
	// changes (e.g., background image pull started, completed, or failed).
	EventTypeSecurityScannerChanged EventType = "security.scanner_changed"
)

// Event is a typed notification published by the runtime event bus.
type Event struct {
	Type      EventType      `json:"type"`
	Timestamp time.Time      `json:"timestamp"`
	Payload   map[string]any `json:"payload,omitempty"`
}

func newEvent(eventType EventType, payload map[string]any) Event {
	return Event{
		Type:      eventType,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
}
