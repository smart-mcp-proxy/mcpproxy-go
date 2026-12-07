package runtime

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// serversChangedCoalescer collapses bursts of servers.changed events into at
// most one publish per interval window, last-write-wins. See spec 047 §B2.
//
// Producers (emitServersChanged) submit a lightweight marker (reason + extra
// fields) via submit(); the marker is stored in `pending` (atomic.Pointer,
// last-write-wins) and the drainer is signalled via the `wake` channel. The
// drainer wakes on either a wake signal or its own timer; on wake it sleeps
// for one interval, then atomically swaps `pending`, materialises the full
// SSE payload via rt.buildServersChangedPayload, and publishes once.
//
// Why build in the drainer, not the producer: the payload requires a
// ListServers call and an N-row BBolt scan per server. Building eagerly in
// the producer means a bulk caller that fires K rapid emits pays K×(1+N)
// BBolt ops, of which K-1 are wasted (the coalescer drops them at publish
// time). Building lazily in the drainer means exactly one build per publish
// window, regardless of how many submits land — Spec 047's amortisation
// promise extended from publish to build.
//
// Tests can drive the coalescer synchronously via flushNow() instead of
// sleeping for the interval.
type serversChangedCoalescer struct {
	rt       *Runtime
	pending  atomic.Pointer[serversChangedMarker]
	wake     chan struct{}
	interval time.Duration

	// parentCtx is set by start() and is the appCtx the drainer was launched
	// with. flushNow uses it as the parent for buildServersChangedPayload's
	// ListServers timeout so app-shutdown cancellation aborts the build
	// instead of waiting up to 2s on a Background()-rooted timeout. nil
	// before start() is called (tests that exercise flushNow directly fall
	// back to context.Background()).
	parentCtx context.Context

	// flush coordination
	flushMu   sync.Mutex
	lastFlush time.Time

	// sleeping, when set, reports whether a server still reads sleeping at
	// flush time. It resolves a pending sleep marker against the later
	// disconnect marker it suppressed: a server that is no longer sleeping at
	// flush gets the disconnect reason instead of a mislabeled sleep. nil keeps
	// the sleep reason (no source to contradict it).
	sleeping func(name string) bool
}

// serversChangedMarker is the lightweight "something happened" record the
// coalescer stores between submit and flush. The drainer materialises the
// full server-list payload at flush time using the marker's reason + extra.
type serversChangedMarker struct {
	reason string
	extra  map[string]any
	// fallback is the marker a sleep suppression swallowed (the disconnect
	// that completes the sleep). Published instead when the server no longer
	// reads sleeping at flush.
	fallback *serversChangedMarker
}

func newServersChangedCoalescer(rt *Runtime, interval time.Duration) *serversChangedCoalescer {
	c := &serversChangedCoalescer{
		rt:       rt,
		wake:     make(chan struct{}, 1),
		interval: interval,
	}
	if rt != nil && rt.supervisor != nil {
		c.sleeping = func(name string) bool {
			state, ok := rt.supervisor.CurrentSnapshot().Servers[name]
			return ok && state.Sleeping
		}
	}
	return c
}

// submit stores a marker as the latest pending change (overwriting any prior
// pending marker) and signals the drainer. Cheap by design: no BBolt or
// ListServers call here — the build happens in flushNow.
func (c *serversChangedCoalescer) submit(reason string, extra map[string]any) {
	marker := &serversChangedMarker{reason: reason, extra: extra}
	for {
		pending := c.pending.Load()
		next := marker
		if sleepMarkerWins(pending, marker) {
			// Going to sleep emits server_sleeping and then the
			// disconnect event that completes it. Keep the sleep reason but
			// remember the swallowed disconnect: flushNow publishes it if the
			// server no longer reads sleeping by then.
			next = &serversChangedMarker{reason: pending.reason, extra: pending.extra, fallback: marker}
		}
		if c.pending.CompareAndSwap(pending, next) {
			break
		}
	}
	select {
	case c.wake <- struct{}{}:
	default:
		// Drainer is already armed.
	}
}

// sleepMarkerWins reports whether next must not replace pending: a server's
// sleep marker survives the disconnect event emitted while going to sleep.
//
// Known bound: within one coalescing window a genuine disconnect of the same
// server is indistinguishable from the disconnect that completes a sleep, so
// its reason is reported as server_sleeping. Only the reason is optimistic;
// the embedded server list still carries connected:false, so clients see the
// outage state. Outside the window the marker has already been flushed.
func sleepMarkerWins(pending, next *serversChangedMarker) bool {
	if pending == nil || pending.reason != "server_sleeping" || next.reason != "server_disconnected" {
		return false
	}
	ps, _ := pending.extra["server"].(string)
	ns, _ := next.extra["server"].(string)
	return ps != "" && ps == ns
}

// flushNow materialises and publishes any pending marker immediately.
// Intended for tests and for shutdown drain. The build (ListServers + N×
// ListToolApprovals) runs synchronously on the caller's goroutine, parented
// to c.parentCtx so app-shutdown cancellation aborts ListServers instead of
// waiting up to 2s on a detached Background()-rooted timeout.
func (c *serversChangedCoalescer) flushNow() {
	marker := c.pending.Swap(nil)
	if marker == nil {
		return
	}
	reason, extra := marker.reason, marker.extra
	if marker.fallback != nil && c.sleeping != nil {
		// A genuine disconnect in the coalescing window must not be reported
		// as a sleep: publish the swallowed marker unless the server still
		// reads sleeping now.
		name, _ := marker.extra["server"].(string)
		if !c.sleeping(name) {
			reason, extra = marker.fallback.reason, marker.fallback.extra
		}
	}
	c.flushMu.Lock()
	c.lastFlush = time.Now()
	c.flushMu.Unlock()
	ctx := c.parentCtx
	if ctx == nil {
		ctx = context.Background()
	}
	evt := c.rt.buildServersChangedPayload(ctx, reason, extra)
	c.rt.publishEvent(evt)
}

