package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"strings"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics/hints"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qahooks"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/idlesleep"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stringutil"
	transportpkg "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// maxLastErrorLen bounds the LastError string shown in the UI; very long
// errors used to hang it.
const maxLastErrorLen = 500

// Wake reasons carried on server.woken. They name the actual trigger of a
// wake and never the reconnect_on_use flag: waking a sleeping server is
// independent of it (Spec 144 v1).
const (
	// wakeReasonCall: a tool/prompt call woke the sleeping server (the
	// synchronous wake path in the manager closes through the connect
	// notification).
	wakeReasonCall = "call"
	// wakeReasonRetry: a reconcile-planned connect/reconnect woke it.
	wakeReasonRetry = "retry"
)

// wakeDuration measures a wake from the activity stamp the wake request
// leaves (the manager stamps activity before it reconnects) to the observed
// connect edge. ok is false when there is no usable stamp: a connect that no
// wake request preceded must not report a bogus duration. The upper bound is
// the dispatch wake budget (15 s in the upstream manager) plus slack for the
// connect to complete.
func wakeDuration(start, connectAt time.Time) (ms int64, ok bool) {
	if start.IsZero() || !connectAt.After(start) {
		return 0, false
	}
	d := connectAt.Sub(start)
	if d > 30*time.Second {
		return 0, false
	}
	return d.Milliseconds(), true
}

// EmitWakeFailed reports a definitive sleeper-wake connect failure (reason
// "call", from the call-route wake in the upstream manager) so the activity
// log records a server_wake_failed row. The supervisor's own reconcile retry
// path emits reason "retry"; distinct reasons avoid double-counting a failed
// call-route wake followed by a successful retry.
func (s *Supervisor) EmitWakeFailed(serverName string, wakeMs int64) {
	s.emitEvent(Event{
		Type:       EventServerWakeFailed,
		ServerName: serverName,
		Timestamp:  time.Now(),
		Payload: map[string]interface{}{
			"reason":  wakeReasonCall,
			"wake_ms": wakeMs,
		},
	})
}

// truncateLastError caps an upstream error for status.LastError without
// splitting a multi-byte rune.
func truncateLastError(msg string) string {
	if len(msg) > maxLastErrorLen {
		return stringutil.UTF8Prefix(msg, maxLastErrorLen) + "... (truncated)"
	}
	return msg
}

// classifyAndAttach converts a raw connection error into a DiagnosticError and
// stores it on the server status. Called from the supervisor's reconcile and
// event paths. Spec 044.
func classifyAndAttach(status *stateview.ServerStatus, err error, hints diagnostics.ClassifierHints) {
	if err == nil {
		status.Diagnostic = nil
		return
	}
	hints.ServerID = status.Name
	code := diagnostics.Classify(err, hints)
	if code == "" {
		// Classify always returns at least UnknownUnclassified for non-nil err,
		// so reaching here means a logic regression. Defensive fallback keeps
		// the UI useful instead of silently dropping the signal.
		code = diagnostics.UnknownUnclassified
	}
	entry, _ := diagnostics.Get(code)
	msg := err.Error()
	const maxCause = 256
	if len(msg) > maxCause {
		msg = stringutil.UTF8Prefix(msg, maxCause) + "..."
	}
	status.Diagnostic = &diagnostics.DiagnosticError{
		Code:     code,
		Severity: entry.Severity,
		Cause:    msg,
		// MCP-2909: runtime-aware override of the static catalog message when
		// context (detected runtime + recommended image + override culprit) is
		// available; empty otherwise so the generic UserMessage is used.
		Remediation: diagnostics.RuntimeAwareRemediation(code, hints),
		ServerID:    status.Name,
		DetectedAt:  time.Now(),
	}
}

// applyRetryStopped projects a connection's permanent-park state onto the read
// model. Both stateview writers (the reconcile sweep and the event fast path)
// call it, because RetryCount is written by both and a status that carried a
// stale RetryStopped next to a fresh RetryCount would tell the user the opposite
// of the truth (GH #1145).
func applyRetryStopped(status *stateview.ServerStatus, ci *types.ConnectionInfo) {
	if ci == nil || !ci.Terminal || ci.RetryCount < types.PermanentFailureAttempts {
		status.RetryStopped = false
		status.RetryStoppedCode = ""
		status.RetryStoppedReason = ""
		return
	}
	status.RetryStopped = true
	status.RetryStoppedCode = ci.TerminalCode
	status.RetryStoppedReason = terminalReason(ci)
}

// terminalReason renders the user-facing cause of a permanent park. It prefers
// the diagnostics catalog message for the code that justified stopping — that is
// the text written to tell a user how to fix exactly this — and falls back to
// the raw error so the reason is never empty.
func terminalReason(ci *types.ConnectionInfo) string {
	if ci == nil {
		return ""
	}
	raw := ""
	if ci.LastError != nil {
		raw = ci.LastError.Error()
	}
	return diagnostics.PermanentFailureReason(diagnostics.Code(ci.TerminalCode), raw)
}

// classifierHints builds the diagnostics.ClassifierHints for a server's failure,
// including the Docker-isolation enrichment context (MCP-2909) the
// DockerExecNotFound remediation needs: the configured command (→ detected
// runtime), the per-server isolation.image override (likely culprit), and the
// global default_images map (→ recommended image). The args come along for
// DockerMissingToolchain, which reads them to tell a git dependency apart from
// any other missing tool (#1144). The enrichment fields are
// only populated for Docker-isolated servers; they are inert for every other
// code.
func (s *Supervisor) classifierHints(srv *config.ServerConfig, transport string) diagnostics.ClassifierHints {
	var global *config.Config
	if snap := s.configSvc.Current(); snap != nil {
		global = snap.Config
	}
	return hints.For(global, srv, transport)
}

// Supervisor manages the desired vs actual state reconciliation for upstream servers.
// It subscribes to config changes and emits events when server states change.
type Supervisor struct {
	logger *zap.Logger

	// Config service for desired state
	configSvc *configsvc.Service

	// Upstream adapter for actual state
	upstream UpstreamInterface

	// State tracking
	snapshot atomic.Value // *ServerStateSnapshot
	version  int64
	stateMu  sync.RWMutex

	// toolTierGeneration is bumped once per publishDiscoveredTools call (Spec
	// 108 FR-027): any tool's effective annotations may have changed, or a
	// tool may have appeared/disappeared, whenever a server's discovered
	// tool set is republished. It is a deliberately coarse, whole-fleet
	// counter — bumped on every discovery publish, not only one that
	// actually changed a tier — rather than a diff against the previous
	// tool set: the safe direction for a cache-invalidation signal is to
	// over-invalidate (an extra read_cache miss) rather than under-invalidate
	// (a stale cached page surviving a real annotation change). Read via
	// ToolTierGeneration(); a caller stamps it on a cache entry's producer
	// authorization (internal/server/cache_authz.go) alongside the profile's
	// own PolicyFingerprint.
	toolTierGeneration atomic.Uint64

	// State view for read model (Phase 4)
	stateView *stateview.View

	// Event publishing
	eventCh   chan Event
	listeners []chan Event
	eventMu   sync.RWMutex

	// Callback for reactive tool discovery on server connection
	onServerConnectedCallback func(serverName string)
	callbackMu                sync.RWMutex

	// errorCodeNotifier is an optional hook called whenever a DiagnosticError
	// is classified and attached to a server status. Used by the telemetry
	// layer to increment diagnostics counters (Spec 044 Phase H). The argument
	// is a stable MCPX_* code string. Safe to leave nil; calls are no-ops.
	errorCodeNotifier func(code string)

	// Inspection exemptions for temporary connections to quarantined servers
	inspectionExemptions   map[string]time.Time
	inspectionExemptionsMu sync.RWMutex
	// exemptionHold reports whether serverName's exemption must be held past
	// its expiry (GH #1722: an OAuth login for the server is in flight, and the
	// expiry-driven disconnect would invalidate it). Nil: no hold. Set once at
	// construction (SetInspectionExemptionHold), read under
	// inspectionExemptionsMu; it must be cheap and must not call back into the
	// supervisor.
	exemptionHold func(serverName string) bool
	// exemptionHoldGrace is how far a held exemption is extended each time its
	// expiry is reached, and the most it outlives the login that held it.
	exemptionHoldGrace time.Duration

	// Circuit breaker for inspection failures (Phase 2: Issue #105 stability)
	inspectionFailures   map[string]*inspectionFailureInfo
	inspectionFailuresMu sync.RWMutex

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// actionWg tracks in-flight reconcile action goroutines (Connect/Disconnect/
	// Reconnect/Remove). Stop() drains it BEFORE disconnecting upstream clients so
	// a Connect can never overlap a Disconnect on the same client (root fix for the
	// MCP-770 race cascade, MCP-783). stopping (guarded by stateMu) gates dispatch
	// so no new action is added once Stop() begins — preventing a WaitGroup
	// Add-after-Wait.
	actionWg sync.WaitGroup
	// actionsInFlight mirrors actionWg as a readable count, and
	// startupReconciled is set once the delayed startup reconciliation pass
	// has dispatched. Together they back ReconcileQuiescent (observability
	// and deterministic tests only; never consulted by production logic).
	actionsInFlight   atomic.Int64
	startupReconciled atomic.Bool
	stopping          bool

	// beforeExecuteAction is a Spec 116 PR3 test seam (plan.md §Test seams):
	// it runs in an action goroutine before the action touches the manager.
	// Nil in production.
	beforeExecuteAction atomic.Pointer[func(serverName string, action ReconcileAction)]
}

// SetBeforeExecuteActionHookForTest installs the beforeExecuteAction seam
// (T3.3, T3.6, T3.9). Test-only.
func (s *Supervisor) SetBeforeExecuteActionHookForTest(fn func(serverName string, action ReconcileAction)) {
	if fn == nil {
		s.beforeExecuteAction.Store(nil)
		return
	}
	s.beforeExecuteAction.Store(&fn)
}

// inspectionFailureInfo tracks inspection failures for circuit breaker pattern
type inspectionFailureInfo struct {
	consecutiveFailures int
	lastFailureTime     time.Time
	cooldownUntil       time.Time
}

// UpstreamInterface defines the interface for upstream adapters.
//
// Spec 116 PR3 (#1563): every registry change and connect is bound to the
// commit generation of the snapshot the action was planned from, and a
// disconnect to the exact instance it observed. The adapter returns
// upstream.ErrStaleGeneration, and does nothing, when a newer commit (or a
// same-generation replacement) superseded the action.
type UpstreamInterface interface {
	// AddServerAt installs (or keeps) the instance serving cfg at gen.
	AddServerAt(name string, cfg *config.ServerConfig, gen int64) error
	// RemoveServerAt removes the instance; gen 0 removes a server the
	// committed configuration no longer has.
	RemoveServerAt(name string, gen int64) error
	// ConnectServerAt connects the instance serving name at gen.
	ConnectServerAt(ctx context.Context, name string, gen int64) error
	// DisconnectServerAt disconnects exactly instance inst serving name at gen.
	DisconnectServerAt(name string, gen int64, inst managed.InstanceID) error
	ConnectAll(ctx context.Context) error
	GetServerState(name string) (*ServerState, error)
	GetAllStates() map[string]*ServerState
	IsUserLoggedOut(name string) bool // Returns true if user explicitly logged out (prevents auto-reconnect)
	Subscribe() <-chan Event
	Unsubscribe(ch <-chan Event)
	Close()
}

// activityCheckedDisconnector is an OPTIONAL adapter capability. An adapter
// that can observe the managed client's live activity edge uses it for
// ActionSleep: a call that arrived after the reconcile snapshot must not be
// slept merely because the pre-fetched snapshot looked idle. Returning
// upstream.ErrStaleGeneration is a no-op (the supervisor treats it as a
// superseded action); adapters without the method keep the plain generation-
// checked disconnect. This deliberately does not widen UpstreamInterface, so
// existing mocks stay valid.
type activityCheckedDisconnector interface {
	DisconnectServerAtIfIdle(name string, gen int64, inst managed.InstanceID, expectedActivity time.Time) error
}

// New creates a new supervisor.
func New(configSvc *configsvc.Service, upstream UpstreamInterface, logger *zap.Logger) *Supervisor {
	if logger == nil {
		logger = zap.NewNop()
	}

	ctx, cancel := context.WithCancel(context.Background())

	s := &Supervisor{
		logger:               logger,
		configSvc:            configSvc,
		upstream:             upstream,
		version:              0,
		stateView:            stateview.New(),
		eventCh:              make(chan Event, 500), // Phase 6: Increased buffer for async operations
		listeners:            make([]chan Event, 0),
		inspectionExemptions: make(map[string]time.Time),
		exemptionHoldGrace:   inspectionExemptionHoldGrace,
		inspectionFailures:   make(map[string]*inspectionFailureInfo),
		ctx:                  ctx,
		cancel:               cancel,
	}

	// Initialize empty snapshot
	s.snapshot.Store(&ServerStateSnapshot{
		Servers:   make(map[string]*ServerState),
		Timestamp: time.Now(),
		Version:   0,
	})

	return s
}

