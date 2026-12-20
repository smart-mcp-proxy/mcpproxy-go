package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// newSSECallerContextRefresher revalidates an agent token before each
// identity-bearing write on a long-lived /events request. The normal auth
// middleware validates once when the GET opens; without this refresh, a token
// retained its old server scope until reconnect after an admin un-shared a
// server or revoked the token.
func (s *Server) newSSECallerContextRefresher(r *http.Request) func() (context.Context, error) {
	base := r.Context()
	ac := auth.AuthContextFromContext(base)
	if ac != nil && ac.IsSessionPrincipal() && s.sessionPrincipalResolver != nil {
		return s.newSSESessionPrincipalRefresher(r, base, ac.CredentialKind)
	}
	if ac == nil || ac.Type != auth.AuthTypeAgent {
		return func() (context.Context, error) { return base, nil }
	}
	if s.tokenStore == nil || s.dataDir == "" {
		return func() (context.Context, error) {
			return nil, fmt.Errorf("agent token storage unavailable")
		}
	}
	rawToken := ExtractToken(r)
	if rawToken == "" {
		return func() (context.Context, error) {
			return nil, fmt.Errorf("agent token missing")
		}
	}
	hmacKey, err := auth.GetOrCreateHMACKey(s.dataDir)
	if err != nil {
		return func() (context.Context, error) { return nil, err }
	}
	return func() (context.Context, error) {
		token, validateErr := s.tokenStore.ValidateAgentToken(rawToken, hmacKey)
		if validateErr != nil {
			return nil, validateErr
		}
		// Spec 118: the pin's reach is re-resolved from the live configuration
		// before every frame, like the token itself — a profile deleted or
		// emptied mid-stream narrows the very next frame (FR-003).
		return auth.WithAuthContext(base, s.bindCallerToPin(token.AuthContext())), nil
	}
}

// newSSESessionPrincipalRefresher re-resolves a SESSION principal (cookie or
// bearer JWT, never an agent token) before every identity-bearing frame on a
// long-lived /events connection (Spec 107 US4,
// contracts/entitlement-predicate.md §4: "The SSE refresher ... calls the
// same resolver with the original (kind, value) before each frame"). The
// credential value is captured once, from the connecting request, and
// replayed on every call — an admin un-sharing a server or disabling the
// account narrows or ends the stream on the very next frame, the same live
// guarantee #1166 gives an agent token. (nil, nil) or an error from the
// resolver ends the stream.
func (s *Server) newSSESessionPrincipalRefresher(r *http.Request, base context.Context, kind auth.CredentialKind) func() (context.Context, error) {
	value := sessionCredentialValue(r, kind)
	return func() (context.Context, error) {
		ac, err := s.sessionPrincipalResolver(r, kind, value)
		if err != nil {
			return nil, err
		}
		if ac == nil {
			return nil, fmt.Errorf("session principal no longer valid")
		}
		ac.CredentialKind = kind
		return auth.WithAuthContext(base, ac), nil
	}
}

// sessionCredentialValue extracts the raw cookie or bearer-token value the
// given kind was originally authenticated with, from the connecting request.
func sessionCredentialValue(r *http.Request, kind auth.CredentialKind) string {
	switch kind {
	case auth.CredentialKindCookie:
		if cookie, err := r.Cookie(httpSessionCookieName); err == nil {
			return cookie.Value
		}
		return ""
	case auth.CredentialKindBearerJWT:
		return bearerToken(r.Header.Get("Authorization"))
	default:
		return ""
	}
}

// The /events door, second half of #1166.
//
// Scoping the servers.changed EMBED (see renderEventPayloadForCaller) closed
// one window in one room. The event bus publishes twenty-odd types and most of
// them name a server in a scalar field, so a token scoped to `alpha` still
// learned, live, that `beta` exists, that it was just disabled, what its
// previous and new state were, when its OAuth refresh failed and what a
// security scan found on it. Observed on the wire by a token scoped to alpha,
// on a second subscriber, while an admin was watching the same stream:
//
//	data: {"payload":{"action":"server_disabled","affected_entity":"beta",
//	       "changed_fields":["enabled"],"new_values":{"enabled":false},
//	       "previous_values":{"enabled":true},"source":"api"},...}
//
// That is the same disclosure #1166 is about — the name, the state and the
// mutation history of a server outside the caller's scope — reaching the same
// door through a different event type.

