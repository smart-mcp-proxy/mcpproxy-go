package managed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics/hints"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"

	mcptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

// Client wraps a core client with state management, concurrency control, and background recovery
type Client struct {
	id string
	// cfg holds the server configuration as an atomic pointer. SetConfig swaps it
	// (reconcile add path, off mc.mu) while many readers — including detached
	// state-change callback goroutines and Connect's unlocked phase — read it
	// concurrently. An atomic pointer makes every read/write data-race-free and
	// is lock-free, so it is safe to read whether or not mc.mu is held (the RLock
	// accessor approach would deadlock the in-lock readers). Access via
	// GetConfig() / SetConfig() only — never touch the field directly. (MCP-770)
	//
	// Spec 116: the config and the commit generation it belongs to are one
	// atomic pair, so a reader never sees a config with another commit's
	// generation (Generation, SetConfigAt).
	cfg        atomic.Pointer[stampedConfig]
	coreClient *core.Client

	// connectGate, when set, can refuse a connect while a service the server
	// needs is not ready (config.ServerConfig.DependsOn). Set once, before the
	// client is reachable.
	connectGate func(dependsOn []string) *types.ServiceWait

	// instanceID identifies this instance (Spec 116 PR3, review R5.2): a
	// process-wide counter assigned at construction and never reused. A
	// commit generation identifies a config; a restart, ForceReconnectAll or
	// Docker recovery installs a new instance at the SAME generation, so an
	// action that targets an existing instance binds to its InstanceID too.
	instanceID InstanceID
	// unregistered is set by upstream.Manager when it removes this instance
	// from its registry (unregisterLocked, under the manager's locks). From
	// then on Connect refuses (ErrInstanceUnregistered), so a worker, the
	// reconnect loop or a sweep that still holds the pointer cannot bring an
	// instance the manager no longer serves back online. Spec 116 PR4
	// extends this to a byte-level retirement barrier (dial gate).
	unregistered atomic.Bool
	// disconnecting is set, under epochMu, while Disconnect closes the
	// transport of the current connection. A call or probe that fails
	// because of that close records no error: the core closed it on purpose,
	// and an error recorded from Ready would be a "connection lost" row in
	// the activity log (Spec 124; QA of v0.76.0-rc.2, review round 6).
	disconnecting atomic.Bool
	logger        *zap.Logger
	StateManager  *types.StateManager // Public field for callback access

	// Configuration for creating fresh connections
	logConfig *config.LogConfig
	// globalConfig holds the proxy-wide config as an atomic pointer so a config
	// hot-reload can swap it under the running background loops (health-check
	// interval re-resolution, spec 074 FR-012) without a lock and without racing
	// the readers. Mirrors the cfg atomic-pointer rationale above. Access via
	// GetGlobalConfig() / SetGlobalConfig() only — never touch the field directly.
	globalConfig atomic.Pointer[config.Config]
	storage      *storage.BoltDB

	// Connection state protection
	mu sync.RWMutex

	// ListTools concurrency control
	listToolsMu         sync.Mutex
	listToolsInProgress bool
	listToolsCancel     context.CancelFunc
	// listToolsCur is the in-flight upstream tools/list request, or nil.
	// Waiters keep the pointer they waited on and read the result from it, so
	// a later leader replacing listToolsCur can never hand them its (nil,
	// not-yet-published) result (RT-05, Sol r6 P1).
	listToolsCur *listToolsCall
	// listToolsLeaderSeq numbers ListTools leaders (incremented each time
	// acquireListToolsContext grants one) so ListToolsFresh can tell an
	// in-flight upstream call that started before it from one that started
	// after it.
	listToolsLeaderSeq uint64
	// listToolsObserver and listToolsBeforeWaiterRead are test seams that
	// let coalescing tests synchronize on a leader election, a waiter
	// attaching to a call, and the window between a waiter waking and
	// reading its call's result, instead of sleeping. Nil in production.
	listToolsObserver         atomic.Pointer[func(ListToolsEvent)]
	listToolsBeforeWaiterRead atomic.Pointer[func(seq uint64)]
	// connectAfterDial is a test seam run by Connect after the transport
	// connected and before Connect re-acquires mc.mu, the window in which a
	// concurrent Disconnect can land. Nil in production.
	connectAfterDial atomic.Pointer[func()]

	// connectSeq identifies the current connect attempt. Guarded by mu. Every
	// Connect takes a new value when it starts and every Disconnect advances
	// it, so a Connect that re-acquires mu after its unlocked dial and finds
	// a different value knows a Disconnect, or a newer attempt, superseded it
	// and must not publish its result.
	connectSeq uint64
	// reconnectAfterTeardown is a test seam run by tryReconnect and
	// TryReconnectSync after they tore the connection down and before their
	// replacement Connect starts. Nil in production.
	reconnectAfterTeardown atomic.Pointer[func()]
	// reconnectMidTeardown is a test seam run inside teardownForReconnect
	// between the transport close and the state reset. Nil in production.
	reconnectMidTeardown atomic.Pointer[func()]

	// Connect cancellation - allows Disconnect() to cancel an in-flight Connect()
	// without waiting for mc.mu (which Connect holds during the entire OAuth flow)
	connectMu     sync.Mutex
	connectCancel context.CancelFunc

	// Background monitoring
	stopMonitoring chan struct{}
	// monitoringDone is closed when the loop the last startBackgroundMonitoring
	// started exits. Each loop gets its own channel: a stop whose wait timed
	// out must not end up waiting for (or racing the start of) the next loop.
	monitoringDone       chan struct{}
	monitoringCancelFunc context.CancelFunc
	monitoringStarted    bool

	// Reconnection protection
	reconnectMu         sync.Mutex
	reconnectInProgress bool

	// wakeFlightMu guards wakeFlight, the single wake of a sleeping server
	// (wake_flight.go). A wake stays set through connect and the initiating
	// route's post-wake checks, and in a failed state until the next
	// successful connect. It is set only by the sleeper wake path.
	wakeFlightMu sync.Mutex
	wakeFlight   *wakeFlightState

	// Tool count caching to reduce upstream ListTools calls
	toolCountMu   sync.RWMutex
	toolCount     int
	toolCountTime time.Time

	// Tool discovery callback for notifications/tools/list_changed handling
	toolDiscoveryCallback func(ctx context.Context, serverName string) error

	// Prompts-changed callback for notifications/prompts/list_changed handling (F13)
	promptsChangedCallback       func(serverName string)
	sessionReinitializedCallback func(serverName string)
	// resourcesChangedCallback runs for an upstream
	// notifications/resources/list_changed (Spec 139 FR-025).
	resourcesChangedCallback func(serverName string)
	// skillsAnnouncedHook is read without mc.mu: the core client runs it
	// inside Connect with its own mutex held, and Disconnect takes mc.mu
	// before the core mutex, so taking mc.mu there would invert the order.
	skillsAnnouncedHook atomic.Pointer[func(serverName string) error]
	// instructionsHook receives every handshake's instructions with this
	// client as their source (Spec 146 FR-001). Read without mc.mu.
	instructionsHook atomic.Pointer[func(serverName, instructions string, source *Client)]

	// consecutiveHealthFailures counts back-to-back transient health-check
	// failures. The state-machine only flips to Error once it reaches
	// healthCheckFailureThreshold; one success resets it. Hard failures
	// (connection refused, no such host, unreachable) bypass the counter
	// and trigger Error immediately. See recordHealthCheckFailure().
	// Atomic: the health loop records failures while Connect's reset can run
	// on whichever goroutine reconnects (ForceReconnect, TryReconnectSync).
	consecutiveHealthFailures atomic.Int32

	// toolInvoker is the tools/call surface CallTool dispatches through. In
	// production it is the coreClient; the narrow interface lets tests inject a
	// fake outcome so the call-path error classification (GH #965) is testable
	// without a live upstream. When nil it falls back to coreClient
	// (hand-constructed clients in tests).
	toolInvoker toolCaller

	// sess is the Spec 113-e session re-init state (single-flight, baseline, counter).
	sess sessionReinit

	// ambiguousProbeInFlight gates the async liveness probe fired after an
	// ambiguous tools/call cancellation (GH #965) so a burst of canceled calls
	// results in at most one probe against the upstream.
	ambiguousProbeInFlight atomic.Bool

	// healthProbe is the liveness surface the background health loop uses. In
	// production it is the coreClient (a lightweight MCP `ping`, spec 074); the
	// narrow interface means the health path provably cannot fall back to a
	// heavyweight tools/list, and tests can inject a fake. When nil the loop
	// falls back to coreClient (hand-constructed clients in tests).
	healthProbe livenessProber

	// oauthCallRequired records that this server connected anonymously (no config
	// OAuth) but a tools/call returned "authorization required" / 401 — the
	// endpoint enforces OAuth only at call time (e.g. Google's sqladmin MCP). The
	// runtime reads it via IsOAuthCallRequired() and feeds it into the health
	// calculator so the UI shows a proactive Sign-in CTA instead of "Ready". A
	// successful call or a fresh Connect clears it. MCP-2084.
	oauthCallRequired atomic.Bool

	// signIn is the sign-in a tools/list or tools/call asked for with a
	// URLElicitationRequiredError (url_sign_in.go), guarded by signInMu; nil
	// when none is pending. signInRecheck is set while recheckSignIn runs;
	// onSignInChanged (also under signInMu) is told when the page shown changes.
	signInMu        sync.Mutex
	signIn          *urlSignIn
	onSignInChanged func()
	signInRecheck   atomic.Bool

	// warnedForwardInert / warnedForwardPlain gate the one-time, name-only
	// Spec 112 warnings (FR-014): an allowlist on a transport that cannot
	// forward, and forwarding to a non-loopback plain-HTTP upstream.
	warnedForwardInert atomic.Bool
	warnedForwardPlain atomic.Bool

	// connectionEpoch is bumped on every successful connect. It identifies the
	// current connection generation so detached goroutines (the ambiguous-call
	// liveness probe) can tell whether the session they observed is still the
	// live one: coreClient is created once and never replaced, so pointer
	// identity proves nothing, and a disconnect+reconnect leaves the state
	// machine back at Ready — indistinguishable from "never left". A stale
	// verdict must not be applied to a brand-new healthy session (GH #965
	// review).
	//
	// Values are drawn from the PROCESS-WIDE counter below, never restarted per
	// client: a replacement client instance installed under the same server
	// name (remove + re-add, config reload) must not restart at the epoch a
	// discovery stamp was certified against, or an epoch-pinned dispatch would
	// match the new instance's first connection and send a stale name to it
	// (Spec 105 FR-009, codex review round 8).
	connectionEpoch atomic.Int64
	// connectsInFlight counts core Connect calls that have not yet opened
	// their connection epoch (Spec 146: a handshake reported during one
	// belongs to the epoch about to be opened, not the current one).
	connectsInFlight atomic.Int32

	// connectSuccesses counts connects that reached Ready. The connectivity
	// watcher compares it across ticks, so a reconnect that succeeded and
	// failed again between two ticks still counts as having connected
	// (GH #1929).
	connectSuccesses atomic.Uint64

	// Idle-sleep telemetry. The supervisor copies these three
	// values into ServerState on every 30 s reconcile tick, so they must be
	// readable without taking any client lock: unix nanos (0 = unknown) for
	// the stamps and a plain count for dispatches currently in flight.
	// NoteActivity/LastActivity and BeginCall/EndCall/InFlightCalls are the
	// only accessors; keep them atomic to avoid a lock order inversion with
	// stateMu (plan.md Phase 4 guardrail).
	lastActivityUnix   atomic.Int64
	connectedSinceUnix atomic.Int64
	idleSleepInFlight  atomic.Int64

	// epochMu serializes the probe goroutine's final epoch-check-and-SetError
	// with Connect's epoch bump. Without it a reconnect could complete between
	// the probe's staleness check and its SetError, letting a stale verdict
	// evict the new session (GH #965 review, rounds 2-3). Lock invariant:
	// epochMu is never held across code that can run foreign callbacks —
	// TransitionTo invokes its state-change callback SYNCHRONOUSLY and so must
	// stay outside; SetError dispatches its callback in a goroutine, so the
	// probe may call it under epochMu.
	epochMu sync.Mutex

	// retired is set by the upstream manager when it replaces or removes this
	// client (Spec 117 PR-3, FR-036): its tool captures are discarded and it
	// is never current on any epoch again.
	retired atomic.Bool

	// admission carries the spec-093 concurrency limiter registry and the
	// rejection observer installed by the manager. Nil (the default) means no
	// admission control at all — the zero-config behaviour (FR-006). Swapped
	// atomically so a hot reload can republish the wiring without a lock; see
	// admission.go.
	admission atomic.Pointer[admissionControl]

	// inFlightMu guards inFlightCalls and inFlightSuppressionSince as ONE
	// coherent pair (#1317 round 3 review): a plain mutex, not two
	// independent atomics, so "the last call ends, count hits 0, the
	// suppression clock resets" and "a new call begins, checks the clock"
	// can never interleave — one always fully precedes the other. A
	// beginInFlightCall()/end() pair replaces the old raw Add(1)/Add(-1),
	// and hasInFlightToolCall/trackInFlightSuppression/
	// resetInFlightSuppression all take this same lock.
	inFlightMu sync.Mutex
	// inFlightCalls counts callTool() invocations currently accepted for
	// dispatch (from just after the connectivity check, through the
	// admission-control wait, to the transport call returning). The
	// background health check and tryReconnect() consult it (#1317): a
	// stdio upstream serves one JSON-RPC exchange at a time on its own
	// process, so a legitimately slow call (e.g. a human consent prompt the
	// upstream is blocked on) can make the health loop's concurrent `ping`
	// time out too. Without this counter that reads as 3 consecutive
	// transient failures, flips the server to Error, and tryReconnect() then
	// disconnects — killing the very process the in-flight call is still
	// waiting on, destroying any state (like that consent) it held.
	inFlightCalls int
	// inFlightSuppressionSince is the moment the first transient ping
	// failure was tolerated, in the CURRENT unbroken streak of such
	// failures, purely because a call was in flight (#1317). Nil means no
	// streak is open. Bounds trackInFlightSuppression's cap: reset to nil
	// the moment a ping succeeds or inFlightCalls reaches 0, so the cap
	// always measures one continuous busy period, never accumulated idle
	// time.
	inFlightSuppressionSince *time.Time
}

// inFlightSuppressionCap bounds how long consecutive transient ping
// failures can be tolerated solely because a tool call is in flight
// (#1317). Generous relative to the default CallToolTimeout (2m) so a
// legitimately slow interactive call -- e.g. one blocked on a human consent
// prompt -- survives, but finite: a caller that keeps a call perpetually in
// flight (immediate back-to-back retries, or overlapping calls with no
// gap) must not suppress eviction of a truly dead upstream forever.
//
// A var, not a const, so tests can shrink it instead of sleeping 15
// real-world minutes to exercise the cap.
var inFlightSuppressionCap = 15 * time.Minute

// beginInFlightCall registers one in-flight callTool() invocation and
// returns the func that ends it. Call defer end() immediately -- the
// decrement-to-zero-then-reset happens atomically with respect to
// hasInFlightToolCall/trackInFlightSuppression, all under inFlightMu.
func (mc *Client) beginInFlightCall() (end func()) {
	mc.inFlightMu.Lock()
	mc.inFlightCalls++
	mc.inFlightMu.Unlock()

	var ended bool
	return func() {
		if ended {
			return
		}
		ended = true
		mc.inFlightMu.Lock()
		mc.inFlightCalls--
		if mc.inFlightCalls == 0 {
			mc.inFlightSuppressionSince = nil
		}
		mc.inFlightMu.Unlock()
	}
}

// hasInFlightToolCall reports whether at least one callTool() invocation is
// currently accepted for dispatch.
func (mc *Client) hasInFlightToolCall() bool {
	mc.inFlightMu.Lock()
	defer mc.inFlightMu.Unlock()
	return mc.inFlightCalls > 0
}

// trackInFlightSuppression opens (on first call in a streak) or continues
// the in-flight suppression window and reports how long it has been open
// and whether that is still within inFlightSuppressionCap, alongside
// whether a call is actually in flight right now (checked under the same
// lock, so callers never act on a stale read from a separate call).
func (mc *Client) trackInFlightSuppression() (elapsed time.Duration, withinCap, inFlight bool) {
	mc.inFlightMu.Lock()
	defer mc.inFlightMu.Unlock()
	if mc.inFlightCalls == 0 {
		return 0, false, false
	}
	now := time.Now()
	if mc.inFlightSuppressionSince == nil {
		mc.inFlightSuppressionSince = &now
	}
	// time.Since (not now.Sub, though equivalent here) makes the monotonic
	// dependency explicit: elapsed must never regress on a backward
	// wall-clock adjustment.
	elapsed = time.Since(*mc.inFlightSuppressionSince)
	return elapsed, elapsed < inFlightSuppressionCap, true
}

// resetInFlightSuppression closes the current suppression window (if any),
// so the NEXT busy streak starts its own cap from zero rather than
// inheriting elapsed time from an unrelated, already-finished one. Exposed
// separately from beginInFlightCall's end() for the ping-succeeded path in
// performHealthCheck, which has no call of its own to attribute the reset to.
func (mc *Client) resetInFlightSuppression() {
	mc.inFlightMu.Lock()
	mc.inFlightSuppressionSince = nil
	mc.inFlightMu.Unlock()
}

// guardReconnectAgainstInFlightCall is the #1317 in-flight-call protection
// shared by every automatic reconnect path that would otherwise disconnect
// unconditionally (tryReconnect, TryReconnectSync): defer disconnecting
// while a tool call is in flight and the bounded suppression window
// (trackInFlightSuppression) hasn't expired -- but ONLY when the recorded
// error is the same transient/ambiguous signal performHealthCheck itself
// tolerates. A hard connection failure or an OAuth error must still evict
// immediately, in-flight call or not, exactly like performHealthCheck's own
// policy -- reusing this guard unconditionally for every reconnect reason
// was review round 2's finding. Returns true if the caller should return
// now WITHOUT disconnecting.
func (mc *Client) guardReconnectAgainstInFlightCall() bool {
	info := mc.StateManager.GetConnectionInfo()
	if info.IsOAuthError || !isTransientHealthCheckError(info.LastError) {
		return false
	}
	elapsed, withinCap, inFlight := mc.trackInFlightSuppression()
	if !inFlight {
		return false
	}
	if withinCap {
		mc.logger.Info("Reconnect deferred: a tool call is still in flight",
			zap.String("server", mc.GetConfig().Name),
			zap.Duration("suppressed_for", elapsed))
		return true
	}
	mc.logger.Warn("Reconnecting despite an in-flight tool call: in-flight suppression cap exceeded",
		zap.String("server", mc.GetConfig().Name),
		zap.Duration("cap", inFlightSuppressionCap))
	return false
}