// start launches the drainer goroutine. It exits when ctx is canceled, after
// a final flush of any residual pending event.
func (c *serversChangedCoalescer) start(ctx context.Context) {
	c.parentCtx = ctx
	go func() {
		ticker := time.NewTicker(c.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				c.flushNow()
				return
			case <-c.wake:
				// Coalesce: hold for at most one interval before publishing.
				select {
				case <-ctx.Done():
					c.flushNow()
					return
				case <-time.After(c.interval):
					c.flushNow()
				}
			case <-ticker.C:
				// Periodic safety net: if a producer raced past the wake
				// signal slot (channel was full), this catches it.
				if c.pending.Load() != nil {
					c.flushNow()
				}
			}
		}
	}()
}

// serversLister is the minimal slice of the management service needed by
// emitServersChanged to fetch the current server list. The runtime holds the
// full management.Service behind an atomic swap (GetManagementService); this
// local interface is the type-assertion target so the event path depends on
// one method, not the whole service. Implemented by
// internal/management.(*service).
type serversLister interface {
	ListServers(ctx context.Context) ([]*contracts.Server, *contracts.ServerStats, error)
}

// containsAny reports whether s contains any of the listed substrings (case-insensitive).
// Used by Spec 042 telemetry classification on error messages — only the
// resulting enum category is ever recorded; the message itself is never.
func containsAny(s string, substrs ...string) bool {
	low := strings.ToLower(s)
	for _, sub := range substrs {
		if strings.Contains(low, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

const defaultEventBuffer = 256 // Increased from 16 to prevent event dropping when many servers.changed events flood the bus

// SubscribeEvents registers a new subscriber and returns a channel that will receive runtime events.
// Callers must not close the returned channel; use UnsubscribeEvents when finished.
func (r *Runtime) SubscribeEvents() chan Event {
	ch := make(chan Event, defaultEventBuffer)
	r.eventMu.Lock()
	if r.eventSubs == nil {
		r.eventSubs = make(map[chan Event]struct{})
	}
	r.eventSubs[ch] = struct{}{}
	r.eventMu.Unlock()
	return ch
}

// subscribeInternalEvents registers a trusted in-process subscriber. These
// subscribers receive detector-only payload fields that must never reach SSE
// or other ordinary event consumers. ActivityService is the only production
// caller.
func (r *Runtime) subscribeInternalEvents() chan Event {
	ch := make(chan Event, defaultEventBuffer)
	r.eventMu.Lock()
	if r.internalEventSubs == nil {
		r.internalEventSubs = make(map[chan Event]struct{})
	}
	r.internalEventSubs[ch] = struct{}{}
	r.eventMu.Unlock()
	return ch
}

// UnsubscribeEvents removes the subscriber and closes the channel.
func (r *Runtime) UnsubscribeEvents(ch chan Event) {
	r.eventMu.Lock()
	if _, ok := r.eventSubs[ch]; ok {
		delete(r.eventSubs, ch)
		close(ch)
	} else if _, ok := r.internalEventSubs[ch]; ok {
		delete(r.internalEventSubs, ch)
		close(ch)
	}
	r.eventMu.Unlock()
}

func (r *Runtime) publishEvent(evt Event) {
	publicEvent := eventWithoutDetectorPayload(evt)
	r.eventMu.RLock()
	for ch := range r.eventSubs {
		select {
		case ch <- publicEvent:
		default:
		}
	}
	for ch := range r.internalEventSubs {
		select {
		case ch <- evt:
		default:
		}
	}
	r.eventMu.RUnlock()
}

// eventWithoutDetectorPayload returns the event representation safe for
// ordinary subscribers. detection_text can contain the complete upstream
// response beyond the activity display limit; only ActivityService needs it.
func eventWithoutDetectorPayload(evt Event) Event {
	if _, sensitive := evt.Payload["detection_text"]; !sensitive {
		return evt
	}
	payload := make(map[string]any, len(evt.Payload)-1)
	for key, value := range evt.Payload {
		if key != "detection_text" {
			payload[key] = value
		}
	}
	evt.Payload = payload
	return evt
}

// emitServersChanged signals that the server list (or any per-server stat)
// may have changed. When the coalescer is wired up (production path) this
// is essentially free: it just stores a marker and signals the drainer.
// The expensive build runs once per coalescing window in the drainer.
//
// The no-coalescer branch (some tests, shutdown paths) builds and publishes
// synchronously to preserve the prior semantics.
func (r *Runtime) emitServersChanged(reason string, extra map[string]any) {
	if hook := r.serversChangedHook.Load(); hook != nil {
		(*hook)(reason, extra)
	}
	if r.coalescer != nil {
		r.coalescer.submit(reason, extra)
		return
	}
	// No coalescer (some tests, code paths that haven't wired one yet) — fall
	// back to inline build + publish. Parented to appCtx so shutdown cancels
	// the build; context.Background() if even the runtime context isn't set
	// yet (very early in test bootstrap).
	ctx := r.appCtx
	if ctx == nil {
		ctx = context.Background()
	}
	evt := r.buildServersChangedPayload(ctx, reason, extra)
	r.publishEvent(evt)
}

func (r *Runtime) emitReviewChanged(serverName string) {
	r.publishEvent(newEvent(EventTypeReviewChanged, map[string]any{"server": serverName}))
}

// buildServersChangedPayload materialises the full servers.changed event
// from a (reason, extra) marker. Spec 047 embeds the current server list +
// stats so SSE subscribers (Swift tray, Web UI) can update local state
// without a follow-up GET /api/v1/servers round trip; on any error we fall
// back to notify-only — older clients (and resilient new clients) handle
// the missing keys.
//
// Cost: 1 ListServers call + N enrichServersWithQuarantineStats reads
// (one BBolt View per server). Lives here so the coalescer drainer can
// invoke it at flush time, amortising the build to one per publish window
// regardless of how many submits land. The caller-supplied parent ctx is
// used as the root of the 2-second ListServers timeout so app-shutdown
// cancellation propagates instead of leaving the drainer goroutine
// blocked on a detached Background-rooted timer.
func (r *Runtime) buildServersChangedPayload(parentCtx context.Context, reason string, extra map[string]any) Event {
	payload := make(map[string]any, len(extra)+3)
	for k, v := range extra {
		payload[k] = v
	}
	payload["reason"] = reason

	if lister, ok := r.GetManagementService().(serversLister); ok && lister != nil {
		ctx, cancel := context.WithTimeout(parentCtx, 2*time.Second)
		servers, stats, err := lister.ListServers(ctx)
		cancel()
		if err != nil {
			r.logger.Warn("buildServersChangedPayload: ListServers failed; emitting notify-only event",
				zap.String("reason", reason),
				zap.Error(err))
		} else {
			redacted := make([]contracts.Server, 0, len(servers))
			for _, s := range servers {
				if s != nil {
					redacted = append(redacted, *s)
				}
			}
			r.redactServerSecrets(redacted)
			// Mirror httpapi.enrichServersWithQuarantineStats so SSE
			// subscribers see the same Quarantine.{Pending,Changed,Blocked}
			// counts the REST list returns. Without this, the Web UI's
			// store-merge strips the previously-set Quarantine field
			// (mergeServers treats incoming as authoritative — absent
			// fields are deleted) and the "N disabled" pill goes stale
			// after a per-tool toggle.
			r.enrichServersWithQuarantineStats(redacted)
			payload["servers"] = redacted
			payload["stats"] = stats
		}
	}

	return newEvent(EventTypeServersChanged, payload)
}

// enrichServersWithQuarantineStats mirrors
// httpapi.(*Server).enrichServersWithQuarantineStats so SSE subscribers receive
// the same pending/changed/blocked counts the REST /api/v1/servers list does.
// Without parity, the frontend's mergeServers (which deletes absent fields)
// would wipe the Quarantine struct on every SSE delivery — the original symptom
// users hit as "quarantine badges go stale after toggling tools, need page
// refresh" and the corresponding "N disabled pill stays after re-enabling".
func (r *Runtime) enrichServersWithQuarantineStats(servers []contracts.Server) {
	if r.storageManager == nil {
		return
	}
	for i := range servers {
		records, err := r.storageManager.ListToolApprovals(servers[i].Name)
		if err != nil {
			r.logger.Debug("Failed to load tool approvals for SSE enrichment",
				zap.String("server", servers[i].Name),
				zap.Error(err))
			continue
		}

		var pending, changed, blocked int
		for _, rec := range records {
			if rec.Disabled {
				blocked++
			}
			switch rec.Status {
			case storage.ToolApprovalStatusPending:
				pending++
			case storage.ToolApprovalStatusChanged:
				changed++
			}
		}

		// Emit the Quarantine block whenever any of the counts is non-zero
		// (matches the REST handler) AND also explicitly when the previous
		// emission set non-zero counts — but here we can't see the prior
		// state, so we follow the same "omit when all-zero" rule as the
		// REST path. The Web UI's mergeServers correctly handles the
		// transition to all-zero by dropping the field.
		if pending > 0 || changed > 0 || blocked > 0 {
			servers[i].Quarantine = &contracts.QuarantineStats{
				PendingCount: pending,
				ChangedCount: changed,
				BlockedCount: blocked,
			}
		}
	}
}

// redactServerSecrets masks the secret-bearing fields of every server in an SSE
// payload. ALWAYS - there is no opt-out on this door.
//
// Issue #1167. A payload produced ONCE for a mixed-privilege audience is
// masked for the least-privileged member of that audience. This function has
// no caller to gate against by construction: publishEvent fans one Event value
// out to every subscriber channel under eventMu, and the subscribers are one
// SSE connection per HTTP client (each with its own privilege level) plus
// three in-process consumers. There is no request context at build time, and
// the payload map and the []contracts.Server it holds are shared, so no
// consumer may re-render it in place either. Emitting raw here and trusting
// each consumer to mask is the fail-open shape #1167 is made of - it is how a
// scoped, read-only agent token subscribed to /events and received every
// server Authorization header, URL credential, argv secret and env secret in
// the clear.
//
// The cost of that, for an operator who deliberately set the opt-in flag, is
// paid at the per-subscriber seam instead: httpapi.renderEventPayloadForCaller
// degrades this embed to the notify-only shape for a caller who MAY see raw
// values, so the client re-fetches through the gated REST door and the two
// doors stay in parity rather than flickering masked/raw.
//
// The field list AND the rules are oauth.RedactServerSecretFields — the same
// function the REST list path calls, applying the same oauth.LiveRedaction the
// MCP payloads are built from. It used to be a hand-copied MIRROR of that list,
// which is exactly how `args` and `oauth.extra_params` came to be masked on the
// MCP surface and published in the clear on both of these doors (issue #1148,
// round 4 finding 3); sharing the list but not the value-shaped detector then
// left a credential under a benign env/header name in the clear here (round 6
// finding 2). Keeping SSE subscribers behind the exact same trust boundary as
// the REST list is load-bearing: the Web UI's mergeServers treats each payload
// as authoritative, so a masked-vs-plaintext mismatch between the two would
// flicker on every delivery.
func (r *Runtime) redactServerSecrets(servers []contracts.Server) {
	for i := range servers {
		oauth.RedactServerSecretFields(&servers[i])
	}
}

func (r *Runtime) emitConfigReloaded(path string) {
	payload := map[string]any{"path": path}
	r.publishEvent(newEvent(EventTypeConfigReloaded, payload))
}

func (r *Runtime) emitConfigSaved(path string) {
	payload := map[string]any{"path": path}
	r.publishEvent(newEvent(EventTypeConfigSaved, payload))
}

func (r *Runtime) emitSecretsChanged(operation string, secretName string, extra map[string]any) {
	payload := make(map[string]any, len(extra)+2)
	for k, v := range extra {
		payload[k] = v
	}
	payload["operation"] = operation
	payload["secret_name"] = secretName
	r.publishEvent(newEvent(EventTypeSecretsChanged, payload))
}

// EmitActiveProfileChanged emits an event when the server-level default active
// profile changes (Profiles v2). UI surfaces subscribe and refetch
// GET /api/v1/profiles/active so a switch made by one client (Web UI, tray, CLI)
// is reflected everywhere. An empty profile means "all servers".
func (r *Runtime) EmitActiveProfileChanged(profile string) {
	payload := map[string]any{"active_profile": profile}
	r.publishEvent(newEvent(EventTypeActiveProfileChanged, payload))
}

// EmitProfilesChanged publishes profiles.changed for one changed profile (or,
// with change "anonymous", the anonymous_profile). previousName is optional.
func (r *Runtime) EmitProfilesChanged(name, change, previousName string) {
	payload := map[string]any{"name": name, "change": change}
	if previousName != "" {
		payload["previous_name"] = previousName
	}
	r.publishEvent(newEvent(EventTypeProfilesChanged, payload))
}

// EmitOAuthTokenRefreshed emits an event when proactive token refresh succeeds.
// This is used by the RefreshManager to notify subscribers of successful token refresh.
func (r *Runtime) EmitOAuthTokenRefreshed(serverName string, expiresAt time.Time) {
	payload := map[string]any{
		"server_name": serverName,
		"expires_at":  expiresAt.Format(time.RFC3339),
	}
	r.publishEvent(newEvent(EventTypeOAuthTokenRefreshed, payload))
}

// EmitOAuthRefreshFailed emits an event when proactive token refresh fails after retries.
// This is used by the RefreshManager to notify subscribers that re-authentication is needed.
func (r *Runtime) EmitOAuthRefreshFailed(serverName string, errorMsg string) {
	// Spec 042: increment the error category counter (no message recorded).
	telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatOAuthRefreshFailed)

	payload := map[string]any{
		"server_name": serverName,
		"error":       errorMsg,
	}
	r.publishEvent(newEvent(EventTypeOAuthRefreshFailed, payload))
}

// EmitActivityToolCallStarted emits an event when a tool execution begins.
// This is used to track activity for observability and debugging.
// source indicates how the call was triggered: "mcp", "cli", or "api"
func (r *Runtime) EmitActivityToolCallStarted(serverName, toolName, sessionID, requestID, source string, args map[string]any) {
	payload := map[string]any{
		"server_name": serverName,
		"tool_name":   toolName,
		"session_id":  sessionID,
		"request_id":  requestID,
		"source":      source,
		"arguments":   args,
	}
	r.publishEvent(newEvent(EventTypeActivityToolCallStarted, payload))
}

// EmitActivityToolCallCompleted emits an event when a tool execution finishes.
// This is used to track activity for observability and debugging.
// source indicates how the call was triggered: "mcp", "cli", or "api"
// arguments is the input parameters passed to the tool call
// toolVariant is the MCP tool variant used (call_tool_read/write/destructive) - optional
// intent is the intent declaration metadata - optional
// detectionText is the spec-084 pre-encoding sensitive-data scan input (FR-007b);
// empty means "scan response as before" (feature off / non-call_tool_* paths)
// toonOutput is the spec-084 per-block encoding decision metadata (FR-010) - optional
// parentID is the correlation id of the parent code_execution call for a
// sandbox sub-call; empty for every top-level dispatch
func (r *Runtime) EmitActivityToolCallCompleted(serverName, toolName, sessionID, requestID, source, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response string, responseTruncated bool, toolVariant string, intent map[string]interface{}, contentTrust, profile string, requestBytes, responseBytes int, detectionText string, toonOutput map[string]interface{}, parentID string) {
	r.EmitActivityToolCallCompletedAttributed(serverName, toolName, sessionID, requestID, source, status, errorMsg, duration, arguments, response, responseTruncated, toolVariant, intent, contentTrust, profile, requestBytes, responseBytes, detectionText, toonOutput, parentID, "", ActivityAttribution{}, ActivityCallOutcome{})
}

// ActivityCallOutcome is the call-error taxonomy of one failed tool call
// (Spec 113-c FR-044/FR-045): the classifier's error_class, fault_domain and,
// when known, the upstream HTTP status. The zero value (a success, or a path
// that has no classification) leaves the payload exactly as it was before
// Spec 113.
type ActivityCallOutcome struct {
	ErrorClass         string
	FaultDomain        string
	UpstreamHTTPStatus int
	// VariantDuration is the end-to-end time of the call_tool_read / _write /
	// _destructive call that carried this dispatch, the duration its
	// call_tool_* mirror row records. It is set on success and failure alike,
	// and only where a mirror row is written, so the tool_call row (the one
	// row a session timeline shows) holds what the mirror would add. Zero
	// (not measured) everywhere else.
	VariantDuration ActivityDuration
}

// Payload keys for the taxonomy; they are also the SSE field names because
// /events forwards the completion payload verbatim.
const (
	payloadKeyErrorClass         = "error_class"
	payloadKeyFaultDomain        = "fault_domain"
	payloadKeyUpstreamHTTPStatus = "upstream_http_status"
	// The end-to-end time of the call_tool_* call that carried a dispatch;
	// stored under the same keys in the tool_call row's metadata.
	payloadKeyVariantDurationMs = "variant_duration_ms"
	payloadKeyVariantDurationUs = "variant_duration_us"
)

func (o ActivityCallOutcome) addTo(payload map[string]any) {
	if o.ErrorClass != "" {
		payload[payloadKeyErrorClass] = o.ErrorClass
	}
	if o.FaultDomain != "" {
		payload[payloadKeyFaultDomain] = o.FaultDomain
	}
	if o.UpstreamHTTPStatus > 0 {
		payload[payloadKeyUpstreamHTTPStatus] = o.UpstreamHTTPStatus
	}
	if o.VariantDuration.Measured() {
		payload[payloadKeyVariantDurationMs] = o.VariantDuration.Milliseconds()
		payload[payloadKeyVariantDurationUs] = o.VariantDuration.d.Microseconds()
	}
}

// EmitActivityToolCallCompletedAttributed is EmitActivityToolCallCompleted plus
// the Spec 108 FR-029 scope attribution (profile, client, token in effect for
// this call). attr is the LAST parameter, so the position of `status` that
// TestActivityCompletionNeverHardcodesSuccess pins does not move; the zero
// value leaves the payload exactly as it was before Spec 108. blockReason is
// the profile.BlockReason of a profile-refused sub-call, "" for everything else.
// outcome (Spec 113-c) is the call-error taxonomy; it is the LAST parameter for
// the same reason as attr, and its zero value adds nothing to the payload.
func (r *Runtime) EmitActivityToolCallCompletedAttributed(serverName, toolName, sessionID, requestID, source, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response string, responseTruncated bool, toolVariant string, intent map[string]interface{}, contentTrust, profile string, requestBytes, responseBytes int, detectionText string, toonOutput map[string]interface{}, parentID string, blockReason string, attr ActivityAttribution, outcome ActivityCallOutcome) {
	// Spec 042: classify failed tool calls into the upstream error categories.
	// We never record the error message itself; only a fixed enum value.
	if status == "error" && errorMsg != "" {
		switch {
		case containsAny(errorMsg, "i/o timeout", "context deadline exceeded", "connect: timeout"):
			telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatUpstreamConnectTimeout)
		case containsAny(errorMsg, "connection refused", "connect: refused"):
			telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatUpstreamConnectRefused)
		case containsAny(errorMsg, "handshake", "tls:"):
			telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatUpstreamHandshakeFailed)
		}
	}

	payload := map[string]any{
		"server_name":        serverName,
		"tool_name":          toolName,
		"session_id":         sessionID,
		"request_id":         requestID,
		"source":             source,
		"status":             status,
		"error_message":      errorMsg,
		"response":           response,
		"response_truncated": responseTruncated,
	}
	duration.putPayload(payload)
	// Add arguments if provided
	if arguments != nil {
		payload["arguments"] = arguments
	}
	// Add intent metadata if provided (Spec 018)
	if toolVariant != "" {
		payload["tool_variant"] = toolVariant
	}
	if intent != nil {
		payload["intent"] = intent
	}
	// Add content trust metadata if provided (Spec 035)
	if contentTrust != "" {
		payload["content_trust"] = contentTrust
	}
	// Spec 057 FR-011: profile slug for tool calls from a /mcp/p/<slug> URL.
	if profile != "" {
		payload["profile"] = profile
	}
	// Spec 069 A1: pre-truncation byte sizes (0 means not measured / legacy callers)
	if requestBytes > 0 {
		payload["request_bytes"] = requestBytes
	}
	if responseBytes > 0 {
		payload["response_bytes"] = responseBytes
	}
	// Spec 084 FR-007b: pre-encoding detection scan input. Only set when
	// non-empty so every existing path (feature off, non-call_tool_* callers)
	// keeps the detector scanning response, byte-for-byte unchanged (issue 2).
	if detectionText != "" {
		payload["detection_text"] = detectionText
	}
	// Spec 084 FR-010: per-block TOON encoding decisions. Only set when the
	// feature ran, so off-mode records carry no toon_output metadata (SC-002).
	if toonOutput != nil {
		payload["toon_output"] = toonOutput
	}
	// Correlation id of the code_execution whose sandbox issued this sub-call.
	// Only set when there IS a parent, so every top-level dispatch keeps the
	// payload it emitted before — and the SSE /events stream, which forwards
	// this map verbatim, carries parent_id for free.
	if parentID != "" {
		payload["parent_id"] = parentID
	}
	// Spec 108 FR-029 (T166): the typed cause of a profile tool-policy refusal
	// of a code_execution sub-call. Only set when non-empty, so every other
	// completion keeps its payload byte-for-byte.
	if blockReason != "" {
		payload[storage.MetadataKeyBlockReason] = blockReason
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	// Spec 113-c FR-044/FR-045: call-error taxonomy, only on failed calls.
	outcome.addTo(payload)
	r.publishEvent(newEvent(EventTypeActivityToolCallCompleted, payload))
}