// eventServerIdentityFields are the runtime-event payload keys whose VALUE is
// the name of an upstream server. Enumerated from every publishEvent call site
// in internal/runtime (event_bus.go, tool_quarantine.go, lifecycle.go):
//
//	server_name     — activity.tool_call.{started,completed,rejected},
//	                  activity.policy_decision, activity.quarantine_change,
//	                  activity.tool_quarantine_change,
//	                  activity.prompt_get.completed, oauth.token_refreshed,
//	                  oauth.refresh_failed, security.scan_settled,
//	                  security.integrity_alert
//	server          — the servers.changed coalescer extras (enable_toggle,
//	                  quarantine_toggle, restart, tools_changed, tools_approved,
//	                  tools_blocked, server_connected, server_disconnected,
//	                  server_state_changed, …)
//	target_server   — activity.internal_tool_call.completed
//	affected_entity — activity.config_change
//
// A key counts only when its value is a NON-EMPTY string, so an event that
// carries no server name at all (config.saved's `path`,
// security.scanner_changed's `scanner_id`) is unaffected, and an empty name is
// not read as "a server called empty-string".
//
// Round 10 corrected what "unaffected" means for a frame that OUGHT to name a
// server and does not — that is undecidable, not harmless, and it is decided by
// identityBearingEventTypes below rather than by this list.
//
// This is a KEY list rather than a per-type table on purpose: a new event type
// that names a server through one of these keys — the shape every producer in
// the tree already uses — is scoped on the day it is added, instead of leaking
// until someone remembers to extend a table. A producer inventing a brand new
// key name is the one remaining gap, and that is what
// TestSSE_EveryRuntimeEventTypeIsClassified pins.
var eventServerIdentityFields = []string{
	"server_name",
	"server",
	"target_server",
	"affected_entity",
}

// adminConfigEventTypes carry no server identity at all, but they announce a
// mutation of the ADMIN CONFIG DOCUMENT: which file was reloaded or saved, and
// which secret was added, changed or deleted.
//
// They are dropped for a scoped caller for parity with the door beside them.
// This change made GET /api/v1/config a 403 for an agent token rather than a
// filtered document, because it is an admin document and not a server list; a
// live notification stream about that same document must not be the way back
// in. Nothing first-party is affected: the Web UI and the tray read this
// stream as admins.
var adminConfigEventTypes = map[internalRuntime.EventType]struct{}{
	internalRuntime.EventTypeConfigReloaded: {},
	internalRuntime.EventTypeConfigSaved:    {},
	internalRuntime.EventTypeSecretsChanged: {},
	// Presence is an administrator-only local-client inventory. The invalidation
	// frame names no server, so scoped callers cannot be given a safe subset.
	internalRuntime.EventTypeClientPresenceChanged: {},
	// A binding change discloses which client is bound to which profile
	// (Spec 108 FR-032 rule): administrator-only, never shown to a scoped
	// caller.
	internalRuntime.EventTypeClientBindingChanged: {},
	// A profile change names profiles (and so servers and policy) a scoped
	// caller may not reach (Spec 108-f FR-038): administrator-only invalidation.
	internalRuntime.EventTypeProfilesChanged: {},
	// Services are admin-owned config that names processes and servers.
	internalRuntime.EventTypeServicesChanged: {},
	// A credential lifecycle invalidation names identities and their
	// profiles (Spec 115 FR-024): administrator-only, like the binding event.
	internalRuntime.EventTypeCredentialsChanged: {},
	// A browser sign-in request names a client and the label it reported
	// (Spec 132): administrator-only, like the credential invalidation.
	internalRuntime.EventTypeOAuthAuthorizationPending: {},
	internalRuntime.EventTypeOAuthAuthorizationDecided: {},
	// A skills catalog change carries per-state counts of every skill of a
	// server, available or not (Spec 125 FR-019a): until agents are offered
	// skills it is an administrator-only invalidation.
	internalRuntime.EventTypeSkillsChanged:       {},
	internalRuntime.EventTypeInstructionsChanged: {},
	// A skill's approval change names a skill that may be unapproved (Spec 125
	// FR-019a); it also carries a server name, but a scoped caller must not
	// learn of an unapproved skill even on a server it can see.
	internalRuntime.EventTypeActivitySkillQuarantineChange: {},
	// Spec 149: policy revisions, proposals and their activity rows name
	// profiles, rules and bindings a scoped caller may not reach.
	internalRuntime.EventTypePolicyChanged:              {},
	internalRuntime.EventTypePolicyProposal:             {},
	internalRuntime.EventTypeActivityPolicyChange:       {},
	internalRuntime.EventTypeActivityInstructionsChange: {},
	// A skill access names the id its caller asked for, which may be a held
	// skill: administrator-only for the same reason.
	internalRuntime.EventTypeActivitySkillAccess: {},
	// A client request row is about another caller's client (#1964):
	// administrator-only, like the stored row.
	internalRuntime.EventTypeActivityClientRequest: {},
	// A tool title decision carries the title text, which may be unreviewed
	// (Spec 137 FR-010a): administrator-only, like the stored row.
	internalRuntime.EventTypeActivityToolTitleChange: {},
}