// GuardReconnectAgainstInFlightCall exposes guardReconnectAgainstInFlightCall
// to reconnect orchestration OUTSIDE this package (#1317 round 6):
// Manager.RetryConnection in internal/upstream/manager.go disconnects and
// reconnects a client directly (OAuth completion, config-change and
// token-monitor triggers), bypassing tryReconnect/Connect/TryReconnectSync
// entirely, so it needs the same guard before its own Disconnect() call.
func (mc *Client) GuardReconnectAgainstInFlightCall() bool {
	return mc.guardReconnectAgainstInFlightCall()
}

// livenessProber is the minimal core-client surface the health loop needs: a
// lightweight MCP `ping` to confirm the connection is alive (spec 074, FR-001).
type livenessProber interface {
	Ping(ctx context.Context) error
}

// toolCaller is the minimal core-client surface CallTool needs. Mirrors
// livenessProber: production wires the coreClient, tests inject a fake.
type toolCaller interface {
	CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error)
}

// ambiguousProbeTimeout bounds the liveness probe fired after an ambiguous
// tools/call cancellation.
const ambiguousProbeTimeout = 5 * time.Second

// healthCheckFailureThreshold is the number of consecutive transient
// health-check failures (timeouts) we tolerate before marking the server
// Error. The loop is serial (the 30-second timer restarts after each probe
// returns), so a server that times out every probe takes about 2.5 minutes
// plus up to healthCheckProbeTimeout per probe (roughly 3.75 minutes). Hard failures (connection refused, DNS gone) still mark Error at
// once. Three misses (90s) was too few on a heavily loaded machine: when a
// few dozen agent sessions start at once, the whole host is CPU-starved for
// minutes, every upstream's ping misses its window together, and each server
// was torn down and reconnected while the clients were mid-request.
const healthCheckFailureThreshold = 5

// healthCheckProbeTimeout bounds one health-check ping. A ping is tiny, but
// on a CPU-starved host the TLS handshake and scheduling alone can take
// several seconds, so 5s produced timeouts for upstreams that were fine.
const healthCheckProbeTimeout = 15 * time.Second

// NewClient creates a new managed client with state management. The instance
// holds no commit generation (0); the daemon builds instances with
// NewClientAt.
func NewClient(id string, serverConfig *config.ServerConfig, logger *zap.Logger, logConfig *config.LogConfig, globalConfig *config.Config, storage *storage.BoltDB, secretResolver *secret.Resolver) (*Client, error) {
	return NewClientAt(id, serverConfig, 0, logger, logConfig, globalConfig, storage, secretResolver)
}

// NewClientAt creates a managed client stamped, from construction, with the
// Spec 116 commit generation gen of serverConfig (Generation).
func NewClientAt(id string, serverConfig *config.ServerConfig, gen int64, logger *zap.Logger, logConfig *config.LogConfig, globalConfig *config.Config, storage *storage.BoltDB, secretResolver *secret.Resolver) (*Client, error) {
	// Create core client
	coreClient, err := core.NewClient(id, serverConfig, logger, logConfig, globalConfig, storage, secretResolver)
	if err != nil {
		return nil, fmt.Errorf("failed to create core client: %w", err)
	}

	// Create managed client
	mc := &Client{
		id:             id,
		coreClient:     coreClient,
		logger:         logger.With(zap.String("component", "managed_client")),
		StateManager:   types.NewStateManager(),
		logConfig:      logConfig,
		storage:        storage,
		stopMonitoring: make(chan struct{}),
		healthProbe:    coreClient,
		toolInvoker:    coreClient,
	}
	mc.instanceID = InstanceID(instanceIDCounter.Add(1))
	mc.cfg.Store(&stampedConfig{cfg: serverConfig, gen: gen})
	mc.globalConfig.Store(globalConfig)

	// Spec 112 R6: coreClient is created once and never replaced, so installing
	// the live provider here covers every reconnect. The closure re-reads the
	// atomically swapped configs on each call, so a hot reload takes effect on
	// the next tools/call with no reconnect.
	coreClient.SetForwardPolicyProvider(mc.forwardPolicy)
	mc.warnForwardHeaders()

	// Set up state change callback
	mc.StateManager.SetStateChangeCallback(mc.onStateChange)

	// A launched HTTP/SSE child that exits leaves nothing behind the URL; mark
	// the connection failed now so the reconnect path relaunches it, instead
	// of reporting Ready until a health check notices. The epoch is read
	// when the child exits, before the core closes its connection, so a
	// connect that follows is not the one marked failed.
	coreClient.SetOnLauncherExit(func() func(error) {
		epoch := mc.connectionEpoch.Load()
		return func(err error) { mc.setErrorIfCurrentConnection(err, epoch) }
	})

	coreClient.SetOnElicitationCompleteCallback(mc.elicitationCompleted)

	// Wire up core notification callback to forward to discovery callback
	coreClient.SetOnToolsChangedCallback(func(serverName string) {
		mc.mu.RLock()
		callback := mc.toolDiscoveryCallback
		mc.mu.RUnlock()

		if callback == nil {
			mc.logger.Debug("No tool discovery callback set - notification ignored",
				zap.String("server", serverName))
			return
		}

		// Run discovery in a goroutine with timeout to avoid blocking the notification handler
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			mc.logger.Debug("Triggering tool discovery from notification",
				zap.String("server", serverName))

			if err := callback(ctx, serverName); err != nil {
				mc.logger.Error("Tool discovery triggered by notification failed",
					zap.String("server", serverName),
					zap.Error(err))
			} else {
				mc.logger.Debug("Tool discovery from notification completed successfully",
					zap.String("server", serverName))
			}
		}()
	})

	// Wire core prompts/list_changed notifications to the manager-level callback
	// (F13). Unlike the tool-discovery callback (which runs a network ListTools
	// and therefore spawns a goroutine), the manager callback only schedules a
	// debounced refresh — non-blocking — so no goroutine is needed on mcp-go's
	// notification goroutine here.
	coreClient.SetOnPromptsChangedCallback(func(serverName string) {
		mc.mu.RLock()
		callback := mc.promptsChangedCallback
		mc.mu.RUnlock()
		if callback == nil {
			mc.logger.Debug("No prompts-changed callback set - notification ignored",
				zap.String("server", serverName))
			return
		}
		callback(serverName)
	})

	coreClient.SetOnSkillsAnnouncedHook(mc.runSkillsAnnouncedHook)
	coreClient.SetOnInitializedHook(mc.runInstructionsHook)

	coreClient.SetOnSessionReinitializedCallback(func(serverName string) {
		mc.mu.RLock()
		callback := mc.sessionReinitializedCallback
		mc.mu.RUnlock()
		if callback != nil {
			callback(serverName)
		}
	})

	// Spec 139 FR-025: like prompts, the manager callback only schedules a
	// debounced rebuild and never blocks the notification goroutine.
	coreClient.SetOnResourcesChangedCallback(func(serverName string) {
		mc.mu.RLock()
		callback := mc.resourcesChangedCallback
		mc.mu.RUnlock()
		if callback != nil {
			callback(serverName)
		}
	})

	return mc, nil
}

// SetConnectGate installs the gate that holds a connect while a service the
// server needs is not ready. Call it before the client is reachable.
func (mc *Client) SetConnectGate(gate func(dependsOn []string) *types.ServiceWait) {
	mc.connectGate = gate
}

// ErrConnectAlreadyActive is returned by Connect when another caller's connect
// is in flight or the client is already Ready. It is a guard, not a failure.
var ErrConnectAlreadyActive = errors.New("connection already in progress or established")

// ErrInstanceUnregistered is returned by Connect on an instance the upstream
// manager has unregistered (Spec 116 PR3): a newer config commit, a removal or
// a same-generation replacement superseded it, so it must not connect.
var ErrInstanceUnregistered = errors.New("instance unregistered: superseded by a newer config commit or replacement")

// ErrInstanceRetired is returned by a tool call, tools/list or probe on an
// instance the upstream manager retired (Spec 116 PR4, FR-026): the server
// was removed, replaced or quarantined while the request was on its way. It
// is the "server unavailable" answer; the internal dialgate.ErrRetired never
// reaches a surface (FR-027). It is not a connection failure: it marks
// nothing unhealthy and is not charged to the replacement instance.
var ErrInstanceRetired = errors.New("server unavailable: it was removed, replaced or quarantined while the request was in flight")

// ErrConnectAborted is returned by Connect when a Disconnect, or a newer
// connect attempt, ran while the transport was being established. The dial's
// result (success or failure) is discarded; the client keeps the state the
// superseding operation left.
var ErrConnectAborted = errors.New("connect superseded by a concurrent disconnect or a newer attempt")

// Connect establishes connection with state management.
// IMPORTANT: mc.mu is only held briefly for state checks/transitions, NOT during the
// potentially slow coreClient.Connect() call (which may involve OAuth flows taking minutes).
// This prevents blocking Disconnect, SetConfig, GetConfig, and other callers.
func (mc *Client) Connect(ctx context.Context) error {
	return mc.connectUnlessStopped(ctx, nil)
}

// connectUnlessStopped is Connect for a health loop's reconnect: it is
// admitted only while that loop's stop channel is open. Disconnect closes the
// channel under mc.mu, so an attempt admitted before the Disconnect is
// superseded by it (see connectSeq) and one admitted after it sees the stop
// and does nothing. A nil stop never fires.
func (mc *Client) connectUnlessStopped(ctx context.Context, stop <-chan struct{}) error {
	// A server waits for the services it needs before anything is started.
	// Checked before mc.mu: the gate reads the service supervisor's state.
	if mc.connectGate != nil {
		if cfg := mc.GetConfig(); cfg != nil {
			if wait := mc.connectGate(cfg.DependsOn); wait != nil {
				return wait
			}
		}
	}

	// Phase 1: Acquire lock, check state, prepare for connection
	mc.mu.Lock()

	// An instance the manager unregistered never connects again: whoever
	// still holds this pointer acts for a superseded config or instance.
	if mc.unregistered.Load() {
		mc.mu.Unlock()
		return ErrInstanceUnregistered
	}

	// The health loop that asked for this reconnect was stopped by a
	// Disconnect: the user (or the manager) wants this client down.
	if monitoringStopped(stop) {
		mc.mu.Unlock()
		return ErrConnectAborted
	}

	// Check if already connecting or connected
	if mc.StateManager.IsConnecting() || mc.StateManager.IsReady() {
		mc.mu.Unlock()
		return fmt.Errorf("%w (state: %s)", ErrConnectAlreadyActive, mc.StateManager.GetState().String())
	}

	// Snapshot the server name while mc.mu is held. Phase 3 below runs WITHOUT
	// mc.mu, so dereferencing mc.GetConfig() there races with SetConfig swapping the
	// pointer under the lock (MCP-770: SetConfig vs Connect). Use this local for
	// any logging in the unlocked window.
	serverName := mc.GetConfig().Name

	mc.listToolsMu.Lock()
	listToolsInProgress := mc.listToolsInProgress
	mc.listToolsMu.Unlock()
	mc.logger.Info("Starting managed connection to upstream server",
		zap.String("server", mc.GetConfig().Name),
		zap.String("current_state", mc.StateManager.GetState().String()),
		zap.Bool("list_tools_in_progress", listToolsInProgress))

	// CRITICAL FIX: When reconnecting from Error state, disconnect core client first
	// to clear stale c.connected flag that may remain from a previous connection
	// that died silently (e.g., HTTP server timeout). Without this, core client
	// rejects the connect attempt with "client already connected" error.
	currentState := mc.StateManager.GetState()
	if currentState == types.StateError || currentState == types.StateDisconnected || currentState == types.StatePendingAuth {
		// #1317 round 5: Connect() is ALSO reached from Error state by the
		// runtime's periodic backgroundConnections sweep (every 60s, via
		// Manager.ConnectAll -> Client.Connect for any non-Ready, non-backed-off
		// client) -- a third automatic path (besides tryReconnect and
		// TryReconnectSync) that would otherwise disconnect unconditionally
		// while a tool call is still in flight on the same connection. Same
		// shared guard.
		if mc.guardReconnectAgainstInFlightCall() {
			mc.mu.Unlock()
			return fmt.Errorf("connect deferred: a tool call is still in flight")
		}
		mc.logger.Debug("Disconnecting core client before reconnect to clear stale state",
			zap.String("server", mc.GetConfig().Name),
			zap.String("from_state", currentState.String()))
		if err := mc.coreClient.DisconnectForReconnect(); err != nil {
			mc.logger.Debug("Core client disconnect before reconnect returned",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(err))
		}
	}

	// Transition to connecting state
	mc.connectSeq++
	attempt := mc.connectSeq
	mc.StateManager.TransitionTo(types.StateConnecting)

	// Release lock BEFORE the slow coreClient.Connect() call
	mc.mu.Unlock()

	// Phase 2: Create cancellable context for Disconnect() to abort in-flight Connect
	connectCtx, cancel := context.WithCancel(ctx)
	mc.connectMu.Lock()
	mc.connectCancel = cancel
	mc.connectMu.Unlock()

	defer func() {
		mc.connectMu.Lock()
		mc.connectCancel = nil
		mc.connectMu.Unlock()
	}()

	// Phase 3: Execute the actual connection (potentially slow - OAuth, MCP initialize)
	// mc.mu is NOT held here, so Disconnect/SetConfig/GetConfig won't block
	mc.logger.Debug("Invoking core client Connect for managed client",
		zap.String("server", serverName))
	mc.connectsInFlight.Add(1)
	connectInFlight := true
	defer func() {
		if connectInFlight {
			mc.connectsInFlight.Add(-1)
		}
	}()
	connectErr := mc.coreClient.Connect(connectCtx)
	if hook := mc.connectAfterDial.Load(); hook != nil {
		(*hook)()
	}

	// Phase 4: Re-acquire lock to update state based on result
	mc.mu.Lock()
	defer mc.mu.Unlock()

	// A Disconnect, or a newer attempt, that ran while this attempt was
	// dialing (mc.mu is not held in phase 3) owns the client's state now.
	// Publishing this attempt's result would undo it: reporting Ready over
	// the transport the Disconnect closed (the stuck re-enable after Spec 116
	// PR1: every call fails with "client not connected", and since the client
	// looks connected nothing reconnects it), or overwriting the reset state
	// with Error/PendingAuth for a dial the Disconnect cancelled.
	// Unregistered while dialing, before the manager's asynchronous
	// Disconnect landed: discard the result and close what this dial opened.
	if mc.connectSeq == attempt && mc.unregistered.Load() {
		mc.connectSeq++
		// A connect waiting for sign-in kept its launched child: stop it too.
		if (connectErr == nil || core.IsOAuthPending(connectErr)) && mc.coreClient != nil {
			_ = mc.coreClient.Disconnect()
		}
		mc.StateManager.Reset()
		mc.logger.Info("Connect finished on an unregistered instance; discarding its result",
			zap.String("server", serverName),
			zap.NamedError("dial_error", connectErr))
		return ErrInstanceUnregistered
	}
	if mc.connectSeq != attempt {
		// Only Disconnects ran since (a newer attempt would have left
		// Connecting, Ready or a failure state): close what this dial opened,
		// because a Disconnect that landed before connectCancel was
		// registered could not abort it. A newer attempt shares the core
		// client, so its transport is left alone.
		if (connectErr == nil || core.IsOAuthPending(connectErr)) && mc.coreClient != nil && mc.StateManager.GetState() == types.StateDisconnected {
			_ = mc.coreClient.Disconnect()
		}
		mc.logger.Info("Connect superseded by a concurrent disconnect or a newer attempt; discarding its result",
			zap.String("server", serverName),
			zap.NamedError("dial_error", connectErr))
		if connectErr != nil {
			return fmt.Errorf("%w: %v", ErrConnectAborted, connectErr)
		}
		return ErrConnectAborted
	}

	if connectErr != nil {
		// A rate-limited upstream (429, or 503 with a hint) told us when to come
		// back. mcp-go flattened that response into connectErr's string, so the
		// deadline comes from the recorder the transport RoundTripper fed (#1040).
		// Stamp it BEFORE the SetError/SetOAuthError branches below so the
		// ConnectionInfo their callbacks publish already carries the window.
		mc.syncRetryAfterFromTransport()

		// Check if this is a deferred OAuth requirement (pending user action)
		if core.IsOAuthPending(connectErr) {
			mc.logger.Info("⏳ OAuth authentication pending user action",
				zap.String("server", mc.GetConfig().Name))
			// Park in PendingAuth. SetPendingAuth (not TransitionTo + SetError:
			// SetError forces StateError and would immediately undo the park, so
			// the supervisor kept redialing a login-blocked server every 30s —
			// #1013).
			// A speculative park (no oauth block, no token, no 401 — GH #1537)
			// is flagged so the reconnect loop re-probes it periodically.
			mc.StateManager.SetPendingAuthProbe(connectErr, core.IsSpeculativeOAuthPending(connectErr))
			return fmt.Errorf("OAuth authentication pending: %w", connectErr)
		}
		// A DNS/dial/timeout failure is a plain retryable error. The OAuth
		// classifiers below match a bare "401" and would misread an address or
		// ephemeral port in the net error text as an auth failure, sending the
		// server onto the 5m-24h OAuth backoff ladder (GH #1537).
		// A local command that did not come up (or exited) is neither: no
		// server answered, and the error quotes the child's own output, which
		// may say "401" or "unauthorized" for reasons of its own.
		isLaunchErr := core.IsLaunchError(connectErr)
		isNetworkErr := core.IsNetworkError(connectErr) && !isLaunchErr
		noAnswer := isNetworkErr || isLaunchErr
		// Check if this is an OAuth authorization requirement (not an error)
		if !noAnswer && mc.isOAuthAuthorizationRequired(connectErr) {
			// Check if this is a token refresh scenario vs full re-auth
			isRefreshScenario := mc.isTokenRefreshScenario(connectErr)
			mc.logger.Info("🎯 OAuth authorization required during MCP initialization",
				zap.String("server", mc.GetConfig().Name),
				zap.Bool("token_refresh_scenario", isRefreshScenario))
			// Don't apply backoff for OAuth authorization requirement
			mc.StateManager.SetError(connectErr)
			return fmt.Errorf("OAuth authorization during MCP init failed: %w", connectErr)
		} else if !noAnswer && mc.isOAuthError(connectErr) {
			// Check if this is a token refresh scenario vs full re-auth
			isRefreshScenario := mc.isTokenRefreshScenario(connectErr)
			mc.logger.Warn("OAuth authentication failed, applying extended backoff",
				zap.String("server", mc.GetConfig().Name),
				zap.Bool("token_refresh_scenario", isRefreshScenario),
				zap.Error(connectErr))
			mc.StateManager.SetOAuthError(connectErr)
		} else if code, parkable := mc.classifyConnectFailure(connectErr); parkable {
			// Deterministic, unrecoverable AND proven so by a typed signal — a
			// code we attached ourselves, or an errno from our own spawn syscall.
			// Park it so the reconcile loop stops re-spawning a guaranteed
			// failure every ladder tick — 55 byte-identical attempts over 19
			// hours in GH #1145. diagnostics.ParkableCode, not IsPermanent: the
			// classifier's string fallbacks match against the child's captured
			// stderr, which can say "no such file or directory" for reasons that
			// clear on their own.
			mc.logger.Warn("Connection failed permanently — automatic reconnection will stop",
				zap.String("server", mc.GetConfig().Name),
				zap.String("code", string(code)),
				zap.Error(connectErr))
			mc.StateManager.SetTerminalError(connectErr, string(code))
		} else if isNetworkErr {
			// No upstream answered (GH #1929): same backoff, but marked so the
			// connectivity watcher reconnects it as soon as the network is back
			// instead of leaving it on a ladder built while the network was gone.
			mc.StateManager.SetNetworkError(connectErr)
		} else {
			mc.StateManager.SetError(connectErr)
		}
		return fmt.Errorf("core client connection failed: %w", connectErr)
	}

	mc.logger.Debug("Core client Connect returned successfully",
		zap.String("server", mc.GetConfig().Name))

	// Open a new connection generation BEFORE exposing Ready. The bump is
	// serialized under epochMu with the ambiguous-call probe's verdict block:
	// once it lands, any stale probe (old epoch) drops its verdict, so the new
	// session can never be evicted by a probe that observed the previous one.
	// A stale verdict that wins the mutex first can only mark the still
	// pre-Ready state, which the TransitionTo below immediately overrides.
	// TransitionTo deliberately stays OUTSIDE the critical section — it invokes
	// the state-change callback synchronously (types.go), and epochMu must
	// never be held across foreign code (GH #965 review, rounds 2-3).
	// The failure counter is reset in the same epochMu section, so a probe
	// of the previous connection that fails after this point cannot add debt
	// to the new one (see recordHealthCheckFailureFor).
	newEpoch := nextConnectionEpoch()
	mc.epochMu.Lock()
	mc.connectionEpoch.Store(newEpoch)
	mc.resetHealthCheckFailures()
	mc.connectsInFlight.Add(-1)
	connectInFlight = false
	mc.epochMu.Unlock()
	mc.connectSuccesses.Add(1)
	// A successful connect clears a failed wake retained for the next connect,
	// and releases a wake its initiating route abandoned (wake_flight.go).
	mc.onConnectSuccessWakeFlight(newEpoch)

	// A successful connection opens a fresh age window and is itself
	// an activity edge, so a newly connected server starts idle counting at
	// connect rather than at the Go zero time. Both stamps are read lock-free
	// by the supervisor on its reconcile tick.
	mc.connectedSinceUnix.Store(time.Now().UnixNano())
	mc.NoteActivity()

	// Spec 113-e FR-080: remember the session id this connect obtained, so a
	// transport that loses it before the first managed request can recover.
	_, _, _ = mc.sessionState()

	// A fresh connection (e.g. a post-sign-in reconnect that now carries a token)
	// starts clean: clear any stale call-time OAuth-required flag so the Sign-in
	// CTA doesn't linger after the user has authenticated. MCP-2084. Before
	// Ready: its state callback may start a tools/list whose sign-in refusal
	// must not be erased.
	mc.oauthCallRequired.Store(false)
	mc.resetURLSignIn()

	// Transition to ready state only if not already ready
	if mc.StateManager.GetState() != types.StateReady {
		mc.StateManager.TransitionTo(types.StateReady)
	}

	// Update state manager with server info
	if serverInfo := mc.coreClient.GetServerInfo(); serverInfo != nil {
		mc.StateManager.SetServerInfo(serverInfo.ServerInfo.Name, serverInfo.ServerInfo.Version)
	}

	mc.logger.Info("Successfully established managed connection",
		zap.String("server", mc.GetConfig().Name))

	// Add a small delay before starting background monitoring to let connection stabilize
	mc.logger.Debug("🔍 Adding stabilization delay before starting background monitoring",
		zap.String("server", mc.GetConfig().Name))

	// Create cancellable context for monitoring startup
	monitoringCtx, monitoringCancel := context.WithCancel(context.Background())
	mc.monitoringCancelFunc = monitoringCancel

	go func() {
		select {
		case <-time.After(2 * time.Second):
			// Check if we're still connected before starting monitoring
			mc.mu.Lock()
			if mc.monitoringCancelFunc != nil {
				mc.logger.Debug("🔍 Starting background monitoring after stabilization delay",
					zap.String("server", mc.GetConfig().Name))
				mc.startBackgroundMonitoring()
			}
			mc.mu.Unlock()
		case <-monitoringCtx.Done():
			mc.logger.Debug("🔍 Background monitoring startup cancelled",
				zap.String("server", mc.GetConfig().Name))
		}
	}()

	return nil
}