// Start begins the supervisor's reconciliation loop.
func (s *Supervisor) Start() {
	s.logger.Info("Starting supervisor")

	// Subscribe to config changes
	configUpdates := s.configSvc.Subscribe(s.ctx)

	// Subscribe to upstream events
	upstreamEvents := s.upstream.Subscribe()

	// Start event forwarding goroutine
	s.wg.Add(1)
	go s.forwardUpstreamEvents(upstreamEvents)

	// Start reconciliation loop
	s.wg.Add(1)
	go s.reconciliationLoop(configUpdates)

	// Start exemption cleanup loop
	s.wg.Add(1)
	go s.exemptionCleanupLoop()

	// Phase 7.1: Trigger initial reconciliation to populate StateView.
	// Registered in s.wg with a ctx-aware timer (Spec 080 FR-010/FR-011,
	// review round 5): Stop() cancels s.ctx and then waits on s.wg, so it
	// either cancels this goroutine inside the 500ms warm-up window or waits
	// for the reconcile to finish. A bare time.Sleep goroutine here could wake
	// AFTER Stop() returned and write last_error_code/diagnostics via
	// reconcile()/updateStateView()/notifyErrorCode() — after the clean-
	// shutdown marker resolved, or against a closed DB.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		timer := time.NewTimer(500 * time.Millisecond) // Give servers time to connect
		defer timer.Stop()
		select {
		case <-s.ctx.Done():
			s.logger.Debug("Supervisor stopping before initial reconciliation")
			return
		case <-timer.C:
		}
		currentConfig := s.configSvc.Current()
		defer s.startupReconciled.Store(true)
		if err := s.reconcile(currentConfig); err != nil {
			s.logger.Error("Initial reconciliation failed", zap.Error(err))
		} else {
			s.logger.Info("Initial reconciliation completed, StateView populated")
		}
	}()

	s.logger.Info("Supervisor started")
}

// reconciliationLoop processes config updates and reconciles state.
func (s *Supervisor) reconciliationLoop(configUpdates <-chan configsvc.Update) {
	defer s.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			s.logger.Info("Supervisor reconciliation loop stopping")
			return

		case update, ok := <-configUpdates:
			if !ok {
				s.logger.Warn("Config updates channel closed")
				return
			}

			s.logger.Info("Config update received, reconciling",
				zap.String("type", string(update.Type)),
				zap.Int64("version", update.Snapshot.Version))

			if err := s.reconcile(update.Snapshot); err != nil {
				s.logger.Error("Reconciliation failed", zap.Error(err))
				s.emitEvent(Event{
					Type:      EventReconciliationFailed,
					Timestamp: time.Now(),
					Payload: map[string]interface{}{
						"error":   err.Error(),
						"version": update.Snapshot.Version,
					},
				})
			} else {
				s.emitEvent(Event{
					Type:      EventReconciliationComplete,
					Timestamp: time.Now(),
					Payload: map[string]interface{}{
						"version": update.Snapshot.Version,
					},
				})
			}

		case <-ticker.C:
			// Periodic reconciliation to handle drift
			s.logger.Debug("Periodic reconciliation check")
			currentConfig := s.configSvc.Current()
			if err := s.reconcile(currentConfig); err != nil {
				s.logger.Error("Periodic reconciliation failed", zap.Error(err))
			}
		}
	}
}

// exemptionCleanupLoop periodically checks for expired inspection exemptions.
func (s *Supervisor) exemptionCleanupLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			s.logger.Info("Exemption cleanup loop stopping")
			return

		case <-ticker.C:
			expiredServers := s.collectExpiredExemptions(time.Now())

			// Trigger reconciliation for each expired exemption to disconnect servers
			for _, serverName := range expiredServers {
				s.logger.Warn("⚠️ Inspection exemption expired, triggering disconnect",
					zap.String("server", serverName))

				currentConfig := s.configSvc.Current()
				if err := s.reconcile(currentConfig); err != nil {
					s.logger.Error("Failed to trigger reconciliation after exemption expiry",
						zap.String("server", serverName),
						zap.Error(err))
				}
			}
		}
	}
}