// identityBearingEventTypes are the event types whose payload is ABOUT one
// upstream server. Membership is a property of the TYPE, not of whether the
// producer happened to fill the field in on this particular publish.
//
// #1166 round 10. The key scan below drops a frame only when an identity key
// holds a NON-EMPTY string, so an identity-bearing frame whose name is missing
// sailed through to a scoped subscriber intact. That is not hypothetical:
// Runtime.EmitActivityInternalToolCall OMITS `target_server` entirely when it is
// empty (event_bus.go), which is every built-in call that is not routed to one
// upstream — retrieve_tools, describe_tool, upstream_servers — and those frames
// carry `arguments` and `response`, i.e. the fleet-wide tool inventory the rest
// of this door exists to withhold. EmitActivityPromptGet and the tool-call
// emitters always SET `server_name` and would publish it as "" on the same
// paths.
//
// The safe default for "this frame is about a server and I cannot tell which"
// is to DROP it, for the same reason auth.RevealSecretsAllowed fails closed:
// an unidentifiable payload cannot be checked against a scope, so it cannot be
// shown to a scoped caller. Deciding by type rather than by populated value
// also means a producer that starts omitting a field — the exact regression
// shape above — cannot silently reopen the door.
//
// servers.changed and attention.changed are deliberately absent: both are
// rendered per subscriber by renderEventPayloadForCaller (FR-006) instead of
// being dropped by this function — see eventVisibleToCaller's early return
// for the two of them.
//
// TestSSE_IdentityBearingEventTypesCoverEveryNamingProducer pins this set
// against the fixtures that exercise each type end-to-end, and
// TestSSE_EveryRuntimeEventTypeIsClassified pins those fixtures against the
// runtime's own constants — so a new event type must be classified in BOTH
// places before it ships.
var identityBearingEventTypes = map[internalRuntime.EventType]struct{}{
	internalRuntime.EventTypeSensitiveDataDetected:        {},
	internalRuntime.EventTypeActivityConfigChange:         {},
	internalRuntime.EventTypeActivityInternalToolCall:     {},
	internalRuntime.EventTypeActivityToolCallStarted:      {},
	internalRuntime.EventTypeActivityToolCallCompleted:    {},
	internalRuntime.EventTypeActivityToolCallRejected:     {},
	internalRuntime.EventTypeActivityPolicyDecision:       {},
	internalRuntime.EventTypeActivityQuarantineChange:     {},
	internalRuntime.EventTypeActivityToolQuarantineChange: {},
	internalRuntime.EventTypeActivityPromptGet:            {},
	internalRuntime.EventTypeActivityResourceRead:         {},
	internalRuntime.EventTypeOAuthTokenRefreshed:          {},
	internalRuntime.EventTypeOAuthRefreshFailed:           {},
	internalRuntime.EventTypeSecurityScanSettled:          {},
	internalRuntime.EventTypeSecurityIntegrityAlert:       {},
	internalRuntime.EventTypeReviewChanged:                {},
}