// Disconnect closes the connection and stops monitoring
func (mc *Client) Disconnect() error {
	return mc.disconnect(false)
}

// StartLauncherForSignIn starts the command of a launched server that is not
// connected, for a login (see core.Client.StartLauncherForSignIn).
func (mc *Client) StartLauncherForSignIn(ctx context.Context) error {
	if mc.coreClient == nil || mc.IsConnected() || mc.IsConnecting() {
		return nil
	}
	return mc.coreClient.StartLauncherForSignIn(ctx)
}

// DisconnectForReconnect is Disconnect for a caller that connects again right
// after: a launched child kept running for sign-in stays up, so the new
// connection reaches the process the login was made against.
func (mc *Client) DisconnectForReconnect() error {
	return mc.disconnect(true)
}

func (mc *Client) disconnect(forReconnect bool) error {
	mc.cancelInFlightListTools()
	mc.cancelInFlightConnect()

	mc.mu.Lock()
	defer mc.mu.Unlock()

	mc.logger.Info("Disconnecting managed client", zap.String("server", mc.GetConfig().Name))

	// Supersede any connect attempt still dialing (see connectSeq).
	mc.connectSeq++

	// Ensure no ListTools operations remain after acquiring the lock
	mc.cancelInFlightListTools()

	// Cancel monitoring startup if it's still pending
	if mc.monitoringCancelFunc != nil {
		mc.monitoringCancelFunc()
		mc.monitoringCancelFunc = nil
	}

	// Stop background monitoring
	mc.stopBackgroundMonitoring()

	// A sign-in the server asked for belongs to this connection.
	mc.resetURLSignIn()

	mc.epochMu.Lock()
	mc.disconnecting.Store(true)
	mc.epochMu.Unlock()
	defer mc.disconnecting.Store(false)

	// Disconnect core client. Nil only for hand-constructed test clients —
	// the same fallback contract as toolInvoker/healthProbe.
	if mc.coreClient != nil {
		disconnectCore := mc.coreClient.Disconnect
		if forReconnect {
			disconnectCore = mc.coreClient.DisconnectForReconnect
		}
		if err := disconnectCore(); err != nil {
			mc.logger.Error("Core client disconnect failed", zap.Error(err))
		}
	}

	// Close this connection generation BEFORE resetting state, serialized with
	// the ambiguous-call probe's verdict block. An in-flight probe either
	// finishes its verdict first (its SetError is overridden by the Reset
	// below) or observes the bumped epoch and drops the verdict — it can never
	// flip the freshly Disconnected state back to Error (GH #965 review,
	// round 4).
	mc.epochMu.Lock()
	mc.connectionEpoch.Store(nextConnectionEpoch())
	mc.epochMu.Unlock()

	// Reset state. Disconnect is the core closing the connection on purpose
	// (quarantine, disable, removal, a replaced client, shutdown, logout), so
	// the transition says so and the activity log does not record a lost
	// connection (Spec 124; QA of v0.76.0-rc.2). The reconnect paths after a
	// failure reset through teardownForReconnect, not here.
	// The age window ends here. LastActivity deliberately survives
	// the disconnect — a sleeping server's idle time is measured from its last
	// real use, not from the moment its process was stopped.
	mc.connectedSinceUnix.Store(0)
	mc.StateManager.ResetOnRequest()

	mc.listToolsMu.Lock()
	listToolsInProgress := mc.listToolsInProgress
	mc.listToolsMu.Unlock()
	mc.logger.Debug("Managed client disconnect complete",
		zap.String("server", mc.GetConfig().Name),
		zap.Bool("list_tools_in_progress", listToolsInProgress))

	return nil
}

// classifyConnectFailure resolves a failed connection attempt to a stable MCPX_*
// code and reports whether that classification is strong enough to park the
// server. It uses the SAME hints builder the supervisor uses for the status
// view (internal/diagnostics/hints) so the retry decision and the message the
// user reads can never disagree about, for instance, whether the server was
// launched through Docker.
func (mc *Client) classifyConnectFailure(err error) (diagnostics.Code, bool) {
	cfg := mc.GetConfig()
	return diagnostics.ParkableCode(err, hints.For(mc.GetGlobalConfig(), cfg, transport.DetermineTransportType(cfg)))
}

// IsConnected returns whether the client is ready for operations
func (mc *Client) IsConnected() bool {
	return mc.StateManager.IsReady()
}

// ConnectionEpoch returns the client's connection-instance token: a
// monotonically increasing counter bumped on every successful Connect and on
// every Disconnect (see connectionEpoch), so two observations that read the
// same value were made on the SAME live connection. The runtime captures it
// before listing a server's tools and the supervisor stamps it on the
// discovery snapshot with ToolsDiscovered (stateview.ServerStatus.
// DiscoveryEpoch); every tool-identity read compares the stamp with the live
// value, so a discovery result that belongs to a previous connection can
// never certify a name on the current one when the connection events were
// dropped or lag (Spec 105 FR-009 "stale generation"; astra r2 C3).
// ConnectInProgress reports that a Connect has completed (or is completing)
// its handshake but has not yet opened its connection epoch.
func (mc *Client) ConnectInProgress() bool {
	return mc.connectsInFlight.Load() > 0
}

func (mc *Client) ConnectionEpoch() int64 {
	return mc.connectionEpoch.Load()
}

// NoteActivity stamps now as the last activity edge. The managed client stamps
// it at the top of its own dispatch (CallTool, CallToolOnEpoch, GetPrompt,
// ReadResource), and the manager's wake path stamps it BEFORE the reconnect, so
// the supervisor never decides from an idle window that predates a call already
// arriving.
func (mc *Client) NoteActivity() {
	if mc == nil {
		return
	}
	mc.lastActivityUnix.Store(time.Now().UnixNano())
}