// reconcile compares desired vs actual state and takes corrective actions.
// Phase 6 Fix: Made fully async to prevent blocking HTTP server startup.
func (s *Supervisor) reconcile(configSnapshot *configsvc.Snapshot) error {
	// IMPORTANT: Fetch ALL manager-dependent data BEFORE acquiring stateMu.Lock().
	// GetAllStates() and IsUserLoggedOut() call manager.GetClient() which needs manager.mu.RLock().
	// If we held stateMu.Lock() first while a concurrent goroutine holds manager.mu.Lock()
	// (e.g., during AddServerConfig), the event processing channel fills up and events are dropped,
	// causing the stateview to permanently show stale "Connecting..." status.
	actualStates := s.upstream.GetAllStates()

	// Pre-fetch user logout status for all servers
	userLoggedOut := make(map[string]bool)
	for _, srv := range configSnapshot.Config.Servers {
		if srv != nil {
			userLoggedOut[srv.Name] = s.upstream.IsUserLoggedOut(srv.Name)
		}
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	s.logger.Debug("Starting reconciliation",
		zap.Int("desired_servers", configSnapshot.ServerCount()),
		zap.Int("actual_states", len(actualStates)))

	plan := s.computeReconcilePlan(configSnapshot, actualStates, userLoggedOut)

	// MCP-783: once Stop() has begun (stopping set under stateMu), do not dispatch
	// new action goroutines. This keeps all actionWg.Add calls strictly ordered
	// before Stop()'s actionWg.Wait (no Add-after-Wait) and guarantees no Connect
	// can start after we begin draining for disconnect.
	if s.stopping {
		s.logger.Debug("Supervisor stopping, skipping reconcile action dispatch")
		s.updateSnapshot(configSnapshot, actualStates)
		return nil
	}

	// Phase 6 Fix: Execute actions asynchronously to prevent blocking
	// Each action runs in its own goroutine with timeout
	actionCount := 0
	for serverName, action := range plan.Actions {
		if action == ActionNone {
			continue // Skip no-op actions
		}

		actionCount++
		s.logger.Debug("Dispatching reconcile action",
			zap.String("server", serverName),
			zap.String("action", string(action)))

		// Launch each action in a goroutine. Tracked by actionWg (Add under stateMu,
		// before the goroutine starts) so Stop() can drain in-flight actions before
		// disconnecting clients.
		s.actionWg.Add(1)
		s.actionsInFlight.Add(1)
		// Bind the action to what it was planned from (Spec 116 PR3): the
		// server's commit generation in this snapshot and, for an action on
		// the live instance, that instance.
		planned := plannedAction{Action: action}
		if sg, ok := configSnapshot.ServerGeneration(serverName); ok {
			planned.Gen = sg.Gen
		}
		if actual, ok := actualStates[serverName]; ok && actual != nil {
			planned.Instance = actual.InstanceID
			// The activity edge this sleep decision was
			// based on. The adapter re-checks it immediately before the
			// disconnect so a call arriving after the pre-fetch cannot be
			// slept on a stale snapshot.
			planned.Activity = actual.LastActivity
		}
		if action == ActionSleep {
			planned.SleepReason = plan.SleepReasons[serverName]
			var current *ServerState
			if snap := s.CurrentSnapshot(); snap != nil {
				current = snap.Servers[serverName]
			}
			planned.SleepTimeout, planned.IdleDuration = sleepTimings(
				configSnapshot.Config, configSnapshot.GetServer(serverName),
				actualStates[serverName], current, planned.SleepReason, plan.Timestamp)
		}
		go func(name string, act plannedAction, snapshot *configsvc.Snapshot) {
			defer s.actionWg.Done()
			defer s.actionsInFlight.Add(-1)
			if err := s.executeAction(name, act, snapshot); err != nil {
				s.logger.Error("Failed to execute action",
					zap.String("server", name),
					zap.String("action", string(act.Action)),
					zap.Error(err))
			} else {
				s.logger.Debug("Action completed successfully",
					zap.String("server", name),
					zap.String("action", string(act.Action)))
			}
		}(serverName, planned, configSnapshot)
	}

	// Update state snapshot immediately using actual states from manager
	s.updateSnapshot(configSnapshot, actualStates)

	s.logger.Debug("Reconciliation dispatched",
		zap.Int("actions_dispatched", actionCount),
		zap.String("note", "actions running asynchronously"))

	return nil
}

// computeReconcilePlan determines what actions need to be taken.
// actualStates and userLoggedOut are pre-fetched OUTSIDE stateMu.Lock() to prevent lock ordering issues.
func (s *Supervisor) computeReconcilePlan(configSnapshot *configsvc.Snapshot, actualStates map[string]*ServerState, userLoggedOut map[string]bool) *ReconcilePlan {
	plan := &ReconcilePlan{
		Actions:      make(map[string]ReconcileAction),
		SleepReasons: make(map[string]string),
		Timestamp:    time.Now(),
		Reason:       "config_update",
	}

	currentSnapshot := s.CurrentSnapshot()
	desiredServers := configSnapshot.Config.Servers

	// Check for servers that need to be added or updated
	for _, desiredServer := range desiredServers {
		if desiredServer == nil {
			continue
		}

		name := desiredServer.Name
		currentState, exists := currentSnapshot.Servers[name]

		// Use actual connection state from manager (more reliable than snapshot which depends on events)
		actuallyConnected := false
		if actual, ok := actualStates[name]; ok {
			actuallyConnected = actual.Connected
		}

		sleeping := exists && currentState != nil && currentState.Sleeping
		if !exists {
			// New server needs to be added
			if desiredServer.Enabled && (!desiredServer.Quarantined || s.IsInspectionExempted(name)) {
				plan.Actions[name] = ActionConnect
			} else {
				plan.Actions[name] = ActionNone
			}
		} else {
			// Existing server - check if config changed
			if s.configChanged(currentState.Config, desiredServer) {
				// Spec 144 FR-047/FR-015: a config change to a sleeping server
				// applies at its next start, so the sleeper is left alone (the
				// wake reads the new config). Disable, removal and quarantine
				// still win at once, which is why they keep the reconnect.
				if sleeping && desiredServer.Enabled && !desiredServer.Quarantined {
					plan.Actions[name] = ActionNone
				} else {
					plan.Actions[name] = ActionReconnect
				}
			} else if desiredServer.Enabled && (!desiredServer.Quarantined || s.IsInspectionExempted(name)) && actuallyConnected {
				// Connected servers are the only sleep candidates. The policy
				// engine owns every guard; this call is a pure decision.
				input := s.idleSleepInput(configSnapshot.Config, desiredServer, actualStates[name], currentState, userLoggedOut[name], plan.Timestamp)
				decision := idlesleep.Evaluate(input)
				if decision.Act == idlesleep.ActSleep {
					plan.Actions[name] = ActionSleep
					plan.SleepReasons[name] = decision.Reason
					continue
				}
				plan.Actions[name] = ActionNone
			} else if desiredServer.Enabled && (!desiredServer.Quarantined || s.IsInspectionExempted(name)) && !actuallyConnected {
				// Should be connected but isn't (or has inspection exemption).
				// A sleeping marker suppresses the next tick's connect;
				// without this the sleep would be undone immediately.
				if sleeping {
					plan.Actions[name] = ActionNone
				} else if userLoggedOut[name] {
					// Don't auto-reconnect if user explicitly logged out
					plan.Actions[name] = ActionNone
				} else if actual, ok := actualStates[name]; ok && !actual.ConnectionInfo.ShouldAutoReconnect(plan.Timestamp) {
					// Respect the client's retry policy: exponential backoff after
					// consecutive failures, the coarse OAuth ladder, half-hourly
					// probes once the client gave up, and PendingAuth servers
					// parked waiting on user OAuth login. Without this gate the
					// periodic 30s reconciliation re-dials a dead upstream forever,
					// hammering the remote server (~3 requests per tick).
					s.logger.Debug("Skipping auto-reconnect (backoff/pending-auth/permanent)",
						zap.String("server", name),
						zap.String("state", actual.ConnectionInfo.State.String()),
						zap.Int("retry_count", actual.ConnectionInfo.RetryCount),
						zap.Bool("terminal", actual.ConnectionInfo.Terminal),
						zap.String("terminal_code", actual.ConnectionInfo.TerminalCode))
					plan.Actions[name] = ActionNone
				} else {
					plan.Actions[name] = ActionConnect
				}
			} else if (!desiredServer.Enabled || (desiredServer.Quarantined && !s.IsInspectionExempted(name))) && actuallyConnected {
				// Shouldn't be connected but is (or exemption expired)
				plan.Actions[name] = ActionDisconnect
			} else {
				plan.Actions[name] = ActionNone
			}
		}
	}

	// Check for servers that need to be removed
	desiredNames := make(map[string]bool)
	for _, srv := range desiredServers {
		if srv != nil {
			desiredNames[srv.Name] = true
		}
	}

	for name := range currentSnapshot.Servers {
		if !desiredNames[name] {
			plan.Actions[name] = ActionRemove
		}
	}

	return plan
}

// idleSleepInput builds the pure policy input from the desired config and the
// actual/snapshot state. An unset idle_sleep_timeout resolves to the built-in
// default (0 in v1: no sleep), so only an explicit positive value arms
// Evaluate.
func (s *Supervisor) idleSleepInput(global *config.Config, desired *config.ServerConfig, actual, current *ServerState, loggedOut bool, now time.Time) idlesleep.Input {
	if global == nil {
		global = &config.Config{}
	}
	if desired == nil {
		desired = &config.ServerConfig{}
	}

	in := idlesleep.Input{
		Now:     now,
		Enabled: desired.Enabled,
		// A quarantine inspection exemption lets a held server run while it is
		// inspected; it never makes that server eligible to sleep.
		Quarantined:   desired.Quarantined,
		UserLoggedOut: loggedOut,
		IdleTimeout:   global.ResolveIdleSleepTimeout(desired),
	}
	// Spec 144 FR-005: an ineligible server ignores the setting entirely. Zero
	// the timeout so Evaluate's guards answer "none" without adding an
	// eligibility field to the pure policy.
	if !idleSleepEligible(global, desired) {
		in.IdleTimeout = 0
	}
	if in.IdleTimeout <= 0 {
		return in
	}

	lastActivity := time.Time{}
	if actual != nil {
		in.Connected = actual.Connected
		in.InFlight = actual.InFlight
		lastActivity = actual.LastActivity
	}
	if current != nil {
		// Only a completed discovery pass for THIS connection certifies the
		// retained state. The adapter does not populate actual.Tools, so
		// without this gate a newly reconnected server could be slept on the
		// previous connection's activity before its fresh discovery pass had
		// published. Zero the timeout (the same encoding as the eligibility
		// gate above) so the policy stays pure and knows nothing about tools:
		// an empty tool set is fine, prompt-only and resource-only servers
		// sleep too (FR-011).
		if !current.ToolsDiscovered || current.DiscoveryEpoch != current.ConnectionEpoch {
			in.IdleTimeout = 0
			return in
		}
		if lastActivity.IsZero() {
			lastActivity = current.LastActivity
		}
	} else {
		in.IdleTimeout = 0
		return in
	}
	in.LastActivity = lastActivity
	return in
}

// idleSleepEligible implements Spec 144 FR-005: only a stdio server that
// MCPProxy launches itself as a local process, without Docker isolation, may
// sleep. Sleep stops the local child; it cannot stop what a remote transport or
// a container actually serves, and the stop cannot confirm a container is gone.
func idleSleepEligible(global *config.Config, srv *config.ServerConfig) bool {
	if srv == nil {
		return false
	}
	// Self-started stdio only. A URL means a remote transport (HTTP/SSE),
	// even when a command is also configured (out of scope for v1).
	if srv.Command == "" || srv.URL != "" {
		return false
	}
	if srv.Protocol != "" && srv.Protocol != "stdio" {
		return false
	}
	// The command itself launches a container: MCPProxy cannot prove it owns
	// that container, and killing the local CLI does not stop a remote one.
	if config.IsDockerCommand(srv.Command) || isContainerRuntimeCLI(srv.Command) {
		return false
	}
	// Docker isolation is out of scope for v1 (a container-identity design is
	// a follow-up): the confirmed stop cannot verify the container is gone.
	if global != nil && config.ResolveIsolation(global.DockerIsolation, srv).Mode == config.IsolationModeDocker {
		return false
	}
	return true
}

// isContainerRuntimeCLI reports whether the command is a container CLI
// (docker, podman, nerdctl, finch): its process serves a container, not the
// stdio server MCPProxy can stop, so the server is never sleep-eligible
// (Spec 144 FR-005/FR-006). Matches the basename, so full paths such as
// /usr/bin/podman are caught too.
func isContainerRuntimeCLI(command string) bool {
	switch strings.ToLower(filepath.Base(strings.TrimSpace(command))) {
	case "docker", "podman", "nerdctl", "finch":
		return true
	default:
		return false
	}
}

// sleepTimings fills the log/event detail fields for a planned sleep action.
func sleepTimings(global *config.Config, desired *config.ServerConfig, actual, current *ServerState, reason string, now time.Time) (timeout, idleDuration time.Duration) {
	if global == nil || desired == nil {
		return 0, 0
	}
	timeout = global.ResolveIdleSleepTimeout(desired)
	last := time.Time{}
	if actual != nil {
		last = actual.LastActivity
	}
	if last.IsZero() && current != nil {
		last = current.LastActivity
	}
	if !last.IsZero() {
		idleDuration = now.Sub(last)
		if idleDuration < 0 {
			idleDuration = 0
		}
	}
	return timeout, idleDuration
}

// configChanged checks if a server's connection configuration has changed, which
// makes the reconcile plan ActionReconnect.
//
// ActionReconnect is computed BEFORE the auto-reconnect backoff gate, so it is
// the documented bypass: a user-driven config change for this server reconnects
// it whatever the ladder says. Since GH #1145 that bypass is also the ONLY way a
// permanently parked server comes back on its own, so the comparison has to see
// every connection field — this used to check five of them, and an unresolvable
// `args` or a wrong `isolation.image` (the two most likely causes of a permanent
// failure) were both invisible to it.
func (s *Supervisor) configChanged(old, new *config.ServerConfig) bool {
	return !config.ConnectionEquivalent(old, new)
}

// plannedAction is a reconcile action bound to what it was planned from
// (Spec 116 PR3): Gen is the server's commit generation in the planning
// snapshot (0 when the snapshot carries none, or the server is absent), and
// Instance the live manager instance the plan observed (0 when none).
// Activity is the observed LastActivity edge behind a sleep decision; an
// adapter that implements activityCheckedDisconnector re-checks it at dispatch.
type plannedAction struct {
	Action      ReconcileAction
	Gen         int64
	Instance    managed.InstanceID
	Activity    time.Time
	SleepReason string
	// SleepTimeout is the resolved idle timeout; IdleDuration is the observed
	// idle time. Both are log/event detail only and never affect the decision.
	SleepTimeout time.Duration
	IdleDuration time.Duration
}

// executeAction performs the specified action on a server. Every manager
// call is bound to the planned generation (and instance), so an action a
// newer commit superseded while it waited is a no-op: the adapter answers
// upstream.ErrStaleGeneration, logged at debug level (FR-020).
func (s *Supervisor) executeAction(serverName string, planned plannedAction, configSnapshot *configsvc.Snapshot) error {
	action := planned.Action
	s.logger.Debug("Executing action",
		zap.String("server", serverName),
		zap.String("action", string(action)),
		zap.Int64("generation", planned.Gen))

	if h := s.beforeExecuteAction.Load(); h != nil && action != ActionNone {
		(*h)(serverName, action)
	}

	stale := func(err error) bool {
		if !errors.Is(err, upstream.ErrStaleGeneration) {
			return false
		}
		s.logger.Debug("Supervisor action superseded by a newer config commit or instance; skipping",
			zap.String("server", serverName),
			zap.String("action", string(action)),
			zap.Int64("generation", planned.Gen),
			zap.Uint64("instance", uint64(planned.Instance)))
		return true
	}

	switch action {
	case ActionNone:
		// No action needed
		return nil

	case ActionConnect, ActionReconnect:
		wasSleeping := s.serverSleeping(serverName)
		// ActionReconnect has deliberately no separate disconnect leg: the
		// commit that changed the connection settings already unregistered
		// the old instance (AdvanceGenerations, commit step 7), and
		// AddServerAt installs the instance for the planned generation only
		// while that generation is current. A by-name disconnect here used
		// to tear down the fresh instance the commit's worker was connecting
		// (the #1603 regression).
		serverConfig := configSnapshot.GetServer(serverName)
		if serverConfig == nil {
			return fmt.Errorf("server config not found: %s", serverName)
		}

		if err := s.upstream.AddServerAt(serverName, serverConfig, planned.Gen); err != nil {
			if stale(err) {
				return nil
			}
			return fmt.Errorf("failed to add server: %w", err)
		}

		// Connect if enabled and (not quarantined OR has inspection exemption)
		if serverConfig.Enabled && (!serverConfig.Quarantined || s.IsInspectionExempted(serverName)) {
			// Log security event when connecting quarantined server via exemption
			if serverConfig.Quarantined && s.IsInspectionExempted(serverName) {
				s.logger.Warn("⚠️ Connecting quarantined server for inspection",
					zap.String("server", serverName),
					zap.String("action", string(action)))
			}

			// s.ctx carries no deadline on purpose (#1772): the manager bounds
			// every connect with the server's resolved init_timeout
			// (Manager.connectInstanceCtx), and a shorter parent deadline here
			// would silently cap an init_timeout above it. The other actions
			// take no context.
			wakeStart := time.Now()
			connectErr := s.upstream.ConnectServerAt(s.ctx, serverName, planned.Gen)
			if connectErr != nil && !stale(connectErr) {
				s.logger.Warn("Failed to connect server (will retry)",
					zap.String("server", serverName),
					zap.Error(connectErr))
				if wasSleeping {
					// Spec 144 FR-030: the wake that failed gets its own row.
					s.emitEvent(Event{
						Type:       EventServerWakeFailed,
						ServerName: serverName,
						Timestamp:  time.Now(),
						Payload: map[string]interface{}{
							"reason":  wakeReasonRetry,
							"wake_ms": time.Since(wakeStart).Milliseconds(),
						},
					})
				}
				// Don't return error - managed client will retry
			}
			if wasSleeping && connectErr == nil {
				s.setSleepingMarker(serverName, false)
				s.emitEvent(Event{
					Type:       EventServerWoken,
					ServerName: serverName,
					Timestamp:  time.Now(),
					Payload: map[string]interface{}{
						"reason":  wakeReasonRetry,
						"wake_ms": time.Since(wakeStart).Milliseconds(),
					},
				})
				s.logger.Info("Server woken from idle sleep",
					zap.String("server", serverName),
					zap.String("reason", wakeReasonRetry))
			}
		}

		return nil

	case ActionSleep:
		reason := planned.SleepReason
		if reason == "" {
			reason = idlesleep.ReasonIdle
		}
		// Set the marker BEFORE the disconnect so a reconcile tick racing
		// with this action cannot plan ActionConnect. Any failed action,
		// stale generation included, restores the previous state.
		previousSleeping := s.serverSleeping(serverName)
		s.setSleepingMarker(serverName, true)
		// The optional activity check closes the window between the
		// pre-fetched reconcile snapshot and this dispatch: a tool/prompt
		// call that stamped a newer activity edge (or is in flight now)
		// makes the sleep action a no-op, exactly like a stale generation.
		var disconnectErr error
		if checked, ok := s.upstream.(activityCheckedDisconnector); ok {
			disconnectErr = checked.DisconnectServerAtIfIdle(serverName, planned.Gen, planned.Instance, planned.Activity)
		} else {
			disconnectErr = s.upstream.DisconnectServerAt(serverName, planned.Gen, planned.Instance)
		}
		if disconnectErr != nil {
			s.setSleepingMarker(serverName, previousSleeping)
			if stale(disconnectErr) {
				return nil
			}
			return disconnectErr
		}
		s.emitEvent(Event{
			Type:       EventServerSleeping,
			ServerName: serverName,
			Timestamp:  time.Now(),
			Payload: map[string]interface{}{
				"reason":   reason,
				"timeout":  planned.SleepTimeout.String(),
				"idle_for": planned.IdleDuration.String(),
			},
		})
		s.logger.Info("Server put to sleep",
			zap.String("server", serverName),
			zap.String("reason", reason),
			zap.Duration("timeout", planned.SleepTimeout),
			zap.Duration("idle_for", planned.IdleDuration))
		return nil

	case ActionDisconnect:
		if qahooks.ParkSupervisorDisconnect != nil {
			qahooks.ParkSupervisorDisconnect(serverName)
		}
		if err := s.upstream.DisconnectServerAt(serverName, planned.Gen, planned.Instance); err != nil {
			if stale(err) {
				return nil
			}
			return err
		}
		return nil

	case ActionRemove:
		// The commit that removed the server already unregistered its
		// instance; this only clears what is left, and only while the
		// committed configuration still lacks the name.
		if err := s.upstream.RemoveServerAt(serverName, 0); err != nil {
			if stale(err) {
				return nil
			}
			return err
		}
		return nil

	default:
		return fmt.Errorf("unknown action: %s", action)
	}
}

// updateSnapshot updates the current state snapshot.
// actualStates is pre-fetched from the manager OUTSIDE stateMu.Lock() to prevent lock ordering issues
// and to ensure we always have the latest connection state (not dependent on event delivery).
func (s *Supervisor) updateSnapshot(configSnapshot *configsvc.Snapshot, actualStates map[string]*ServerState) {
	s.version++
	now := time.Now()

	// Get existing snapshot for data that's only available from events (tools, last seen, etc.)
	currentSnapshot := s.CurrentSnapshot()
	existingStates := make(map[string]*ServerState)
	if currentSnapshot != nil {
		for name, state := range currentSnapshot.Servers {
			existingStates[name] = state
		}
	}

	// Merge desired and actual state
	newSnapshot := &ServerStateSnapshot{
		Servers:   make(map[string]*ServerState),
		Timestamp: now,
		Version:   s.version,
	}
	// Servers whose live connection token moved unobserved (astra r2 C3);
	// their reactive discovery is kicked once the snapshot is stored.
	var rediscover []string

	// Add all configured servers
	for _, srv := range configSnapshot.Config.Servers {
		if srv == nil {
			continue
		}

		state := &ServerState{
			Name:           srv.Name,
			Config:         srv,
			Enabled:        srv.Enabled,
			Quarantined:    srv.Quarantined,
			DesiredVersion: configSnapshot.Version,
			LastReconcile:  now,
		}
		if g, ok := configSnapshot.ServerGeneration(srv.Name); ok {
			state.Incarnation = g.Incarnation
		}

		// Use ACTUAL state from manager (authoritative, not dependent on events)
		if actual, ok := actualStates[srv.Name]; ok && actual != nil {
			state.Connected = actual.Connected
			state.ConnectionInfo = actual.ConnectionInfo
			state.ToolCount = actual.ToolCount
			state.ConnectionEpoch = actual.ConnectionEpoch
			// Policy stamps: the managed client owns these values;
			// fixed-up snapshots fall back to the retained ones below.
			state.InFlight = actual.InFlight
			state.LastActivity = actual.LastActivity
			state.ConnectedAt = actual.ConnectedAt
		}

		// Merge with existing snapshot for data only available from events.
		//
		// Spec 116 PR2 review round 6 (FR-017): the retained state is keyed
		// by NAME, and a same-name replacement is a different server. Its
		// incarnation differs from the retained one, so nothing discovered
		// for the removed server (tools, discovery stamp) is carried into
		// it; the connection generation moves, so a discovery result
		// captured before the replacement is dropped at publish time, and a
		// connected replacement's discovery is kicked again (its own result
		// may have been captured under the old generation). Incarnation zero
		// means the snapshot carried no generations (the snapshot the config
		// service was constructed with): that is the same server, not a
		// replacement.
		existing, ok := existingStates[srv.Name]
		previousActivity := time.Time{}
		if ok && existing != nil {
			previousActivity = existing.LastActivity
		}
		if ok && existing.Incarnation != 0 && state.Incarnation != 0 && existing.Incarnation != state.Incarnation {
			state.ConnectionGeneration = existing.ConnectionGeneration + 1
			ok = false
			if state.Connected {
				rediscover = append(rediscover, srv.Name)
			}
		}
		if ok {
			state.LastSeen = existing.LastSeen
			state.Tools = existing.Tools // Tools come from background discovery
			if !srv.Enabled || srv.Quarantined {
				// Spec 117 FR-034 (#1610): a disabled or quarantined server
				// keeps no tool list, so neither this snapshot nor the
				// StateView copy below republishes tools the runtime purged
				// from the index. Re-enabling restores them only through a
				// fresh capture (the connect discovery).
				state.Tools = nil
			}
			// Sleep metadata lives on the retained snapshot. Tools
			// are NOT cleared for a sleep disconnect; only a real disconnect
			// event clears the StateView copy (phase 5). A disabled or
			// quarantined server is not asleep: the admin state wins, so the
			// stale marker cannot keep showing "Sleeping" on that row or
			// suppress its reconnect after re-enabling (Spec 144 FR-025).
			state.Sleeping = existing.Sleeping && srv.Enabled && !srv.Quarantined
			if state.Sleeping {
				// Same sleep episode: keep its start time (FR-026 `since`).
				state.SleepingSince = existing.SleepingSince
			}
			if state.LastActivity.IsZero() {
				state.LastActivity = previousActivity
			}
			if state.ConnectedAt.IsZero() {
				state.ConnectedAt = existing.ConnectedAt
			}
			if state.InFlight == 0 {
				state.InFlight = existing.InFlight
			}
			activityEdge := !previousActivity.IsZero() && !state.LastActivity.IsZero() && state.LastActivity.After(previousActivity)
			// A wake attempt can fail: the manager still reports disconnected,
			// but the call that tried to wake has already advanced
			// LastActivity. Keeping the marker would leave health saying
			// healthy/sleeping and the plan settled, with no retry (FR-022:
			// a failed wake is a real failure). Clear it so the ordinary
			// error state and today's retry policy own the server again. It
			// is NOT a wake: no server.woken is emitted, only a real connect
			// edge reports one.
			if state.Sleeping && activityEdge && !state.Connected {
				state.Sleeping = false
				state.SleepingSince = time.Time{}
				s.logger.Debug("Sleep marker cleared after a wake attempt that did not connect",
					zap.String("server", srv.Name),
					zap.Time("last_activity", state.LastActivity))
			}
			if state.Connected && state.Sleeping {
				state.Sleeping = false
				state.SleepingSince = time.Time{}
				// The upstream connect handler and executeAction normally
				// clear the marker and emit first; this covers a dropped
				// connect event under stateMu, where the edge is still
				// precise and duplicate-free.
				payload := map[string]interface{}{"reason": wakeReasonRetry}
				if ms, ok := wakeDuration(state.LastActivity, now); ok {
					payload["wake_ms"] = ms
				}
				s.emitEvent(Event{
					Type:       EventServerWoken,
					ServerName: srv.Name,
					Timestamp:  now,
					Payload:    payload,
				})
				s.logger.Info("Server woken from idle sleep",
					zap.String("server", srv.Name),
					zap.String("reason", wakeReasonRetry))
			}
			state.ConnectionGeneration = existing.ConnectionGeneration
			// Reconcile is authoritative for Connected, so it is authoritative
			// for the per-connection discovery marker too (astra r1 I4): a
			// disconnect the manager reports but whose event was dropped
			// (actor_pool.emitEvent drops on a full channel) must not carry
			// the previous connection's stamp — or its generation — forward.
			state.ToolsDiscovered = existing.ToolsDiscovered && state.Connected
			state.DiscoveryEpoch = existing.DiscoveryEpoch
			if existing.Connected && !state.Connected {
				state.ConnectionGeneration++
			}
			// The live client's connection token is the edge detector the
			// events are not (astra r2 C3): a disconnect+reconnect whose BOTH
			// events were dropped leaves the manager reporting "connected"
			// on both observations, so the marker, tools and generation of
			// the previous connection would survive until the next sweep
			// (default 5 min). A token that moved since the last observation
			// is a missed edge, and a stamp captured under a token other
			// than the live one is the previous connection's: clear the
			// marker, move the generation (a result captured on the old
			// connection is dropped at publish time) and kick the reactive
			// discovery the dropped connect event would have kicked.
			if state.Connected && state.ConnectionEpoch != 0 {
				missedEdge := existing.ConnectionEpoch != 0 && existing.ConnectionEpoch != state.ConnectionEpoch
				staleStamp := state.ToolsDiscovered && state.DiscoveryEpoch != state.ConnectionEpoch
				if missedEdge || staleStamp {
					s.logger.Info("Reconcile observed a connection the events did not report; invalidating the server's discovery stamp and re-listing",
						zap.String("server", srv.Name),
						zap.Int64("observed_epoch", existing.ConnectionEpoch),
						zap.Int64("discovery_epoch", state.DiscoveryEpoch),
						zap.Int64("live_epoch", state.ConnectionEpoch))
					state.ToolsDiscovered = false
					state.ConnectionGeneration++
					rediscover = append(rediscover, srv.Name)
				}
			}
			if !state.ToolsDiscovered {
				state.DiscoveryEpoch = 0
			}
			// If actual state didn't have tool count but existing does, keep it
			if state.ToolCount == 0 && existing.ToolCount > 0 {
				state.ToolCount = existing.ToolCount
			}
		}

		newSnapshot.Servers[srv.Name] = state

		// Update stateview (Phase 4)
		s.updateStateView(srv.Name, state)
	}

	s.snapshot.Store(newSnapshot)

	if len(rediscover) > 0 {
		s.callbackMu.RLock()
		callback := s.onServerConnectedCallback
		s.callbackMu.RUnlock()
		if callback != nil {
			for _, name := range rediscover {
				// Asynchronous, exactly as the connect event dispatches it:
				// the caller holds stateMu.
				go callback(name)
			}
		}
	}

	// Remove servers from stateview that are no longer in config
	currentView := s.stateView.Snapshot()
	for name := range currentView.Servers {
		if _, exists := newSnapshot.Servers[name]; !exists {
			s.stateView.RemoveServer(name)
		}
	}
}

// updateStateView updates the stateview with current server state.
func (s *Supervisor) updateStateView(name string, state *ServerState) {
	var classifiedCode string
	s.stateView.UpdateServer(name, func(status *stateview.ServerStatus) {
		// Edge-trigger basis. View.UpdateServer deep-clones the snapshot and
		// hands us the PREVIOUS status, so these two reads (taken before any
		// mutation below) are the state as of the last pass. See
		// shouldNotifyErrorCode for why they gate the telemetry notification.
		prevCode, prevRetryCount, prevErrorTime := errorCodeEdgeBasis(status)

		oldState := status.State
		status.Config = state.Config
		status.Enabled = state.Enabled
		status.Quarantined = state.Quarantined
		status.Connected = state.Connected
		status.Sleeping = state.Sleeping
		status.ToolCount = state.ToolCount

		// Phase 7.1: Convert ToolMetadata to ToolInfo and cache in StateView
		status.Tools = toolInfosFromMetadata(state.Tools)
		if !state.ToolsDiscovered || status.DiscoveryEpoch != state.DiscoveryEpoch || status.Incarnation != state.Incarnation {
			status.RetainedAfterEmptyList = false
		}
		status.Incarnation = state.Incarnation
		status.ToolsDiscovered = state.ToolsDiscovered
		status.DiscoveryEpoch = state.DiscoveryEpoch

		// Map connection state to string
		// Use detailed state from ConnectionInfo when available to avoid mislabeling disconnected servers as "connecting"
		if state.ConnectionInfo != nil {
			status.State = strings.ToLower(state.ConnectionInfo.State.String())
		} else if state.Connected {
			status.State = "connected"
		} else if state.Enabled && !state.Quarantined {
			status.State = "connecting"
		} else if state.Enabled {
			status.State = "disconnected"
		} else {
			status.State = "idle"
		}

		// Update connection time if connected
		if state.Connected && !state.LastSeen.IsZero() {
			t := state.LastSeen
			status.ConnectedAt = &t
		}

		// CRITICAL: Clear error when connected, even if ConnectionInfo is unavailable
		// This ensures stale OAuth/connection errors don't persist after successful reconnection
		if state.Connected {
			status.LastError = ""
			status.LastErrorTime = nil
			status.Diagnostic = nil
			applyRetryStopped(status, nil)
		}

		// Update connection info if available
		if state.ConnectionInfo != nil {
			// Extract LastError from ConnectionInfo and convert to string with limit
			if state.ConnectionInfo.LastError != nil {
				status.LastError = truncateLastError(state.ConnectionInfo.LastError.Error())

				// Spec 044: classify raw error into stable diagnostic code.
				// Use the RESOLVED transport, not the raw Config.Protocol: an
				// auto-detected stdio server has Protocol=="" + Command!="" and
				// would otherwise miss the stdio-gated classifier rules (#599).
				transport := ""
				if state.Config != nil {
					transport = transportpkg.DetermineTransportType(state.Config)
				}
				classifyAndAttach(status, state.ConnectionInfo.LastError, s.classifierHints(state.Config, transport))
				// Spec 044 Phase H / Spec 080 FR-012: capture the classified
				// code; delivered synchronously after the stateview lock is
				// released (see notifyErrorCode). MCP-2967: only on an EDGE —
				// reconcile() runs this for every configured server every 30s
				// and ConnectionInfo.LastError is sticky, so propagating
				// unconditionally counted the same standing failure ~2880
				// times a day per server.
				if status.Diagnostic != nil {
					code := string(status.Diagnostic.Code)
					if shouldNotifyErrorCode(prevCode, code, prevRetryCount, state.ConnectionInfo.RetryCount, prevErrorTime, state.ConnectionInfo.LastRetryTime) {
						classifiedCode = code
					}
				}

				// Set last error time if available
				if !state.ConnectionInfo.LastRetryTime.IsZero() {
					t := state.ConnectionInfo.LastRetryTime
					status.LastErrorTime = &t
				}
			}
			// Note: error already cleared above if connected=true
			// Only set error from ConnectionInfo if it has one

			// Copy retry count
			status.RetryCount = state.ConnectionInfo.RetryCount

			// GH #1145: surface a permanently parked server explicitly. Without
			// this it is indistinguishable from a server still working through
			// its backoff, and the user waits for a retry that never comes.
			applyRetryStopped(status, state.ConnectionInfo)

			// Store full connection info in metadata for debugging
			if status.Metadata == nil {
				status.Metadata = make(map[string]interface{})
			}
			status.Metadata["connection_info"] = state.ConnectionInfo
		}

		// Debug: log state transitions during reconcile
		if oldState != status.State {
			s.logger.Debug("🔄 StateView updated via reconcile",
				zap.String("server", name),
				zap.String("old_state", oldState),
				zap.String("new_state", status.State),
				zap.Bool("connected", state.Connected),
				zap.Bool("has_conn_info", state.ConnectionInfo != nil))
		}
	})
	s.notifyErrorCode(classifiedCode)
}

// errorCodeEdgeBasis extracts the previous diagnostic code and retry count
// from a ServerStatus. It must be called at the very top of a
// View.UpdateServer callback, before any mutation: View.UpdateServer clones
// the snapshot and passes the PREVIOUS status in, so these are last-pass
// values only until the callback starts writing.
func errorCodeEdgeBasis(status *stateview.ServerStatus) (code string, retryCount int, errorTime time.Time) {
	if status == nil {
		return "", 0, time.Time{}
	}
	if status.Diagnostic != nil {
		code = string(status.Diagnostic.Code)
	}
	if status.LastErrorTime != nil {
		errorTime = *status.LastErrorTime
	}
	return code, status.RetryCount, errorTime
}

// shouldNotifyErrorCode reports whether a freshly classified diagnostic is a
// new EVENT rather than the same standing condition re-observed.
//
// MCP-2967. The telemetry counter behind diagnostics.error_code_counts_24h was
// level-triggered: reconcile() calls updateStateView for EVERY configured
// server on a 30s ticker, and ConnectionInfo.LastError is sticky (cleared only
// on a transition to Ready, see upstream/types.SetState). A server parked
// awaiting OAuth login therefore emitted 86400/30 = 2880 "events" a day while
// making zero connection attempts, and the number tracked failing-server count
// times uptime rather than anything a user did. Field data corroborated:
// install-days above the tick cadence averaged 3.89x it, on installs averaging
// 18.8 configured servers.
//
// The edge is any of:
//   - a different classified code — a new failure, or the first failure after
//     a recovery that cleared the standing diagnostic;
//   - a changed ConnectionInfo.RetryCount — the count advances on each failed
//     attempt, and the state machine resets it to 0 on a transition to Ready,
//     so a DECREASE marks a new failure episode after a recovery that no
//     stateview pass happened to observe. Either direction is a real event,
//     which is why this compares != rather than >.
//   - a changed ConnectionInfo.LastRetryTime — the timestamp every failure
//     setter stamps with time.Now() (upstream/types.SetError:347,
//     SetTerminalError:400, SetPendingAuth:465, SetOAuthError:726) and that
//     nothing else advances, so a fresh value is a fresh ATTEMPT. Without this
//     term, OAuth failures coalesced without bound rather than within an
//     observation window: SetOAuthError increments oauthRetryCount and NOT
//     retryCount, so a server failing OAuth over and over held (same code,
//     same RetryCount) and edged exactly once, ever. It also closes two ABA
//     routes that need no dropped event — a Reset()+Connect() that returns to
//     the same (code, RetryCount), and a recover-then-refail observed through
//     a state fetched after the queued connected event.
//     Re-observing a STICKY error does not advance it, which is the whole
//     point; reconcile never writes it.
//
// The standing condition itself is not lost: classifyAndAttach still runs on
// every pass (so the UI, REST API and CLI keep rendering the diagnostic), and
// Supervisor.CurrentErrorCodes reports the standing set for telemetry.
//
// Known and accepted imprecision — this is a SAMPLED predicate over two
// observations, not an event log tapped at the failure site, so it can alias:
//   - Coalescing (under-count): several attempts failing between two
//     observations collapse into one notification, and a transient different
//     code that has already reverted is not seen at all. Bounded by the
//     observation cadence.
//   - ABA (under-count): a recovery followed by a new failure that returns to
//     the identical (code, RetryCount, LastRetryTime) triple with no
//     observation in between. Needs all three to match, so in practice it
//     needs a clock that did not move.
//   - Double-stamping (over-count): one attempt routed through two failure
//     setters (SetError then SetPendingAuth, say) stamps LastRetryTime twice
//     and can edge twice. Bounded at a small constant per attempt.
//   - Stale-observation replay (over-count): reconcile pre-fetches upstream
//     states BEFORE taking stateMu (a deliberate lock-ordering choice, see
//     reconcile), so it can publish a state older than one the event writer
//     already applied, clearing the diagnostic and letting the same standing
//     failure edge a second time.
//
// All are bounded by the observation cadence or by a small constant, and are
// orders of magnitude smaller than the ~2880/day/server they replace. Closing
// them means giving failures a monotonic identity at the source rather than
// diffing sampled projections, which is a supervisor-wide change and
// deliberately out of scope here. Treat the counter as "roughly how often
// something newly broke", and read CurrentErrorCodes for an exact right-now
// number.
func shouldNotifyErrorCode(prevCode, code string, prevRetryCount, retryCount int, prevErrorTime, errorTime time.Time) bool {
	if code == "" {
		return false
	}
	if code != prevCode {
		return true
	}
	if retryCount != prevRetryCount {
		return true
	}
	// Zero means the state manager never stamped an attempt time (a synthesised
	// ConnectionInfo, or one built before the failure setters ran); fall back to
	// the two counter terms rather than inventing an edge.
	return !errorTime.IsZero() && !errorTime.Equal(prevErrorTime)
}

// CurrentErrorCodes returns the standing diagnostic state of this install:
// stable MCPX_* code -> number of configured servers currently in that state.
// Returns nil when nothing is failing.
//
// This is the companion to the edge-triggered counter above and exists because
// edge-triggering alone would DELETE the "installs currently affected" signal:
// diagnostics.error_code_counts_24h decays over a 24h window, carries
// omitempty, and the whole Diagnostics object is omitted when isZero(). A
// permanently parked install would emit one event and then vanish from the
// payload — trading an inflated number for a missing one, which reads as zero.
//
// Anonymity: the map is keyed exclusively by the fixed MCPX_ catalog (~30
// codes, prefix-checked here as defense in depth) and valued by a count. It
// carries no server name, URL, command, or free text. Only enabled,
// non-quarantined servers are counted — a server the user disabled or
// quarantined is not "currently affected".
func (s *Supervisor) CurrentErrorCodes() map[string]int {
	snap := s.stateView.Snapshot()
	if snap == nil || len(snap.Servers) == 0 {
		return nil
	}
	counts := make(map[string]int)
	for _, status := range snap.Servers {
		if status == nil || status.Diagnostic == nil {
			continue
		}
		if !status.Enabled || status.Quarantined {
			continue
		}
		code := string(status.Diagnostic.Code)
		if !strings.HasPrefix(code, "MCPX_") {
			continue
		}
		counts[code]++
	}
	if len(counts) == 0 {
		return nil
	}
	return counts
}

// notifyErrorCode delivers a freshly classified MCPX_* code to the registered
// error-code notifier, synchronously, outside the stateview lock. Spec 080
// (US3, FR-012): the pre-churn last_error_code write must complete at the
// classification site — a crash right after classification is exactly the
// moment the field exists for, and an async hand-off could lose the final
// pre-crash code. Locking: callbackMu is released before invoking the
// callback; callers (reconcile / the event loop) may hold stateMu, which is
// safe because the telemetry callback only performs BBolt writes and never
// re-enters the supervisor — no lock cycle, and the write is sub-ms.
func (s *Supervisor) notifyErrorCode(code string) {
	if code == "" {
		return
	}
	s.callbackMu.RLock()
	notifier := s.errorCodeNotifier
	s.callbackMu.RUnlock()
	if notifier != nil {
		notifier(code)
	}
}

// SetOnServerConnectedCallback sets a callback to be invoked when a server connects.
// This allows for reactive tool discovery instead of relying on periodic polling.
func (s *Supervisor) SetOnServerConnectedCallback(callback func(serverName string)) {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	s.onServerConnectedCallback = callback
}

// SetErrorCodeNotifier registers a callback that fires whenever a diagnostic
// error code is classified and attached to a server (Spec 044 Phase H). The
// callback receives the stable MCPX_* code string and is invoked
// SYNCHRONOUSLY at the classification site (Spec 080 FR-012: the pre-churn
// last_error_code must be durable before a crash can follow the
// classification). The callback must be fast (sub-ms), must not call back
// into the Supervisor, and must NOT spawn goroutines that outlive the call:
// Runtime.Close relies on Supervisor.Stop() as a barrier — once Stop returns,
// no callback-driven DB write may remain in flight, or it could land after
// the clean-shutdown marker resolves or after the DB closes (Spec 080
// FR-010).
func (s *Supervisor) SetErrorCodeNotifier(fn func(code string)) {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	s.errorCodeNotifier = fn
}

// toolInfosFromMetadata converts cached upstream tool metadata into the
// StateView ToolInfo representation. Shared by reconcile, background-discovery
// refresh, and reconnect repopulation so all three paths produce an identical
// StateView tool set (MCP-2094).
// titleFreeAnnotations / titleFreeListing strip tool titles from what the
// StateView caches (Spec 137 FR-008): the approval record is the only title
// authority, and every surface that serves a title asks the runtime's
// projection for it, so the cache never carries title text to a surface that
// would serve it unreviewed. The input is shared with discovery and never
// mutated.
func titleFreeAnnotations(a *config.ToolAnnotations) *config.ToolAnnotations {
	if a == nil || a.Title == "" {
		return a
	}
	c := *a
	c.Title = ""
	return &c
}

func titleFreeListing(e *config.ToolListingExtras) *config.ToolListingExtras {
	if e == nil || (e.Title == "" && e.TitleInvalid == nil && e.AnnotationsTitleInvalid == nil) {
		return e
	}
	c := *e
	// The invalid-title previews are title text too; the approval record
	// keeps them for administrators.
	c.Title, c.TitleInvalid, c.AnnotationsTitleInvalid = "", nil, nil
	return &c
}

func toolInfosFromMetadata(tools []*config.ToolMetadata) []stateview.ToolInfo {
	if tools == nil {
		return nil
	}
	infos := make([]stateview.ToolInfo, len(tools))
	for i, tool := range tools {
		// Parse ParamsJSON into InputSchema. StateView is served verbatim by the
		// REST/CLI tool listings, so a malformed schema must stay nil (field
		// omitted downstream) rather than become a misleading empty object.
		var inputSchema map[string]interface{}
		if tool.ParamsJSON != "" {
			if err := json.Unmarshal([]byte(tool.ParamsJSON), &inputSchema); err != nil {
				inputSchema = nil
			}
		}

		infos[i] = stateview.ToolInfo{
			Name:              tool.Name,
			Description:       tool.Description,
			InputSchema:       inputSchema,
			Annotations:       titleFreeAnnotations(tool.Annotations),
			AnnotationsTitled: tool.Annotations != nil && tool.Annotations.Title != "",
			OutputSchemaJSON:  tool.OutputSchemaJSON,
			Listing:           titleFreeListing(tool.Listing),
		}
	}
	return infos
}

// DiscoveryGenerations returns every known server's current
// DiscoveryCapture — the Supervisor's ConnectionGeneration and the live
// client's connection token. A discovery caller captures it BEFORE listing
// tools and hands it back to the publish call, which drops any server whose
// generation has moved on (Spec 105 FR-009 "stale generation"; astra r1 I2)
// and stamps the token on the result (astra r2 C3).
func (s *Supervisor) DiscoveryGenerations() map[string]DiscoveryCapture {
	// The live tokens come from the adapter (manager lock) and are read
	// BEFORE stateMu, per the lock-ordering rule reconcile documents.
	actual := s.upstream.GetAllStates()

	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	snapshot := s.CurrentSnapshot()
	gens := make(map[string]DiscoveryCapture, len(snapshot.Servers))
	for name, state := range snapshot.Servers {
		if state == nil {
			continue
		}
		capture := DiscoveryCapture{Generation: state.ConnectionGeneration}
		if live, ok := actual[name]; ok && live != nil {
			capture.Epoch = live.ConnectionEpoch
		}
		gens[name] = capture
	}
	return gens
}

// DiscoveryGeneration returns one server's current DiscoveryCapture (a zero
// Generation for a server the snapshot does not hold — the live token is
// still captured, so the StateView write such a server gets carries it); see
// DiscoveryGenerations.
func (s *Supervisor) DiscoveryGeneration(serverName string) DiscoveryCapture {
	var epoch int64
	if live, err := s.upstream.GetServerState(serverName); err == nil && live != nil {
		epoch = live.ConnectionEpoch
	}

	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if state, ok := s.CurrentSnapshot().Servers[serverName]; ok && state != nil {
		return DiscoveryCapture{Generation: state.ConnectionGeneration, Epoch: epoch}
	}
	return DiscoveryCapture{Epoch: epoch}
}

// RefreshToolsFromDiscovery updates both the Supervisor snapshot and StateView with tools from background discovery.
// This is called after DiscoverAndIndexTools completes to keep the cached tool lists in sync.
//
// Only servers that contributed at least one tool are touched: a server absent
// from the flat list cannot be told apart from one that listed zero tools, so
// it keeps whatever the previous pass published. A single server whose
// discovery completed with ZERO tools is published through
// RefreshServerToolsFromDiscovery, which names the server explicitly.
//
// gens is the DiscoveryGenerations() capture taken before the tools were
// listed: a server whose connection generation has moved on since is NOT
// published (its result belongs to a previous connection) and is returned in
// stale, so the caller can re-list it under the current connection.
func (s *Supervisor) RefreshToolsFromDiscovery(tools []*config.ToolMetadata, gens map[string]DiscoveryCapture) (stale []string, err error) {
	if tools == nil {
		return nil, nil
	}

	// Group tools by server name
	toolsByServer := make(map[string][]*config.ToolMetadata)
	for _, tool := range tools {
		toolsByServer[tool.ServerName] = append(toolsByServer[tool.ServerName], tool)
	}

	stale = s.publishDiscoveredTools(toolsByServer, gens)
	s.logger.Debug("Refreshed tools in Supervisor snapshot and StateView from discovery",
		zap.Int("server_count", len(toolsByServer)),
		zap.Int("total_tools", len(tools)),
		zap.Strings("stale_servers", stale))
	return stale, nil
}

// RefreshServerToolsFromDiscovery publishes ONE server's completed discovery
// result — tools may be empty — into the Supervisor snapshot and the
// StateView, stamping ToolsDiscovered for it (Spec 105 FR-009, research D4).
// This is the per-server discovery path (connect, tools/list_changed, the
// operator's refresh), where an empty result is authoritative: the server
// really lists no tools, so every name on it must resolve as undiscovered
// rather than fall through to the connect→discovery window's fallback.
//
// gen is the server's DiscoveryGeneration() captured before the tools were
// listed; published reports whether the result landed (false: the connection
// generation moved on, the result was dropped and the caller should re-list).
func (s *Supervisor) RefreshServerToolsFromDiscovery(serverName string, tools []*config.ToolMetadata, gen DiscoveryCapture) (published bool, err error) {
	if serverName == "" {
		return false, nil
	}
	serverTools := make([]*config.ToolMetadata, 0, len(tools))
	for _, tool := range tools {
		if tool != nil && tool.ServerName == serverName {
			serverTools = append(serverTools, tool)
		}
	}
	stale := s.publishDiscoveredTools(map[string][]*config.ToolMetadata{serverName: serverTools}, map[string]DiscoveryCapture{serverName: gen})
	s.logger.Debug("Refreshed tools in Supervisor snapshot and StateView from server discovery",
		zap.String("server", serverName),
		zap.Int("total_tools", len(serverTools)),
		zap.Bool("published", len(stale) == 0))
	return len(stale) == 0, nil
}

// MarkServersToolsDiscovered stamps ToolsDiscovered on the named servers
// WITHOUT touching their tool sets (Spec 105 FR-009, research D4). It is the
// marker for a discovery pass that completed with zero tools on a path that
// deliberately keeps whatever tool set the server already has — the lenient
// reactive connect path and the sweep, which must not wipe a server's tools on
// a transient empty result. A server that has never published a tool set is
// thereby "discovered, nothing served": every name on it resolves as absent
// (refused) rather than lingering in the connect→discovery window.
//
// For a set already certified on this connection, remember the empty
// observation for counts without changing routing or the discovery stamp.
// A server that still HOLDS a tool set is deliberately NOT stamped (astra r1
// I1): the disconnect clears the marker but keeps the retained Tools (MCP-2094,
// restored on reconnect for counts and listings), so an unstamped server with
// tools is carrying the PREVIOUS connection's discovery result — and this
// connection listed none of it. Stamping would certify names this connection
// never served; wiping the set would break the lenient path's "never wipe on
// a transient empty result" contract. It stays in the discovery window
// (refusal says "retry") until a non-empty or authoritative pass replaces the
// set. gens is the DiscoveryGenerations() capture taken before the list; a
// server whose generation moved on is skipped.
func (s *Supervisor) MarkServersToolsDiscovered(serverNames []string, gens map[string]DiscoveryCapture) {
	if len(serverNames) == 0 {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	// The StateView is what identity resolution reads, and both sides clear
	// the marker on every connection edge, so a server needs stamping when
	// EITHER side lacks the marker. Both reads and both writes happen under
	// stateMu so a connection event cannot interleave between them.
	view := s.stateView.Snapshot()
	currentSnapshot := s.snapshot.Load().(*ServerStateSnapshot)
	newServers := make(map[string]*ServerState, len(currentSnapshot.Servers))
	for name, state := range currentSnapshot.Servers {
		newState := *state
		newServers[name] = &newState
	}
	snapshotChanged := false
	stampView := make([]string, 0, len(serverNames))
	var skipped []string
	for _, name := range serverNames {
		// The generation and retained-set rules are decided on the retained
		// Supervisor state; a server the snapshot does not hold (a unit
		// fixture without reconcile) is judged on the StateView alone, as
		// publishDiscoveredTools does.
		if state, exists := newServers[name]; exists {
			if gen, ok := gens[name]; !ok || gen.Generation != state.ConnectionGeneration {
				skipped = append(skipped, name)
				continue
			}
			if len(state.Tools) > 0 && (!state.ToolsDiscovered || state.DiscoveryEpoch != gens[name].Epoch) {
				// A retained set from a previous connection must stay uncertified.
				skipped = append(skipped, name)
				continue
			}
			if !state.ToolsDiscovered || state.DiscoveryEpoch != gens[name].Epoch {
				state.ToolsDiscovered = true
				state.DiscoveryEpoch = gens[name].Epoch
				snapshotChanged = true
			}
		}
		status := view.Servers[name]
		if status == nil {
			continue
		}
		gen, supplied := gens[name]
		sameDiscovery := status.ToolsDiscovered && status.DiscoveryEpoch == gen.Epoch
		switch {
		case len(status.Tools) == 0 && !sameDiscovery:
			stampView = append(stampView, name)
		case len(status.Tools) > 0 && supplied && sameDiscovery && !status.RetainedAfterEmptyList:
			// Retain the index for routing, but count the latest list (#2391).
			s.stateView.UpdateServer(name, func(st *stateview.ServerStatus) { st.RetainedAfterEmptyList = true })
		}
	}
	if snapshotChanged {
		s.snapshot.Store(&ServerStateSnapshot{
			Servers:   newServers,
			Timestamp: time.Now(),
			Version:   currentSnapshot.Version + 1,
		})
		s.version++
	}
	for _, name := range stampView {
		epoch := gens[name].Epoch
		s.stateView.UpdateServer(name, func(status *stateview.ServerStatus) {
			status.RetainedAfterEmptyList = false
			status.ToolsDiscovered = true
			status.DiscoveryEpoch = epoch
		})
	}
	if snapshotChanged || len(stampView) > 0 || len(skipped) > 0 {
		s.logger.Debug("Stamped discovery completed for servers that listed no tools",
			zap.Strings("servers", stampView), zap.Bool("snapshot_changed", snapshotChanged),
			zap.Strings("skipped_retained_or_stale", skipped))
	}
}

// publishDiscoveredTools writes a completed discovery result per server into
// the Supervisor snapshot (source of truth) and the StateView, stamping
// ToolsDiscovered on both so identity resolution can tell "discovery has not
// run" from "discovery found nothing". Publication is bound to the connection
// generation the result was captured under (gens): a server whose generation
// has moved on since is skipped and returned — the result is the previous
// connection's and must not land on the new one (astra r1 I2). Both the
// snapshot and the StateView are written under stateMu, the same lock
// updateSnapshotFromEvent holds across its own two-sided write, so a
// disconnect cannot interleave between the two halves and resurrect a marker
// the snapshot side just cleared.
func (s *Supervisor) publishDiscoveredTools(toolsByServer map[string][]*config.ToolMetadata, gens map[string]DiscoveryCapture) (stale []string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	currentSnapshot := s.snapshot.Load().(*ServerStateSnapshot)

	// Clone the snapshot
	newServers := make(map[string]*ServerState)
	for name, state := range currentSnapshot.Servers {
		// Shallow copy of ServerState
		newState := *state
		newServers[name] = &newState
	}

	// Update tool counts and tools for servers with discovered tools
	accepted := make(map[string][]*config.ToolMetadata, len(toolsByServer))
	for serverName, serverTools := range toolsByServer {
		captured := gens[serverName]
		state, exists := newServers[serverName]
		if !exists {
			// A server the snapshot does not hold (removed from config, or a
			// unit fixture without reconcile): the StateView is still written
			// so listings stay consistent, exactly as before.
			accepted[serverName] = serverTools
			continue
		}
		if _, ok := gens[serverName]; !ok || captured.Generation != state.ConnectionGeneration {
			s.logger.Debug("Dropping stale discovery result: the server's connection changed while it was captured",
				zap.String("server", serverName),
				zap.Uint64("captured_generation", captured.Generation),
				zap.Uint64("current_generation", state.ConnectionGeneration),
				zap.Bool("generation_supplied", ok))
			stale = append(stale, serverName)
			continue
		}
		state.ToolCount = len(serverTools)
		state.Tools = serverTools
		state.ToolsDiscovered = true
		state.DiscoveryEpoch = captured.Epoch
		accepted[serverName] = serverTools
	}

	newSnapshot := &ServerStateSnapshot{
		Servers:   newServers,
		Timestamp: time.Now(),
		Version:   currentSnapshot.Version + 1,
	}

	s.snapshot.Store(newSnapshot)
	s.version++
	s.toolTierGeneration.Add(1)

	// Update StateView for each accepted server
	for serverName, serverTools := range accepted {
		epoch := gens[serverName].Epoch
		s.stateView.UpdateServer(serverName, func(status *stateview.ServerStatus) {
			// StateView mirrors the Supervisor snapshot (updated unconditionally
			// above for every accepted server), so apply discovery results as
			// last-writer-wins. A prior size-based guard skipped updates
			// whenever the new set was smaller, which pinned StateView to a
			// stale higher count when a server legitimately dropped tools —
			// diverging from the snapshot and from the bleve index. Servers
			// with zero discovered tools never reach this loop from the sweep
			// (they're absent from toolsByServer), so a size guard could not
			// protect against empty/stale discoveries anyway (MCP-2094).
			status.ToolCount = len(serverTools)
			status.Tools = toolInfosFromMetadata(serverTools)
			status.RetainedAfterEmptyList = false
			status.ToolsDiscovered = true
			status.DiscoveryEpoch = epoch
		})
	}
	return stale
}

// forwardUpstreamEvents forwards upstream events to supervisor listeners.
func (s *Supervisor) forwardUpstreamEvents(upstreamEvents <-chan Event) {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return

		case event, ok := <-upstreamEvents:
			if !ok {
				return
			}

			s.logger.Debug("📨 Upstream event received",
				zap.String("server", event.ServerName),
				zap.String("type", string(event.Type)),
				zap.Any("connected", event.Payload["connected"]),
				zap.Any("title", event.Payload["title"]))

			// Forward to supervisor listeners
			s.emitEvent(event)

			// Update snapshot on state changes
			if event.Type == EventServerStateChanged || event.Type == EventServerConnected || event.Type == EventServerDisconnected {
				s.updateSnapshotFromEvent(event)
			}
		}
	}
}