// eventVisibleToCaller reports whether a runtime event may be delivered to the
// SSE subscriber carried by ctx AT ALL.
//
// DROPPING the frame, rather than redacting the identifying field, is the
// deliberate choice:
//
//   - These are audit notifications ABOUT one resource. Blanking the name
//     leaves `{"action":"server_disabled","changed_fields":["enabled"],
//     "previous_values":{"enabled":true}}` on the wire — the mutation, its
//     shape and its timing, which is most of what the disclosure was — and the
//     surviving frame is still an exact count oracle for how many servers the
//     caller cannot see, one frame at a time, live.
//   - No consumer depends on receiving every frame. The Web UI's authoritative
//     mergeServers — the reason renderEventPayloadForCaller renders rather than
//     edits — keys off servers.changed, which is never dropped, and the Web UI
//     authenticates with the admin API key. The Swift tray reads the same
//     stream over the unix socket, which bypasses the API key entirely
//     (OS-level auth) and is never scoped either. A scoped subscriber is an
//     mcp_agt_ token, and every frame dropped here is about a resource it
//     cannot GET, list, or call.
//
// servers.changed is the ONE type never dropped, whatever its extras name. It
// is the state-carrying event and it is COALESCED last-write-wins: a window in
// which both alpha and beta changed publishes ONE event whose marker may name
// beta, so dropping on that name would strand the scoped subscriber's view of
// alpha until some unrelated change happened to fire. It is RENDERED instead —
// renderEventPayloadForCaller narrows the embed and removes the out-of-scope
// extras — which is the narrowing the coalescer's shape actually permits.
//
// An admin, or a request that carries no AuthContext at all, gets every event
// untouched (see auth.CanEnumerateServer for why absence is unrestricted).
func eventVisibleToCaller(ctx context.Context, evt internalRuntime.Event) bool {
	if !auth.IsScopedCaller(ctx) {
		return true
	}
	if evt.Type == internalRuntime.EventTypeServersChanged {
		return serversChangedDeliverable(ctx, evt.Payload)
	}
	if evt.Type == internalRuntime.EventTypeAttentionChanged {
		return true
	}
	if _, adminOnly := adminConfigEventTypes[evt.Type]; adminOnly {
		return false
	}
	// A detection names the activity row it was found in. A row a scoped
	// caller cannot read (storage.IsAdminOnlyActivityType) must not reach it
	// through this derived event either; a detection whose row type is not
	// stated is undecidable and fails closed.
	if evt.Type == internalRuntime.EventTypeSensitiveDataDetected && !detectionRowReadable(evt.Payload) {
		return false
	}
	// Spec 125 FR-019a: a review change caused by skills tells of held skills
	// by its timing alone, even on a server the caller can see.
	if isSkillsReviewChange(evt) && !skillVisibleTo(ctx) {
		return false
	}
	if evt.Type == internalRuntime.EventTypeReviewChanged {
		if batch, ok := evt.Payload["servers"]; ok {
			names, _ := batch.([]string)
			return slices.ContainsFunc(names, func(name string) bool { return canSeeReviewServer(ctx, name) })
		}
	}
	named := false
	for _, key := range eventServerIdentityFields {
		name, ok := evt.Payload[key].(string)
		if !ok || name == "" {
			continue
		}
		named = true
		if !canSeeServer(ctx, name) {
			return false
		}
	}
	// The frame is about a server but names none: undecidable, so fail closed.
	// See identityBearingEventTypes for why this is keyed on the TYPE and not
	// on whether the producer happened to populate the field.
	if _, bearsIdentity := identityBearingEventTypes[evt.Type]; bearsIdentity && !named {
		return false
	}
	return true
}

// detectionRowReadable reports whether a non-admin caller may read the
// activity row a sensitive_data.detected event names.
func detectionRowReadable(payload map[string]any) bool {
	activityType, _ := payload["activity_type"].(string)
	return activityType != "" && !storage.IsAdminOnlyActivityType(storage.ActivityType(activityType))
}

func canSeeReviewServer(ctx context.Context, name string) bool {
	return name != "" && canSeeServer(ctx, name)
}

// serversChangedDeliverable decides whether a coalesced servers.changed frame
// reaches a PINNED subscriber at all (Spec 118 FR-007).
//
// The type is rendered rather than dropped on identity (see
// eventVisibleToCaller): one coalesced frame may stand for changes to several
// servers, so a frame whose marker names a hidden server may still carry the
// caller's own rows. For a pinned caller it is dropped only when it would
// carry NOTHING the caller may see: every identity extra names a hidden server
// AND the narrowed embed is empty (or there is no embed — the notify-only
// path, where the extra was the whole payload). A frame with at least one
// visible row, at least one visible identity, or no identity at all is
// delivered, with the hidden extras withheld by renderEventPayloadForCaller as
// before. That last case — an identity-less frame, or a change to a hidden
// server alone while the caller still has visible rows — is the accepted
// residual: it tells the caller that something changed, never what or where.
//
// An UNPINNED scoped caller (a --servers token) keeps the #1166 delivery: the
// frame arrives with the hidden identity and its sibling extras withheld
// (FR-004 holds its responses unchanged apart from the extras withholding
// renderEventPayloadForCaller now applies to every scoped caller).
func serversChangedDeliverable(ctx context.Context, payload map[string]interface{}) bool {
	if !authContextHasPin(auth.AuthContextFromContext(ctx)) {
		return true
	}
	hiddenIdentity, visibleIdentity := false, false
	for _, key := range eventServerIdentityFields {
		name, ok := payload[key].(string)
		if !ok || name == "" {
			continue
		}
		if canSeeServer(ctx, name) {
			visibleIdentity = true
		} else {
			hiddenIdentity = true
		}
	}
	if !hiddenIdentity || visibleIdentity {
		return true
	}
	servers, ok := payload["servers"].([]contracts.Server)
	if !ok {
		return false
	}
	for i := range servers {
		if canSeeServer(ctx, servers[i].Name) {
			return true
		}
	}
	return false
}