// LastActivity returns the last stamped activity edge, or time.Time{} when
// none has been recorded. The zero stamp means "unknown" to the policy engine.
func (mc *Client) LastActivity() time.Time {
	if mc == nil {
		return time.Time{}
	}
	ns := mc.lastActivityUnix.Load()
	if ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// ConnectedSince returns the start of the current successful connection, or
// time.Time{} while disconnected. It is set on the Connect success path and
// zeroed by Disconnect; it is not persisted across process restarts.
func (mc *Client) ConnectedSince() time.Time {
	if mc == nil {
		return time.Time{}
	}
	ns := mc.connectedSinceUnix.Load()
	if ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// BeginCall registers one real tool/prompt dispatch as in flight. The sleep
// policy refuses to cut a server while this count is non-zero.
func (mc *Client) BeginCall() {
	if mc == nil {
		return
	}
	mc.idleSleepInFlight.Add(1)
}

// EndCall unregisters one dispatch. The compare-and-swap loop makes an
// unmatched EndCall a no-op instead of driving the count negative; callers
// normally pair it with BeginCall via defer.
func (mc *Client) EndCall() {
	if mc == nil {
		return
	}
	for {
		cur := mc.idleSleepInFlight.Load()
		if cur <= 0 {
			return
		}
		if mc.idleSleepInFlight.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// InFlightCalls reports how many tool/prompt dispatches are currently in
// flight. It is a lock-free read intended for the supervisor's reconcile tick.
func (mc *Client) InFlightCalls() int {
	if mc == nil {
		return 0
	}
	n := mc.idleSleepInFlight.Load()
	if n <= 0 {
		return 0
	}
	if max := int64(^uint(0) >> 1); n > max {
		return int(max)
	}
	return int(n)
}

// WithConnectionEpoch runs fn while this client remains on expectedEpoch.
// Connect and Disconnect serialize their epoch transitions through epochMu, so
// callers that have already established the managed-client identity can make a
// short, non-transport state update linearizable with that identity.
//
// fn must not call back into Connect, Disconnect, or a path that waits for a
// connection transition; those operations intentionally wait for this bounded
// section to finish.
func (mc *Client) WithConnectionEpoch(expectedEpoch int64, fn func() error) (current bool, err error) {
	mc.epochMu.Lock()
	defer mc.epochMu.Unlock()
	if mc.retired.Load() || mc.connectionEpoch.Load() != expectedEpoch {
		return false, nil
	}
	if err := fn(); err != nil {
		return true, err
	}
	return true, nil
}

// IsConnecting returns whether the client is in a connecting state
func (mc *Client) IsConnecting() bool {
	return mc.StateManager.IsConnecting()
}

// IsReconnecting reports whether a reconnect attempt is running on this
// client: the synchronous wake path (TryReconnectSyncEpoch) or the health
// loop's tryReconnect. Service callbacks read it to leave a wake alone
// (Spec 144 FR-042): a service transition must not tear down or redial the
// connection a wake is opening.
func (mc *Client) IsReconnecting() bool {
	mc.reconnectMu.Lock()
	defer mc.reconnectMu.Unlock()
	return mc.reconnectInProgress
}

// GetState returns the current connection state
func (mc *Client) GetState() types.ConnectionState {
	return mc.StateManager.GetState()
}

// GetConnectionInfo returns detailed connection information
func (mc *Client) GetConnectionInfo() types.ConnectionInfo {
	return mc.StateManager.GetConnectionInfo()
}

// GetConfig returns the current server configuration pointer in a thread-safe,
// lock-free manner. Safe to call whether or not mc.mu is held.
func (mc *Client) GetConfig() *config.ServerConfig {
	if p := mc.cfg.Load(); p != nil {
		return p.cfg
	}
	return nil
}

// stampedConfig pairs a server config with the Spec 116 commit generation it
// was committed at (0 when the instance was built by a path that does not know
// it yet).
type stampedConfig struct {
	cfg *config.ServerConfig
	gen int64
}

// Generation returns the commit generation of the config this instance holds
// (Spec 116): the generation of the commit that created or last restamped it,
// or 0 when the instance was built without one. Discovery captures it and
// drops a result whose generation no longer matches the stored row (D15).
func (mc *Client) Generation() int64 {
	if p := mc.cfg.Load(); p != nil {
		return p.gen
	}
	return 0
}

// ConfigAt returns the config this instance holds together with the commit
// generation it was stamped with, read from ONE atomic load. A caller that
// binds an action to (config, generation) must use it instead of separate
// GetConfig and Generation calls: a restamp (SetConfigAt) between those two
// reads would pair the OLD config with the NEW generation (Spec 116 PR3 Sol
// round 1).
func (mc *Client) ConfigAt() (*config.ServerConfig, int64) {
	if p := mc.cfg.Load(); p != nil {
		return p.cfg, p.gen
	}
	return nil, 0
}

// SetConfigAt stores cfg together with its commit generation gen as one atomic
// pair, but only when gen is newer than the generation the instance holds, so
// a late legacy worker can never roll the config back (Spec 116 review R9.1).
// It reports whether it applied. Lock-free, like SetConfig.
func (mc *Client) SetConfigAt(cfg *config.ServerConfig, gen int64) bool {
	for {
		cur := mc.cfg.Load()
		if cur != nil && gen <= cur.gen {
			return false
		}
		if mc.cfg.CompareAndSwap(cur, &stampedConfig{cfg: cfg, gen: gen}) {
			mc.applyConfigSideEffects(cfg)
			return true
		}
	}
}

// SetConfig atomically swaps the server configuration. Lock-free; callers must
// not hold mc.mu (they don't need to — the swap is atomic).
//
// Also pushes ExposePrompts and ExposeSkills down to the coreClient (PR #973
// review, P2; Spec 125):
// coreClient.config is set once at connect time and never reassigned, so
// without this a hot-reloaded expose_prompts value would stay frozen at
// whatever was in effect when the connection was created, until the next
// reconnect-forcing change or restart.
//
// The instance keeps the commit generation it holds (Spec 116): SetConfig is
// the legacy path that does not know one.
func (mc *Client) SetConfig(config *config.ServerConfig) {
	for {
		cur := mc.cfg.Load()
		next := &stampedConfig{cfg: config}
		if cur != nil {
			next.gen = cur.gen
		}
		if mc.cfg.CompareAndSwap(cur, next) {
			break
		}
	}
	mc.applyConfigSideEffects(config)
}

// applyConfigSideEffects pushes the parts of a swapped config that a running
// connection caches.
func (mc *Client) applyConfigSideEffects(config *config.ServerConfig) {
	if mc.coreClient != nil && config != nil {
		mc.coreClient.SetExposePrompts(config.ExposePrompts)
		mc.coreClient.SetExposeResources(config.ExposeResources)
		mc.coreClient.SetExposeSkills(config.ExposeSkills)
	}
	mc.warnForwardHeaders()
}

// forwardPolicy is the live client-header forwarding policy (Spec 112 FR-010):
// the global switch (including the env override) and this server's allowlist
// and static header names, read from the atomic config pointers on every call.
// The transport type is filled in by core.Client, which knows the resolved one.
func (mc *Client) forwardPolicy() headerfwd.Policy {
	cfg := mc.GetConfig()
	if cfg == nil {
		return headerfwd.Policy{}
	}
	return headerfwd.Policy{
		Enabled: mc.GetGlobalConfig().IsClientHeaderForwardingEnabled(),
		Allow:   cfg.ForwardHeaders,
		Static:  cfg.Headers,
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// warnForwardHeaders emits the one-time Spec 112 FR-014 warnings. Names only:
// header values are never in scope here.
func (mc *Client) warnForwardHeaders() {
	cfg := mc.GetConfig()
	if cfg == nil || len(cfg.ForwardHeaders) == 0 || !mc.GetGlobalConfig().IsClientHeaderForwardingEnabled() {
		return
	}
	switch tt := transport.DetermineTransportType(cfg); tt {
	case transport.TransportHTTP, transport.TransportStreamableHTTP:
		if u, err := url.Parse(cfg.URL); err == nil && strings.EqualFold(u.Scheme, "http") &&
			!isLoopbackHost(u.Hostname()) && mc.warnedForwardPlain.CompareAndSwap(false, true) {
			mc.logger.Warn("forward_headers: upstream is plain HTTP on a non-loopback host; forwarded client headers are sent unencrypted",
				zap.String("server", cfg.Name),
				zap.Strings("headers", cfg.ForwardHeaders))
		}
	default:
		if mc.warnedForwardInert.CompareAndSwap(false, true) {
			mc.logger.Warn("forward_headers is set on a server whose transport cannot forward client headers; it has no effect (only http/streamable-http forward)",
				zap.String("server", cfg.Name),
				zap.String("transport", tt),
				zap.Strings("headers", cfg.ForwardHeaders))
		}
	}
}

// GetServerInfo returns server information
func (mc *Client) GetServerInfo() *mcp.InitializeResult {
	return mc.coreClient.GetServerInfo()
}

// GetLastError returns the last error from the state manager
func (mc *Client) GetLastError() error {
	info := mc.StateManager.GetConnectionInfo()
	return info.LastError
}

// GetConnectionStatus returns detailed connection status information for compatibility
func (mc *Client) GetConnectionStatus() map[string]interface{} {
	info := mc.StateManager.GetConnectionInfo()

	status := map[string]interface{}{
		"state":        info.State.String(),
		"connected":    mc.IsConnected(),
		"connecting":   mc.IsConnecting(),
		"should_retry": mc.ShouldRetry(),
		"retry_count":  info.RetryCount,
		"server_name":  info.ServerName,
		// Spec 113-e FR-085: in-place Streamable HTTP session re-initializations.
		"session_reinit_count": mc.SessionReinitCount(),
	}

	if info.LastError != nil {
		status["last_error"] = info.LastError.Error()
	}

	if !info.LastRetryTime.IsZero() {
		status["last_retry_time"] = info.LastRetryTime
	}

	return status
}

// GetEnvManager returns the environment manager for testing purposes
func (mc *Client) GetEnvManager() interface{} {
	// This is a wrapper method to access the core client's environment manager
	// We use interface{} to avoid exposing internal types
	return mc.coreClient.GetEnvManager()
}

// ShouldRetry returns whether connection should be retried
func (mc *Client) ShouldRetry() bool {
	return mc.StateManager.ShouldRetry()
}

// DependsOnDocker reports whether starting this server needs a working Docker
// daemon, and therefore whether its connect budget has to absorb an image pull.
// It is the ONLY input to the 3-minute connect-timeout floor
// (Manager.resolveConnectTimeout).
//
// It delegates to config.ServerDependsOnDocker, which is built on the SAME
// resolver the spawn path branches on, so the budget can never be chosen for a
// launch shape the server will not have — while still covering the server whose
// OWN command is `docker`, which the resolver deliberately reports as
// mode=none (we must not double-wrap it) but which pays image-pull latency all
// the same.
//
// It replaced a hand-rolled mirror of the two LEGACY booleans, which pre-date
// isolation modes: a per-server `mode: "docker"` override is honoured at spawn
// even over a legacy `enabled: false`, yet got the SHORT stdio timeout and
// could be killed mid-pull; while `mode: "sandbox"` servers were handed the long
// Docker budget they have no use for (GH #1142).
func (mc *Client) DependsOnDocker() bool {
	var global *config.DockerIsolationConfig
	if gc := mc.globalConfig.Load(); gc != nil {
		global = gc.DockerIsolation
	}
	return config.ServerDependsOnDocker(global, mc.GetConfig())
}

// SetUserLoggedOut marks that the user has explicitly logged out
// This prevents automatic reconnection until cleared (e.g., by explicit login)
func (mc *Client) SetUserLoggedOut(loggedOut bool) {
	mc.StateManager.SetUserLoggedOut(loggedOut)
}

// IsUserLoggedOut returns true if the user has explicitly logged out
func (mc *Client) IsUserLoggedOut() bool {
	return mc.StateManager.IsUserLoggedOut()
}

// ConnectedWithOAuth reports whether the live connection was established by
// the OAuth auth strategy — i.e. the stored OAuth token is what authenticated
// it. False when disconnected, when another strategy (static headers,
// anonymous) won, or for a hand-constructed client with no core. The runtime
// uses it to decide whether a stored token record is evidence about this
// server at all (GH #1172).
func (mc *Client) ConnectedWithOAuth() bool {
	return mc.coreClient != nil && mc.coreClient.AuthStrategy() == core.AuthStrategyOAuth
}

// IsOAuthCallRequired reports whether a tools/call against this otherwise-
// connected server returned "authorization required" / 401, indicating the
// endpoint enforces OAuth only at call time. The runtime feeds this into the
// health calculator to surface a proactive Sign-in CTA. Cleared by a successful
// call or a fresh Connect. MCP-2084.
func (mc *Client) IsOAuthCallRequired() bool {
	return mc.oauthCallRequired.Load()
}

// SetStateChangeCallback sets a callback for state changes
func (mc *Client) SetStateChangeCallback(callback func(oldState, newState types.ConnectionState, info *types.ConnectionInfo)) {
	mc.StateManager.SetStateChangeCallback(callback)
}

// SetToolDiscoveryCallback sets the callback for triggering tool re-indexing when
// a notifications/tools/list_changed notification is received from the upstream server.
func (mc *Client) SetToolDiscoveryCallback(callback func(ctx context.Context, serverName string) error) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.toolDiscoveryCallback = callback
}

// SetPromptsChangedCallback sets the callback invoked when a
// notifications/prompts/list_changed notification is received from the upstream
// server (F13).
func (mc *Client) SetPromptsChangedCallback(callback func(serverName string)) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.promptsChangedCallback = callback
}

// SetSessionReinitializedCallback sets the callback invoked after an in-place
// session re-initialize succeeded (Spec 139).
func (mc *Client) SetSessionReinitializedCallback(callback func(serverName string)) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.sessionReinitializedCallback = callback
}

// SetResourcesChangedCallback sets the callback invoked when the upstream
// sends notifications/resources/list_changed on its current session.
func (mc *Client) SetResourcesChangedCallback(callback func(serverName string)) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.resourcesChangedCallback = callback
}

// runSkillsAnnouncedHook is what the core client calls on a handshake that
// announces skills. It must never take mc.mu (see skillsAnnouncedHook).
func (mc *Client) runSkillsAnnouncedHook(serverName string) error {
	hook := mc.skillsAnnouncedHook.Load()
	if hook == nil || *hook == nil {
		return nil
	}
	return (*hook)(serverName)
}

// runInstructionsHook forwards a handshake's instructions with this client as
// the source. It must never take mc.mu (the core client may hold its own).
func (mc *Client) runInstructionsHook(serverName, instructions string) {
	hook := mc.instructionsHook.Load()
	if hook == nil || *hook == nil {
		return
	}
	(*hook)(serverName, instructions, mc)
}

// SetInstructionsHook sets the hook that receives every successful
// handshake's instructions (Spec 146). It must not block.
func (mc *Client) SetInstructionsHook(hook func(serverName, instructions string, source *Client)) {
	mc.instructionsHook.Store(&hook)
}

// SetSkillsAnnouncedHook sets the hook run synchronously on every handshake
// that announces the skills extension (Spec 139 FR-017). It must not call
// back into this client.
func (mc *Client) SetSkillsAnnouncedHook(hook func(serverName string) error) {
	mc.skillsAnnouncedHook.Store(&hook)
}

// SetClientRequestObserver installs the sink every request this upstream sends
// to a client (elicitation, sampling, roots) is reported to. The core client
// is created once, so this covers every reconnect.
func (mc *Client) SetClientRequestObserver(fn func(clientrelay.Event)) {
	mc.coreClient.SetClientRequestObserver(fn)
}

// NotifyClientRootsChanged forwards a client's roots change to this upstream
// when that client is the last one that called it (#1966).
func (mc *Client) NotifyClientRootsChanged(sessionID string) {
	mc.coreClient.NotifyClientRootsChanged(sessionID)
}

// ListToolsEvent reports one step of ListTools coalescing to a test observer:
// Leader is true when the caller became the leader of call Seq, false when
// it attached to call Seq as a waiter. Fresh marks a ListToolsFresh caller.
type ListToolsEvent struct {
	Seq    uint64
	Leader bool
	Fresh  bool
}

// SetListToolsObserver installs a test observer for ListTools coalescing
// (nil removes it). It lets cross-package tests acknowledge that a caller has
// attached to an in-flight tools/list before releasing it. Tests only.
func (mc *Client) SetListToolsObserver(fn func(ListToolsEvent)) {
	if fn == nil {
		mc.listToolsObserver.Store(nil)
		return
	}
	mc.listToolsObserver.Store(&fn)
}

func (mc *Client) observeListTools(ev ListToolsEvent) {
	if fn := mc.listToolsObserver.Load(); fn != nil {
		(*fn)(ev)
	}
}

// listToolsCall is one upstream tools/list request owned by a leader. The
// leader publishes into it before release() closes done; waiters read the
// result of the exact request they waited on.
type listToolsCall struct {
	done      chan struct{}
	seq       uint64
	tools     []*config.ToolMetadata
	err       error
	published bool
	// capture is the flight's inventory capture (Spec 117 PR-3, FR-030),
	// stamped when the leader acquires the list and before the upstream
	// request. Immutable after acquisition.
	capture InventoryCapture
}

// acquireListToolsContext claims the in-progress flag for an upstream ListTools
// call. When successful it allocates a fresh listToolsCall, so any concurrent
// ListTools waiter can block on its done channel and read the result that this
// leader publishes into it. release() must be called exactly once; it cancels
// the timeout and closes the call's done channel so coalesced waiters wake up.
func (mc *Client) acquireListToolsContext(ctx context.Context, timeout time.Duration) (context.Context, func() bool, bool) {
	mc.listToolsMu.Lock()
	if mc.listToolsInProgress {
		mc.listToolsMu.Unlock()
		return nil, nil, false
	}

	mc.listToolsInProgress = true
	mc.listToolsLeaderSeq++
	call := &listToolsCall{done: make(chan struct{}), seq: mc.listToolsLeaderSeq, capture: mc.newCapture()}
	mc.listToolsCur = call
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	mc.listToolsCancel = cancel
	mc.listToolsMu.Unlock()

	release := func() bool {
		cancel()
		mc.listToolsMu.Lock()
		mc.listToolsCancel = nil
		mc.listToolsInProgress = false
		if mc.listToolsCur == call {
			mc.listToolsCur = nil
		}
		close(call.done)
		mc.listToolsMu.Unlock()
		return mc.IsConnected()
	}

	return listCtx, release, true
}

// publishListToolsResult records the outcome of the in-flight upstream
// ListTools call so that coalesced waiters in ListTools() can read it once the
// call's done channel is closed. All call sites that go through
// acquireListToolsContext (ListTools and the tool-count refresh) must publish
// their result; a waiter that finds no published result lists again rather
// than treating it as an empty tool list.
func (mc *Client) publishListToolsResult(tools []*config.ToolMetadata, err error) {
	mc.listToolsMu.Lock()
	if call := mc.listToolsCur; call != nil {
		call.tools = tools
		call.err = err
		call.published = true
	}
	mc.listToolsMu.Unlock()
}

// ListTools retrieves tools with concurrency control and coalesces concurrent
// callers onto a single in-flight upstream call.
func (mc *Client) ListTools(ctx context.Context) ([]*config.ToolMetadata, error) {
	tools, _, err := mc.listTools(ctx, false, 0)
	return tools, err
}

// ListToolsFresh is ListTools for a caller that must see the tools as they
// are AFTER the call was made — a contract verification triggered by
// notifications/tools/list_changed (RT-05, Sol r5 P2). It never joins an
// upstream tools/list that was already in flight when it was called (that
// request may have been answered before the change the notification
// announces): it waits for such a request to finish and then lists again,
// joining only a request that started after the call.
func (mc *Client) ListToolsFresh(ctx context.Context) ([]*config.ToolMetadata, error) {
	tools, _, err := mc.ListToolsFreshCaptured(ctx)
	return tools, err
}

// listTools implements ListTools and ListToolsFresh. With fresh set, an
// in-flight leader numbered at or below entrySeq started before the caller,
// so its result is not accepted. It returns the capture of the flight whose
// result it returns (Spec 117 PR-3).
func (mc *Client) listTools(ctx context.Context, fresh bool, entrySeq uint64) ([]*config.ToolMetadata, InventoryCapture, error) {
	tools, capture, err := mc.listToolsUnmapped(ctx, fresh, entrySeq)
	if err != nil && mc.retired.Load() {
		// Spec 116 PR4 (FR-026), as for a tool call: the instance was
		// retired while the list (led or joined) was in flight. Its gate
		// refused the send or closed the connection under the read, so
		// the error is dialgate.ErrRetired or a bare transport failure.
		// Either way the answer is "unavailable", never a failure that
		// says something about the server.
		mc.logger.Debug("tools/list failed on a retired instance",
			zap.String("server", mc.GetConfig().Name),
			zap.Error(err))
		return nil, InventoryCapture{}, ErrInstanceRetired
	}
	return tools, capture, err
}

func (mc *Client) listToolsUnmapped(ctx context.Context, fresh bool, entrySeq uint64) ([]*config.ToolMetadata, InventoryCapture, error) {
	mc.logger.Debug("🔍 ListTools called",
		zap.String("server", mc.GetConfig().Name),
		zap.String("state", mc.StateManager.GetState().String()),
		zap.Bool("connected", mc.IsConnected()))

	if mc.retired.Load() {
		return nil, InventoryCapture{}, ErrInstanceRetired
	}
	if !mc.IsConnected() {
		mc.logger.Debug("🔍 ListTools rejected - client not connected",
			zap.String("server", mc.GetConfig().Name),
			zap.String("state", mc.StateManager.GetState().String()))
		return nil, InventoryCapture{}, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}

	for {
		listCtx, release, ok := mc.acquireListToolsContext(ctx, 30*time.Second)
		if ok {
			if mc.listToolsObserver.Load() != nil {
				mc.listToolsMu.Lock()
				seq := mc.listToolsLeaderSeq
				mc.listToolsMu.Unlock()
				mc.observeListTools(ListToolsEvent{Seq: seq, Leader: true, Fresh: fresh})
			}
			mc.listToolsMu.Lock()
			capture := mc.listToolsCur.capture
			mc.listToolsMu.Unlock()
			tools, err := mc.runListToolsAsLeader(listCtx, release)
			if err != nil {
				return nil, InventoryCapture{}, err
			}
			return tools, capture, nil
		}

		mc.listToolsMu.Lock()
		call := mc.listToolsCur
		inProgress := mc.listToolsInProgress
		mc.listToolsMu.Unlock()

		if !inProgress {
			// Race: holder released between the failed acquire and our re-check.
			// Try to become the leader again.
			continue
		}
		if call == nil {
			// Defensive fallback: every leader path is supposed to allocate a
			// call via acquireListToolsContext, so this should be unreachable.
			// Fail fast rather than block forever.
			return nil, InventoryCapture{}, fmt.Errorf("ListTools operation already in progress for server %s", mc.GetConfig().Name)
		}

		mc.logger.Debug("🔍 ListTools already in progress, waiting for shared result",
			zap.String("server", mc.GetConfig().Name))
		mc.observeListTools(ListToolsEvent{Seq: call.seq, Fresh: fresh})

		select {
		case <-ctx.Done():
			return nil, InventoryCapture{}, ctx.Err()
		case <-call.done:
			if fresh && call.seq <= entrySeq {
				// That request predates the caller: list again.
				continue
			}
			if hook := mc.listToolsBeforeWaiterRead.Load(); hook != nil {
				(*hook)(call.seq)
			}
			mc.listToolsMu.Lock()
			res, err, published, capture := call.tools, call.err, call.published, call.capture
			mc.listToolsMu.Unlock()
			if !published {
				// The leader ended without a result (it never reached the
				// upstream call): that is not an empty tool list. List again.
				continue
			}
			if err != nil {
				return nil, InventoryCapture{}, fmt.Errorf("ListTools failed: %w", err)
			}
			return res, capture, nil
		}
	}
}

// runListToolsAsLeader performs the upstream ListTools call as the elected
// leader and publishes the result before release() closes the wait channel,
// so coalesced waiters always see a consistent result.
func (mc *Client) runListToolsAsLeader(listCtx context.Context, release func() bool) ([]*config.ToolMetadata, error) {
	defer func() {
		if release() {
			mc.logger.Debug("🔍 ListTools operation completed, flag reset",
				zap.String("server", mc.GetConfig().Name))
		} else {
			mc.logger.Debug("🔍 ListTools operation completed while disconnected",
				zap.String("server", mc.GetConfig().Name))
		}
	}()

	listEpoch := mc.connectionEpoch.Load()
	tools, err := mc.listToolsUpstream(listCtx)
	mc.publishListToolsResult(tools, err)

	if err != nil {
		if mc.connectionEpoch.Load() == listEpoch { // not a refusal from a replaced connection
			mc.recordURLSignIn(err, "")
		}
		// Debug for the same reason as the core layer: this is the middle of
		// three logs of one failure. A ListTools miss that matters is either
		// re-logged by the caller or promoted by the isConnectionError branch
		// just below, which raises a Warn AND moves the state machine.
		mc.logger.Debug("ListTools operation failed",
			zap.String("server", mc.GetConfig().Name),
			zap.Error(err))

		// A retired instance's failure says nothing about the server
		// (FR-026): it moves no state machine.
		if !mc.retired.Load() && mc.isConnectionError(err) {
			mc.logger.Warn("Connection error detected during ListTools, updating server state",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(err))
			// Guarded like the call and health paths: only the connection
			// that produced the failure may be marked, once.
			mc.setErrorIfCurrentConnection(err, listEpoch)
		}
		return nil, fmt.Errorf("ListTools failed: %w", err)
	}

	mc.listSucceeded(tools)
	mc.setToolCountCache(len(tools))
	return tools, nil
}

// ErrClientNotConnected is returned by a call on a client that is not
// connected. Callers that have no not-connected check of their own (the
// code_execution sub-call) recognise it to record the call by the server's
// state rather than as a proxy failure (release QA F1).
var ErrClientNotConnected = errors.New("client not connected")

// ErrConnectionGenerationChanged is CallToolOnEpoch's refusal: the client's
// connection generation is no longer the one the caller certified the tool
// identity against, so the call was NOT sent. It is returned verbatim (never
// wrapped with server context) so the dispatch paths can map it onto their
// own unresolved-identity refusal with errors.Is.
var ErrConnectionGenerationChanged = errors.New("connection generation changed since the tool identity was resolved")

// CallTool executes a tool with error handling
func (mc *Client) CallTool(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	return mc.callTool(ctx, toolName, args, nil)
}

// CallToolOnEpoch is CallTool pinned to the connection generation the caller
// certified the tool identity against (Spec 105 FR-009 "stale generation";
// codex r3 D2). The server-side identity check (resolveExactToolIdentity /
// liveIdentityRefusal) validates a name, its tier and its approval hash on
// ONE generation (ConnectionEpoch); this entry point makes the dispatch reach
// the transport on that same generation, or not at all. The generation is
// re-checked twice: cheaply on entry, and again AFTER the admission-control
// queue wait — where a call can sit for seconds while a disconnect and a
// reconnect complete — immediately before the transport, under epochMu, the
// mutex Connect's and Disconnect's bumps take. A mismatch is refused with
// ErrConnectionGenerationChanged and zero transport calls. A disconnected
// client is refused the same way (Disconnect closes the generation), so a
// reconnect can never happen inside a pinned dispatch.
//
// epochMu is never held across the transport (Client.epochMu's invariant), so
// check→invoke is not atomic; the residual gap is the scheduling instant
// between the unlock and the transport's own send, which no lock-free design
// can close without holding the mutex across foreign code.
func (mc *Client) CallToolOnEpoch(ctx context.Context, toolName string, args map[string]interface{}, expectedEpoch int64) (*mcp.CallToolResult, error) {
	return mc.callTool(ctx, toolName, args, &expectedEpoch)
}

// generationIs reports whether the client is connected on exactly the
// expected generation, read under epochMu so it cannot interleave with
// Connect's or Disconnect's bump.
func (mc *Client) generationIs(expectedEpoch int64) bool {
	mc.epochMu.Lock()
	defer mc.epochMu.Unlock()
	return mc.IsConnected() && mc.connectionEpoch.Load() == expectedEpoch
}

// callTool is the shared body of CallTool and CallToolOnEpoch; expectedEpoch
// nil means unpinned.
func (mc *Client) callTool(ctx context.Context, toolName string, args map[string]interface{}, expectedEpoch *int64) (*mcp.CallToolResult, error) {
	// Idle-sleep bookkeeping lives HERE, in the client's own dispatch, so no
	// route can forget it: call_tool_*, code execution, direct mode and REST
	// replay all funnel through CallTool / CallToolOnEpoch. The in-flight count
	// brackets the WHOLE call (admission wait included, so a long
	// code_execution call stays protected) and is registered before any
	// refusal; the activity edge is stamped at the END of an ADMITTED call
	// (FR-007) -- a call refused before the transport is not activity -- and
	// both deferred ends run on every return path.
	mc.BeginCall()
	defer mc.EndCall()
	admitted := false
	defer func() {
		if admitted {
			mc.NoteActivity()
		}
	}()

	// A pinned call on a moved generation is refused before the connection
	// check: a Disconnect bumps the epoch, so a dropped client fails here
	// too, with the generation verdict rather than the not-connected one.
	if expectedEpoch != nil && !mc.generationIs(*expectedEpoch) {
		return nil, ErrConnectionGenerationChanged
	}
	if mc.retired.Load() {
		return nil, ErrInstanceRetired
	}
	if !mc.IsConnected() {
		return nil, fmt.Errorf("%w (state: %s)", ErrClientNotConnected, mc.StateManager.GetState().String())
	}
	// #1317 round 2: counted from HERE, before admission control, not just
	// around the transport call below — a call already queued in
	// acquireAdmission's wait is just as "in flight" from tryReconnect()'s
	// point of view as one actively on the wire, and a health check or
	// reconnect racing the admission wait must see it too.
	// beginInFlightCall's end() decrements and, exactly on the transition to
	// 0, resets the suppression clock -- under the SAME lock
	// hasInFlightToolCall/trackInFlightSuppression use (#1317 round 3), so a
	// health check or tryReconnect() can never observe a stale, already-
	// expired clock left over from a streak that has actually ended.
	endInFlightCall := mc.beginInFlightCall()
	defer endInFlightCall()

	// #1317 round 4: publish-then-revalidate. The FIRST connectivity check
	// above and this registration are two separate reads with a gap between
	// them, so a reconnect could read the counter as 0 in that exact gap and
	// proceed to disconnect before the registration lands. Re-checking here,
	// immediately after registering, closes it: either a reconnect's guard
	// runs AFTER this registration (sees this call, defers per
	// guardReconnectAgainstInFlightCall) or it ran BEFORE (this re-check then
	// observes the state it already set, e.g. StateError -- tryReconnect
	// never runs while still Ready, so the transition always precedes it).
	// No mutex is held across Disconnect() or the transport to get this.
	if expectedEpoch != nil {
		if !mc.generationIs(*expectedEpoch) {
			return nil, ErrConnectionGenerationChanged
		}
	} else if !mc.IsConnected() {
		return nil, fmt.Errorf("%w (state: %s)", ErrClientNotConnected, mc.StateManager.GetState().String())
	}

	// Spec 093 FR-003/FR-005: admission control sits here, above
	// coreClient.CallTool (which is where the call_tool_timeout context is
	// created), so queue waiting never consumes the execution budget and every
	// in-process dispatch path is bounded by the same limits.
	releaseSlot, err := mc.acquireAdmission(ctx, toolName)
	if err != nil {
		return nil, err
	}
	defer releaseSlot()

	// The queue wait is the window D2 names: re-check the generation after
	// it, immediately before the transport (the deferred release returns the
	// slot on refusal).
	if expectedEpoch != nil && !mc.generationIs(*expectedEpoch) {
		return nil, ErrConnectionGenerationChanged
	}
	// The same window for the caller's own policy verdicts (Spec 117
	// FR-018): a gate snapshot read before the queue wait is re-read here.
	if err := runDispatchRecheck(ctx); err != nil {
		return nil, err
	}

	invoker := mc.toolInvoker
	if invoker == nil {
		invoker = mc.coreClient
	}

	// The connection generation this call runs on, read AFTER the admission
	// wait (a queued call may outlive a reconnect), so a transport failure is
	// only ever charged to the session that produced it (RC4-STDIO-001).
	callEpoch := mc.connectionEpoch.Load()
	// Every refusal above kept the call out of the transport; from here on it
	// is an admitted call and its end stamps the activity edge (FR-007).
	admitted = true
	result, err := mc.callToolWithSession(core.WithConnectionGeneration(ctx, callEpoch), invoker, toolName, args, expectedEpoch)
	if err != nil && mc.retired.Load() {
		// Spec 116 PR4 (FR-026): the instance was retired while the call
		// was in flight; its gate closed the connection or refused the
		// send. Unavailable, and nothing to classify: a retired instance's
		// failure says nothing about the server's health.
		mc.logger.Debug("Tool call failed on a retired instance",
			zap.String("server", mc.GetConfig().Name),
			zap.String("tool", toolName),
			zap.Error(err))
		return nil, ErrInstanceRetired
	}
	if err != nil {
		if errors.Is(err, ErrSessionReestablished) || errors.Is(err, ErrConnectionGenerationChanged) {
			// Spec 113-e: the session was re-established and the call was
			// deliberately not repeated. Not a connection failure.
			mc.logger.Warn("Tool call not repeated after upstream session re-initialize",
				zap.String("server", mc.GetConfig().Name),
				zap.String("tool", toolName),
				zap.Error(err))
			return nil, err
		}
		mc.recordCallToolOAuthSignal(toolName, err)
		if mc.connectionEpoch.Load() == callEpoch { // not a refusal from a replaced connection
			mc.recordURLSignIn(err, toolName)
		}
		// A 429 answered to a tools/call is the same instruction as one answered
		// to connect (#1040). Recording it here does NOT mark the server
		// unhealthy — the classification below owns that — it only makes sure
		// the hint survives into the state machine, where the reconnect gates
		// can honour it if this upstream later needs redialing.
		mc.syncRetryAfterFromTransport()
		// GH #965: a canceled or timed-out CALL is not a dead SERVER. SetError
		// flips the whole upstream to Error and burns a retry, evicting it for
		// every other client — so only hard evidence of a broken transport may
		// take that path. Classify, most-specific first.
		switch {
		case ctx.Err() != nil:
			// The caller itself went away (HTTP client disconnect, per-request
			// deadline). Call-scoped by definition — never touch server state.
			mc.logger.Warn("Tool call canceled/deadline by caller; not marking server unhealthy",
				zap.String("server", mc.GetConfig().Name),
				zap.String("tool", toolName),
				zap.Error(ctx.Err()))

		case !mc.isConnectionError(err):
			// Log non-connection errors at error level
			mc.logger.Error("Tool call failed",
				zap.String("server", mc.GetConfig().Name),
				zap.String("tool", toolName),
				zap.Error(err))

		case isAmbiguousCancellationError(err):
			// Cancellation surfaced from inside the transport while our caller
			// context is still live (mcp-go internals, an HTTP client timeout,
			// or remote error text). It could be a dead server or just a dropped
			// request — probe asynchronously instead of evicting on a guess.
			mc.logger.Warn("Tool call failed with an ambiguous cancellation; probing server liveness before marking it unhealthy",
				zap.String("server", mc.GetConfig().Name),
				zap.String("tool", toolName),
				zap.Error(err))
			mc.probeAfterAmbiguousCallError(err)

		default:
			// Hard evidence (connection refused/reset, broken pipe, dial i/o
			// timeout…): the transport is genuinely broken — existing behavior.
			if mc.isNormalReconnectionError(err) {
				mc.logger.Warn("Tool call failed due to connection loss, will attempt reconnection",
					zap.String("server", mc.GetConfig().Name),
					zap.String("tool", toolName),
					zap.String("error_type", "normal_reconnection"),
					zap.Error(err))
			} else {
				mc.logger.Error("Tool call failed with connection error",
					zap.String("server", mc.GetConfig().Name),
					zap.String("tool", toolName),
					zap.Error(err))
			}
			mc.recordDeadConnection(toolName, err, callEpoch)
		}
		return nil, err
	}

	mc.toolSucceeded(toolName)
	// A successful call means OAuth (if it was ever required at call time) is now
	// satisfied — clear the Sign-in CTA flag. MCP-2084.
	if mc.oauthCallRequired.CompareAndSwap(true, false) {
		mc.logger.Info("🔓 Tool call succeeded; clearing OAuth Sign-in CTA flag",
			zap.String("server", mc.GetConfig().Name))
	}

	return result, nil
}

// recordDeadConnection flips the server to Error after a tools/call produced
// hard evidence that its connection is broken (refused/reset, broken pipe, or
// a dead stdio transport). The health loop's next tick then reconnects through
// the normal ShouldRetry backoff.
//
// The verdict is applied only while the client is still Ready on the SAME
// connection generation the call ran on, serialized with Connect/Disconnect
// through epochMu (the same pairing probeAfterAmbiguousCallError uses):
//   - a call that was on the wire when the user disconnected the server sees
//     "transport closed" too; that belongs to the closed generation and must
//     not flip the Disconnected client to Error;
//   - a burst of concurrent calls hitting the same dead transport records ONE
//     failure, not one per call — every extra SetError would bump retryCount
//     and stretch the reconnect backoff for a single process death.
func (mc *Client) recordDeadConnection(toolName string, err error, callEpoch int64) {
	if !mc.setErrorIfCurrentConnection(err, callEpoch) {
		mc.logger.Debug("Tool call connection failure belongs to a connection that is already gone; not re-marking",
			zap.String("server", mc.GetConfig().Name),
			zap.String("tool", toolName),
			zap.Error(err))
	}
}

// setErrorIfCurrentConnection applies SetError(err) only while the client is
// still Ready on connection generation epoch, serialized with Connect and
// Disconnect through epochMu. It reports whether the error was recorded.
//
// Both the tools/call path and the health loop use it: Disconnect closes the
// transport (every in-flight request then fails with "transport closed")
// BEFORE it bumps the epoch and Resets the state, so a verdict computed from
// that failure must not land on the freshly Disconnected client.
func (mc *Client) setErrorIfCurrentConnection(err error, epoch int64) bool {
	mc.epochMu.Lock()
	defer mc.epochMu.Unlock()
	// A retired instance's failure says nothing about the server (Spec 116
	// PR4, FR-026; review round 2): retirement kills its transport under any
	// request in flight, and the epoch does not move until a teardown runs.
	if mc.retired.Load() || mc.disconnecting.Load() || !mc.IsConnected() || mc.connectionEpoch.Load() != epoch {
		return false
	}
	if mc.isRemoteNetworkFailure(err) {
		// GH #1929 (review r4): a live connection that failed on the network
		// (ping, call, list) is a network failure like a failed connect, so
		// the connectivity watcher keeps watching it instead of dropping the
		// outage it had observed.
		mc.StateManager.SetNetworkError(err)
	} else {
		mc.StateManager.SetError(err)
	}
	return true
}

// isRemoteNetworkFailure reports whether err, seen on a remote (HTTP/SSE)
// server, is a network failure: a typed one (core.IsNetworkError), or the
// text of a hard network fault that reached us flattened into a string (for
// example inside an OAuth token error the transport wrapped). Stdio servers
// have no network path, so their failures never qualify.
func (mc *Client) isRemoteNetworkFailure(err error) bool {
	if err == nil {
		return false
	}
	cfg := mc.GetConfig()
	if cfg == nil || cfg.URL == "" || cfg.Command != "" {
		return false
	}
	if core.IsNetworkError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, p := range []string{"connection refused", "no such host", "network is unreachable", "no route to host", "connection reset", "econnrefused",
		"actively refused", "forcibly closed by the remote host", "aborted by the software in your host machine"} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// recordCallToolOAuthSignal inspects a failed tools/call error and, when it is an
// "authorization required" / 401 from an otherwise-connected server (NOT a
// connection error), flags the server as needing OAuth sign-in. This covers
// endpoints that connect + list tools anonymously but enforce OAuth only at
// call time (e.g. Google's sqladmin MCP). The flag drives a proactive Sign-in
// CTA via the health calculator. MCP-2084.
func (mc *Client) recordCallToolOAuthSignal(toolName string, err error) {
	if err == nil || mc.isConnectionError(err) {
		return
	}
	if !mc.isOAuthAuthorizationRequired(err) && !mc.isOAuthError(err) {
		return
	}
	if mc.oauthCallRequired.CompareAndSwap(false, true) {
		mc.logger.Info("🔐 Tool call requires OAuth sign-in; flagging server for Sign-in CTA",
			zap.String("server", mc.GetConfig().Name),
			zap.String("tool", toolName))
	}
}

// isAmbiguousCancellationError reports whether a tools/call error is a
// cancellation/deadline signal rather than hard evidence that the transport is
// broken (GH #965).
//
// These arrive with a live caller context — mcp-go cancelling internally, the
// HTTP client's own timeout firing, or the remote echoing cancellation text —
// so they say nothing definitive about the server's health. isConnectionError
// matches them by substring today, which is what evicted the whole upstream on
// a single client disconnect. It is deliberately NOT modified: ListTools, the
// health loop and reconnect all rely on its current matching.
func isAmbiguousCancellationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	errStr := err.Error()
	// "cancelled" (British) is how mcp-go's sse.go spells it; the plain-text
	// forms cover errors whose chain was stripped before reaching us.
	for _, marker := range []string{"context canceled", "context cancelled", "context deadline exceeded"} {
		if containsString(errStr, marker) {
			return true
		}
	}
	return false
}

// probeAfterAmbiguousCallError fires one bounded liveness probe after an
// ambiguous tools/call cancellation (GH #965) and classifies the outcome:
//
//   - healthy probe → the call was merely canceled; the server is left untouched.
//   - transient probe failure (deadline exceeded on the ping, momentary
//     overload, or a non-connection error such as an upstream without `ping`)
//     → nothing happens here. A busy upstream is precisely what produces slow
//     calls and ambiguous cancellations, so a single missed 5s ping is not
//     eviction-grade evidence; the background health loop owns transient
//     failures and its healthCheckFailureThreshold consecutive-miss budget.
//   - hard probe failure (connection refused/reset, broken pipe, no such
//     host…) on the SAME connection generation → Error, as before.
//
// Runs asynchronously so the tool call returns immediately, and is gated to a
// single in-flight probe so a burst of canceled calls cannot stampede the
// upstream. The connection epoch captured before launching guards against a
// disconnect+reconnect completing mid-probe: a verdict about a superseded
// session is dropped rather than applied to the fresh one.
func (mc *Client) probeAfterAmbiguousCallError(cause error) {
	if mc.retired.Load() {
		return
	}
	if !mc.ambiguousProbeInFlight.CompareAndSwap(false, true) {
		return
	}

	epoch := mc.connectionEpoch.Load()

	go func() {
		defer mc.ambiguousProbeInFlight.Store(false)

		if !mc.IsConnected() || mc.connectionEpoch.Load() != epoch {
			return
		}

		prober := mc.healthProbe
		if prober == nil {
			if mc.coreClient == nil {
				return
			}
			prober = mc.coreClient
		}

		// Derived from Background: the caller context that produced the
		// ambiguous error is very likely already dead.
		ctx, cancel := context.WithTimeout(context.Background(), ambiguousProbeTimeout)
		defer cancel()

		err := prober.Ping(ctx)
		if err == nil {
			mc.logger.Debug("Liveness probe after canceled tool call succeeded; server left untouched",
				zap.String("server", mc.GetConfig().Name),
				zap.NamedError("call_error", cause))
			return
		}

		// Only hard transport evidence evicts. Transient failures are the
		// background health loop's business — it counts consecutive misses
		// instead of acting on one. consecutiveHealthFailures is deliberately
		// NOT touched here: it is only synchronized for the monitor goroutine.
		if !mc.isConnectionError(err) || isTransientHealthCheckError(err) {
			mc.logger.Info("Liveness probe after canceled tool call failed transiently; leaving state to the background health loop",
				zap.String("server", mc.GetConfig().Name),
				zap.NamedError("call_error", cause),
				zap.Error(err))
			return
		}

		// The state may have moved on while the probe was in flight (disconnect,
		// or a full reconnect that opened a new connection generation) — this
		// verdict describes a session nobody is using any more. epochMu pairs
		// this check-and-SetError with Connect's bump-and-Ready so a reconnect
		// cannot complete between the check and the verdict (GH #965 review,
		// round 2).
		mc.epochMu.Lock()
		defer mc.epochMu.Unlock()
		// A retirement while the probe was in flight (Spec 116 PR4,
		// FR-026; review round 2) closed its transport: no verdict.
		if mc.retired.Load() || mc.disconnecting.Load() || !mc.IsConnected() || mc.connectionEpoch.Load() != epoch {
			mc.logger.Debug("Liveness probe after canceled tool call failed, but the connection it observed is gone; skipping",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(err))
			return
		}

		mc.logger.Warn("Liveness probe after canceled tool call failed with hard connection evidence; marking server unhealthy",
			zap.String("server", mc.GetConfig().Name),
			zap.NamedError("call_error", cause),
			zap.Error(err))
		mc.StateManager.SetError(err)
	}()
}

func (mc *Client) cancelInFlightListTools() {
	mc.listToolsMu.Lock()
	cancel := mc.listToolsCancel
	inProgress := mc.listToolsInProgress
	mc.listToolsMu.Unlock()

	if !inProgress || cancel == nil {
		return
	}

	mc.logger.Debug("Cancelling in-flight ListTools operation",
		zap.String("server", mc.GetConfig().Name))

	cancel()

	deadline := time.Now().Add(500 * time.Millisecond)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		<-ticker.C
		mc.listToolsMu.Lock()
		done := !mc.listToolsInProgress
		mc.listToolsMu.Unlock()
		if done {
			return
		}
	}

	mc.logger.Debug("Timed out waiting for ListTools operation to cancel",
		zap.String("server", mc.GetConfig().Name))
}

// teardownForReconnect closes the transport and resets the state for the
// reconnect helpers (tryReconnect, TryReconnectSync), which then start their
// own Connect. The sequence bump, the transport close and the reset form one
// mc.mu section, as in Disconnect, so Connect admission (phase 1, under mc.mu)
// is ordered against the whole teardown: an attempt admitted before it is
// superseded (see connectSeq) and discards its result instead of publishing
// Ready over the closed transport; an attempt admitted after it dials a fresh
// transport. The caller must not hold mc.mu.
//
// stop is the stop channel of the health loop asking for the reconnect (nil
// for the other callers). A Disconnect closes it under mc.mu, so a loop that
// waited here for a Disconnect to release mc.mu finds it closed and tears
// nothing down (errReconnectStopped).
func (mc *Client) teardownForReconnect(reset func(), stop <-chan struct{}) error {
	mc.mu.Lock()
	stopped := monitoringStopped(stop)
	mc.mu.Unlock()
	if stopped {
		return errReconnectStopped
	}

	mc.cancelInFlightConnect()
	mc.cancelInFlightListTools()

	mc.mu.Lock()
	defer mc.mu.Unlock()
	if monitoringStopped(stop) {
		return errReconnectStopped
	}
	mc.connectSeq++
	var err error
	if mc.coreClient != nil {
		err = mc.coreClient.DisconnectForReconnect()
	}
	if hook := mc.reconnectMidTeardown.Load(); hook != nil {
		(*hook)()
	}
	reset()
	return err
}

// errReconnectStopped reports that the health loop which asked for a reconnect
// was stopped (by Disconnect) before the reconnect could start.
var errReconnectStopped = errors.New("reconnect abandoned: health monitoring was stopped")

// monitoringStopped reports whether a health loop's stop channel is closed.
// A nil channel (a reconnect that no loop asked for) is never stopped.
func monitoringStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// cancelInFlightConnect cancels any in-flight Connect() operation.
// This is called from Disconnect() BEFORE acquiring mc.mu, so Disconnect()
// doesn't block on a Connect() that holds mc.mu during slow OAuth flows.
func (mc *Client) cancelInFlightConnect() {
	mc.connectMu.Lock()
	cancel := mc.connectCancel
	mc.connectMu.Unlock()

	if cancel == nil {
		return
	}

	mc.logger.Debug("Cancelling in-flight Connect operation",
		zap.String("server", mc.GetConfig().Name))
	cancel()
}

// logSafeURL renders the configured upstream URL for a LOG FIELD, with its
// credential-bearing query parameters and any userinfo password masked.
//
// Issue #1148, round 4: the deprecated-endpoint branch of onStateChange below
// logged mc.GetConfig().URL verbatim, at Error level — the exact twin of the
// connection_oauth.go site round 3 fixed, and it fires on every 410 Gone from a
// server whose URL carries `?token=…`. The line goes to main.log and to the
// per-server log, and `upstream_servers tail_log` hands the latter to any MCP
// caller. Scheme, host, path and non-sensitive parameters survive, so the
// "your URL needs updating" advice stays actionable.
func (mc *Client) logSafeURL() string {
	cfg := mc.GetConfig()
	if cfg == nil {
		return ""
	}
	return oauth.LogSafeURL(cfg.URL)
}

// onStateChange handles state transition events
func (mc *Client) onStateChange(oldState, newState types.ConnectionState, info *types.ConnectionInfo) {
	mc.logger.Info("State transition",
		zap.String("from", oldState.String()),
		zap.String("to", newState.String()),
		zap.String("server", mc.GetConfig().Name))

	// Handle error states with appropriate log levels
	if newState == types.StateError && info.LastError != nil {
		// Check for deprecated endpoint errors first - these require URL changes, not reconnection
		if mc.isDeprecatedEndpointError(info.LastError) {
			mc.logger.Error("⚠️ ENDPOINT DEPRECATED: Server URL needs to be updated",
				zap.String("server", mc.GetConfig().Name),
				zap.String("current_url", mc.logSafeURL()),
				zap.String("error_type", "endpoint_deprecated"),
				zap.String("action", "Update the server URL in your configuration"),
				zap.String("hint", "The server may have migrated from /sse to /mcp - check the server's documentation"),
				zap.Error(info.LastError))
			return // Don't log as normal reconnection error
		}

		if mc.isNormalReconnectionError(info.LastError) {
			mc.logger.Warn("Connection error, will attempt automatic reconnection",
				zap.String("server", mc.GetConfig().Name),
				zap.String("error_type", "normal_reconnection"),
				zap.Error(info.LastError),
				zap.Int("retry_count", info.RetryCount))
		} else {
			mc.logger.Error("Connection error",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(info.LastError),
				zap.Int("retry_count", info.RetryCount))
		}
	}
}

// startBackgroundMonitoring starts monitoring the connection health.
//
// Idempotent: tryReconnect() re-enters Connect() after tearing down only the
// core client, so this is reached again on every reconnect while the existing
// monitor is still running (stopBackgroundMonitoring is only called from the
// managed client's Disconnect()). Without this guard each reconnect leaked
// another backgroundHealthCheck goroutine, multiplying the ListTools liveness
// probes sent to the upstream server for the rest of the process's life.
func (mc *Client) startBackgroundMonitoring() {
	if mc.monitoringStarted {
		return
	}

	// Mark that monitoring has been started
	mc.monitoringStarted = true
	// Each loop owns the stop channel it was started with. stopBackgroundMonitoring
	// swaps mc.stopMonitoring for a fresh channel after closing it, so a loop that
	// re-read the field could miss its own stop (e.g. it was still inside a probe
	// or reconnect when the 1s stop wait timed out) and keep running next to the
	// loop a later Connect starts.
	stop := mc.stopMonitoring
	done := make(chan struct{})
	mc.monitoringDone = done
	go func() {
		defer close(done)
		mc.backgroundHealthCheck(stop)
	}()
}

// stopBackgroundMonitoring stops the background monitoring
func (mc *Client) stopBackgroundMonitoring() {
	// Only proceed if monitoring was actually started
	if !mc.monitoringStarted {
		mc.logger.Debug("Background monitoring was never started, skipping stop",
			zap.String("server", mc.GetConfig().Name))
		return
	}

	close(mc.stopMonitoring)

	// Wait for this loop only, with a timeout to prevent hanging during
	// shutdown. A loop still inside a probe when the wait times out exits on
	// its own once the probe returns: it holds the stop channel just closed.
	select {
	case <-mc.monitoringDone:
		mc.logger.Debug("Background monitoring stopped successfully",
			zap.String("server", mc.GetConfig().Name))
	case <-time.After(1 * time.Second):
		mc.logger.Warn("Background monitoring stop timed out after 1s, forcing shutdown",
			zap.String("server", mc.GetConfig().Name))
	}

	mc.monitoringStarted = false

	// Recreate the channel for potential reuse
	mc.stopMonitoring = make(chan struct{})
}

// healthCheckDisabledRecheckInterval is how long the health loop sleeps between
// re-checks when probing is disabled (resolved interval <= 0). It is NOT a
// probe — it just lets a later config hot-reload re-enable the loop without a
// restart (spec 074, FR-012).
const healthCheckDisabledRecheckInterval = 30 * time.Second

// GetGlobalConfig returns the current proxy-wide config snapshot (may be nil for
// hand-constructed test clients). Lock-free; safe to call whether or not mc.mu
// is held.
func (mc *Client) GetGlobalConfig() *config.Config {
	return mc.globalConfig.Load()
}

// SetGlobalConfig swaps the proxy-wide config the background loops re-resolve
// against. Called on a config hot-reload (via Manager.SetGlobalConfig) so the
// resettable health-check timer picks up a new global interval without a restart
// (spec 074, FR-012). Lock-free atomic swap.
func (mc *Client) SetGlobalConfig(cfg *config.Config) {
	mc.globalConfig.Store(cfg)
	// Issue #2253: the core client resolves the OAuth callback address
	// against the global default; push it so a running instance and a login
	// client built from cfg agree.
	if mc.coreClient != nil {
		var base string
		if cfg != nil {
			base = cfg.OAuthCallbackBaseURL
		}
		mc.coreClient.SetDefaultOAuthCallbackBaseURL(base)
	}
}

// resolveHealthCheckInterval resolves this server's effective health-check
// interval (per-server override → global → built-in default). A nil
// globalConfig (hand-constructed clients) falls back to the built-in default.
func (mc *Client) resolveHealthCheckInterval() time.Duration {
	cfg := mc.globalConfig.Load()
	if cfg == nil {
		cfg = &config.Config{}
	}
	return cfg.ResolveHealthCheckInterval(mc.GetConfig())
}

// planHealthCheckCycle decides one iteration of the health loop: whether to
// probe and how long to wait first. A positive interval probes on that cadence;
// a non-positive interval disables probing and waits the re-check window.
func planHealthCheckCycle(interval, disabledRecheck time.Duration) (probe bool, wait time.Duration) {
	if interval <= 0 {
		return false, disabledRecheck
	}
	return true, interval
}

// backgroundHealthCheck performs periodic health checks. The interval is
// re-resolved every cycle from config, so a hot-reload changes the cadence (or
// disables the loop entirely) without restarting the server (spec 074).
func (mc *Client) backgroundHealthCheck(stop <-chan struct{}) {
	for {
		probe, wait := planHealthCheckCycle(mc.resolveHealthCheckInterval(), healthCheckDisabledRecheckInterval)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			if probe {
				mc.performHealthCheckFor(stop)
			}
		case <-stop:
			timer.Stop()
			mc.logger.Debug("Background health monitoring stopped",
				zap.String("server", mc.GetConfig().Name))
			return
		}
	}
}