// updateSnapshotFromEvent updates the snapshot based on an upstream event.
func (s *Supervisor) updateSnapshotFromEvent(event Event) {
	// IMPORTANT: Fetch server state BEFORE acquiring stateMu to prevent lock ordering issues.
	// GetServerState() needs manager.mu.RLock(), and if we hold stateMu.Lock() first while
	// a concurrent goroutine holds manager.mu.Lock() (e.g. during AddServerConfig/reconciliation),
	// we create a blocking chain that permanently stalls the reconciliation loop.
	var toolCount int
	var connInfo *types.ConnectionInfo
	var liveEpoch int64
	if actualState, err := s.upstream.GetServerState(event.ServerName); err == nil && actualState != nil {
		toolCount = actualState.ToolCount
		connInfo = actualState.ConnectionInfo
		liveEpoch = actualState.ConnectionEpoch
	} else if err != nil {
		s.logger.Warn("Failed to get server state for tool count",
			zap.String("server", event.ServerName),
			zap.Error(err))
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	current := s.CurrentSnapshot()
	if existing, ok := current.Servers[event.ServerName]; ok {
		// Copy-on-write publish. Lock-free readers (computeReconcilePlan,
		// serverSleeping, the API projections) hold the current snapshot
		// without stateMu, so mutating a published *ServerState in place is a
		// data race that can produce wrong sleep/wake decisions. Clone the map
		// and this one state, mutate the clone, publish it when the lock is
		// released (the deferred Store runs before the deferred Unlock).
		stateCopy := *existing
		state := &stateCopy
		nextVersion := current.Version + 1
		s.version = nextVersion
		next := &ServerStateSnapshot{
			Servers:   make(map[string]*ServerState, len(current.Servers)),
			Timestamp: time.Now(),
			Version:   nextVersion,
		}
		for name, other := range current.Servers {
			if name == event.ServerName {
				next.Servers[name] = state
			} else {
				next.Servers[name] = other
			}
		}
		defer func() { s.snapshot.Store(next) }()

		// Capture before mutation: a sleep disconnect still has its marker on
		// the retained state, while a genuine disconnect does not.
		sleeping := state.Sleeping
		// Update connection status
		if connected, ok := event.Payload["connected"].(bool); ok {
			state.Connected = connected
			state.LastSeen = event.Timestamp
			// The discovery-completed marker (Spec 105 FR-009, research D4)
			// is per connection: the next connection needs its own discovery
			// pass. It is cleared on BOTH edges (astra r1 I4) — on the
			// disconnect, and again on the connect in case the disconnect
			// event was dropped (actor_pool.emitEvent drops on a full
			// channel): a connection has just been established, and the
			// previous connection's result is not this one's. Discovery for
			// this connection is kicked off from this very event
			// (onServerConnectedCallback) and re-stamps it. It is cleared on
			// the retained Supervisor state as well as on the StateView below
			// — reconcile copies the retained state back into the StateView,
			// and the reconnect branch restores the retained tool set from
			// it, so a stale stamp here would resurrect "discovery completed"
			// for a connection that has not discovered anything yet. The
			// retained Tools themselves are kept (MCP-2094). The connection
			// generation moves on every edge, so a discovery result captured
			// under the previous connection is dropped at publish time
			// (publishDiscoveredTools, astra r1 I2).
			state.ToolsDiscovered = false
			state.DiscoveryEpoch = 0
			state.ConnectionGeneration++
			// The live token this observation was made under (astra r2 C3):
			// reconcile compares its own observation against it to detect
			// an edge whose events were dropped.
			if liveEpoch != 0 {
				state.ConnectionEpoch = liveEpoch
			}

			// Update ConnectionInfo from pre-fetched server state
			if connInfo != nil {
				state.ConnectionInfo = connInfo
			}

			// A real tool/prompt wake calls TryReconnectSync directly on the
			// manager: it never enters the supervisor's ActionConnect branch.
			// This connect notification is the only place that can close that
			// lifecycle gap. The retained marker still says Sleeping here,
			// so emit the same canonical woken event the config-driven wake
			// emits, and clear the marker so the next tick does not plan
			// ActionNone for an already-connected server.
			if connected && sleeping {
				state.Sleeping = false
				state.SleepingSince = time.Time{}
				payload := map[string]interface{}{"reason": wakeReasonCall}
				if ms, ok := wakeDuration(state.LastActivity, event.Timestamp); ok {
					payload["wake_ms"] = ms
				}
				s.emitEvent(Event{
					Type:       EventServerWoken,
					ServerName: event.ServerName,
					Timestamp:  event.Timestamp,
					Payload:    payload,
				})
				s.logger.Info("Server woken from idle sleep",
					zap.String("server", event.ServerName),
					zap.String("reason", wakeReasonCall))
			}

			// Update stateview
			var classifiedCode string
			s.stateView.UpdateServer(event.ServerName, func(status *stateview.ServerStatus) {
				// Edge-trigger basis, read before any mutation — same
				// contract as updateStateView above (MCP-2967).
				prevCode, prevRetryCount, prevErrorTime := errorCodeEdgeBasis(status)

				oldState := status.State
				status.Connected = connected
				status.Sleeping = false // a connect edge is a wake

				// Use detailed state from ConnectionInfo if available
				// Normalize to lowercase to match health calculator expectations
				if connInfo != nil && connInfo.State != types.StateDisconnected {
					status.State = strings.ToLower(connInfo.State.String())
				} else if connected {
					status.State = "connected"
				} else {
					status.State = "disconnected"
				}

				s.logger.Debug("📡 StateView updated via event",
					zap.String("server", event.ServerName),
					zap.String("old_state", oldState),
					zap.String("new_state", status.State),
					zap.Bool("connected", connected),
					zap.Bool("has_conn_info", connInfo != nil))

				if connected {
					t := event.Timestamp
					status.ConnectedAt = &t
					// A new connection has no completed discovery pass yet,
					// whatever the StateView held (a dropped disconnect event
					// leaves the previous stamp and tools in place; astra r1
					// I4). The retained tools stay for counts and listings;
					// only the marker is dropped.
					status.RetainedAfterEmptyList = false
					status.ToolsDiscovered = false
					status.DiscoveryEpoch = 0
					// Repopulate the per-server tool set from the retained
					// Supervisor snapshot so StateView stays the consistent
					// source of truth across a reconnect/unquarantine. The
					// disconnect branch below clears StateView.Tools, but the
					// snapshot keeps them (Tools are never cleared in the
					// snapshot), so we can restore immediately instead of
					// waiting for background discovery to re-run. Background
					// discovery (RefreshToolsFromDiscovery) later overwrites
					// with fresh data. Without this, StateView consumers that
					// don't use the #635 read fallback (tray counts, SSE
					// servers.changed, health/diagnostics) report 0 tools for a
					// connected server that has tools (MCP-2094).
					if len(status.Tools) == 0 {
						if len(state.Tools) > 0 && state.Enabled && !state.Quarantined {
							status.Tools = toolInfosFromMetadata(state.Tools)
							status.ToolCount = len(state.Tools)
							// The restored set is the PREVIOUS connection's
							// discovery result, kept for counts and listings
							// until discovery re-runs; the discovery-completed
							// marker is not restored with it — it was cleared
							// on both sides above, and this connection has not
							// completed a pass yet (an unlisted name reads as
							// "discovery not completed, retry", never as
							// "stale name").
						} else {
							status.ToolCount = toolCount
						}
					}
					// If tools are already populated, keep the existing set/count

					// CRITICAL: Clear error when connected, even if connInfo is unavailable
					// This ensures stale OAuth/connection errors don't persist after successful reconnection
					status.LastError = ""
					status.LastErrorTime = nil
					status.Diagnostic = nil
				} else {
					t := event.Timestamp
					status.DisconnectedAt = &t
					status.Sleeping = sleeping
					if sleeping {
						// The process is stopped, but
						// the last-good list stays visible. Restore it from
						// the retained snapshot if the StateView has none.
						if len(status.Tools) == 0 && len(state.Tools) > 0 && state.Enabled && !state.Quarantined {
							status.Tools = toolInfosFromMetadata(state.Tools)
							status.ToolCount = len(state.Tools)
						}
					} else {
						status.Tools = nil // A genuine disconnect clears the view only
						status.ToolCount = 0
					}
					// The retained-after-empty marker describes the live
					// connection's latest list: either disconnect edge ends
					// that connection, so drop it (#2395). The sleep branch
					// above keeps the tools visible, but they are last-good
					// data for a stopped process, not a certified listing.
					status.RetainedAfterEmptyList = false
					status.ToolsDiscovered = false // the next connection needs its own discovery pass
					status.DiscoveryEpoch = 0
				}

				// Update ConnectionInfo for immediate error propagation to UI
				if connInfo != nil {
					if connInfo.LastError != nil {
						status.LastError = truncateLastError(connInfo.LastError.Error())

						// Spec 044: classify raw error into stable diagnostic code.
						// Resolved transport (not raw Config.Protocol) so auto-detected
						// stdio servers (Protocol=="" + Command!="") hit the stdio
						// classifier rules (#599).
						transport := ""
						if status.Config != nil {
							transport = transportpkg.DetermineTransportType(status.Config)
						}
						classifyAndAttach(status, connInfo.LastError, s.classifierHints(status.Config, transport))
						// Spec 044 Phase H / Spec 080 FR-012: capture the
						// classified code; delivered synchronously after the
						// stateview lock is released (see notifyErrorCode).
						// MCP-2967: edge-triggered, see shouldNotifyErrorCode.
						if status.Diagnostic != nil {
							code := string(status.Diagnostic.Code)
							if shouldNotifyErrorCode(prevCode, code, prevRetryCount, connInfo.RetryCount, prevErrorTime, connInfo.LastRetryTime) {
								classifiedCode = code
							}
						}

						if !connInfo.LastRetryTime.IsZero() {
							t := connInfo.LastRetryTime
							status.LastErrorTime = &t
						}
					}
					// Note: We already cleared error above when connected=true
					// Only set error from connInfo if it has one
					status.RetryCount = connInfo.RetryCount
					applyRetryStopped(status, connInfo)
				}
			})
			s.notifyErrorCode(classifiedCode)

			// Trigger reactive tool discovery when server connects
			if connected {
				s.callbackMu.RLock()
				callback := s.onServerConnectedCallback
				s.callbackMu.RUnlock()

				if callback != nil {
					// Run callback asynchronously to avoid blocking supervisor
					go callback(event.ServerName)
				}
			}
		}
	}
}

// CurrentSnapshot returns the current state snapshot (lock-free read).
func (s *Supervisor) CurrentSnapshot() *ServerStateSnapshot {
	return s.snapshot.Load().(*ServerStateSnapshot)
}

// serverSleeping reads the sleep marker from the current snapshot.
func (s *Supervisor) serverSleeping(name string) bool {
	current := s.CurrentSnapshot()
	if current == nil {
		return false
	}
	state := current.Servers[name]
	return state != nil && state.Sleeping
}

// SetSleepingMarkerForTest flips one server's sleep marker, creating the
// snapshot entry when the fixture never reconciled it. It exists only so tests
// outside this package can drive the authoritative retained snapshot;
// production sleep/wake actions use setSleepingMarker directly.
func (s *Supervisor) SetSleepingMarkerForTest(name string, sleeping bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	current := s.CurrentSnapshot()
	nextVersion := current.Version + 1
	s.version = nextVersion
	next := &ServerStateSnapshot{
		Servers:   make(map[string]*ServerState, len(current.Servers)+1),
		Timestamp: time.Now(),
		Version:   nextVersion,
	}
	for serverName, existing := range current.Servers {
		if existing == nil {
			next.Servers[serverName] = existing
			continue
		}
		copyState := *existing
		if serverName == name {
			copyState.Sleeping = sleeping
			if sleeping {
				copyState.SleepingSince = time.Now()
				copyState.Connected = false
			} else {
				copyState.SleepingSince = time.Time{}
			}
		}
		next.Servers[serverName] = &copyState
	}
	if _, ok := next.Servers[name]; !ok {
		entry := &ServerState{Name: name, Sleeping: sleeping}
		if sleeping {
			entry.SleepingSince = time.Now()
		}
		next.Servers[name] = entry
	}
	s.snapshot.Store(next)
}

// setSleepingMarker flips one server's sleep marker by publishing a new
// snapshot. States are shallow-copied so no reader observes an in-place
// mutation of a state it already holds; retained tools are never touched.
func (s *Supervisor) setSleepingMarker(name string, sleeping bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	current := s.CurrentSnapshot()
	if current == nil {
		return
	}
	state, ok := current.Servers[name]
	if !ok || state == nil || state.Sleeping == sleeping {
		return
	}
	// A published snapshot is a new version: readers (and the reconcile
	// ordering checks) key staleness on it, so it must move exactly like
	// every other publish path (updateSnapshot, updateSnapshotFromEvent).
	nextVersion := current.Version + 1
	s.version = nextVersion
	next := &ServerStateSnapshot{
		Servers:   make(map[string]*ServerState, len(current.Servers)),
		Timestamp: time.Now(),
		Version:   nextVersion,
	}
	for serverName, existing := range current.Servers {
		if existing == nil {
			next.Servers[serverName] = existing
			continue
		}
		copyState := *existing
		if serverName == name {
			copyState.Sleeping = sleeping
			if sleeping {
				copyState.SleepingSince = time.Now()
				copyState.Connected = false
			} else {
				copyState.SleepingSince = time.Time{}
			}
		}
		next.Servers[serverName] = &copyState
	}
	s.snapshot.Store(next)
}

// StateView returns the read-only state view (Phase 4).
// This provides a lock-free view of server statuses for API consumers.
func (s *Supervisor) StateView() *stateview.View {
	return s.stateView
}

// ToolTierGeneration returns the Spec 108 FR-027 counter bumped once per
// publishDiscoveredTools call — a coarse, whole-fleet signal that some
// server's discovered tool set (and therefore some tool's effective
// annotations) may have changed since a caller last read it. Lock-free.
func (s *Supervisor) ToolTierGeneration() uint64 {
	return s.toolTierGeneration.Load()
}

// Subscribe returns a channel that receives supervisor events.
func (s *Supervisor) Subscribe() <-chan Event {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()

	ch := make(chan Event, 200) // Phase 6: Increased buffer for async reconciliation
	s.listeners = append(s.listeners, ch)
	return ch
}

// Unsubscribe removes a subscriber.
func (s *Supervisor) Unsubscribe(ch <-chan Event) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()

	for i, listener := range s.listeners {
		if listener == ch {
			s.listeners = append(s.listeners[:i], s.listeners[i+1:]...)
			close(listener)
			break
		}
	}
}