// EmitActivityToolCallRejected emits an event when a concurrency limiter shed a
// tool call (spec 093 FR-012). This is the ORIGIN-INDEPENDENT rejection seam:
// it is invoked from the limiter observer inside the managed client, so a shed
// is recorded identically whether the call came from an MCP tool-call variant,
// the REST endpoint, a sandboxed code-execution script or an activity replay.
//
// reason is queue_full | queue_timeout | rate_limited; scope is server | global | token.
// Unlike every other activity emission, the RECORD is written synchronously
// here rather than by the activity service's bus subscriber: publishEvent drops
// events for any subscriber whose channel is full, and a burst of sheds is
// precisely the load that fills it. The bus copy is still published, but only
// so live subscribers (SSE, tray) see the rejection — the durable row no longer
// depends on it.
func (r *Runtime) EmitActivityToolCallRejected(serverName, toolName, source, requestID, reason, scope, message string, limit int, retryAfterMs, waitedMs int64) {
	r.EmitActivityToolCallRejectedAttributed(serverName, toolName, source, requestID, reason, scope, message, limit, retryAfterMs, waitedMs, ActivityAttribution{})
}

// EmitActivityToolCallRejectedAttributed is EmitActivityToolCallRejected for a
// rejection that names the caller. A rate_limited rejection is about ONE agent
// token, so its record carries the token (and client) in the attribution
// fields; the concurrency sheds stay unattributed, as before. reason is also
// rate_limited, and scope token, for that case.
func (r *Runtime) EmitActivityToolCallRejectedAttributed(serverName, toolName, source, requestID, reason, scope, message string, limit int, retryAfterMs, waitedMs int64, attr ActivityAttribution) {
	payload := map[string]any{
		"server_name":    serverName,
		"tool_name":      toolName,
		"source":         source,
		"request_id":     requestID,
		"reason":         reason,
		"scope":          scope,
		"message":        message,
		"limit":          limit,
		"retry_after_ms": retryAfterMs,
		"duration_ms":    waitedMs,
		// Spec 113-c FR-045: same taxonomy the persisted record carries.
		"error_class":  "proxy_policy",
		"fault_domain": "proxy",
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	evt := newEvent(EventTypeActivityToolCallRejected, payload)
	r.activityService.RecordToolCallRejected(evt)
	r.publishEvent(evt)
}

// EmitActivityPolicyDecision emits an event when a policy blocks a tool call.
//
// requestID is the dispatch's correlation id, and it is what lets a consumer
// recognise the live event and the record persisted from it as one thing rather
// than two. Every other activity event already carries it; policy decisions
// gained it in spec 090, so records written before then have none and must not
// be correlated at all (FR-015) rather than correlated by an empty key.
func (r *Runtime) EmitActivityPolicyDecision(serverName, toolName, sessionID, requestID, decision, reason string) {
	r.emitActivityPolicyDecision(serverName, toolName, sessionID, requestID, decision, reason, "", ActivityAttribution{})
}

// EmitActivityPolicyDecisionWithBlockReason records the typed profile reason
// alongside the operator-facing policy decision metadata.
func (r *Runtime) EmitActivityPolicyDecisionWithBlockReason(serverName, toolName, sessionID, requestID, decision, reason, blockReason string) {
	r.emitActivityPolicyDecision(serverName, toolName, sessionID, requestID, decision, reason, blockReason, ActivityAttribution{})
}

// EmitActivityPolicyDecisionAttributed is the policy-decision emitter with the
// Spec 108 FR-029 scope attribution. blockReason may be empty.
func (r *Runtime) EmitActivityPolicyDecisionAttributed(serverName, toolName, sessionID, requestID, decision, reason, blockReason string, attr ActivityAttribution) {
	r.emitActivityPolicyDecision(serverName, toolName, sessionID, requestID, decision, reason, blockReason, attr)
}

func (r *Runtime) emitActivityPolicyDecision(serverName, toolName, sessionID, requestID, decision, reason, blockReason string, attr ActivityAttribution) {
	// Spec 042: classify policy blocks as a tool quarantine error category.
	// "blocked" decisions are user-visible reliability events worth counting.
	if decision == "blocked" || decision == "block" {
		telemetry.RecordErrorOn(r.TelemetryRegistry(), telemetry.ErrCatToolQuarantineBlocked)
	}

	payload := map[string]any{
		"server_name": serverName,
		"tool_name":   toolName,
		"session_id":  sessionID,
		"request_id":  requestID,
		"decision":    decision,
		"reason":      reason,
	}
	if blockReason != "" {
		payload["block_reason"] = blockReason
	}
	// A companion decision stands next to the tool_call event of the same
	// attempt (Spec 124 D2); stream consumers that list one row per attempt
	// (activity watch --view calls) skip it.
	if attr.Companion {
		payload["companion"] = true
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	r.publishEvent(newEvent(EventTypeActivityPolicyDecision, payload))
}

// EmitActivityQuarantineChange emits an event when a server's quarantine state
// changes with no caller behind it (the config-load admission gate, a scanner
// verdict). A change an operator or agent requested goes through
// EmitActivityQuarantineChangeCtx so the record names them (issue #1698).
func (r *Runtime) EmitActivityQuarantineChange(serverName string, quarantined bool, reason string) {
	r.EmitActivityQuarantineChangeCtx(context.Background(), serverName, quarantined, reason)
}

// EmitActivityQuarantineChangeCtx is EmitActivityQuarantineChange carrying the
// caller of ctx (RequestActor) and its request id on the event, so the stored
// quarantine_change row says who approved or quarantined the server.
func (r *Runtime) EmitActivityQuarantineChangeCtx(ctx context.Context, serverName string, quarantined bool, reason string) {
	payload := map[string]any{
		"server_name": serverName,
		"quarantined": quarantined,
		"reason":      reason,
	}
	stampActor(ctx, payload)
	r.publishEvent(newEvent(EventTypeActivityQuarantineChange, payload))
}

// EmitActivitySystemStart emits an event when MCPProxy server starts (Spec 024).
func (r *Runtime) EmitActivitySystemStart(version, listenAddress string, startupDurationMs int64, configPath string) {
	payload := map[string]any{
		"version":             version,
		"listen_address":      listenAddress,
		"startup_duration_ms": startupDurationMs,
		"config_path":         configPath,
	}
	r.publishEvent(newEvent(EventTypeActivitySystemStart, payload))
}

// EmitActivitySystemStop emits an event when MCPProxy server stops (Spec 024).
func (r *Runtime) EmitActivitySystemStop(reason, signal string, uptimeSeconds int64, errorMsg string) {
	payload := map[string]any{
		"reason":         reason,
		"signal":         signal,
		"uptime_seconds": uptimeSeconds,
		"error_message":  errorMsg,
	}
	r.publishEvent(newEvent(EventTypeActivitySystemStop, payload))
}

// EmitActivityInternalToolCall emits an event when an internal tool is called (Spec 024).
// internalToolName is the name of the internal tool (retrieve_tools, call_tool_read, etc.)
// targetServer and targetTool are used for call_tool_* handlers
// arguments contains the input parameters, response contains the output
// intent is the intent declaration metadata
func (r *Runtime) EmitActivityInternalToolCall(internalToolName, targetServer, targetTool, toolVariant, sessionID, requestID, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response interface{}, intent map[string]interface{}, contentTrust string) {
	r.EmitActivityInternalToolCallTruncated(internalToolName, targetServer, targetTool, toolVariant, sessionID, requestID, status, errorMsg, duration, arguments, response, intent, contentTrust, false)
}

// EmitActivityInternalToolCallTruncated is EmitActivityInternalToolCall for a
// built-in whose RECORDED response is larger than the one the agent received.
//
// The non-internal path has carried this since Spec 024 (see the
// "response_truncated" key in EmitActivityToolCallCompleted); the internal path
// did not, and that asymmetry is a correctness problem rather than a cosmetic
// one. retrieve_tools deliberately writes its FULL pre-truncation response to
// the activity log while the agent consumed only the cut text, so a record that
// does not say it was truncated is indistinguishable from a complete one.
// Anything recomputing cost from the log then tokenizes text the agent never
// paid for and OVERSTATES what mcpproxy cost — the one direction of error the
// Spec 103 token benchmark exists to prevent, and one that cannot be detected
// after the fact.
func (r *Runtime) EmitActivityInternalToolCallTruncated(internalToolName, targetServer, targetTool, toolVariant, sessionID, requestID, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response interface{}, intent map[string]interface{}, contentTrust string, responseTruncated bool) {
	r.EmitActivityInternalToolCallAttributed(internalToolName, targetServer, targetTool, toolVariant, sessionID, requestID, status, errorMsg, duration, arguments, response, intent, contentTrust, responseTruncated, ActivityAttribution{})
}

// EmitActivityInternalToolCallAttributed is EmitActivityInternalToolCallTruncated
// plus the Spec 108 FR-029 scope attribution.
func (r *Runtime) EmitActivityInternalToolCallAttributed(internalToolName, targetServer, targetTool, toolVariant, sessionID, requestID, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response interface{}, intent map[string]interface{}, contentTrust string, responseTruncated bool, attr ActivityAttribution) {
	payload := map[string]any{
		"internal_tool_name": internalToolName,
		"session_id":         sessionID,
		"request_id":         requestID,
		"status":             status,
		"error_message":      errorMsg,
	}
	duration.putPayload(payload)
	if targetServer != "" {
		payload["target_server"] = targetServer
	}
	if targetTool != "" {
		payload["target_tool"] = targetTool
	}
	if toolVariant != "" {
		payload["tool_variant"] = toolVariant
	}
	if arguments != nil {
		payload["arguments"] = arguments
	}
	if response != nil {
		payload["response"] = response
	}
	if intent != nil {
		payload["intent"] = intent
	}
	if contentTrust != "" {
		payload["content_trust"] = contentTrust
	}
	// Always set, never omitempty-style conditional: absent and false must not be
	// the same wire state here, because a consumer reading "no key" as "not
	// truncated" is exactly the silent understatement this flag prevents.
	payload["response_truncated"] = responseTruncated
	// Spec 103: pre-truncation byte lengths, the same measure the upstream
	// tool-call path carries. Every built-in call was unaccountable without
	// these — 0 means UNKNOWN in the activity log, not free, so a cost
	// recomputation had to withhold every internal row (bench records the gap
	// as ReasonInternalNoByteCounts).
	//
	// `response` here is the FULL pre-truncation value (see the doc on
	// MCPProxyServer.emitActivityInternalToolCallTruncated), which is exactly
	// what response_bytes is defined to mean. When responseTruncated is set the
	// agent consumed LESS than this, and the flag travelling beside it is what
	// lets a consumer exclude the row rather than overstate mcpproxy's cost.
	if n := jsonByteLen(arguments); n > 0 {
		payload["request_bytes"] = n
	}
	if n := jsonByteLen(response); n > 0 {
		payload["response_bytes"] = n
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	r.publishEvent(newEvent(EventTypeActivityInternalToolCall, payload))
}

// EmitActivityPromptGet emits an event when an upstream prompts/get completes
// (Finding F10). serverName/promptName identify the prompt, arguments are the
// prompt inputs, response is the *mcp.GetPromptResult (marshaled by the handler).
func (r *Runtime) EmitActivityPromptGet(serverName, promptName, sessionID, requestID, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response interface{}) {
	r.EmitActivityPromptGetAttributed(serverName, promptName, sessionID, requestID, status, errorMsg, duration, arguments, response, ActivityAttribution{})
}

// EmitActivityPromptGetAttributed is EmitActivityPromptGet plus the Spec 108
// FR-029 scope attribution.
func (r *Runtime) EmitActivityPromptGetAttributed(serverName, promptName, sessionID, requestID, status, errorMsg string, duration ActivityDuration, arguments map[string]interface{}, response interface{}, attr ActivityAttribution) {
	payload := map[string]any{
		"server_name":   serverName,
		"prompt_name":   promptName,
		"session_id":    sessionID,
		"request_id":    requestID,
		"status":        status,
		"error_message": errorMsg,
	}
	duration.putPayload(payload)
	if arguments != nil {
		payload["arguments"] = arguments
	}
	if response != nil {
		payload["response"] = response
	}
	if a := attr.payload(); a != nil {
		payload[attributionPayloadKey] = a
	}
	r.publishEvent(newEvent(EventTypeActivityPromptGet, payload))
}

// emitUpstreamPromptsChanged signals that a connected upstream changed its
// advertised prompt list at runtime (F13). Debounced by promptsRefreshDebouncer,
// so it fires at most once per window regardless of how many upstreams changed.
// server.listenForRoutingModeRefresh subscribes and calls RefreshPrompts once.
func (r *Runtime) emitUpstreamPromptsChanged() {
	r.publishEvent(newEvent(EventTypeUpstreamPromptsChanged, nil))
}

// EmitActivityConfigChange emits an event when configuration changes (Spec 024).
// action is one of: server_added, server_removed, server_updated, settings_changed
// source indicates how the change was triggered: "mcp", "cli", or "api".
// A change made by an authenticated caller goes through
// EmitActivityConfigChangeCtx so the record names them (issue #1698).
func (r *Runtime) EmitActivityConfigChange(action, affectedEntity, source string, changedFields []string, previousValues, newValues map[string]interface{}) {
	r.emitConfigChange(context.Background(), action, affectedEntity, source, changedFields, previousValues, newValues, nil)
}

// EmitActivityConfigChangeCtx is EmitActivityConfigChange for a change the
// caller of ctx made: the event carries the actor (RequestActor) and request
// id, and its source follows the actor's surface (cli, mcp, else api).
func (r *Runtime) EmitActivityConfigChangeCtx(ctx context.Context, action, affectedEntity string, changedFields []string, previousValues, newValues map[string]interface{}) {
	r.emitConfigChange(ctx, action, affectedEntity, "", changedFields, previousValues, newValues, nil)
}

// EmitActivityServerRemoved records a server removal as a config change. purged
// is the removal's purge summary ({bucket: count}, Spec 116 PR2); the activity
// record carries it in metadata["purged"] (additive).
func (r *Runtime) EmitActivityServerRemoved(name, source string, purged map[string]int) {
	r.emitConfigChange(context.Background(), "server_removed", name, source, nil, nil, nil, purged)
}

// EmitActivityServerRemovedCtx is EmitActivityServerRemoved naming the caller
// of ctx (issue #1698).
func (r *Runtime) EmitActivityServerRemovedCtx(ctx context.Context, name string, purged map[string]int) {
	r.emitConfigChange(ctx, "server_removed", name, "", nil, nil, nil, purged)
}

// EmitActivityServerRenamedCtx records a server rename as a config_change on
// the new name, carrying the old one: activity rows written before the rename
// keep the name they were recorded under, and this row links the two.
func (r *Runtime) EmitActivityServerRenamedCtx(ctx context.Context, from, to string, purged map[string]int) {
	r.emitConfigChange(ctx, "server_renamed", to, "", []string{"name"},
		map[string]interface{}{"name": from}, map[string]interface{}{"name": to}, purged)
}

// emitConfigChange is the one builder behind the config_change emitters. An
// empty source is derived from the actor's surface when ctx names one and is
// "api" otherwise (the pre-#1698 default of the REST door).
func (r *Runtime) emitConfigChange(ctx context.Context, action, affectedEntity, source string, changedFields []string, previousValues, newValues map[string]interface{}, purged map[string]int) {
	payload := map[string]any{
		"action":          action,
		"affected_entity": affectedEntity,
	}
	actor, hasActor := stampActor(ctx, payload)
	if source == "" {
		source = string(storage.ActivitySourceAPI)
		if hasActor {
			source = string(surfaceSource(actor.Surface))
		}
	}
	payload["source"] = source
	if len(changedFields) > 0 {
		payload["changed_fields"] = changedFields
	}
	if previousValues != nil {
		payload["previous_values"] = previousValues
	}
	if newValues != nil {
		payload["new_values"] = newValues
	}
	if len(purged) > 0 {
		summary := make(map[string]any, len(purged))
		for bucket, n := range purged {
			summary[bucket] = n
		}
		payload["purged"] = summary
	}
	r.publishEvent(newEvent(EventTypeActivityConfigChange, payload))
}

// EmitSensitiveDataDetected emits an event when sensitive data is detected in a tool call (Spec 026).
// activityID is the ID of the activity record where sensitive data was detected.
// detectionCount is the number of sensitive data detections found.
// maxSeverity is the highest severity level among detections (e.g., "high", "medium", "low").
// detectionTypes is a list of detection type names (e.g., "credit_card", "api_key").
// activityType is the type of that row: the SSE layer withholds the event from
// callers who may not read rows of that type (storage.IsAdminOnlyActivityType).
func (r *Runtime) EmitSensitiveDataDetected(activityID string, activityType storage.ActivityType, detectionCount int, maxSeverity string, detectionTypes []string, serverName string) {
	payload := map[string]any{
		"server_name":     serverName,
		"activity_id":     activityID,
		"activity_type":   string(activityType),
		"detection_count": detectionCount,
		"max_severity":    maxSeverity,
		"detection_types": detectionTypes,
	}
	r.publishEvent(newEvent(EventTypeSensitiveDataDetected, payload))
}

// EmitSecurityScanStarted feeds the scan-notification debouncer (Spec 077 US4,
// MCP-2207). The started signal is intentionally dropped: it is part of the
// per-scanner storm the debouncer collapses. The service still invalidates its
// summary cache independently so the UI shows "scanning" while the scan runs.
func (r *Runtime) EmitSecurityScanStarted(serverName string, _ []string, _ string) {
	// No-op for notifications: a single settled event replaces the whole
	// per-scanner lifecycle. Kept to satisfy the scanner EventEmitter contract.
	_ = serverName
}

// EmitSecurityScanProgress is dropped: intermediate per-scanner progress is the
// noise the settled-event model eliminates (Spec 077 US4).
func (r *Runtime) EmitSecurityScanProgress(_, _, _ string, _ int) {}

// EmitSecurityScanCompleted records a terminal scan result for the debouncer,
// which publishes exactly one settled event per server per scan (Spec 077 US4).
func (r *Runtime) EmitSecurityScanCompleted(serverName string, findingsSummary map[string]int) {
	if r.scanNotify != nil {
		r.scanNotify.noteTerminal(serverName, "completed", findingsSummary, "")
		return
	}
	// Fallback (no debouncer wired, e.g. some tests): publish directly so the
	// terminal result is not silently lost.
	r.publishScanSettled(serverName, "completed", findingsSummary, "")
}

// EmitSecurityScanFailed records a terminal failure for the debouncer. Under
// Spec 077 the baseline verdict is derived elsewhere; here we only ensure the
// storm still collapses to a single settled event (Spec 077 US4).
func (r *Runtime) EmitSecurityScanFailed(serverName, _, errMsg string) {
	if r.scanNotify != nil {
		r.scanNotify.noteTerminal(serverName, "failed", nil, errMsg)
		return
	}
	r.publishScanSettled(serverName, "failed", nil, errMsg)
}

// EmitSecurityScanTelemetry is the sole producer of the schema-v8 TPA scanner
// counters. The scanner package calls it exactly once per terminal, real
// (non-dry-run) Pass-1 scan JOB — never per scanner and never for the Pass-2
// deep supply-chain audit — so scans_completed/scans_failed count scans, not
// scanner invocations or passes. See scanCallbackAdapter.countsForTelemetry.
//
// Only counts cross this boundary: the server name, the scanner id, and the
// error text are not parameters at all, and the registry drops any severity key
// outside the fixed enum. Nil-safe: telemetry may be disabled or not yet
// initialized.
func (r *Runtime) EmitSecurityScanTelemetry(completed bool, findingsBySeverity map[string]int) {
	if completed {
		telemetry.RecordTPAScanCompletedOn(r.TelemetryRegistry(), findingsBySeverity)
		return
	}
	telemetry.RecordTPAScanFailedOn(r.TelemetryRegistry())
}

// publishScanSettled emits the single debounced terminal scan event.
func (r *Runtime) publishScanSettled(serverName, status string, findingsSummary map[string]int, errMsg string) {
	payload := map[string]any{
		"server_name":      serverName,
		"status":           status,
		"findings_summary": findingsSummary,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	r.publishEvent(newEvent(EventTypeSecurityScanSettled, payload))
}

// EmitSecurityIntegrityAlert emits an event for integrity violations (Spec 039).
func (r *Runtime) EmitSecurityIntegrityAlert(serverName, alertType, action string) {
	payload := map[string]any{
		"server_name": serverName,
		"alert_type":  alertType,
		"action":      action,
	}
	r.publishEvent(newEvent(EventTypeSecurityIntegrityAlert, payload))
}

// EmitSecurityScannerChanged emits an event when a scanner plugin's state
// changes — notably while a Docker image is being pulled in the background
// (Spec 039). The UI listens for this and refreshes its scanner list.
func (r *Runtime) EmitSecurityScannerChanged(scannerID, status, errMsg string) {
	payload := map[string]any{
		"scanner_id": scannerID,
		"status":     status,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	r.publishEvent(newEvent(EventTypeSecurityScannerChanged, payload))
}

// jsonByteLen returns the JSON-serialized byte length of v, or 0 when there is
// nothing to measure or it cannot be marshaled. A typed-nil pointer inside a
// non-nil interface encodes as "null"; that is 4 bytes of nothing, so it is
// reported as 0 rather than as a measured response.
func jsonByteLen(v interface{}) int {
	if v == nil {
		return 0
	}
	if rv := reflect.ValueOf(v); (rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Map ||
		rv.Kind() == reflect.Slice || rv.Kind() == reflect.Interface) && rv.IsNil() {
		return 0
	}
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}