// performHealthCheck checks if the connection is still healthy and attempts reconnection if needed
func (mc *Client) performHealthCheck() {
	mc.performHealthCheckFor(nil)
}

// performHealthCheckFor is performHealthCheck run by the health loop that owns
// stop: a reconnect it starts does nothing once that loop is stopped.
func (mc *Client) performHealthCheckFor(stop <-chan struct{}) {
	// A retired instance has no health to report (Spec 116 PR4, FR-026):
	// its probes are refused by its gate, and their failure must not drive
	// a reconnect or an Error state.
	if mc.retired.Load() {
		return
	}
	// Skip all health/reconnect work when user explicitly logged out
	if mc.IsUserLoggedOut() {
		mc.logger.Debug("Health check skipped - user explicitly logged out",
			zap.String("server", mc.GetConfig().Name))
		return
	}

	// Handle OAuth errors with extended backoff
	if mc.StateManager.GetState() == types.StateError && mc.StateManager.IsOAuthError() {
		if mc.StateManager.ShouldRetryOAuth() {
			info := mc.StateManager.GetConnectionInfo()
			mc.logger.Info("Attempting OAuth reconnection with extended backoff",
				zap.String("server", mc.GetConfig().Name),
				zap.Int("oauth_retry_count", info.OAuthRetryCount),
				zap.Time("last_oauth_attempt", info.LastOAuthAttempt))
			mc.tryReconnectFor(stop)
		} else {
			info := mc.StateManager.GetConnectionInfo()
			mc.logger.Debug("OAuth backoff period not elapsed, skipping reconnection",
				zap.String("server", mc.GetConfig().Name),
				zap.Int("oauth_retry_count", info.OAuthRetryCount),
				zap.Time("last_oauth_attempt", info.LastOAuthAttempt))
		}
		return
	}

	// Check if client is in error state and should retry connection (non-OAuth errors)
	if mc.StateManager.GetState() == types.StateError {
		info := mc.StateManager.GetConnectionInfo()
		if info.GaveUp {
			// Log once at WARN then suppress — server needs manual reconnect
			if info.RetryCount == types.MaxConnectionRetries {
				mc.logger.Warn("Giving up automatic reconnection after max retries — use manual reconnect or reconnect-on-use",
					zap.String("server", mc.GetConfig().Name),
					zap.Int("retry_count", info.RetryCount))
			}
			return
		}
		if mc.ShouldRetry() {
			mc.logger.Info("Attempting automatic reconnection with exponential backoff",
				zap.String("server", mc.GetConfig().Name),
				zap.Int("retry_count", info.RetryCount))

			mc.tryReconnectFor(stop)
			return
		}
	}

	// Skip health checks if not connected
	if !mc.IsConnected() {
		return
	}

	// Skip health checks for Docker servers to avoid interference with container management
	if mc.isDockerServer() {
		mc.logger.Debug("Skipping health check for Docker server",
			zap.String("server", mc.GetConfig().Name),
			zap.String("command", mc.GetConfig().Command))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), healthCheckProbeTimeout)
	defer cancel()

	// Probe liveness with the MCP-standard lightweight `ping` rather than
	// re-listing every tool (spec 074, FR-001). This removes the dominant
	// source of recurring background `tools/list` traffic (#608) while still
	// detecting a dead transport. The heavyweight ListTools coalescing
	// machinery (acquireListToolsContext/publishListToolsResult) remains for
	// real discovery callers; the health path no longer participates.
	prober := mc.healthProbe
	if prober == nil {
		prober = mc.coreClient
	}
	// The generation this ping runs on: a Disconnect racing the ping closes
	// the transport (the ping fails with "transport closed") and only then
	// bumps the epoch, so the verdict below must land on this generation only.
	pingEpoch := mc.connectionEpoch.Load()
	err := mc.probeLiveness(ctx, prober)

	// Retired while the ping was in flight (Spec 116 PR4, FR-026; review
	// round 2): its failure (the retirement closed the transport) is no
	// health evidence, and neither is a success. No accounting either way.
	if mc.retired.Load() {
		return
	}

	if err != nil {
		// Pick up any rate-limit hint this ping's response carried, BEFORE the
		// classification below (#1040). A 429 does not read as a connection
		// error — isConnectionError matches transport-level failures, not HTTP
		// statuses — so gating the sync on that branch would make it
		// unreachable for exactly the case it exists for. Recording the window
		// does not change the health verdict; it only stops the automatic
		// reconnect paths from returning before the upstream said we may.
		mc.syncRetryAfterFromTransport()

		// Only mark as error if it's a real connection issue, not timeout during high activity
		if mc.isConnectionError(err) {
			// #1317: a transient ping failure while a tool call is in flight
			// is fully explained by the upstream serving one JSON-RPC
			// exchange at a time on the same stdio process — it is not
			// evidence the connection is dead. Don't let it accumulate
			// toward the eviction threshold; the in-flight call's own
			// CallToolTimeout already bounds how long this can mask a truly
			// dead upstream. Hard failures (connection refused/reset, broken
			// pipe) still evict immediately below, in-flight call or not —
			// that IS real evidence.
			if isTransientHealthCheckError(err) {
				elapsed, withinCap, inFlight := mc.trackInFlightSuppression()
				switch {
				case inFlight && withinCap:
					mc.logger.Info("Health check ping failed while a tool call is in flight, tolerating",
						zap.String("server", mc.GetConfig().Name),
						zap.Duration("suppressed_for", elapsed),
						zap.Error(err))
					return
				case inFlight:
					mc.logger.Warn("In-flight suppression cap exceeded; resuming normal eviction accounting despite in-flight call",
						zap.String("server", mc.GetConfig().Name),
						zap.Duration("suppressed_for", elapsed),
						zap.Duration("cap", inFlightSuppressionCap),
						zap.Error(err))
					// Deliberately fall through to the normal accounting
					// below WITHOUT resetting the suppression clock -- a
					// still-busy upstream must not re-enter tolerance
					// mid-streak once the cap trips (that would defeat the
					// cap). The clock only resets once inFlightCalls reaches
					// 0 (beginInFlightCall's end(), or below on success).
				}
			} else {
				mc.resetInFlightSuppression()
			}
			trip, current := mc.recordHealthCheckFailureFor(err, pingEpoch)
			if !current {
				mc.logger.Debug("Health check failure belongs to a previous connection; not counting it",
					zap.String("server", mc.GetConfig().Name),
					zap.Error(err))
				return
			}
			if trip {
				if mc.setErrorIfCurrentConnection(err, pingEpoch) {
					mc.logger.Warn("Health check failed repeatedly, marking as error",
						zap.String("server", mc.GetConfig().Name),
						zap.Int32("consecutive_failures", mc.consecutiveHealthFailures.Load()),
						zap.Error(err))
				} else {
					mc.logger.Debug("Health check failure belongs to a connection that is already gone; not marking",
						zap.String("server", mc.GetConfig().Name),
						zap.Error(err))
				}
			} else {
				mc.logger.Info("Health check failed transiently, tolerating below threshold",
					zap.String("server", mc.GetConfig().Name),
					zap.Int32("consecutive_failures", mc.consecutiveHealthFailures.Load()),
					zap.Int("threshold", healthCheckFailureThreshold),
					zap.Error(err))
			}
		} else {
			mc.logger.Debug("Health check failed with timeout (high activity), ignoring",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(err))
		}
		return
	}

	mc.resetInFlightSuppression()
	mc.recordHealthCheckSuccess()
	mc.logger.Debug("Health check passed successfully",
		zap.String("server", mc.GetConfig().Name))
}