// emitEvent sends an event to all subscribers.
func (s *Supervisor) emitEvent(event Event) {
	s.eventMu.RLock()
	defer s.eventMu.RUnlock()

	for _, ch := range s.listeners {
		select {
		case ch <- event:
		default:
			s.logger.Warn("Supervisor event channel full, dropping event",
				zap.String("event_type", string(event.Type)))
		}
	}
}

// actionDrainTimeout bounds how long Stop() waits for in-flight reconcile action
// goroutines to finish before disconnecting clients. Stop() has cancelled their
// context by then, so the timeout is only a backstop against a wedged Connect.
const actionDrainTimeout = shutdown.ActionDrain

// Stop gracefully stops the supervisor.
func (s *Supervisor) Stop() {
	s.logger.Info("Stopping supervisor")

	// MCP-783: mark stopping under stateMu so reconcile() dispatches no further
	// action goroutines. Serializing on stateMu (the same lock reconcile holds while
	// dispatching) ensures every actionWg.Add has happened before the drain below.
	s.stateMu.Lock()
	s.stopping = true
	s.stateMu.Unlock()

	s.cancel()
	s.wg.Wait()

	// Drain in-flight reconcile actions (Connect/Disconnect/...) BEFORE disconnecting
	// upstream clients. Without this, ShutdownAll -> Disconnect overlaps an in-flight
	// Connect on the same client — the root of the MCP-770 race cascade.
	s.drainActions()

	// Close upstream adapter
	s.upstream.Close()

	// Close event channels
	s.eventMu.Lock()
	for _, ch := range s.listeners {
		close(ch)
	}
	s.listeners = nil
	s.eventMu.Unlock()

	s.logger.Info("Supervisor stopped")
}