// isOutOfScopeIdentityField reports whether a payload key must be withheld from
// the caller carried by ctx because its value names a server that caller may
// not enumerate.
//
// It applies to the one event type eventVisibleToCaller never drops. Without
// it, a servers.changed whose embed was correctly narrowed to `alpha` still
// shipped `"server":"beta"` beside it in the coalescer extras — and on the
// notify-only path (ListServers failed upstream, so there is no embed to
// narrow) that extra WAS the entire disclosure.
func isOutOfScopeIdentityField(ctx context.Context, key string, value interface{}) bool {
	name, ok := value.(string)
	if !ok || name == "" {
		return false
	}
	for _, identity := range eventServerIdentityFields {
		if key == identity {
			return !canSeeServer(ctx, name)
		}
	}
	return false
}

// renderActivityAttributionForCaller renders the Spec 108 FR-029 `attribution`
// object of an activity event for ONE SSE subscriber. The payload map is
// shared by pointer with every other subscriber, so a changed view is a fresh
// map and nothing is written into the original.
//
//   - `_token_prefix` is internal: it lets this function recognise a scoped
//     subscriber's OWN events and is stripped for EVERY subscriber, admins
//     included, so it never reaches the wire.
//   - An admin (or a caller with no AuthContext) sees the rest of the object.
//   - A scoped subscriber sees it only on events its own token made (prefix
//     and name both match); on every other event the whole object is removed,
//     because it discloses which profile and client another token used
//     (binding disclosure is admin-only, FR-032).
//
// The legacy flat `profile` key (Spec 057, the /mcp/p/<slug> a call arrived on)
// names a profile exactly as attribution.profile does, so on an activity.*
// event it follows the same rule: a scoped subscriber keeps it only on its own
// events, and an event that carries no ownership proof (no attribution) is
// treated as foreign.
func renderActivityAttributionForCaller(ctx context.Context, eventType internalRuntime.EventType, payload map[string]interface{}) map[string]interface{} {
	raw, hasAttr := payload["attribution"]
	_, hasFlatProfile := payload["profile"]
	flatProfile := hasFlatProfile && strings.HasPrefix(string(eventType), "activity.")
	if !hasAttr && !flatProfile {
		return payload
	}
	attr, _ := raw.(map[string]any)

	scoped := auth.IsScopedCaller(ctx)
	owned := attr != nil
	if owned && scoped {
		ac := auth.AuthContextFromContext(ctx)
		prefix, _ := attr["_token_prefix"].(string)
		name, _ := attr["token_name"].(string)
		owned = ac.Type == auth.AuthTypeAgent && ac.TokenPrefix != "" && prefix == ac.TokenPrefix && name == ac.AgentName
	}
	keep := owned
	// Without a scope restriction there is nothing to withhold from.
	keepFlatProfile := !scoped || owned
	if !hasAttr && !scoped {
		return payload
	}

	out := make(map[string]interface{}, len(payload))
	for k, v := range payload {
		switch {
		case k == "attribution":
		case k == "profile" && flatProfile && !keepFlatProfile:
		default:
			out[k] = v
		}
	}
	if keep {
		view := make(map[string]any, len(attr))
		for k, v := range attr {
			// Keys that start with an underscore are internal to the
			// activity service (the token prefix, the owning user id, the
			// work-session id and the counting marks); no subscriber gets
			// them.
			if !strings.HasPrefix(k, "_") {
				view[k] = v
			}
		}
		if len(view) > 0 {
			out["attribution"] = view
		}
	}
	return out
}