// recordHealthCheckFailure increments the consecutive-failure counter and
// returns whether the caller should now flip the state machine to Error.
//
// Transient errors (timeout, deadline exceeded, context canceled) need
// healthCheckFailureThreshold consecutive misses before they're considered a
// real outage — slow upstreams (e.g. hf.co/mcp under load) routinely miss a
// single 15-second health-check window without actually being down. Hard
// failures (connection refused, host unreachable, DNS gone) trigger Error
// immediately because waiting buys nothing — the server is genuinely
// unreachable and the user should see that.
// syncRetryAfterFromTransport copies any rate-limit hint the transport
// RoundTripper recorded for this upstream into the state machine, where both
// reconnect gates can see it (#1040).
//
// It is called from every path that turns an upstream failure into Error state,
// not just connect: a 429 answered to a tools/call or to the health-check ping
// is just as much a "come back later" as one answered to initialize, and the
// recorder is the only place that hint exists — mcp-go has already flattened
// the response into a string by the time the error reaches us.
func (mc *Client) syncRetryAfterFromTransport() {
	if mc.coreClient == nil {
		return
	}
	deadline := mc.coreClient.RetryAfterDeadline()
	if deadline.IsZero() {
		return
	}
	mc.logger.Warn("Upstream rate-limited us; parking reconnects until it says we may return",
		zap.String("server", mc.GetConfig().Name),
		zap.Time("retry_not_before", deadline),
		zap.Duration("retry_after", time.Until(deadline)))
	mc.StateManager.SetRetryAfter(deadline)
}