// drainActions waits for in-flight reconcile action goroutines to finish, bounded
// by actionDrainTimeout. Called from Stop() before disconnecting clients so a
// Connect can never overlap a Disconnect on the same client (MCP-783).
func (s *Supervisor) drainActions() {
	done := make(chan struct{})
	go func() {
		s.actionWg.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.logger.Debug("Drained in-flight reconcile actions before disconnect")
	case <-time.After(actionDrainTimeout):
		s.logger.Warn("Timed out draining in-flight reconcile actions before disconnect; "+
			"proceeding to disconnect (a Connect may still be in flight)",
			zap.Duration("timeout", actionDrainTimeout))
	}
}

// ReconcileQuiescent reports whether the delayed startup reconciliation has
// dispatched and no reconcile action goroutine is in flight.
func (s *Supervisor) ReconcileQuiescent() bool {
	return s.startupReconciled.Load() && s.actionsInFlight.Load() == 0
}

// inspectionExemptionHoldGrace is the default exemptionHoldGrace: a held
// exemption is extended by this much each time it reaches its expiry while
// the login is in flight, so once the login completes the freshly
// authenticated connection has this long to be reviewed before the quarantine
// policy disconnects it again.
const inspectionExemptionHoldGrace = 5 * time.Minute

// SetInspectionExemptionHold installs the predicate that holds a server's
// inspection exemption past its expiry (GH #1722). The runtime passes "an
// OAuth login is in flight for this server". Call it before Start.
func (s *Supervisor) SetInspectionExemptionHold(hold func(serverName string) bool) {
	s.inspectionExemptionsMu.Lock()
	defer s.inspectionExemptionsMu.Unlock()
	s.exemptionHold = hold
}

// heldPastExpiryLocked is the one place an expired exemption is either
// extended (the hold predicate says a login is in flight: the expiry moves out
// by exemptionHoldGrace and the entry stays) or reported expired. Caller holds
// inspectionExemptionsMu.
func (s *Supervisor) heldPastExpiryLocked(serverName string, now time.Time) bool {
	if s.exemptionHold == nil || !s.exemptionHold(serverName) {
		return false
	}
	grace := s.exemptionHoldGrace
	if grace <= 0 {
		grace = inspectionExemptionHoldGrace
	}
	s.inspectionExemptions[serverName] = now.Add(grace)
	s.logger.Info("Inspection exemption held: an OAuth login for the server is in flight",
		zap.String("server", serverName),
		zap.Duration("extended_by", grace))
	return true
}

// collectExpiredExemptions removes and returns the exemptions whose expiry
// has passed as of now, skipping (and extending) the ones the hold predicate
// keeps alive. The cleanup loop disconnects what it returns.
func (s *Supervisor) collectExpiredExemptions(now time.Time) []string {
	s.inspectionExemptionsMu.Lock()
	defer s.inspectionExemptionsMu.Unlock()
	expiredServers := make([]string, 0)
	for serverName, expiryTime := range s.inspectionExemptions {
		if !now.After(expiryTime) {
			continue
		}
		if s.heldPastExpiryLocked(serverName, now) {
			continue
		}
		expiredServers = append(expiredServers, serverName)
		delete(s.inspectionExemptions, serverName)
	}
	return expiredServers
}