func (mc *Client) recordHealthCheckFailure(err error) bool {
	n := mc.consecutiveHealthFailures.Add(1)
	if !isTransientHealthCheckError(err) {
		return true
	}
	return n >= healthCheckFailureThreshold
}

// recordHealthCheckFailureFor is recordHealthCheckFailure for a probe that ran
// on connection generation epoch. A probe of a previous connection that fails
// after Connect opened a new one (and reset the counter in the same epochMu
// section) counts nothing: current is false.
func (mc *Client) recordHealthCheckFailureFor(err error, epoch int64) (trip, current bool) {
	mc.epochMu.Lock()
	defer mc.epochMu.Unlock()
	if mc.connectionEpoch.Load() != epoch {
		return false, false
	}
	return mc.recordHealthCheckFailure(err), true
}

// recordHealthCheckSuccess resets the consecutive-failure counter. One good
// check is enough to wipe the slate — we're not trying to track flap
// frequency, just preventing single misses from looking like outages.
func (mc *Client) recordHealthCheckSuccess() {
	mc.consecutiveHealthFailures.Store(0)
}

// resetHealthCheckFailures clears the counter. Called from the connect
// success path so a successful reconnect doesn't carry stale failure debt
// from before the disconnect.
func (mc *Client) resetHealthCheckFailures() {
	mc.consecutiveHealthFailures.Store(0)
}

// isTransientHealthCheckError identifies failure modes that warrant
// flap-resistance — slow upstream / momentary timeout — vs. hard failures
// that should surface to the user immediately.
func isTransientHealthCheckError(err error) bool {
	if err == nil {
		return false
	}
	// A dead transport (the stdio child exited, its pipes closed) never
	// recovers by waiting: every later request fails the same way until the
	// process is respawned (RC4-STDIO-001).
	if isDeadTransportError(err) {
		return false
	}
	// A typed socket error decides by type (review r6 on GH #1929): a timeout
	// is a soft miss, anything else (refused, reset, unreachable network or
	// host, in any OS's words) is hard.
	if opErr, ok := socketOpError(err); ok {
		return opErr.Timeout()
	}
	msg := strings.ToLower(err.Error())
	// Hard failures: short-circuit to "not transient" so the caller flips
	// Error on the first miss. Order matters — check these BEFORE the
	// generic timeout heuristics below.
	switch {
	case strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "no such host"),
		strings.Contains(msg, "network is unreachable"),
		strings.Contains(msg, "no route to host"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "econnrefused"),
		// Windows wordings of the same hard failures (GH #1929 CI).
		strings.Contains(msg, "actively refused"),
		strings.Contains(msg, "forcibly closed by the remote host"),
		strings.Contains(msg, "aborted by the software in your host machine"):
		return false
	}
	// Soft failures: short-window misses we want to tolerate.
	switch {
	case strings.Contains(msg, "deadline exceeded"),
		strings.Contains(msg, "timeout"),
		strings.Contains(msg, "context canceled"):
		return true
	}
	return false
}

// RefreshOAuthTokenDirect forces an OAuth token refresh without reconnecting.
// This delegates to the core client's direct refresh implementation.
// Used by the RefreshManager for proactive token refresh before expiration.
func (mc *Client) RefreshOAuthTokenDirect(ctx context.Context) error {
	if mc == nil || mc.coreClient == nil {
		return fmt.Errorf("client not initialized")
	}
	// Spec 116 PR4 (FR-024): a retired instance runs no refresh.
	if mc.retired.Load() || mc.unregistered.Load() {
		return ErrInstanceRetired
	}
	return mc.coreClient.RefreshOAuthTokenDirect(ctx)
}

// SetCredentialBinding binds the instance's OAuth state to the committed
// credential binding b of the view it was built for (Spec 116 PR2b). The
// upstream manager calls it before the instance becomes reachable.
func (mc *Client) SetCredentialBinding(b commitview.CredentialBinding) {
	if mc == nil || mc.coreClient == nil {
		return
	}
	mc.coreClient.SetCredentialBinding(b)
}

// CredentialBinding returns the instance's credential binding (zero when
// unbound).
func (mc *Client) CredentialBinding() commitview.CredentialBinding {
	if mc == nil || mc.coreClient == nil {
		return commitview.CredentialBinding{}
	}
	return mc.coreClient.CredentialBinding()
}

// ResolvedConfig returns the server config the core client runs with: a copy
// with ${env:...} and ${keyring:...} references expanded. Nil without a core
// client. It holds resolved secrets: use it only to make the upstream's own
// requests (the logout's token revocation, issue #2281), never to show or
// return a config.
func (mc *Client) ResolvedConfig() *config.ServerConfig {
	if mc == nil || mc.coreClient == nil {
		return nil
	}
	return mc.coreClient.GetConfig()
}

// OAuthKeyURL is the URL this instance's stored OAuth token is keyed on: the
// core client's resolved URL (references expanded), which is what its token
// store uses, or the configured URL when there is no core client. The two
// differ only when the configured URL holds a ${env:...}, ${keyring:...} or
// ${file:...} reference. It can hold a resolved secret: use it to address
// the token store, never to show or log.
func (mc *Client) OAuthKeyURL() string {
	if mc == nil {
		return ""
	}
	if cfg := mc.ResolvedConfig(); cfg != nil {
		return cfg.URL
	}
	if cfg := mc.GetConfig(); cfg != nil {
		return cfg.URL
	}
	return ""
}

// OAuthServerKey is the oauth_tokens bucket key of this instance's stored
// token (oauth.GenerateServerKey over the name and OAuthKeyURL), or "" for a
// server with no URL. Every reader outside the core client must use it: a
// key built from the configured URL names no record when that URL holds a
// reference (issue #2292).
func (mc *Client) OAuthServerKey() string {
	cfg := mc.GetConfig()
	keyURL := mc.OAuthKeyURL()
	if cfg == nil || keyURL == "" {
		return ""
	}
	return oauth.GenerateServerKey(cfg.Name, keyURL)
}

// Gate returns the instance's retirement barrier (Spec 116 PR4). The upstream
// manager shares it with the transient clients of a manual OAuth flow.
func (mc *Client) Gate() *dialgate.Gate {
	if mc == nil || mc.coreClient == nil {
		return nil
	}
	return mc.coreClient.Gate()
}

// ForceReconnect triggers an immediate reconnection attempt regardless of backoff state.
func (mc *Client) ForceReconnect(reason string) {
	if mc == nil {
		return
	}

	if mc.IsUserLoggedOut() {
		mc.logger.Info("Force reconnect skipped - user explicitly logged out",
			zap.String("server", mc.GetConfig().Name),
			zap.String("reason", reason))
		return
	}

	serverName := ""
	if mc.GetConfig() != nil {
		serverName = mc.GetConfig().Name
	}

	if mc.IsConnected() {
		mc.logger.Debug("Force reconnect skipped - client already connected",
			zap.String("server", serverName),
			zap.String("reason", reason))
		return
	}

	if mc.IsConnecting() {
		mc.logger.Debug("Force reconnect skipped - client currently connecting",
			zap.String("server", serverName),
			zap.String("reason", reason))
		return
	}

	mc.logger.Info("Force reconnect requested",
		zap.String("server", serverName),
		zap.String("reason", reason),
		zap.String("state", mc.StateManager.GetState().String()))

	// Full Reset clears retryCount so a "gave up" server can be retried
	mc.StateManager.Reset()
	go mc.tryReconnect()
}

// tryReconnect attempts to reconnect the client with proper error handling
func (mc *Client) tryReconnect() {
	mc.tryReconnectFor(nil)
}

// tryReconnectFor is tryReconnect for the health loop that owns stop. That
// loop may have been waiting for mc.mu while a Disconnect held it; once the
// Disconnect closed stop, the reconnect tears nothing down and does not
// Connect, so it cannot bring back a server that was just disconnected.
func (mc *Client) tryReconnectFor(stop <-chan struct{}) {
	mc.tryReconnectWithin(context.Background(), stop)
}

// tryReconnectWithin is tryReconnectFor bounded by parent as well: the
// connectivity watcher passes the manager's shutdown context, so a reconnect
// it started is abandoned when the manager shuts down (GH #1929).
func (mc *Client) tryReconnectWithin(parent context.Context, stop <-chan struct{}) {
	if mc.IsUserLoggedOut() {
		mc.logger.Info("Skipping reconnection attempt - user explicitly logged out",
			zap.String("server", mc.GetConfig().Name))
		return
	}
	// A server waiting for a service is reconnected by the service supervisor
	// once the service is ready; tearing it down here on every tick is noise.
	if mc.connectGate != nil {
		if wait := mc.connectGate(mc.GetConfig().DependsOn); wait != nil {
			mc.logger.Debug("Skipping reconnection attempt - waiting for a service",
				zap.String("server", mc.GetConfig().Name), zap.Error(wait))
			return
		}
	}

	// CRITICAL FIX: Prevent concurrent reconnection attempts to avoid duplicate containers
	mc.reconnectMu.Lock()
	if mc.reconnectInProgress {
		mc.reconnectMu.Unlock()
		mc.logger.Debug("Reconnection already in progress, skipping duplicate attempt",
			zap.String("server", mc.GetConfig().Name))
		return
	}
	mc.reconnectInProgress = true
	mc.reconnectMu.Unlock()

	// Ensure we clear the reconnection flag when done
	defer func() {
		mc.reconnectMu.Lock()
		mc.reconnectInProgress = false
		mc.reconnectMu.Unlock()
	}()

	// Create a timeout context for the reconnection attempt - increased for OAuth flows
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	mc.logger.Info("Starting reconnection attempt",
		zap.String("server", mc.GetConfig().Name),
		zap.String("current_state", mc.StateManager.GetState().String()))

	// #1317: the health check's own in-flight check (performHealthCheck)
	// happens BEFORE this point in time, so a call can start in the gap
	// between that check and this reconnect attempt actually running. The
	// only race-free place to guard the disconnect is right here,
	// immediately before it: re-check now via guardReconnectAgainstInFlightCall,
	// which shares the SAME bounded suppression window the health check
	// itself uses, so a truly stuck call still eventually loses this
	// protection. Skipping here just leaves reconnectInProgress cleared
	// (deferred above) and StateError in place — the next health-check tick
	// (or a fresh ForceReconnect) tries again, so this is a delay, not a
	// permanently abandoned reconnect.
	if mc.guardReconnectAgainstInFlightCall() {
		return
	}

	// First, disconnect the current client to clean up any broken connections,
	// cancelling any in-flight connect/listTools, and transition to
	// disconnected for reconnect, preserving retryCount for backoff.
	if err := mc.teardownForReconnect(mc.StateManager.ResetForReconnect, stop); err != nil {
		if errors.Is(err, errReconnectStopped) {
			mc.logger.Debug("Skipping reconnection attempt - health monitoring was stopped",
				zap.String("server", mc.GetConfig().Name))
			return
		}
		mc.logger.Warn("Failed to disconnect during reconnection attempt",
			zap.String("server", mc.GetConfig().Name),
			zap.Error(err))
	}
	if hook := mc.reconnectAfterTeardown.Load(); hook != nil {
		(*hook)()
	}

	// Attempt to reconnect using the existing Connect method
	// The Connect method already handles state transitions and error management
	if err := mc.connectUnlessStopped(ctx, stop); err != nil {
		if monitoringStopped(stop) {
			mc.logger.Debug("Reconnection abandoned - health monitoring was stopped",
				zap.String("server", mc.GetConfig().Name))
			return
		}
		info := mc.StateManager.GetConnectionInfo()

		// Use different log levels based on error type and retry count
		if mc.isOAuthError(err) {
			mc.logger.Warn("OAuth reconnection attempt failed, extended backoff will apply",
				zap.String("server", mc.GetConfig().Name),
				zap.String("error_type", "oauth_authentication"),
				zap.Error(err),
				zap.Int("oauth_retry_count", info.OAuthRetryCount))
		} else if mc.isNormalReconnectionError(err) && info.RetryCount <= 5 {
			mc.logger.Warn("Reconnection attempt failed, will retry with exponential backoff",
				zap.String("server", mc.GetConfig().Name),
				zap.String("error_type", "normal_reconnection"),
				zap.Error(err),
				zap.Int("retry_count", info.RetryCount))
		} else {
			mc.logger.Error("Reconnection attempt failed",
				zap.String("server", mc.GetConfig().Name),
				zap.Error(err),
				zap.Int("retry_count", info.RetryCount))
		}
		// Connect method already sets the error state, so we don't need to do it here
		return
	}

	mc.logger.Info("Reconnection attempt successful",
		zap.String("server", mc.GetConfig().Name),
		zap.String("new_state", mc.StateManager.GetState().String()))
}

// TryReconnectSync attempts a synchronous reconnection within the given context.
// Unlike ForceReconnect which spawns a goroutine, this blocks until the reconnect
// attempt completes or the context is cancelled. It uses the existing reconnectInProgress
// flag to prevent concurrent reconnection storms.
//
// Shares the #1317 in-flight-call guard with tryReconnect (see
// guardReconnectAgainstInFlightCall): IsConnected()==false above proves this
// client isn't Ready right now, but NOT that every call on it is doomed —
// an unrelated concurrent failure can flip state to Error while a genuinely
// healthy CallTool is still in flight on the same connection (review round
// 3 caught this: an earlier version of this comment assumed otherwise).
//
// Returns nil if reconnection succeeds, error otherwise.
func (mc *Client) TryReconnectSync(ctx context.Context) error {
	_, err := mc.TryReconnectSyncEpoch(ctx)
	return err
}

// TryReconnectSyncEpoch is TryReconnectSync returning the connection epoch
// captured under epochMu when the connect completed (0 on failure). A caller
// that dispatches after the wake pins the dispatch to this epoch: sampling
// ConnectionEpoch() afterwards could name a generation opened by a concurrent
// Disconnect/Connect that the caller never observed.
func (mc *Client) TryReconnectSyncEpoch(ctx context.Context) (int64, error) {
	var epoch int64
	err := mc.tryReconnectSync(ctx, &epoch)
	return epoch, err
}

// captureConnectionEpoch records the live connection token under epochMu, the
// same lock Connect/Disconnect use for epoch transitions.
func (mc *Client) captureConnectionEpoch(out *int64) {
	if out == nil {
		return
	}
	mc.epochMu.Lock()
	*out = mc.connectionEpoch.Load()
	mc.epochMu.Unlock()
}

// ObservedConnectionEpoch returns the live connection token read under
// epochMu, so a caller that pins a dispatch names a generation that cannot be
// mid-transition while it is observed.
func (mc *Client) ObservedConnectionEpoch() int64 {
	var epoch int64
	mc.captureConnectionEpoch(&epoch)
	return epoch
}

func (mc *Client) tryReconnectSync(ctx context.Context, epochOut *int64) error {
	if mc == nil {
		return fmt.Errorf("client is nil")
	}

	// Check context before starting
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context already cancelled: %w", err)
	}

	// Skip if user explicitly logged out
	if mc.IsUserLoggedOut() {
		return fmt.Errorf("reconnect skipped: user explicitly logged out")
	}

	// Skip if already connected
	if mc.IsConnected() {
		mc.captureConnectionEpoch(epochOut)
		return nil
	}

	// A connect another caller started (a concurrent wake, the health loop,
	// the supervisor) is JOINED, never refused: the caller waits for the one
	// attempt to settle and shares its result. A second call during a wake
	// must get the wake's outcome instead of "currently connecting"
	// (Spec 144 A4/FR-021). Only a live Connecting state is joined: an
	// attempt the state machine already superseded (e.g. Error set while it
	// dials) is still torn down below, as the reconnect helpers own it.
	if mc.IsConnecting() {
		return mc.waitForConnectSettled(ctx, epochOut)
	}

	// Acquire reconnect lock to prevent storms
	mc.reconnectMu.Lock()
	if mc.reconnectInProgress {
		mc.reconnectMu.Unlock()
		// Another reconnect is in progress — wait for it to finish by polling
		// with the context deadline rather than starting a duplicate attempt
		if err := mc.waitForReconnectCompletion(ctx); err != nil {
			return err
		}
		mc.captureConnectionEpoch(epochOut)
		return nil
	}
	mc.reconnectInProgress = true
	mc.reconnectMu.Unlock()

	// Clear reconnect flag when done
	defer func() {
		mc.reconnectMu.Lock()
		mc.reconnectInProgress = false
		mc.reconnectMu.Unlock()
	}()

	serverName := ""
	if mc.GetConfig() != nil {
		serverName = mc.GetConfig().Name
	}

	mc.logger.Info("TryReconnectSync: starting synchronous reconnect",
		zap.String("server", serverName))

	// #1317 round 3: IsConnected()==false above only proves this client
	// isn't Ready right now -- not that every call on it is doomed. A
	// concurrent, unrelated failure (e.g. a ListTools timeout) can flip
	// state to Error while a genuinely healthy CallTool is still in flight
	// on the same connection; reconnect-on-use (manager.go) then reaches
	// this unconditional Disconnect() next. Same guard as tryReconnect().
	if mc.guardReconnectAgainstInFlightCall() {
		return fmt.Errorf("reconnect deferred: a tool call is still in flight")
	}

	// Disconnect stale state first and reset state to disconnected (one
	// mc.mu section, see teardownForReconnect).
	if err := mc.teardownForReconnect(mc.StateManager.Reset, nil); err != nil {
		mc.logger.Warn("TryReconnectSync: disconnect during reconnect returned error",
			zap.String("server", serverName),
			zap.Error(err))
	}
	if hook := mc.reconnectAfterTeardown.Load(); hook != nil {
		(*hook)()
	}

	// Attempt synchronous connect with the provided context
	if err := mc.Connect(ctx); err != nil {
		mc.logger.Warn("TryReconnectSync: reconnect failed",
			zap.String("server", serverName),
			zap.Error(err))
		return fmt.Errorf("reconnect failed: %w", err)
	}

	mc.logger.Info("TryReconnectSync: reconnect succeeded",
		zap.String("server", serverName),
		zap.String("new_state", mc.StateManager.GetState().String()))

	mc.captureConnectionEpoch(epochOut)
	return nil
}

// AwaitConnect joins an in-flight connect attempt on this client: it waits
// until the attempt settles (or ctx ends) and reports whether it connected.
// It is a no-op when nothing is connecting. Concurrent callers of a wake share
// the one attempt instead of being refused (Spec 144 A4/FR-021).
func (mc *Client) AwaitConnect(ctx context.Context) error {
	if mc == nil || mc.IsConnected() || !mc.IsConnecting() {
		return nil
	}
	return mc.waitForConnectSettled(ctx, nil)
}

// waitForConnectSettled joins an in-flight connect attempt on this client:
// it waits until the attempt settles (or ctx ends) and reports the settled
// result, capturing the connection epoch when it connected. Concurrent
// callers of a wake share the one attempt this way instead of the later ones
// being refused while the first is inside the handshake (Spec 144 A4/FR-021).
func (mc *Client) waitForConnectSettled(ctx context.Context, epochOut *int64) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		if !mc.IsConnecting() && !mc.ConnectInProgress() {
			if mc.IsConnected() {
				mc.captureConnectionEpoch(epochOut)
				return nil
			}
			if last := mc.GetLastError(); last != nil {
				return fmt.Errorf("the concurrent connection attempt did not connect: %w", last)
			}
			return fmt.Errorf("the concurrent connection attempt finished without a connection (state: %s)", mc.StateManager.GetState().String())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for the in-progress connection: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// waitForReconnectCompletion polls until an in-progress reconnect completes or the context expires.
func (mc *Client) waitForReconnectCompletion(ctx context.Context) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for in-progress reconnect: %w", ctx.Err())
		case <-ticker.C:
			mc.reconnectMu.Lock()
			inProgress := mc.reconnectInProgress
			mc.reconnectMu.Unlock()

			if !inProgress {
				// Reconnect finished — check if it succeeded
				if mc.IsConnected() {
					return nil
				}
				return fmt.Errorf("concurrent reconnect completed but connection not established")
			}
		}
	}
}

// isDeadTransportError reports whether err proves the transport itself is
// closed, as opposed to one request failing on a live connection. The stdio
// case is RC4-STDIO-001: when the upstream's child process dies, mcp-go's
// stdio reader hits EOF and closes the transport, and every later request
// returns transport.ErrTransportClosed ("transport closed") — which matched
// none of isConnectionError's markers, so the health loop ignored it as a
// "high activity timeout" and the server stayed Ready with every call failing.
//
// The classifier is shared by every protocol, so it only accepts evidence that
// the LOCAL end of the transport is closed:
//   - io.EOF / io.ErrUnexpectedEOF are deliberately NOT matched. net/http wraps
//     them for a single truncated or reset response on a live HTTP/SSE
//     upstream (LB idle timeout, keep-alive race), which must stay subject to
//     the normal flap tolerance. A stdio child's death never surfaces as them:
//     mcp-go's stdio reader turns its EOF into ErrTransportClosed.
//   - The text fallbacks (for chains flattened before they reach us) only
//     count after mcp-go's "transport error: " prefix, i.e. text produced by
//     transport.Error — never a live server's JSON-RPC error message, which
//     mcp-go returns unwrapped and which may echo errno text such as
//     "file already closed".
func isDeadTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, mcptransport.ErrTransportClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, os.ErrClosed) {
		return true
	}
	// Text fallback, for chains that were flattened into a string: only the
	// payload of mcp-go's own transport wrapper counts — either the typed
	// *transport.Error, or a message that STARTS with its prefix. A server's
	// JSON-RPC error is surfaced unwrapped (errors.New(message)), so text it
	// supplies can only match if it is the entire message, not by containing
	// the phrase somewhere.
	var transportMsg string
	var tErr *mcptransport.Error
	if errors.As(err, &tErr) && tErr.Err != nil {
		transportMsg = tErr.Err.Error()
	} else {
		const transportPrefix = "transport error: "
		msg := err.Error()
		if !strings.HasPrefix(msg, transportPrefix) {
			return false
		}
		transportMsg = strings.TrimPrefix(msg, transportPrefix)
	}
	for _, marker := range []string{
		mcptransport.ErrTransportClosed.Error(), // "transport closed"
		os.ErrClosed.Error(),                    // "file already closed"
		io.ErrClosedPipe.Error(),                // "io: read/write on closed pipe"
	} {
		if strings.Contains(transportMsg, marker) {
			return true
		}
	}
	return false
}

// isConnectionError checks if an error indicates a connection problem
func (mc *Client) isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if isDeadTransportError(err) {
		return true
	}
	// A socket-level failure is a connection error whatever the OS calls it
	// (review r6 on GH #1929: Windows words unreachable networks and timeouts
	// in ways no phrase list keeps up with).
	if _, ok := socketOpError(err); ok {
		return true
	}

	errStr := err.Error()
	connectionErrors := []string{
		"connection refused",
		"no such host",
		"connection reset",
		"broken pipe",
		"network is unreachable",
		"timeout",
		"deadline exceeded",
		"context canceled",
		// SSE and HTTP transport specific errors
		"terminated",
		"fetch failed",
		"TypeError",
		"ECONNREFUSED",
		"SSE stream disconnected",
		"stream disconnected",
		"Failed to reconnect SSE stream",
		"Maximum reconnection attempts",
		"connect ECONNREFUSED",
		// Windows socket wordings (GH #1929 CI): a refused dial, and a
		// connection the peer or the local stack dropped.
		"actively refused",
		"forcibly closed by the remote host",
		"aborted by the software in your host machine",
	}

	for _, connErr := range connectionErrors {
		if containsString(errStr, connErr) {
			return true
		}
	}

	return false
}

// isOAuthAuthorizationRequired checks if OAuth authorization is needed (not an error)
func (mc *Client) isOAuthAuthorizationRequired(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	authRequiredErrors := []string{
		"OAuth authorization during MCP init failed",
		"OAuth authorization not implemented",
		"OAuth authorization required",
		"authorization required",
	}

	for _, authErr := range authRequiredErrors {
		if containsString(errStr, authErr) {
			return true
		}
	}

	return false
}

// isTokenRefreshScenario checks if we're in a token refresh scenario vs full re-auth.
// Returns true if we have a refresh token available but need new access token.
func (mc *Client) isTokenRefreshScenario(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	// Token refresh scenarios typically involve expired access tokens
	// but still having a valid refresh token
	tokenRefreshIndicators := []string{
		"token expired",
		"access_token expired",
		"token refresh",
		"refresh_token",
		"automatic refresh",
	}

	for _, indicator := range tokenRefreshIndicators {
		if containsString(errStr, indicator) {
			mc.logger.Debug("🔄 Detected token refresh scenario",
				zap.String("server", mc.GetConfig().Name),
				zap.String("indicator", indicator))
			return true
		}
	}

	return false
}

// isOAuthError checks if the error is OAuth-related (actual authentication failure)
func (mc *Client) isOAuthError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	oauthErrors := []string{
		"invalid_token",
		"invalid_grant",
		"access_denied",
		"unauthorized",
		"401", // HTTP 401 Unauthorized
		"Missing or invalid access token",
		"OAuth authentication failed",
		"oauth timeout",
		"oauth error",
	}

	for _, oauthErr := range oauthErrors {
		if containsString(errStr, oauthErr) {
			return true
		}
	}

	return false
}

// isNormalReconnectionError checks if error is part of normal reconnection flow
func (mc *Client) isNormalReconnectionError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	normalReconnectionErrors := []string{
		"SSE stream disconnected",
		"stream disconnected",
		"terminated",
		"fetch failed",
		"Failed to reconnect SSE stream",
		"Maximum reconnection attempts",
		"TypeError: terminated",
		"OAuth authorization required",
		"authentication strategies failed",
	}

	for _, reconnErr := range normalReconnectionErrors {
		if containsString(errStr, reconnErr) {
			return true
		}
	}

	return false
}

// isDeprecatedEndpointError checks if error indicates a deprecated/removed endpoint (HTTP 410 Gone)
// This helps detect when an MCP server has migrated to a new endpoint URL
func (mc *Client) isDeprecatedEndpointError(err error) bool {
	// GH #1929: one classifier for both layers; a socket failure naming an
	// address that contains "410" is not a 410 Gone.
	return transport.LooksLikeDeprecatedEndpoint(err)
}

// GetCachedToolCount returns the cached tool count or fetches fresh count if cache is expired
// Uses a 2-minute cache TTL to reduce frequent ListTools calls
func (mc *Client) GetCachedToolCount(ctx context.Context) (int, error) {
	const cacheTimeout = 2 * time.Minute

	mc.toolCountMu.RLock()
	cachedCount := mc.toolCount
	cachedTime := mc.toolCountTime
	mc.toolCountMu.RUnlock()

	// Check if cache is valid and not expired
	if !cachedTime.IsZero() && time.Since(cachedTime) < cacheTimeout {
		// Cache hit - return cached count without logging to reduce noise
		return cachedCount, nil
	}

	// Cache miss or expired - need to fetch fresh count
	if !mc.IsConnected() {
		mc.logger.Debug("🔍 Tool count fetch skipped - client not connected",
			zap.String("server", mc.GetConfig().Name),
			zap.String("state", mc.StateManager.GetState().String()))
		return 0, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}

	listCtx, release, ok := mc.acquireListToolsContext(ctx, 30*time.Second)
	if !ok {
		mc.logger.Debug("🔍 Tool count fetch skipped - ListTools already in progress",
			zap.String("server", mc.GetConfig().Name))
		// Return cached count even if expired rather than causing another concurrent call
		return cachedCount, nil
	}
	defer release()

	mc.logger.Debug("🔍 Tool count cache miss - fetching fresh count",
		zap.String("server", mc.GetConfig().Name),
		zap.Bool("cache_expired", !cachedTime.IsZero()),
		zap.Duration("cache_age", time.Since(cachedTime)))

	// Fetch fresh tool count with timeout. Publish the result so any concurrent
	// ListTools waiter coalesced behind us receives the real tools list.
	countEpoch := mc.connectionEpoch.Load()
	tools, err := mc.listToolsUpstream(listCtx)
	mc.publishListToolsResult(tools, err)
	if err != nil {
		mc.logger.Debug("Tool count fetch failed, returning cached value",
			zap.String("server", mc.GetConfig().Name),
			zap.Error(err),
			zap.Int("cached_count", cachedCount))

		// Check if it's a connection error and update state (guarded: only
		// the connection that produced the failure may be marked, once).
		if mc.isConnectionError(err) {
			mc.setErrorIfCurrentConnection(err, countEpoch)
		}

		// Return cached count if available, even if stale
		if !cachedTime.IsZero() {
			return cachedCount, nil
		}
		return 0, fmt.Errorf("tool count fetch failed: %w", err)
	}

	freshCount := len(tools)

	// Update cache with the latest count
	mc.setToolCountCache(freshCount)

	mc.logger.Debug("🔍 Tool count cache updated",
		zap.String("server", mc.GetConfig().Name),
		zap.Int("fresh_count", freshCount),
		zap.Int("previous_count", cachedCount))

	return freshCount, nil
}

// GetCachedToolCountNonBlocking returns the cached tool count without any blocking calls
// Returns 0 if cache is not populated yet. Safe to call from SSE/API handlers.
func (mc *Client) GetCachedToolCountNonBlocking() int {
	mc.toolCountMu.RLock()
	count := mc.toolCount
	mc.toolCountMu.RUnlock()
	return count
}

// InvalidateToolCountCache clears the tool count cache
// Should be called when tools are known to have changed
func (mc *Client) InvalidateToolCountCache() {
	mc.toolCountMu.Lock()
	mc.toolCount = 0
	mc.toolCountTime = time.Time{}
	mc.toolCountMu.Unlock()

	mc.logger.Debug("🔍 Tool count cache invalidated",
		zap.String("server", mc.GetConfig().Name))
}

// Helper function to check if string contains substring
func containsString(str, substr string) bool {
	if substr == "" {
		return true
	}
	if len(str) < len(substr) {
		return false
	}

	for i := 0; i <= len(str)-len(substr); i++ {
		if str[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// IsDockerCommand returns whether this client is running a Docker command
func (mc *Client) IsDockerCommand() bool {
	return mc.isDockerServer()
}

// GetContainerID returns the Docker container ID if this is a Docker-based server
func (mc *Client) GetContainerID() string {
	if mc.coreClient == nil {
		return ""
	}
	return mc.coreClient.GetContainerID()
}

// ForceRemoveTrackedContainerIfOwned is the manager's disconnect-timeout
// path: it removes the container tracked as containerID only after the core
// client re-establishes canonical ownership (Spec 105 FR-007 / D9, codex
// round 3) and hands back the owner label it read at that moment (codex
// round 5). See core.Client.ForceRemoveTrackedContainerIfOwned.
func (mc *Client) ForceRemoveTrackedContainerIfOwned(ctx context.Context, containerID string) (string, bool, error) {
	if mc.coreClient == nil {
		return "", false, nil
	}
	return mc.coreClient.ForceRemoveTrackedContainerIfOwned(ctx, containerID)
}

// setToolCountCache records the latest tool count and timestamp for non-blocking consumers.
func (mc *Client) setToolCountCache(count int) {
	mc.toolCountMu.Lock()
	mc.toolCount = count
	mc.toolCountTime = time.Now()
	mc.toolCountMu.Unlock()
}

// isDockerServer checks if the server is running via Docker
func (mc *Client) isDockerServer() bool {
	return containsString(mc.GetConfig().Command, "docker")
}

// InstanceID identifies one managed client instance (Spec 116 PR3). Zero is
// never assigned by NewClient.
type InstanceID uint64

// instanceIDCounter hands out instance ids to every managed client in the
// process; an id is never reused.
var instanceIDCounter atomic.Uint64

// InstanceID returns this instance's process-unique id (0 for a client that
// was not built by NewClient).
func (mc *Client) InstanceID() InstanceID { return mc.instanceID }

// MarkUnregistered records that the upstream manager removed this instance
// from its registry. Called only by upstream.Manager, under its registry
// locks; from then on Connect refuses with ErrInstanceUnregistered.
func (mc *Client) MarkUnregistered() { mc.unregistered.Store(true) }

// Unregistered reports whether the upstream manager removed this instance
// from its registry.
func (mc *Client) Unregistered() bool { return mc.unregistered.Load() }

// connectionEpochCounter hands out connection epochs to every managed client
// in the process. It is process-wide so an epoch never repeats across client
// instances that share a server name (see Client.connectionEpoch).
var connectionEpochCounter atomic.Int64

// nextConnectionEpoch returns a fresh, strictly increasing epoch.
func nextConnectionEpoch() int64 { return connectionEpochCounter.Add(1) }

// socketOpError returns the socket-level *net.OpError in err's chain. A TLS
// alert the peer sent ("remote error: tls: certificate required", "bad
// certificate") is also reported as an OpError, but it is the server rejecting
// our credentials, not a network failure (review r7 on GH #1929), so it is not
// returned and the caller falls back to its text rules.
func socketOpError(err error) (*net.OpError, bool) {
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op == "remote error" {
		return nil, false
	}
	return opErr, true
}