// RequestInspectionExemption grants temporary connection permission for a quarantined server.
// This allows security inspection to temporarily connect to quarantined servers.
// Triggers immediate reconciliation to connect the server.
//
// A grant never shortens an exemption that is already in force (GH #1722):
// the admission scan's 15-minute grant used to overwrite the hour a new
// server's add had granted, and the operator's login then ran into the
// shortened expiry.
func (s *Supervisor) RequestInspectionExemption(serverName string, duration time.Duration) error {
	s.inspectionExemptionsMu.Lock()
	expiryTime := time.Now().Add(duration)
	if current, exists := s.inspectionExemptions[serverName]; exists && current.After(expiryTime) {
		expiryTime = current
	}
	s.inspectionExemptions[serverName] = expiryTime
	s.inspectionExemptionsMu.Unlock()

	s.logger.Warn("⚠️ Temporary connection exemption granted for quarantined server inspection",
		zap.String("server", serverName),
		zap.Duration("duration", duration),
		zap.Time("expires_at", expiryTime))

	// Trigger immediate reconciliation to connect the server
	currentConfig := s.configSvc.Current()
	if err := s.reconcile(currentConfig); err != nil {
		s.logger.Error("Failed to trigger reconciliation after exemption grant",
			zap.String("server", serverName),
			zap.Error(err))
		return fmt.Errorf("failed to trigger reconciliation: %w", err)
	}

	return nil
}

// RevokeInspectionExemption revokes the temporary connection permission and triggers disconnection.
func (s *Supervisor) RevokeInspectionExemption(serverName string) {
	if s.DropInspectionExemption(serverName) {
		s.ReconcileAfterExemptionChange()
	}
}

// DropInspectionExemption removes serverName's inspection exemption without
// reconciling, and reports whether one existed. It takes only the exemption
// mutex (a leaf), so the config commit calls it for a purged server inside
// its commit section (Spec 116 PR2, review round 2); the caller reconciles
// with ReconcileAfterExemptionChange once its locks are released.
func (s *Supervisor) DropInspectionExemption(serverName string) bool {
	s.inspectionExemptionsMu.Lock()
	_, exists := s.inspectionExemptions[serverName]
	if exists {
		delete(s.inspectionExemptions, serverName)
	}
	s.inspectionExemptionsMu.Unlock()
	if exists {
		s.logger.Warn("⚠️ Inspection exemption revoked for quarantined server",
			zap.String("server", serverName))
	}
	return exists
}

// ReconcileAfterExemptionChange reconciles against the current configuration
// so a server whose exemption was dropped is disconnected.
func (s *Supervisor) ReconcileAfterExemptionChange() {
	currentConfig := s.configSvc.Current()
	if err := s.reconcile(currentConfig); err != nil {
		s.logger.Error("Failed to trigger reconciliation after exemption revocation", zap.Error(err))
	}
}

// IsInspectionExempted checks if a server has an active inspection exemption.
// Automatically cleans up expired exemptions.
func (s *Supervisor) IsInspectionExempted(serverName string) bool {
	s.inspectionExemptionsMu.Lock()
	defer s.inspectionExemptionsMu.Unlock()

	expiryTime, exists := s.inspectionExemptions[serverName]
	if !exists {
		return false
	}

	// Check if exemption has expired
	if now := time.Now(); now.After(expiryTime) {
		if s.heldPastExpiryLocked(serverName, now) {
			return true
		}
		delete(s.inspectionExemptions, serverName)
		s.logger.Warn("⚠️ Inspection exemption expired, forcing disconnect",
			zap.String("server", serverName))
		return false
	}

	return true
}

// ===== Circuit Breaker for Inspection Failures (Issue #105) =====

const (
	maxInspectionFailures = 3                // Max consecutive failures before cooldown
	inspectionCooldown    = 5 * time.Minute  // Cooldown duration after max failures
	failureResetTimeout   = 10 * time.Minute // Reset counter if no failures for this long
)

// CanInspect checks if inspection is allowed for a server (circuit breaker)
// Returns (allowed bool, reason string, cooldownRemaining time.Duration)
func (s *Supervisor) CanInspect(serverName string) (bool, string, time.Duration) {
	s.inspectionFailuresMu.RLock()
	defer s.inspectionFailuresMu.RUnlock()

	info, exists := s.inspectionFailures[serverName]
	if !exists {
		// No failure history - allow inspection
		return true, "", 0
	}

	now := time.Now()

	// Check if cooldown is active
	if now.Before(info.cooldownUntil) {
		remaining := info.cooldownUntil.Sub(now)
		reason := fmt.Sprintf("Server '%s' has failed inspection %d times. Circuit breaker active - please wait %v before retrying. This prevents cascading failures with unstable servers (see issue #105).",
			serverName, info.consecutiveFailures, remaining.Round(time.Second))
		return false, reason, remaining
	}

	// Check if failures should be reset (no failures for failureResetTimeout)
	if now.Sub(info.lastFailureTime) > failureResetTimeout {
		// Failures are old - will be reset on next inspection
		return true, "", 0
	}

	// Within failure window but not in cooldown
	return true, "", 0
}

// RecordInspectionFailure records an inspection failure for circuit breaker
func (s *Supervisor) RecordInspectionFailure(serverName string) {
	s.inspectionFailuresMu.Lock()
	defer s.inspectionFailuresMu.Unlock()

	now := time.Now()

	info, exists := s.inspectionFailures[serverName]
	if !exists {
		info = &inspectionFailureInfo{}
		s.inspectionFailures[serverName] = info
	}

	// Reset counter if last failure was too long ago
	if now.Sub(info.lastFailureTime) > failureResetTimeout {
		info.consecutiveFailures = 0
	}

	info.consecutiveFailures++
	info.lastFailureTime = now

	s.logger.Warn("Inspection failure recorded",
		zap.String("server", serverName),
		zap.Int("consecutive_failures", info.consecutiveFailures),
		zap.Int("max_before_cooldown", maxInspectionFailures))

	// Activate cooldown if max failures reached
	if info.consecutiveFailures >= maxInspectionFailures {
		info.cooldownUntil = now.Add(inspectionCooldown)
		s.logger.Error("⚠️ Inspection circuit breaker activated - too many failures",
			zap.String("server", serverName),
			zap.Int("failures", info.consecutiveFailures),
			zap.Duration("cooldown", inspectionCooldown),
			zap.Time("cooldown_until", info.cooldownUntil),
			zap.String("issue", "#105 - preventing cascading failures"))
	}
}

// RecordInspectionSuccess records a successful inspection, resetting failure counter
func (s *Supervisor) RecordInspectionSuccess(serverName string) {
	s.inspectionFailuresMu.Lock()
	defer s.inspectionFailuresMu.Unlock()

	info, exists := s.inspectionFailures[serverName]
	if !exists {
		return
	}

	if info.consecutiveFailures > 0 {
		s.logger.Info("Inspection succeeded - resetting failure counter",
			zap.String("server", serverName),
			zap.Int("previous_failures", info.consecutiveFailures))
	}

	// Reset failure counter
	delete(s.inspectionFailures, serverName)
}

// GetInspectionStats returns inspection failure statistics for a server
func (s *Supervisor) GetInspectionStats(serverName string) (failures int, inCooldown bool, cooldownRemaining time.Duration) {
	s.inspectionFailuresMu.RLock()
	defer s.inspectionFailuresMu.RUnlock()

	info, exists := s.inspectionFailures[serverName]
	if !exists {
		return 0, false, 0
	}

	now := time.Now()
	if now.Before(info.cooldownUntil) {
		return info.consecutiveFailures, true, info.cooldownUntil.Sub(now)
	}

	return info.consecutiveFailures, false, 0
}
