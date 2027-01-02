package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"

	"github.com/mark3labs/mcp-go/client"
	"go.uber.org/zap"
)

const (
	// Default OAuth redirect URI base - port will be dynamically assigned
	DefaultRedirectURIBase = "http://" + config.LoopbackIPv4Host
	// DefaultRedirectPath aliases the canonical callback path. The constant is
	// defined in internal/config because `oauth.redirect_uri` has to be
	// validated where the operator types it, and internal/config cannot import
	// this package.
	DefaultRedirectPath = config.OAuthCallbackPath

	// oauthLoggerName is the logger name every record in this package carries.
	// Log filters and runbooks are written against it, so it is applied exactly
	// once (see namedOAuthLogger).
	oauthLoggerName         = "oauth"
	oauthCallbackLoggerName = "oauth-callback"

	// Rate limit retry constants for resource auto-detection
	resourceDetectMaxRetries     = 3                // Maximum retry attempts on 429
	resourceDetectMaxWait        = 30 * time.Second // Maximum wait time per retry
	resourceDetectDefaultBackoff = 5 * time.Second  // Default backoff when no Retry-After hint
	resourceDetectRequestTimeout = 5 * time.Second  // Timeout for preflight requests
)

// ParsePinnedRedirectURI validates an operator-pinned OAuth redirect URI (the
// per-server `oauth.redirect_uri` config field) and returns the loopback port it
// pins.
//
// The rules live in internal/config (ParseLoopbackRedirectURI) so that the REST
// config API, the MCP `upstream_servers` tool and this flow all reject exactly
// the same values. See that function for the rationale.
func ParsePinnedRedirectURI(rawURI string) (int, error) {
	_, port, _, err := config.ParseLoopbackRedirectURI(rawURI)
	return port, err
}

// ParsePinnedRedirectURIBinding is ParsePinnedRedirectURI plus the loopback host
// the callback listener must bind and the callback path it must serve. A pinned
// `http://[::1]:PORT/oauth/callback` is only honored if something actually
// listens on ::1 — binding 127.0.0.1 for it produced an authorize URL nobody
// could call back to. The path defaults to "/" (not DefaultRedirectPath) when
// the pinned URI has none - what an HTTP client actually requests for a
// path-less URL (issue #1304: some providers publish a shared OAuth
// application whose registered redirect path an operator cannot change).
func ParsePinnedRedirectURIBinding(rawURI string) (bindHost string, port int, path string, err error) {
	return config.ParseLoopbackRedirectURI(rawURI)
}

// LogSafeRedirectURI renders a stored callback URI for a log line or message
// without userinfo, query and fragment. ParseLoopbackRedirectURI refuses these
// now, but a registration an older version stored can still carry them.
func LogSafeRedirectURI(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(unreadable redirect URI)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// namedOAuthLogger returns logger tagged with this package's logger name.
//
// It is idempotent: applying it twice must not produce "oauth.oauth" and break
// every filter written against the documented name. A nil logger falls back to
// the zap global, which is what the pre-logger-threading call sites used.
func namedOAuthLogger(logger *zap.Logger) *zap.Logger {
	if logger == nil {
		return zap.L().Named(oauthLoggerName)
	}
	name := logger.Name()
	if name == oauthLoggerName || strings.HasSuffix(name, "."+oauthLoggerName) {
		return logger
	}
	return logger.Named(oauthLoggerName)
}

// CallbackServerManager manages OAuth callback servers for dynamic port allocation
type CallbackServerManager struct {
	servers map[string]*CallbackServer
	mu      sync.RWMutex

	// logger is guarded by mu. It starts as the zap global, which in this
	// binary is the NO-OP logger (zap.ReplaceGlobals is never called), so every
	// record the callback surface emits would be silently discarded — the
	// tear-down of a live listener, a dropped waiter, a failed bind on a pinned
	// port, and "did the callback ever arrive?" all vanish. SetLogger (and the
	// logger threaded through StartCallbackServerOnHost) replaces it with the
	// caller's real logger the first time a flow runs.
	logger *zap.Logger
}

// SetLogger installs a real logger on the manager. Safe to call repeatedly; a
// nil logger is ignored so a caller without one cannot blind the manager again.
func (m *CallbackServerManager) SetLogger(logger *zap.Logger) {
	if logger == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adoptLoggerLocked(logger)
}

// adoptLoggerLocked records the caller's logger as the manager logger and
// returns the logger to use for this call. m.mu must be held.
func (m *CallbackServerManager) adoptLoggerLocked(logger *zap.Logger) *zap.Logger {
	if logger != nil {
		m.logger = logger.Named(oauthCallbackLoggerName)
	}
	if m.logger == nil {
		m.logger = zap.L().Named(oauthCallbackLoggerName)
	}
	return m.logger
}

// subjectLoggerLocked returns the logger one server's callback records are
// written through (Spec 105 FR-007, subject-bound routing): the caller's own
// logger — the tee into that server's per-server log — or, for a caller that
// supplies none (the deprecated StartCallbackServer), the zap global. It is
// never the manager logger: that is whichever server's logger was installed
// last, so resolving a nil logger through it recorded loggerB.With(server=a)
// for a server started without a logger and wrote a's start and stop records
// into b's log (codex round 2). A caller's logger is still adopted as the
// manager logger for the manager's own records. m.mu must be held.
func (m *CallbackServerManager) subjectLoggerLocked(logger *zap.Logger) *zap.Logger {
	if logger == nil {
		return zap.L().Named(oauthCallbackLoggerName)
	}
	return m.adoptLoggerLocked(logger)
}

// CallbackServer represents an active OAuth callback server.
//
// Callback parameters are dispatched by the `state` parameter (issue #975):
// every flow registers the state it minted before opening the browser and gets
// its own single-use channel. A callback whose state nobody registered is
// rejected with an explicit failure page instead of being handed to whichever
// flow happened to be listening.
type CallbackServer struct {
	Port        int
	RedirectURI string
	Server      *http.Server
	ServerName  string
	// BindHost is the loopback address the listener is actually bound to
	// ("127.0.0.1" or "::1"). A pinned `http://[::1]:PORT/oauth/callback` is
	// only honored when the listener is on the same family, so the binding is
	// recorded rather than assumed.
	BindHost string
	// Path is the callback path this listener's mux actually serves. Defaults
	// to DefaultRedirectPath; a pinned `oauth.redirect_uri` can override it.
	Path   string
	logger *zap.Logger
	// served is closed when the serving goroutine has ended, and so when the
	// port is free.
	served chan struct{}

	waitersMu         sync.Mutex
	waiters           map[string]chan CallbackResult
	remoteCallbackURL string // protected by waitersMu
	// issuerChecks holds the RFC 9207 expectation each flow armed for its
	// state (Spec 135 FR-002/FR-003). Protected by waitersMu; an entry lives
	// exactly as long as the state's waiter.
	issuerChecks map[string]IssuerExpectation
	// reserved holds states a flow has claimed before its authorization URL
	// (and so its issuer check) exists. A reserved state keeps the listener
	// in use (waiterCount) but cannot take a callback: no URL carrying it
	// has left the flow yet. RegisterArmedState turns it into a waiter.
	// Protected by waitersMu.
	reserved map[string]struct{}
	// invalidated maps a state whose flow gave up (its instance was retired
	// while it waited, GH #1722) to the reason, so the callback that arrives
	// later can say why the login was invalidated. Protected by waitersMu;
	// bounded by maxInvalidatedStates, oldest dropped first.
	invalidated      map[string]string
	invalidatedOrder []string
	// stopped is closed when the manager stops this listener (and drops its
	// waiters), so a flow parked on it can end instead of waiting out its
	// deadline (GH #2193). Created lazily; protected by waitersMu.
	stopped     chan struct{}
	stoppedDone bool
}

// Stopped returns a channel closed once the manager has stopped this
// listener. Waiters registered on it can no longer receive a callback then.
func (c *CallbackServer) Stopped() <-chan struct{} {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if c.stopped == nil {
		c.stopped = make(chan struct{})
		if c.stoppedDone {
			close(c.stopped)
		}
	}
	return c.stopped
}

// markStopped closes the Stopped channel (once).
func (c *CallbackServer) markStopped() {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if c.stoppedDone {
		return
	}
	c.stoppedDone = true
	if c.stopped != nil {
		close(c.stopped)
	}
}

// maxInvalidatedStates bounds CallbackServer.invalidated.
const maxInvalidatedStates = 16

var globalCallbackManager = &CallbackServerManager{
	servers: make(map[string]*CallbackServer),
	logger:  zap.L().Named(oauthCallbackLoggerName),
}

// oauthCompletion is a recorded login completion and the credential binding
// of the instance that completed it (zero: unbound, e.g. the CLI process).
// Spec 116 PR2b review r8 (#1607): the flag is bound like the DB event, so a
// completion of an instance a commit superseded never reads as recent for a
// same-name replacement.
type oauthCompletion struct {
	at      time.Time
	binding commitview.CredentialBinding
}

// Global token store manager to persist tokens across client instances
type TokenStoreManager struct {
	stores                  map[string]client.TokenStore
	completedOAuth          map[string]oauthCompletion // Track successful OAuth completions
	mu                      sync.RWMutex
	logger                  *zap.Logger
	oauthCompletionCallback func(serverName string)                      // Callback when OAuth completes
	oauthFailureCallback    func(serverName string, err error)           // Callback when an unattended OAuth flow fails
	tokenSavedCallback      func(serverName string, expiresAt time.Time) // Callback when token is saved
	tokenSavedBoundCallback func(serverName string, expiresAt time.Time, binding commitview.CredentialBinding)
	// Spec 116 PR2b review r9: the binding-aware completion callback (it
	// wins over oauthCompletionCallback) and the resolver of the binding of
	// the instance that serves a name now. A bound completion of a binding
	// the resolver no longer reports records nothing and calls back nothing.
	oauthCompletionBoundCallback func(serverName string, binding commitview.CredentialBinding)
	completionBindingResolver    func(serverName string) (commitview.CredentialBinding, bool)
}

var globalTokenStoreManager = &TokenStoreManager{
	stores:         make(map[string]client.TokenStore),
	completedOAuth: make(map[string]oauthCompletion),
	logger:         zap.L().Named("oauth-tokens"),
}

// GetOrCreateTokenStore returns a shared token store for the given server
func (m *TokenStoreManager) GetOrCreateTokenStore(serverName string) client.TokenStore {
	m.mu.Lock()
	defer m.mu.Unlock()

	if store, exists := m.stores[serverName]; exists {
		m.logger.Info("Reusing existing token store",
			zap.String("server", serverName),
			zap.String("note", "tokens should be available if OAuth was completed"))
		return store
	}

	store := newCoordinatedMemoryTokenStore(serverName)
	m.stores[serverName] = store
	m.logger.Info("Created new token store", zap.String("server", serverName))
	return store
}

// HasTokenStore checks if a token store exists for the server in memory (for debugging)
// Note: This only checks the in-memory store, not persisted tokens in BBolt.
// Use HasPersistedToken() to check for tokens in persistent storage.
func (m *TokenStoreManager) HasTokenStore(serverName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, exists := m.stores[serverName]
	return exists
}

// HasPersistedToken checks if a token exists in persistent storage (BBolt) for the server.
// This is the preferred method to check for existing tokens as it reflects actual token availability.
//
// A zero ExpiresAt (time.Time{}) is treated as "no expiration" — some authorization servers
// (e.g. Atlassian's MCP endpoint) issue access tokens without an `expires_in` field, which
// the oauth2 library deserializes as the Go zero time. Returning isExpired=true for those
// records would make the upstream connection loop forever asking for re-auth even though a
// valid token is on disk. This mirrors HasValidToken (see below), which already treats
// IsZero() as "never expires".
//
// Spec 123 FR-031: err is non-nil only for a stored row the configured key
// cannot decrypt (TokenUndecryptableError, MCPX_OAUTH_TOKEN_UNDECRYPTABLE):
// the row exists but cannot be used, and a caller must not read that as "no
// token, log in". Any other read failure, "not found" included, is reported
// as no token with a nil error, as before.
func HasPersistedToken(serverName, serverURL string, boltStorage *storage.BoltDB) (hasToken bool, hasRefreshToken bool, isExpired bool, err error) {
	return HasPersistedTokenBound(serverName, serverURL, boltStorage, commitview.CredentialBinding{})
}

// HasPersistedTokenBound is HasPersistedToken for an upstream instance bound
// to b (Spec 116 PR2b): a record written under another binding is absent.
func HasPersistedTokenBound(serverName, serverURL string, boltStorage *storage.BoltDB, b commitview.CredentialBinding) (hasToken bool, hasRefreshToken bool, isExpired bool, err error) {
	if boltStorage == nil {
		return false, false, false, nil
	}

	serverKey := GenerateServerKey(serverName, serverURL)
	record, rerr := boltStorage.GetOAuthTokenBound(serverKey, b)
	if IsTokenUndecryptable(rerr) {
		return false, false, false, TokenUndecryptableError(serverName, rerr)
	}
	if rerr != nil || record == nil {
		return false, false, false, nil
	}

	hasToken = record.AccessToken != ""
	hasRefreshToken = record.RefreshToken != ""
	if record.ExpiresAt.IsZero() {
		isExpired = false
	} else {
		isExpired = time.Now().After(record.ExpiresAt)
	}
	return
}

// GetPersistedRefreshToken retrieves the refresh token from persistent storage if available.
// Returns empty string if no token exists or token has no refresh_token.
//
// Spec 123 FR-031: an undecryptable stored row returns "" with
// TokenUndecryptableError: do not refresh, report.
func GetPersistedRefreshToken(serverName, serverURL string, boltStorage *storage.BoltDB) (string, error) {
	if boltStorage == nil {
		return "", nil
	}

	serverKey := GenerateServerKey(serverName, serverURL)
	record, err := boltStorage.GetOAuthToken(serverKey)
	if IsTokenUndecryptable(err) {
		return "", TokenUndecryptableError(serverName, err)
	}
	if err != nil || record == nil {
		return "", nil
	}

	return record.RefreshToken, nil
}

// TokenRefreshResult contains the result of a token refresh attempt.
type TokenRefreshResult struct {
	Success     bool
	NewToken    *storage.OAuthTokenRecord
	Error       error
	Attempt     int
	MaxAttempts int
}

// RefreshTokenConfig contains configuration for token refresh operations.
type RefreshTokenConfig struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// DefaultRefreshConfig returns the default token refresh configuration.
func DefaultRefreshConfig() RefreshTokenConfig {
	return RefreshTokenConfig{
		MaxAttempts:    3,
		InitialBackoff: 1 * time.Second,
		MaxBackoff:     10 * time.Second,
	}
}

// GetTokenStoreManager returns the global token store manager for debugging
func GetTokenStoreManager() *TokenStoreManager {
	return globalTokenStoreManager
}

// SetOAuthCompletionCallback sets a callback function to be called when OAuth completes
func (m *TokenStoreManager) SetOAuthCompletionCallback(callback func(serverName string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.oauthCompletionCallback = callback
}

// SetOAuthCompletionBoundCallback sets the binding-aware completion callback
// (Spec 116 PR2b review r9). When set it is called instead of the name-only
// callback, with the binding of the instance that completed the login (zero
// for an unbound completion, e.g. the CLI process).
func (m *TokenStoreManager) SetOAuthCompletionBoundCallback(callback func(serverName string, binding commitview.CredentialBinding)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.oauthCompletionBoundCallback = callback
}

// SetCompletionBindingResolver sets the resolver of the credential binding of
// the instance that serves a name now (Spec 116 PR2b review r9). nil keeps the
// pre-PR2b behaviour: every bound completion is recorded and called back.
func (m *TokenStoreManager) SetCompletionBindingResolver(resolve func(serverName string) (commitview.CredentialBinding, bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.completionBindingResolver = resolve
}

// SetOAuthFailureCallback sets a callback invoked when an OAuth flow fails in a
// place that has no caller to return the error to — a callback that could not
// be delivered, a state mismatch, or a background token exchange that failed.
// The upstream manager wires this to the server's connection status so the
// failure is visible to the operator rather than only in the log (issue #975).
// Pass nil to clear it.
func (m *TokenStoreManager) SetOAuthFailureCallback(callback func(serverName string, err error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.oauthFailureCallback = callback
}

// RecordOAuthFailure reports an OAuth failure that nobody is waiting on.
func (m *TokenStoreManager) RecordOAuthFailure(serverName string, err error) {
	if err == nil {
		return
	}
	// Spec 116 PR2b: a result discarded because the server was removed,
	// replaced or reconfigured belongs to no current server.
	if errors.Is(err, ErrCredentialBindingStale) {
		m.logger.Debug("OAuth failure of a superseded server instance not recorded",
			zap.String("server", serverName), zap.Error(err))
		return
	}

	m.mu.RLock()
	callback := m.oauthFailureCallback
	m.mu.RUnlock()

	m.logger.Warn("OAuth failure recorded",
		zap.String("server", serverName),
		zap.Error(err))

	if callback != nil {
		callback(serverName, err)
	}
}

// SetTokenSavedCallback sets a callback function to be called when a token is saved.
// Used by RefreshManager to reschedule proactive refresh when tokens are updated.
func (m *TokenStoreManager) SetTokenSavedCallback(callback func(serverName string, expiresAt time.Time)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokenSavedCallback = callback
}

// SetTokenSavedBoundCallback sets the binding-aware token saved callback
// (Spec 116 PR2b). When set it is called instead of the plain callback, with
// the credential binding the token was saved under (zero when unbound).
func (m *TokenStoreManager) SetTokenSavedBoundCallback(callback func(serverName string, expiresAt time.Time, binding commitview.CredentialBinding)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokenSavedBoundCallback = callback
}

// NotifyTokenSaved triggers the token saved callback if set, for a token
// saved without a credential binding.
func (m *TokenStoreManager) NotifyTokenSaved(serverName string, expiresAt time.Time) {
	m.NotifyTokenSavedFor(serverName, expiresAt, commitview.CredentialBinding{})
}

// NotifyTokenSavedFor triggers the token saved callback for a token saved
// under binding. Called by PersistentTokenStore.SaveToken() and the stored-DCR
// refresh to notify the RefreshManager.
func (m *TokenStoreManager) NotifyTokenSavedFor(serverName string, expiresAt time.Time, binding commitview.CredentialBinding) {
	m.mu.RLock()
	callback := m.tokenSavedCallback
	bound := m.tokenSavedBoundCallback
	m.mu.RUnlock()

	switch {
	case bound != nil:
		bound(serverName, expiresAt, binding)
	case callback != nil:
		callback(serverName, expiresAt)
	}
}

// MarkOAuthCompleted records that OAuth was successfully completed for a server
// This method is used by CLI processes to notify server processes about OAuth completion
func (m *TokenStoreManager) MarkOAuthCompleted(serverName string) {
	m.MarkOAuthCompletedBound(serverName, commitview.CredentialBinding{})
}

// MarkOAuthCompletedBound is MarkOAuthCompleted for an upstream instance bound
// to binding: the recorded completion reads as recent only for readers with
// the same binding (or unbound readers), never for a same-name replacement.
//
// Review r9: a bound completion of an instance a commit superseded (the
// resolver reports another binding, or no instance, for the name) records
// nothing and invokes no completion callback, so it can neither retry nor
// disconnect a same-name replacement.
func (m *TokenStoreManager) MarkOAuthCompletedBound(serverName string, binding commitview.CredentialBinding) {
	m.mu.RLock()
	resolve := m.completionBindingResolver
	m.mu.RUnlock()
	if !binding.IsZero() && resolve != nil {
		if cur, ok := resolve(serverName); !ok || cur != binding {
			m.logger.Debug("OAuth completion of a superseded server instance not recorded",
				zap.String("server", serverName),
				zap.String("binding", binding.String()))
			return
		}
	}

	m.mu.Lock()
	callback := m.oauthCompletionCallback
	boundCallback := m.oauthCompletionBoundCallback
	completionTime := time.Now()
	m.completedOAuth[serverName] = oauthCompletion{at: completionTime, binding: binding}
	m.mu.Unlock()

	if boundCallback != nil {
		m.logger.Info("Triggering in-process OAuth completion callback",
			zap.String("server", serverName))
		boundCallback(serverName, binding)
		return
	}

	m.logger.Info("OAuth completion recorded",
		zap.String("server", serverName),
		zap.Time("completion_time", completionTime))

	// Trigger in-process callback if available (for same process)
	if callback != nil {
		m.logger.Info("Triggering in-process OAuth completion callback",
			zap.String("server", serverName))
		callback(serverName)
	} else {
		m.logger.Info("No in-process callback registered - OAuth completion will be handled via database events",
			zap.String("server", serverName))
	}
}

// MarkOAuthCompletedWithDB records OAuth completion in the database for cross-process notification
// This is the new preferred method that works across different processes
func (m *TokenStoreManager) MarkOAuthCompletedWithDB(serverName string, storage DatabaseOAuthNotifier) error {
	m.mu.Lock()
	completionTime := time.Now()
	m.completedOAuth[serverName] = oauthCompletion{at: completionTime}
	m.mu.Unlock()

	// Save to database for cross-process notification
	event := &CompletionEvent{
		ServerName:  serverName,
		CompletedAt: completionTime,
	}

	if err := storage.SaveOAuthCompletionEvent(event); err != nil {
		m.logger.Error("Failed to save OAuth completion event to database",
			zap.String("server", serverName),
			zap.Error(err))
		return err
	}

	m.logger.Info("OAuth completion saved to database for cross-process notification",
		zap.String("server", serverName),
		zap.Time("completion_time", completionTime))

	return nil
}

// DatabaseOAuthNotifier interface for database-based OAuth completion notifications
type DatabaseOAuthNotifier interface {
	SaveOAuthCompletionEvent(event *CompletionEvent) error
}

// BoundOAuthNotifier records a completion event bound to the credential
// binding of the instance that completed the login (Spec 116 PR2b, T055c).
type BoundOAuthNotifier interface {
	SaveOAuthCompletionEventIfBound(event *CompletionEvent, binding commitview.CredentialBinding) (bool, error)
}

// MarkOAuthCompletedWithDBBound is MarkOAuthCompletedWithDB for an upstream
// instance bound to binding: the event is written only while the server's
// row still carries the binding, and carries it, so the consumer never
// retries a replacement for a login an instance the commit superseded
// completed. A refused write is not an error, and records nothing in memory
// either: the in-memory recent-completion flag is set (bound to binding) only
// once the bound DB write landed (review r8), so a superseded instance's login
// cannot make a replacement skip its automatic OAuth deferral.
func (m *TokenStoreManager) MarkOAuthCompletedWithDBBound(serverName string, storage BoundOAuthNotifier, binding commitview.CredentialBinding) error {
	completionTime := time.Now()
	event := &CompletionEvent{ServerName: serverName, CompletedAt: completionTime}
	written, err := storage.SaveOAuthCompletionEventIfBound(event, binding)
	if err != nil {
		m.logger.Error("Failed to save OAuth completion event to database",
			zap.String("server", serverName),
			zap.Error(err))
		return err
	}
	if !written {
		m.logger.Debug("OAuth completion event skipped: binding mismatch",
			zap.String("server", serverName),
			zap.String("binding", binding.String()))
		return nil
	}
	m.mu.Lock()
	m.completedOAuth[serverName] = oauthCompletion{at: completionTime, binding: binding}
	m.mu.Unlock()
	m.logger.Info("OAuth completion saved to database for cross-process notification",
		zap.String("server", serverName),
		zap.Time("completion_time", completionTime))
	return nil
}

// OAuthCompletionEvent represents an OAuth completion event (re-exported from storage)
type CompletionEvent = storage.OAuthCompletionEvent

// HasRecentOAuthCompletion checks if OAuth was recently completed for a server
func (m *TokenStoreManager) HasRecentOAuthCompletion(serverName string) bool {
	return m.HasRecentOAuthCompletionBound(serverName, commitview.CredentialBinding{})
}

// HasRecentOAuthCompletionBound is HasRecentOAuthCompletion for an upstream
// instance bound to binding: a completion recorded for another binding (an
// old incarnation, or an OAuth epoch a commit superseded) is not recent for
// it. An unbound reader, or an unbound record (the CLI process), keeps the
// name-only semantics.
func (m *TokenStoreManager) HasRecentOAuthCompletionBound(serverName string, binding commitview.CredentialBinding) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rec, exists := m.completedOAuth[serverName]
	if !exists {
		return false
	}
	if !binding.IsZero() && !rec.binding.IsZero() && rec.binding != binding {
		return false
	}
	completionTime := rec.at

	// Consider OAuth recent if completed within last 5 minutes
	isRecent := time.Since(completionTime) < 5*time.Minute
	m.logger.Debug("Checking OAuth completion status",
		zap.String("server", serverName),
		zap.Time("completion_time", completionTime),
		zap.Bool("is_recent", isRecent))

	return isRecent
}

// HasValidToken checks if a server has a valid, non-expired OAuth token
// Returns true if token exists and hasn't expired (with grace period)
func (m *TokenStoreManager) HasValidToken(ctx context.Context, serverName string, storage *storage.BoltDB) bool {
	m.mu.RLock()
	store, exists := m.stores[serverName]
	m.mu.RUnlock()

	if !exists {
		m.logger.Debug("No token store found for server",
			zap.String("server", serverName))
		return false
	}

	// Try to get token from persistent store if available
	if persistentStore, ok := store.(*PersistentTokenStore); ok && storage != nil {
		token, err := persistentStore.GetToken(ctx)
		if err != nil {
			// No token or error retrieving it
			m.logger.Debug("Failed to retrieve token from persistent store",
				zap.String("server", serverName),
				zap.Error(err))
			return false
		}

		// Check if token is expired (considering grace period)
		now := time.Now()
		if token.ExpiresAt.IsZero() {
			// No expiration time means token is always valid (unusual but possible)
			m.logger.Debug("Token has no expiration, treating as valid",
				zap.String("server", serverName))
			return true
		}

		isExpired := now.After(token.ExpiresAt)
		m.logger.Debug("Token expiration check",
			zap.String("server", serverName),
			zap.Bool("is_expired", isExpired),
			zap.Time("expires_at", token.ExpiresAt),
			zap.Duration("time_until_expiry", token.ExpiresAt.Sub(now)))

		return !isExpired
	}

	// For in-memory stores, just check if store exists
	// (no expiration checking for non-persistent stores)
	m.logger.Debug("Using in-memory token store, assuming valid",
		zap.String("server", serverName))
	return true
}

// CreateOAuthConfigWithExtraParams creates an OAuth configuration and returns auto-detected extra parameters.
// This function implements RFC 8707 resource auto-detection for zero-config OAuth.
//
// The function returns:
//   - *client.OAuthConfig: The OAuth configuration for mcp-go client
//   - map[string]string: Extra parameters (including auto-detected resource) to inject into authorization URL
//
// Resource auto-detection logic (in priority order):
//  1. Manual extra_params.resource from config (highest priority - preserves backward compatibility)
//  2. Auto-detected resource from RFC 9728 Protected Resource Metadata
//  3. Fallback to server URL if metadata is unavailable or lacks resource field
func CreateOAuthConfigWithExtraParams(ctx context.Context, serverConfig *config.ServerConfig, storage *storage.BoltDB) (*client.OAuthConfig, map[string]string) {
	cfg, extraParams, _ := CreateOAuthConfigWithExtraParamsAndLogger(ctx, serverConfig, storage, nil)
	return cfg, extraParams
}

// CreateOAuthConfigWithExtraParamsAndLogger is CreateOAuthConfigWithExtraParams
// with the caller's logger and the reason it failed.
//
// Both additions exist because this package used to log through zap.L(), and
// zap.ReplaceGlobals is never called in this binary — so zap.L() is the NO-OP
// logger and every diagnostic here was silently discarded, including the one
// that names a malformed `oauth.redirect_uri`. Callers now pass a real logger
// and surface the returned error instead of reporting the generic "server may
// not support OAuth".
func CreateOAuthConfigWithExtraParamsAndLogger(ctx context.Context, serverConfig *config.ServerConfig, storage *storage.BoltDB, logger *zap.Logger) (*client.OAuthConfig, map[string]string, error) {
	return CreateOAuthConfigWithEnv(Env{Ctx: ctx}, serverConfig, storage, logger)
}

// CreateOAuthConfigWithEnv is CreateOAuthConfigWithExtraParamsAndLogger in an
// upstream instance's environment (Spec 116 PR4, FR-024, FR-024a): the
// resource auto-detection, the scope and metadata preflights, the discovery
// cache fetches and the OAuth HTTP client mcp-go uses for registration, code
// exchange and refresh all run on env.Transport, so a retired instance sends
// nothing through any of them.
func CreateOAuthConfigWithEnv(env Env, serverConfig *config.ServerConfig, storage *storage.BoltDB, logger *zap.Logger) (*client.OAuthConfig, map[string]string, error) {
	logger = namedOAuthLogger(logger)

	// Initialize extraParams map
	extraParams := make(map[string]string)

	// Priority 1: Check for manual extra_params.resource from config
	if serverConfig.OAuth != nil && len(serverConfig.OAuth.ExtraParams) > 0 {
		for key, value := range serverConfig.OAuth.ExtraParams {
			extraParams[key] = value
		}
		if resource, hasResource := extraParams["resource"]; hasResource {
			logger.Info("Using manual resource parameter from config",
				zap.String("server", serverConfig.Name),
				zap.String("resource", logSafeURL(resource)))
		}
	}

	// Priority 2 & 3: Auto-detect resource if not manually specified
	if _, hasResource := extraParams["resource"]; !hasResource {
		// The well-known metadata first: autoDetectResource sends an
		// unauthenticated POST, which some servers count as a failed login.
		if metadata := wellKnownPRM(env, serverConfig.URL, overridesFromConfig(serverConfig), resourceDetectRequestTimeout, logger); metadata != nil {
			extraParams["resource"] = metadata.Resource
			logger.Info("Auto-detected resource parameter from well-known Protected Resource Metadata (RFC 9728)",
				zap.String("server", serverConfig.Name),
				zap.String("resource", logSafeURL(metadata.Resource)))
		} else if detectedResource := autoDetectResource(env, serverConfig, logger); detectedResource != "" {
			extraParams["resource"] = detectedResource
		}
	}

	// Create the base OAuth config, passing extraParams for transport wrapper injection
	oauthConfig, err := createOAuthConfigInternal(env, serverConfig, storage, extraParams, logger)

	return oauthConfig, extraParams, err
}

// parseRateLimitWait extracts wait duration from a 429 response.
// Checks (in order):
// 1. Retry-After header (seconds or HTTP-date per RFC 7231)
// 2. JSON body with reset_at field (Unix timestamp)
// Returns 0 if no hints found (caller should use backoff).
func parseRateLimitWait(resp *http.Response, body []byte) time.Duration {
	// Try Retry-After header first (RFC 7231)
	if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
		// Try parsing as seconds
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		// Try parsing as HTTP-date
		if t, err := http.ParseTime(retryAfter); err == nil {
			wait := time.Until(t)
			if wait > 0 {
				return wait
			}
		}
	}

	// Try JSON body with reset_at (common pattern in rate limit responses)
	// Supports both top-level and nested in "detail" object
	var rateLimit struct {
		ResetAt int64 `json:"reset_at"`
		Detail  struct {
			ResetAt int64 `json:"reset_at"`
		} `json:"detail"`
	}
	if json.Unmarshal(body, &rateLimit) == nil {
		resetAt := rateLimit.ResetAt
		if resetAt == 0 {
			resetAt = rateLimit.Detail.ResetAt
		}
		if resetAt > 0 {
			wait := time.Until(time.Unix(resetAt, 0))
			if wait > 0 {
				return wait
			}
		}
	}

	return 0 // No hints, caller should use backoff
}

// parseRateLimitWaitWithSource extracts wait duration and its source from a 429 response.
// Returns (duration, source) where source is one of:
// - "retry-after-header" (Retry-After header with seconds or HTTP-date)
// - "json-body-reset-at" (JSON body with reset_at field)
// - "" (no hints found, caller should use backoff)
func parseRateLimitWaitWithSource(resp *http.Response, body []byte) (time.Duration, string) {
	// Try Retry-After header first (RFC 7231)
	if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
		// Try parsing as seconds
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second, "retry-after-header"
		}
		// Try parsing as HTTP-date
		if t, err := http.ParseTime(retryAfter); err == nil {
			wait := time.Until(t)
			if wait > 0 {
				return wait, "retry-after-header"
			}
		}
	}

	// Try JSON body with reset_at (common pattern in rate limit responses)
	// Supports both top-level and nested in "detail" object
	var rateLimit struct {
		ResetAt int64 `json:"reset_at"`
		Detail  struct {
			ResetAt int64 `json:"reset_at"`
		} `json:"detail"`
	}
	if json.Unmarshal(body, &rateLimit) == nil {
		resetAt := rateLimit.ResetAt
		if resetAt == 0 {
			resetAt = rateLimit.Detail.ResetAt
		}
		if resetAt > 0 {
			wait := time.Until(time.Unix(resetAt, 0))
			if wait > 0 {
				return wait, "json-body-reset-at"
			}
		}
	}

	return 0, "" // No hints, caller should use backoff
}

// autoDetectResource attempts to discover the RFC 8707 resource parameter.
// Returns the detected resource URL, or server URL as fallback, or empty string if
// the server clearly doesn't require OAuth.
//
// This function handles rate limiting (429) by retrying with appropriate backoff,
// respecting Retry-After headers and JSON body reset_at fields.
// The context allows cancellation during rate limit waits (e.g., during shutdown).
func autoDetectResource(env Env, serverConfig *config.ServerConfig, logger *zap.Logger) string {
	ctx := env.ctx()
	httpClient := env.client(resourceDetectRequestTimeout)

	for attempt := 0; attempt <= resourceDetectMaxRetries; attempt++ {
		// Check context before making request
		if ctx.Err() != nil {
			logger.Debug("Context cancelled before resource detection request",
				zap.String("server", serverConfig.Name),
				zap.Int("attempt", attempt),
				zap.Error(ctx.Err()))
			return serverConfig.URL
		}

		// POST is the only method guaranteed by MCP spec for the main endpoint
		req, err := http.NewRequestWithContext(ctx, "POST", serverConfig.URL, strings.NewReader("{}"))
		if err != nil {
			logger.Debug("Failed to create request for resource detection",
				zap.String("server", serverConfig.Name),
				zap.Int("attempt", attempt),
				zap.Error(err))
			return serverConfig.URL
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			logger.Debug("Failed to make preflight request for resource detection",
				zap.String("server", serverConfig.Name),
				zap.Int("attempt", attempt),
				zap.Error(err))
			// Network error - fallback to server URL per spec
			return serverConfig.URL
		}

		// Read body for potential rate limit info or later use
		// Limit read size to prevent memory exhaustion from unexpectedly large responses
		const maxBodySize = 1 << 20 // 1MB
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
		resp.Body.Close()

		switch {
		case resp.StatusCode == http.StatusUnauthorized:
			// 401 - Normal path: extract resource from metadata
			return handleUnauthorizedResponse(env, resp, body, serverConfig, logger)

		case resp.StatusCode == http.StatusTooManyRequests:
			// 429 - Rate limited: retry with appropriate wait time
			if attempt < resourceDetectMaxRetries {
				waitTime, waitSource := parseRateLimitWaitWithSource(resp, body)
				if waitTime == 0 {
					// No hint from server, use exponential backoff
					waitTime = resourceDetectDefaultBackoff * time.Duration(1<<uint(attempt))
					waitSource = "exponential-backoff"
				}
				// Cap wait time to avoid blocking too long
				if waitTime > resourceDetectMaxWait {
					waitTime = resourceDetectMaxWait
				}

				logger.Info("Rate limited during resource auto-detection, waiting before retry",
					zap.String("server", serverConfig.Name),
					zap.Int("attempt", attempt+1),
					zap.Int("max_attempts", resourceDetectMaxRetries+1),
					zap.Duration("wait_time", waitTime),
					zap.String("wait_source", waitSource))

				// Context-aware wait: allows cancellation during shutdown
				select {
				case <-time.After(waitTime):
					continue
				case <-ctx.Done():
					logger.Debug("Rate-limit wait cancelled",
						zap.String("server", serverConfig.Name),
						zap.Int("attempt", attempt+1),
						zap.Duration("remaining_wait", waitTime),
						zap.Error(ctx.Err()))
					return serverConfig.URL
				}
			}

			// Exhausted retries - fallback to server URL
			logger.Warn("Rate limited during resource auto-detection, exhausted retries, using server URL as fallback",
				zap.String("server", serverConfig.Name),
				zap.Int("attempts", resourceDetectMaxRetries+1),
				zap.String("fallback_resource", logSafeURL(serverConfig.URL)))
			return serverConfig.URL

		case resp.StatusCode >= 400:
			// Other 4xx/5xx errors - can't determine auth requirements, fallback to server URL
			logger.Debug("Server returned error during resource auto-detection, using server URL as fallback",
				zap.String("server", serverConfig.Name),
				zap.Int("status_code", resp.StatusCode),
				zap.String("fallback_resource", logSafeURL(serverConfig.URL)))
			return serverConfig.URL

		default:
			// 2xx/3xx - Server doesn't require authentication at this endpoint
			logger.Debug("Server did not return 401, skipping resource auto-detection",
				zap.String("server", serverConfig.Name),
				zap.Int("status_code", resp.StatusCode))
			return ""
		}
	}

	// Should not reach here, but fallback just in case
	return serverConfig.URL
}

// handleUnauthorizedResponse processes a 401 response to extract the resource parameter.
func handleUnauthorizedResponse(env Env, resp *http.Response, body []byte, serverConfig *config.ServerConfig, logger *zap.Logger) string {
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	metadataURL := ExtractResourceMetadataURL(wwwAuth)

	if metadataURL != "" {
		// A 401 that advertises a different resource_metadata URL than the one the
		// cached discovery results came from makes them stale (Spec 113 FR-026).
		if globalDiscoveryCache.noteResourceMetadataURL(serverConfig.URL, metadataURL) {
			logger.Info("Server advertised a different resource_metadata URL; discarded cached OAuth discovery",
				zap.String("server", serverConfig.Name),
				zap.String("metadata_url", logSafeURL(metadataURL)))
		}
		// Try to fetch Protected Resource Metadata (cached)
		metadata, err := cachedPRM(env, serverConfig.URL, overridesFromConfig(serverConfig), metadataURL, resourceDetectRequestTimeout)
		if err != nil {
			logger.Debug("Failed to fetch Protected Resource Metadata",
				zap.String("server", serverConfig.Name),
				zap.String("metadata_url", logSafeURL(metadataURL)),
				logSafeErrorField(err))
			// Fallback to server URL
			return serverConfig.URL
		}

		// Use resource from metadata if available
		if metadata.Resource != "" {
			logger.Info("Auto-detected resource parameter from Protected Resource Metadata (RFC 9728)",
				zap.String("server", serverConfig.Name),
				zap.String("resource", logSafeURL(metadata.Resource)))
			return metadata.Resource
		}

		// Metadata exists but lacks resource field - fallback to server URL
		logger.Info("Protected Resource Metadata lacks resource field, using server URL as fallback",
			zap.String("server", serverConfig.Name),
			zap.String("fallback_resource", logSafeURL(serverConfig.URL)))
		return serverConfig.URL
	}

	// No resource_metadata in WWW-Authenticate - fallback to server URL
	logger.Debug("WWW-Authenticate header lacks resource_metadata, using server URL as fallback",
		zap.String("server", serverConfig.Name),
		zap.String("fallback_resource", logSafeURL(serverConfig.URL)))
	return serverConfig.URL
}

// CreateOAuthConfig creates an OAuth configuration for dynamic client registration
// This implements proper callback server coordination required for Cloudflare OAuth
//
// Note: For zero-config OAuth with auto-detected resource parameter, use
// CreateOAuthConfigWithExtraParams() instead, which returns both config and extraParams.
func CreateOAuthConfig(serverConfig *config.ServerConfig, storage *storage.BoltDB) *client.OAuthConfig {
	cfg, _ := CreateOAuthConfigWithLogger(serverConfig, storage, nil)
	return cfg
}

// CreateOAuthConfigWithLogger is CreateOAuthConfig with the caller's logger and
// the reason it failed. See CreateOAuthConfigWithExtraParamsAndLogger.
func CreateOAuthConfigWithLogger(serverConfig *config.ServerConfig, storage *storage.BoltDB, logger *zap.Logger) (*client.OAuthConfig, error) {
	// Extract manual extra_params from config for backward compatibility
	var extraParams map[string]string
	if serverConfig.OAuth != nil && len(serverConfig.OAuth.ExtraParams) > 0 {
		extraParams = serverConfig.OAuth.ExtraParams
	}
	return createOAuthConfigInternal(defaultEnv(), serverConfig, storage, extraParams, logger)
}

// clearOAuthCredentials drops a DCR registration so the next login
// re-registers. It is bound (Spec 116 PR2b, review R6.2, R9.4): it clears
// only the registration fields of the record at revision observedRev, the one
// the hygiene check read, and only while the server's row still carries the
// instance's binding, so a config build of an instance a commit superseded
// never erases its replacement's registration.
func clearOAuthCredentials(logger *zap.Logger, storage *storage.BoltDB, env Env, serverKey, serverName string, observedRev uint64) {
	if storage == nil {
		return
	}
	if hook := oauthBeforeClearHook; hook != nil {
		hook(serverName, env.Binding, "dcr_client")
	}
	cleared, err := storage.ClearOAuthClientIfBound(serverKey, serverName, env.Binding, observedRev)
	if err != nil {
		logger.Warn("Failed to clear DCR credentials",
			zap.String("server", serverName),
			zap.Error(err))
		return
	}
	if !cleared {
		logger.Debug("oauth clear skipped: binding mismatch or record changed since it was read",
			zap.String("server", serverName),
			zap.String("binding", env.Binding.String()))
	}
}

// registrationHoldsRefreshGrant reports whether the stored DCR registration is
// a public client (no secret) whose record holds a refresh token. A
// confidential one is cleared as before: recoverStaleDCRClient stops a
// sign-in that would re-register one instead of replacing it in place.
func registrationHoldsRefreshGrant(storage *storage.BoltDB, env Env, serverKey string) bool {
	if storage == nil {
		return false
	}
	rec, err := storage.GetOAuthTokenBound(serverKey, env.Binding)
	return err == nil && rec.ClientID != "" && rec.ClientSecret == "" && rec.RefreshToken != ""
}

// createOAuthConfigInternal is the internal implementation that accepts extraParams
// for transport wrapper injection. This enables both manual and auto-detected params
// to be injected into token exchange and refresh requests.
func createOAuthConfigInternal(env Env, serverConfig *config.ServerConfig, storage *storage.BoltDB, extraParams map[string]string, logger *zap.Logger) (*client.OAuthConfig, error) {
	startTime := time.Now()
	// Applied exactly once per record: namedOAuthLogger is idempotent, so the
	// wrappers above may have named it already without producing "oauth.oauth".
	logger = namedOAuthLogger(logger)

	// Hand the real logger to the callback-server manager, whose own default is
	// the no-op zap global. Without this the entire callback surface — the bind
	// attempt on a pinned port, a tear-down, a dropped waiter, the arrival of
	// the callback itself — is invisible in main.log and the per-server log.
	globalCallbackManager.SetLogger(logger)

	logger.Debug("🚀 Starting OAuth config creation",
		zap.String("server", serverConfig.Name),
		zap.String("url", logSafeURL(serverConfig.URL)))

	// Defer logging of total duration
	defer func() {
		logger.Debug("⏱️ OAuth config creation completed",
			zap.String("server", serverConfig.Name),
			zap.Duration("total_duration", time.Since(startTime)))
	}()

	logger.Debug("Creating OAuth config for dynamic registration",
		zap.String("server", serverConfig.Name))

	// Scope discovery waterfall (FR-003):
	// 1. Config-specified scopes (highest priority - manual override)
	// 2. RFC 9728 Protected Resource Metadata
	// 3. RFC 8414 Authorization Server Metadata
	// 4. Empty scopes (server specifies via WWW-Authenticate)
	var scopes []string

	// Priority 1: Check config-specified scopes first (manual override)
	if serverConfig.OAuth != nil && len(serverConfig.OAuth.Scopes) > 0 {
		scopes = serverConfig.OAuth.Scopes
		logger.Info("✅ Using config-specified OAuth scopes",
			zap.String("server", serverConfig.Name),
			zap.Strings("scopes", scopes))
	}

	// Priority 2: Try RFC 9728 Protected Resource Metadata discovery
	// (cached per server URL + overrides; Spec 113 FR-026)
	ov := overridesFromConfig(serverConfig)
	scopeSource := ""
	if len(scopes) > 0 {
		scopeSource = "config"
	}
	if len(scopes) == 0 {
		baseURL, err := parseBaseURL(serverConfig.URL)
		if err == nil && baseURL != "" {
			logger.Debug("Attempting Protected Resource Metadata scope discovery (RFC 9728)",
				zap.String("server", serverConfig.Name),
				zap.String("base_url", logSafeURL(baseURL)))

			res, err := cachedDiscover(globalDiscoveryCache, makeDiscoveryKey("prm-scopes", serverConfig.URL, ov), serverConfig.URL,
				func() (prmScopeResult, error) { return preflightPRMScopes(env, serverConfig, ov, logger) })
			if err == nil && len(res.scopes) > 0 {
				scopes = append([]string(nil), res.scopes...)
				scopeSource = "prm"
			}
		}
	}

	// Priority 3: Fallback to RFC 8414 Authorization Server Metadata
	if len(scopes) == 0 {
		baseURL, err := parseBaseURL(serverConfig.URL)
		if err == nil && baseURL != "" {
			logger.Debug("Attempting Authorization Server Metadata scope discovery (RFC 8414)",
				zap.String("server", serverConfig.Name),
				zap.String("base_url", logSafeURL(baseURL)))

			discoveredScopes, err := discoverASScopesCached(env, serverConfig, ov, baseURL, logger)
			if err == nil && len(discoveredScopes) > 0 {
				scopes = append([]string(nil), discoveredScopes...)
				scopeSource = "as"
				logger.Info("✅ Auto-discovered OAuth scopes from Authorization Server Metadata (RFC 8414)",
					zap.String("server", serverConfig.Name),
					zap.Strings("scopes", scopes))
			} else if err == nil {
				logger.Warn("Authorization Server Metadata returned no scopes; some OAuth clients will wait until scopes_supported is published",
					zap.String("server", serverConfig.Name),
					zap.String("metadata_url", logSafeURL(baseURL+"/.well-known/oauth-authorization-server")))
			} else {
				logger.Warn("Authorization Server Metadata discovery failed",
					zap.String("server", serverConfig.Name),
					zap.String("metadata_url", logSafeURL(baseURL+"/.well-known/oauth-authorization-server")),
					logSafeErrorField(err))
			}
		}
	}

	// Priority 4: Final fallback to empty scopes (valid OAuth 2.1)
	if len(scopes) == 0 {
		scopes = []string{}
		logger.Warn("No OAuth scopes discovered; falling back to empty list. Some providers (e.g., Google) require `openid`/`email` to be set manually.",
			zap.String("server", serverConfig.Name),
			zap.String("hint", "Set oauth.scopes in server config or ensure PRM/AS metadata advertises scopes_supported"))
	}

	// A static client_id in the server config is an operator-supplied credential.
	// It is never obtained from — nor refreshable by — Dynamic Client Registration,
	// so the DCR "clear and re-register" recovery paths below must never wipe it.
	hasStaticClientID := serverConfig.OAuth != nil && serverConfig.OAuth.ClientID != ""
	// The effective callback base: the server's own oauth.callback_base_url,
	// none for its "loopback" opt-out, else the global default (issue #2253).
	remoteRedirectURI, err := config.OAuthRemoteCallbackURL(config.EffectiveOAuthCallbackBaseURL(env.DefaultCallbackBaseURL, serverConfig), serverConfig.Name)
	if err != nil {
		return nil, err
	}

	// An explicit `oauth.redirect_uri` pins the loopback callback port. Providers
	// such as GitHub OAuth Apps match the callback URL exactly and reject
	// wildcards, so an operator must be able to nail the port down (issue #975).
	var pinnedRedirectURI string
	var pinnedPort int
	var pinnedPath string
	bindHost := config.LoopbackIPv4Host
	if serverConfig.OAuth != nil && strings.TrimSpace(serverConfig.OAuth.RedirectURI) != "" {
		host, port, path, err := ParsePinnedRedirectURIBinding(serverConfig.OAuth.RedirectURI)
		if err != nil {
			// Fail loudly: silently falling back to a random port would leave the
			// operator believing they pinned the callback URL when they had not.
			logger.Error("❌ Invalid oauth.redirect_uri in server config - refusing to fall back to a random callback port",
				zap.String("server", serverConfig.Name),
				zap.Error(err), // names the problem, never the URI
				zap.String("expected_format", "http://127.0.0.1:<port>"+DefaultRedirectPath))
			// Returned, not just logged: the caller's "server may not support
			// OAuth" message never mentions redirect_uri, which made a typo here
			// a permanent, undiagnosable connect failure.
			return nil, fmt.Errorf("invalid oauth.redirect_uri for server %q: %w", serverConfig.Name, err)
		}
		pinnedRedirectURI = strings.TrimSpace(serverConfig.OAuth.RedirectURI)
		pinnedPort = port
		pinnedPath = path
		// Bind the family the operator pinned. Binding 127.0.0.1 for a pinned
		// `http://[::1]:PORT/...` produced an authorize URL whose callback hit a
		// closed port, and the login then hung to the callback timeout.
		bindHost = host
	}

	// Check for stored callback port from previous DCR (Spec 022: OAuth Redirect URI Port Persistence)
	//
	// The stored record is read whether or not a port is pinned. A pin only
	// short-circuits the PORT CHOICE; it must not short-circuit the Spec 022
	// credential hygiene below, because a DCR client_id is registered against
	// the redirect_uri it was created with. Skipping the read meant a stale
	// registration was reused forever under a new pin, producing a permanent
	// redirect_uri_mismatch that no retry could clear.
	var preferredPort int
	var serverKey string
	var storedClientID string
	var storedPort int
	var storedRedirectURI string
	var storedRev uint64
	if storage != nil {
		serverKey = GenerateServerKey(serverConfig.Name, serverConfig.URL)
		var storedErr error
		storedClientID, _, storedPort, storedRedirectURI, storedRev, storedErr = storage.GetOAuthClientCredentialsBound(serverKey, env.Binding)
		if storedErr != nil {
			storedClientID, storedPort, storedRedirectURI, storedRev = "", 0, "", 0
		}
	}

	switch {
	case pinnedPort > 0:
		preferredPort = pinnedPort
		logger.Info("📌 Using operator-pinned OAuth callback port from oauth.redirect_uri",
			zap.String("server", serverConfig.Name),
			zap.String("redirect_uri", pinnedRedirectURI),
			zap.String("bind_host", bindHost),
			zap.Int("preferred_port", preferredPort))
	case storedPort > 0:
		preferredPort = storedPort
		logger.Info("🔄 Found stored callback port from previous OAuth login",
			zap.String("server", serverConfig.Name),
			zap.Int("preferred_port", preferredPort))
	}

	// Spec 022 credential hygiene, independent of the pin. Only DCR-issued
	// credentials are ever cleared: a static client_id is operator-supplied,
	// cannot be re-registered, and clearing it would only destroy configuration.
	//
	// A DCR client_id is registered against the EXACT redirect_uri it was
	// created with (host spelling, port and path all included), so any change
	// that alters what will actually be sent this time — adding, removing or
	// editing a pin, including one that only changes host spelling or
	// percent-encoding — must be caught, not just a changed port or path
	// (issue #1304, cross-model review rounds 3-4).
	if storage != nil && storedClientID != "" && !hasStaticClientID {
		expectedRedirectURI := pinnedRedirectURI
		if pinnedPort == 0 {
			// Not pinned this time: mcpproxy will bind the historical default
			// path on whatever port it ends up using — storedPort when reusing
			// one (the `case storedPort > 0` branch above), which is exactly
			// what StartCallbackServerOnHost will try first.
			expectedRedirectURI = fmt.Sprintf("http://%s%s", net.JoinHostPort(config.LoopbackIPv4Host, strconv.Itoa(storedPort)), DefaultRedirectPath)
		}
		if remoteRedirectURI != "" {
			expectedRedirectURI = remoteRedirectURI
		}

		switch {
		case storedPort == 0:
			// Legacy DCR credentials exist but the port is unknown. Clear them to
			// force fresh registration with port tracking.
			logger.Warn("⚠️ Legacy DCR credentials found without stored port, clearing for re-registration",
				zap.String("server", serverConfig.Name),
				zap.String("client_id", storedClientID))
			clearOAuthCredentials(logger, storage, env, serverKey, serverConfig.Name, storedRev)
		case storedRedirectURI == "" && (pinnedPort > 0 || remoteRedirectURI != ""):
			// A legacy record (predates persisting the exact redirect_uri, or
			// was never pinned before) is about to be used under a pin. Whether
			// it still matches cannot be verified from a port number alone —
			// the previous registration might have used a different host
			// spelling or, pre-fix, could only ever have used
			// "/oauth/callback" while the new pin may specify a different path
			// — so always re-register rather than risk a silent
			// redirect_uri_mismatch. This costs at most one extra
			// registration for an operator whose unchanged pin happens to
			// match exactly; the fresh registration then persists the exact
			// URI and this branch never fires again for it.
			logger.Warn("⚠️ DCR credentials with no persisted redirect_uri are about to be used under a pin, clearing for re-registration",
				zap.String("server", serverConfig.Name),
				zap.String("client_id", storedClientID),
				zap.String("pinned_redirect_uri", pinnedRedirectURI))
			clearOAuthCredentials(logger, storage, env, serverKey, serverConfig.Name, storedRev)
		case storedRedirectURI != "" && storedRedirectURI != expectedRedirectURI && registrationHoldsRefreshGrant(storage, env, serverKey):
			// The redirect URI moved while the server stayed signed in: a
			// live change of the global oauth_callback_base_url does not sign
			// inheriting servers out (issue #2253; a change to a server's own
			// oauth block does, so it never reaches here with a grant). A
			// refresh request carries no redirect_uri and works only for the
			// client the refresh token was issued to, so keep the
			// registration, as for a callback port change below; a sign-in on
			// the new address re-registers (recoverStaleDCRClient).
			logger.Warn("⚠️ Redirect URI changed; keeping the DCR registration because the stored refresh token was issued to it",
				zap.String("server", serverConfig.Name),
				zap.String("client_id", storedClientID),
				zap.String("stored_redirect_uri", LogSafeRedirectURI(storedRedirectURI)),
				zap.String("expected_redirect_uri", expectedRedirectURI),
				zap.String("hint", "a sign-in on the new redirect URI registers a new client"))
		case storedRedirectURI != "" && storedRedirectURI != expectedRedirectURI:
			// The registration was created for a different redirect_uri than
			// the one about to be used, so the provider will reject it. This is
			// the feature's most likely upgrade path: log in unpinned (DCR
			// registers a default-path URI), then add oauth.redirect_uri
			// because the provider needed an exact port or a different
			// callback path (issue #1304) — or remove a pin, which is the same
			// problem in reverse. Re-register rather than fail forever.
			logger.Warn("⚠️ Stored DCR credentials were registered for a different redirect_uri than the one about to be used, clearing for re-registration",
				zap.String("server", serverConfig.Name),
				zap.String("client_id", storedClientID),
				zap.String("stored_redirect_uri", LogSafeRedirectURI(storedRedirectURI)),
				zap.String("expected_redirect_uri", expectedRedirectURI))
			clearOAuthCredentials(logger, storage, env, serverKey, serverConfig.Name, storedRev)
			// NOT handled here, deliberately: storedRedirectURI == "" (legacy)
			// while pinnedPort == 0 (currently unpinned). Cross-model review
			// flagged that such a record could theoretically have been pinned
			// to a non-default HOST before ("localhost"/"::1", never a
			// non-default PATH — path was hardcoded before this feature
			// existed) and now silently mismatches after the pin is removed.
			// That risk is real but pre-existing and out of this issue's scope
			// (issue #1304 is about the PATH; host pinning already existed and
			// was never hygiene-checked at all before this fix). Clearing
			// every such record unconditionally would force a one-time
			// re-login for essentially every already-deployed DCR-connected
			// server on the very first run after upgrading to this fix — on
			// the day it ships, storedRedirectURI is empty for 100% of
			// existing installations, not just ones that ever used a pin —
			// which is a far larger, more disruptive regression than the
			// narrow edge case (pin a non-default host, then remove the pin)
			// it would close. Left as a known limitation rather than traded
			// for a universal forced re-auth.
		}
	}

	// The metadata is settled before the callback server starts, so a refused
	// document leaves no listener behind (Spec 135 D0).
	//
	// Try to find a working metadata URL by validating multiple URL patterns
	// Different servers use different URL formats:
	// - Smithery: Uses separate domains (server.smithery.ai/x for MCP, auth.smithery.ai/x for OAuth)
	//   OAuth metadata at: https://auth.smithery.ai/.well-known/oauth-authorization-server/googledrive
	// - Cloudflare: Same domain for MCP and OAuth
	//   OAuth metadata at: https://logs.mcp.cloudflare.com/.well-known/oauth-authorization-server
	//
	// Without a snapshot the metadata is not available now. The config is
	// still built, because a stored access token needs none of it; the wrapper
	// resolves again when mcp-go asks for the metadata.
	snapshot, resolveErr := ResolveASMetadata(env, serverConfig, logger)
	if asMetadataRefusal(resolveErr) != nil {
		return nil, resolveErr
	}
	authServerMetadataURL := handlerMetadataURL(serverConfig, ov)
	var published *OAuthServerMetadata
	if snapshot != nil {
		authServerMetadataURL = snapshot.MetadataURL
		published = snapshot.published
		logger.Info("Using OAuth metadata URL",
			zap.String("server", serverConfig.Name),
			zap.String("issuer_source", string(snapshot.Expected.Source)),
			zap.String("metadata_url", logSafeURL(authServerMetadataURL)))
	} else {
		logger.Warn("OAuth metadata is not available; it is looked up again when a sign-in or refresh needs it",
			zap.String("server", serverConfig.Name),
			logSafeErrorField(resolveErr))
	}

	// Start callback server first to get the exact port (as documented in successful approach)
	logger.Info("🔧 Starting OAuth callback server",
		zap.String("server", serverConfig.Name),
		zap.Int("preferred_port", preferredPort),
		zap.String("approach", "MCPProxy callback server coordination for exact URI matching"))

	// Start our own callback server to get exact port for Cloudflare OAuth
	callbackServer, err := globalCallbackManager.StartCallbackServerOnHost(serverConfig.Name, CallbackBinding{
		Host:        bindHost,
		Port:        preferredPort,
		Path:        pinnedPath,
		RedirectURI: pinnedRedirectURI,
		Pinned:      pinnedPort > 0,
		Logger:      logger,
	})
	if err != nil {
		logger.Error("Failed to start OAuth callback server",
			zap.String("server", serverConfig.Name),
			zap.Error(err))
		return nil, fmt.Errorf("failed to start OAuth callback server for %q: %w", serverConfig.Name, err)
	}

	// Spec 022: Detect port conflict and clear DCR credentials if port changed
	// This forces fresh DCR with the new port
	// An unpinned private listener moving does not change an HTTPS redirect.
	if preferredPort > 0 && callbackServer.Port != preferredPort && (remoteRedirectURI == "" || pinnedPort > 0) {
		switch {
		case pinnedPort > 0:
			// The operator pinned this port; any other port produces a
			// redirect_uri the provider will reject. Abort instead of pretending.
			logger.Error("❌ Pinned OAuth callback port is unavailable - cannot honor oauth.redirect_uri",
				zap.String("server", serverConfig.Name),
				zap.String("redirect_uri", pinnedRedirectURI),
				zap.Int("pinned_port", pinnedPort),
				zap.Int("bound_port", callbackServer.Port),
				zap.String("hint", "free the pinned port, or change oauth.redirect_uri (and the provider's callback URL) to a free one"))
			if stopErr := globalCallbackManager.StopCallbackServerWithLogger(serverConfig.Name, logger); stopErr != nil {
				logger.Warn("Failed to stop callback server bound to the wrong port",
					zap.String("server", serverConfig.Name),
					zap.Error(stopErr))
			}
			return nil, fmt.Errorf("pinned OAuth callback port %d for server %q is unavailable (bound %d instead); free it or change oauth.redirect_uri and the provider's callback URL",
				pinnedPort, serverConfig.Name, callbackServer.Port)
		case hasStaticClientID:
			// Static credentials are not re-registerable, so clearing them would
			// only destroy the operator's configuration for no benefit.
			logger.Warn("⚠️ Callback port changed for a statically configured OAuth client; keeping credentials",
				zap.String("server", serverConfig.Name),
				zap.Int("stored_port", preferredPort),
				zap.Int("new_port", callbackServer.Port),
				zap.String("hint", "pin the port with oauth.redirect_uri if the provider requires an exact callback URL"))
		case registrationHoldsRefreshGrant(storage, env, serverKey):
			// A refresh token only works for the client it was issued to
			// (RFC 6749 §6), and a refresh request carries no redirect_uri, so
			// clearing the registration here would leave the stored refresh
			// token unusable until the user signs in again. The redirect_uri
			// only matters for a new authorization: recoverStaleDCRClient
			// re-registers when a sign-in sends a different one.
			logger.Warn("⚠️ Callback port changed; keeping the DCR registration because the stored refresh token was issued to it",
				zap.String("server", serverConfig.Name),
				zap.Int("stored_port", preferredPort),
				zap.Int("new_port", callbackServer.Port),
				zap.String("hint", "a sign-in on the new port registers a new client"))
		default:
			logger.Warn("⚠️ Callback port changed, clearing DCR credentials for re-registration",
				zap.String("server", serverConfig.Name),
				zap.Int("stored_port", preferredPort),
				zap.Int("new_port", callbackServer.Port))
			clearOAuthCredentials(logger, storage, env, serverKey, serverConfig.Name, storedRev)
		}
	}

	// The pinned URI is sent to the provider verbatim so the string matches the
	// one registered there (host spelling included: localhost vs 127.0.0.1).
	redirectURI := callbackServer.RedirectURI
	if pinnedRedirectURI != "" {
		redirectURI = pinnedRedirectURI
	}
	if remoteRedirectURI != "" {
		redirectURI = remoteRedirectURI
	}
	if err := callbackServer.configureRemoteCallback(remoteRedirectURI); err != nil {
		return nil, err
	}

	logger.Info("Using exact redirect URI from allocated callback server",
		zap.String("server", serverConfig.Name),
		zap.String("redirect_uri", redirectURI),
		zap.Int("port", callbackServer.Port))

	logger.Info("OAuth callback server started successfully",
		zap.String("server", serverConfig.Name),
		zap.String("redirect_uri", redirectURI),
		zap.Int("port", callbackServer.Port))

	// FR-020: the PRM-derived scope list gains offline_access when the AS
	// advertises it; explicit oauth.scopes and AS-derived scopes are never touched.
	if published != nil {
		if scopeSource == "prm" && containsString(published.ScopesSupported, "offline_access") && !containsString(scopes, "offline_access") {
			scopes = append(scopes, "offline_access")
			logger.Info("Requesting offline_access (advertised by the authorization server) so the login can be refreshed",
				zap.String("server", serverConfig.Name))
		}
		// FR-021
		warnIfNoRefreshGrant(logger, serverConfig.Name, published)
	}

	// Use persistent token store to persist tokens across daemon restarts if storage is available
	var tokenStore client.TokenStore
	if storage != nil {
		tokenStore = NewBoundPersistentTokenStoreWithLogger(serverConfig.Name, serverConfig.URL, storage, env.Binding, logger)
		logger.Info("🔧 Using persistent token store for OAuth tokens",
			zap.String("server", serverConfig.Name),
			zap.String("storage", "BBolt database"))

		// Check if token exists in persistent storage
		existingToken, err := tokenStore.GetToken(context.Background())
		if err != nil {
			logger.Info("🔍 No existing token found in persistent storage",
				zap.String("server", serverConfig.Name),
				zap.Error(err))
		} else {
			logger.Info("✅ Found existing token in persistent storage",
				zap.String("server", serverConfig.Name),
				zap.Time("expires_at", existingToken.ExpiresAt),
				zap.Bool("expired", time.Now().After(existingToken.ExpiresAt)))
		}
	} else {
		tokenStore = globalTokenStoreManager.GetOrCreateTokenStore(serverConfig.Name)
		logger.Info("🔧 Using in-memory token store for OAuth tokens (CLI mode)",
			zap.String("server", serverConfig.Name),
			zap.String("storage", "memory"))
	}

	// Create HTTP client with transport wrapper for all OAuth servers.
	// The wrapper injects extra params (if any) and normalizes non-standard
	// token response status codes (e.g., 201 Created from Supabase → 200 OK).
	if len(extraParams) > 0 {
		masked := maskExtraParams(extraParams)
		logger.Debug("OAuth extra parameters will be injected into token requests",
			zap.String("server", serverConfig.Name),
			zap.Any("extra_params", masked))
	}

	wrapper := NewOAuthTransportWrapper(GuardedTransport(env.transport()), extraParams, logger)
	lateEnv := env
	lateEnv.Ctx = nil // the build context ends with the connection attempt
	lateConfig := *serverConfig
	if lateConfig.OAuth != nil {
		oauthBlock := *lateConfig.OAuth
		lateConfig.OAuth = &oauthBlock
	}
	wrapper.setMetadata(authServerMetadataURL, ov, snapshot, func() (*Snapshot, error) {
		return ResolveASMetadata(lateEnv, &lateConfig, logger)
	})
	httpClient := &http.Client{
		Transport:     wrapper,
		Timeout:       30 * time.Second,
		CheckRedirect: CredentialCheckRedirect,
	}

	// Check if static OAuth credentials are provided in config
	// If not provided, will attempt DCR or fall back to public client OAuth with PKCE
	var clientID, clientSecret string
	var registrationMode string

	if serverConfig.OAuth != nil && serverConfig.OAuth.ClientID != "" {
		// Use static credentials from config
		clientID = serverConfig.OAuth.ClientID
		clientSecret = serverConfig.OAuth.ClientSecret
		registrationMode = "static credentials"
		logger.Info("✅ Using static OAuth credentials from config",
			zap.String("server", serverConfig.Name),
			zap.String("client_id", clientID))
	} else {
		// Try to load persisted DCR credentials for token refresh.
		// Re-read rather than reuse the earlier snapshot: the Spec 022 hygiene
		// above may have just cleared a registration that is no longer valid for
		// this callback port.
		if storage != nil {
			// The registration and the server it belongs to come from one read.
			persisted := storedRegistration(storage, env, serverKey)
			if persisted != nil && snapshot != nil && BoundElsewhere(persisted, snapshot.Binding()) {
				// Spec 135: the next sign-in registers a client with the
				// current server; the stored one is kept until it completes.
				registrationMode = "public client (PKCE)"
				logger.Warn("Stored OAuth client registration belongs to another authorization server; not using it",
					zap.String("server", serverConfig.Name))
			} else if persisted != nil {
				clientID = persisted.ClientID
				clientSecret = persisted.ClientSecret
				wrapper.registration = persisted
				registrationMode = "persisted DCR credentials"
				logger.Info("✅ Using persisted DCR credentials for token refresh",
					zap.String("server", serverConfig.Name),
					zap.String("client_id", clientID))
			} else {
				// No persisted credentials - will attempt DCR or use public client OAuth with PKCE
				clientID = ""
				clientSecret = ""
				registrationMode = "public client (PKCE)"
				logger.Info("🔓 No persisted DCR credentials found - will attempt DCR or use public client mode",
					zap.String("server", serverConfig.Name),
					zap.String("mode", "Public client OAuth with PKCE"))
			}
		} else {
			// No storage available (CLI mode) - will attempt DCR
			clientID = ""
			clientSecret = ""
			registrationMode = "public client (PKCE)"
			logger.Info("🔓 No storage available - will attempt DCR or use public client mode",
				zap.String("server", serverConfig.Name),
				zap.String("mode", "Public client OAuth with PKCE"))
		}
	}

	oauthConfig := &client.OAuthConfig{
		ClientID:              clientID,
		ClientSecret:          clientSecret,
		RedirectURI:           redirectURI, // Exact redirect URI: operator-pinned, or the allocated port
		Scopes:                scopes,
		TokenStore:            tokenStore,            // Shared token store for this server
		PKCEEnabled:           true,                  // Always enable PKCE for security
		AuthServerMetadataURL: authServerMetadataURL, // Explicit metadata URL for proper discovery
		HTTPClient:            httpClient,            // Custom HTTP client with transport wrapper (extra params + status normalization)
		// Spec 135 FR-019 (research R1a): mcp-go v1.0 always sent a client
		// secret in the token request body. v1.2+ follows the registration
		// response or the metadata, and mcpproxy does not persist the
		// registered method, so a reconnect could switch methods mid-grant.
		// Without a secret this still sends none.
		TokenEndpointAuthMethod: "client_secret_post",
	}

	logger.Info("OAuth config created successfully",
		zap.String("server", serverConfig.Name),
		zap.Strings("scopes", scopes),
		zap.Bool("pkce_enabled", true),
		zap.String("redirect_uri", redirectURI),
		zap.String("auth_server_metadata_url", logSafeURL(authServerMetadataURL)),
		zap.String("registration_mode", registrationMode),
		zap.String("discovery_mode", "explicit metadata URL"), // Using explicit metadata URL to avoid discovery timeouts
		zap.String("token_store", "shared"))                   // Using shared token store for token persistence

	return oauthConfig, nil
}

// CallbackBinding describes the loopback endpoint a flow needs its OAuth
// callback server on.
type CallbackBinding struct {
	// Host is the loopback address to listen on ("127.0.0.1" or "::1").
	// Empty means 127.0.0.1.
	Host string
	// Port is the port to try first. 0 means dynamic allocation.
	Port int
	// Path is the callback path the listener must serve. Empty means
	// DefaultRedirectPath. An operator's `oauth.redirect_uri` can pin a
	// different path (issue #1304) when the provider's registered callback URL
	// uses one mcpproxy does not control.
	Path string
	// RedirectURI, when set, is the EXACT verbatim string a pin supplies
	// (operator-typed, sent to the provider unchanged) and is recorded as-is on
	// the resulting CallbackServer instead of being reconstructed from
	// Host/Port/Path. Reconstruction round-trips the decoded Path back into a
	// URL string, which is only safe for DefaultRedirectPath's fixed ASCII
	// value — an operator-pinned path can contain characters (e.g. a decoded
	// "?" from a percent-encoded pin) that change meaning when
	// naively re-embedded in a fresh URL string, and the host spelling the
	// operator typed (e.g. "localhost") is lost once resolved to a bind
	// address. Empty means "reconstruct as before" (the unpinned/dynamic case,
	// where Path is always the fixed DefaultRedirectPath).
	RedirectURI string
	// Pinned reports whether Port came from an operator's `oauth.redirect_uri`
	// rather than from the Spec 022 stored-port record.
	//
	// It is carried explicitly instead of being inferred from Port > 0 because
	// the two cases need opposite handling when a cached server is already
	// bound elsewhere: a pin CANNOT be satisfied by another port (the provider
	// rejects the mismatched redirect_uri), whereas a stored port is only a
	// preference and must never cost a live flow its listener.
	Pinned bool
	// Logger is the caller's real logger. Without it the callback surface logs
	// into the no-op zap global and the whole flow is invisible.
	Logger *zap.Logger
}

func (b CallbackBinding) host() string {
	if b.Host == "" {
		return config.LoopbackIPv4Host
	}
	return b.Host
}

func (b CallbackBinding) path() string {
	if b.Path == "" {
		return DefaultRedirectPath
	}
	return b.Path
}

// StartCallbackServer starts a new OAuth callback server for the given server name.
// If preferredPort > 0, it attempts to bind to that port first for redirect URI persistence (Spec 022).
// Falls back to dynamic allocation if the preferred port is unavailable.
//
// Deprecated in favour of StartCallbackServerOnHost, which can bind IPv6
// loopback and carries the caller's logger. Kept for callers that have
// neither; a server started here records the zap global as its logger (its
// records are not routed into any per-server log — never into another
// server's, Spec 105 FR-007).
func (m *CallbackServerManager) StartCallbackServer(serverName string, preferredPort int) (*CallbackServer, error) {
	return m.StartCallbackServerOnHost(serverName, CallbackBinding{Port: preferredPort})
}

// StartCallbackServerOnHost starts (or reuses) the OAuth callback server for a
// server name on the requested loopback binding.
//
// Reuse rules, in order:
//
//   - A cached server that already satisfies the binding is reused. Reuse must
//     preserve parked waiters: callbacks are dispatched by `state` (issue #975),
//     so several flows can safely share one listener.
//   - A cached server bound elsewhere is REPLACED only when that cannot strand a
//     live flow — i.e. when nothing is parked on it — or when the caller pinned
//     the port, in which case reusing the wrong port would hand the provider a
//     redirect_uri it rejects and the flow could never complete anyway.
//   - Otherwise the cached server is reused despite the mismatch, and the
//     mismatch is logged. This is the case that matters for a static client_id
//     whose stored port is occupied by another process: attempt 1 falls back to
//     a dynamic port and parks a waiter, attempt 2 still prefers the stored
//     port, and tearing down attempt 1's listener would make that server
//     impossible to log into for as long as the stored port stays occupied.
func (m *CallbackServerManager) StartCallbackServerOnHost(serverName string, binding CallbackBinding) (*CallbackServer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.subjectLoggerLocked(binding.Logger)
	bindHost := binding.host()
	preferredPort := binding.Port
	path := binding.path()

	// Check if we already have a server for this name
	if existing, exists := m.servers[serverName]; exists {
		// wantRedirectURI is what THIS attempt would want the callback server's
		// RedirectURI to be: binding.RedirectURI verbatim for a pin, or the
		// same reconstructed form StartCallbackServerOnHost uses for an
		// unpinned request. Two attempts can resolve to the same
		// bindHost/port/path while wanting different exact strings - e.g. a
		// PRIOR pinned attempt cached "http://localhost:P/cb" and THIS attempt
		// is unpinned (a config hot-reload that removed the pin) and wants the
		// canonical "http://127.0.0.1:P/oauth/callback" - and reusing the
		// cached server on host/port/path alone would leave
		// CallbackServer.RedirectURI (and anything that persists it) holding
		// the OLD spelling. Comparing the exact string this attempt wants,
		// unconditionally, catches that; a healthy reuse (nothing changed)
		// always reconstructs the same string the cache already holds.
		wantRedirectURI := binding.RedirectURI
		if wantRedirectURI == "" {
			wantRedirectURI = fmt.Sprintf("http://%s%s", net.JoinHostPort(bindHost, strconv.Itoa(existing.Port)), path)
		}
		matchesBinding := existing.BindHost == bindHost &&
			existing.Path == path &&
			(preferredPort == 0 || existing.Port == preferredPort) &&
			existing.RedirectURI == wantRedirectURI

		switch {
		case matchesBinding:
			// No draining here (issue #975): params are dispatched per `state`, so a
			// stale callback can no longer be mistaken for this attempt's, and a
			// waiter already parked on this server must survive the reuse.
			logger.Debug("Reusing existing callback server",
				zap.String("server", serverName),
				zap.String("bind_host", existing.BindHost),
				zap.Int("port", existing.Port))
			return existing, nil

		case existing.waiterCount() == 0 || binding.Pinned:
			logger.Warn("Replacing stale OAuth callback server that does not match the requested binding",
				zap.String("server", serverName),
				zap.String("cached_bind_host", existing.BindHost),
				zap.Int("cached_port", existing.Port),
				zap.String("cached_path", existing.Path),
				zap.String("requested_bind_host", bindHost),
				zap.Int("requested_port", preferredPort),
				zap.String("requested_path", path),
				zap.Bool("pinned", binding.Pinned),
				zap.Int("waiters_dropped", existing.waiterCount()))
			if err := m.stopCallbackServerLocked(serverName, logger); err != nil {
				logger.Warn("Failed to stop stale OAuth callback server",
					zap.String("server", serverName),
					zap.Error(err))
			}

		default:
			// A flow is parked on the cached listener. Dropping it would send a
			// user's browser to a closed port; the preference is not worth that.
			logger.Warn("Keeping the existing OAuth callback server: a flow is still waiting on it",
				zap.String("server", serverName),
				zap.String("cached_bind_host", existing.BindHost),
				zap.Int("cached_port", existing.Port),
				zap.Int("requested_port", preferredPort),
				zap.Int("waiters", existing.waiterCount()),
				zap.String("hint", "free the preferred port and retry once the pending login finishes or times out"))
			return existing, nil
		}
	}

	var listener net.Listener
	var err error

	// Try preferred port first if specified (Spec 022: OAuth Redirect URI Port Persistence)
	if preferredPort > 0 {
		listener, err = net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(preferredPort)))
		if err != nil {
			logger.Warn("Preferred port unavailable, falling back to dynamic allocation",
				zap.String("server", serverName),
				zap.String("bind_host", bindHost),
				zap.Int("preferred_port", preferredPort),
				zap.Bool("pinned", binding.Pinned),
				zap.Error(err))
			// Fall through to dynamic allocation
		} else {
			logger.Info("✅ Using preferred port for OAuth callback (port persistence)",
				zap.String("server", serverName),
				zap.String("bind_host", bindHost),
				zap.Int("port", preferredPort))
		}
	}

	// Fall back to dynamic port allocation if no listener yet
	if listener == nil {
		listener, err = net.Listen("tcp", net.JoinHostPort(bindHost, "0"))
		if err != nil {
			return nil, fmt.Errorf("failed to allocate dynamic port on %s: %w", bindHost, err)
		}
	}

	// Extract the dynamically allocated port
	addr := listener.Addr().(*net.TCPAddr)
	port := addr.Port
	listenAddr := net.JoinHostPort(bindHost, strconv.Itoa(port))
	// The stored/reported redirect URI. binding.RedirectURI (set only for a
	// pin) is the operator's EXACT verbatim string - never reconstructed, so
	// host spelling ("localhost" vs the resolved bind address) and any
	// percent-encoding in the path survive unchanged. Reconstructing via
	// fmt.Sprintf is only safe for the unpinned case, where path is always the
	// fixed, plain-ASCII DefaultRedirectPath - JoinHostPort brackets an IPv6
	// literal, which is what the redirect URI needs too
	// ("http://[::1]:PORT/oauth/callback").
	redirectURI := binding.RedirectURI
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://%s%s", listenAddr, path)
	}

	// Create callback server instance
	callbackServer := &CallbackServer{
		Port:        port,
		RedirectURI: redirectURI,
		ServerName:  serverName,
		BindHost:    bindHost,
		Path:        path,
		logger:      logger.With(zap.String("server", serverName), zap.String("bind_host", bindHost), zap.Int("port", port), zap.String("path", path)),
		served:      make(chan struct{}),
		waiters:     make(map[string]chan CallbackResult),
	}

	// The handler is a plain http.HandlerFunc, deliberately NOT registered
	// through http.ServeMux, for two reasons found in cross-model review of
	// issue #1304 (an operator-configurable callback path):
	//   - Go 1.22+'s ServeMux treats "{"/"}" and a trailing "..." in a
	//     PATTERN as wildcard syntax, so registering an arbitrary
	//     operator-supplied path as a pattern could panic on a malformed one.
	//   - ServeMux unconditionally 301-redirects any request whose path is not
	//     already "clean" (e.g. "/oauth//callback", or one with "."/".."
	//     segments) to the cleaned path BEFORE any handler runs. A pinned path
	//     that is not already in clean form would then never reach the exact
	//     comparison below at all - the provider's callback request gets
	//     redirected instead of delivered, and the login hangs.
	// A raw handler function receives r.URL.Path exactly as net/http parsed
	// it, with neither risk.
	handler := http.HandlerFunc(callbackServer.handleRequest)

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second, // Security: prevent Slowloris attacks
		ReadTimeout:       30 * time.Second, // Extended timeout for OAuth discovery
		WriteTimeout:      30 * time.Second, // Extended timeout for OAuth responses
	}
	callbackServer.Server = server

	// Start the server using the existing listener
	go func() {
		defer close(callbackServer.served)
		defer listener.Close()
		callbackServer.logger.Info("Starting OAuth callback server")

		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			callbackServer.logger.Error("OAuth callback server error", zap.Error(err))
		} else {
			callbackServer.logger.Info("OAuth callback server stopped")
		}
	}()

	// Store the server
	m.servers[serverName] = callbackServer

	callbackServer.logger.Info("OAuth callback server started successfully",
		zap.String("redirect_uri", redirectURI))

	return callbackServer, nil
}

// RegisterState registers the OAuth `state` a flow just minted and returns the
// channel its callback parameters will be delivered on. Call it BEFORE opening
// the browser so a fast user cannot beat the registration, and pair it with
// UnregisterState so a finished or cancelled flow's state cannot be reused.
//
// Registering the same state twice returns the same channel, which lets the
// flow that mints the state register early and the goroutine that waits for it
// obtain the same channel later without a second buffer.
func (c *CallbackServer) RegisterState(state string) <-chan CallbackResult {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()

	if ch, exists := c.waiters[state]; exists {
		return ch
	}

	ch := make(chan CallbackResult, 1)
	c.waiters[state] = ch
	c.logger.Debug("Registered OAuth callback waiter", zap.String("state", StateFingerprint(state)))
	return ch
}

// UnregisterState drops the waiter for a state. Safe to call more than once and
// safe to call after delivery (delivery already removes the waiter).
func (c *CallbackServer) UnregisterState(state string) {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()

	delete(c.reserved, state)
	if _, exists := c.waiters[state]; exists {
		delete(c.waiters, state)
		delete(c.issuerChecks, state)
		c.logger.Debug("Unregistered OAuth callback waiter", zap.String("state", StateFingerprint(state)))
	}
}

// ReserveState claims state for the flow that minted it before its
// authorization URL exists (Spec 135 FR-002). The reservation keeps this
// listener from being replaced by another flow's binding in that window
// (waiterCount counts it), but it is not a waiter: a callback for a reserved
// state is refused as unknown, because no issuer check exists for it yet.
// RegisterArmedState completes it; UnregisterState releases it.
func (c *CallbackServer) ReserveState(state string) {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if _, exists := c.waiters[state]; exists {
		return
	}
	if c.reserved == nil {
		c.reserved = make(map[string]struct{})
	}
	c.reserved[state] = struct{}{}
}

// RegisterArmedState registers the waiter for state and records its issuer
// expectation in one step under one lock (Spec 135 FR-002), so no callback can
// take the waiter before the issuer check exists. Registering a state that
// already has a waiter returns that waiter and replaces its expectation.
func (c *CallbackServer) RegisterArmedState(state string, e IssuerExpectation) <-chan CallbackResult {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	ch, exists := c.waiters[state]
	if !exists {
		ch = make(chan CallbackResult, 1)
		c.waiters[state] = ch
	}
	delete(c.reserved, state)
	if c.issuerChecks == nil {
		c.issuerChecks = make(map[string]IssuerExpectation)
	}
	c.issuerChecks[state] = e
	c.logger.Debug("Registered OAuth callback waiter with its issuer check", zap.String("state", StateFingerprint(state)))
	return ch
}

// ArmIssuerCheck records the issuer expectation of the flow that registered
// state (Spec 135 FR-002). The flow calls it after its authorization URL is
// built and before the URL leaves it, so the callback handler decides the
// response's iss for that flow before choosing the page (FR-003). It returns
// false, storing nothing, when no waiter is registered for state.
func (c *CallbackServer) ArmIssuerCheck(state string, e IssuerExpectation) bool {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if _, exists := c.waiters[state]; !exists {
		return false
	}
	if c.issuerChecks == nil {
		c.issuerChecks = make(map[string]IssuerExpectation)
	}
	c.issuerChecks[state] = e
	return true
}

// InvalidateState drops the waiter for a state whose flow cannot finish any
// more (GH #1722: the instance that owns it was retired while the person was
// still signing in) and remembers reason, so the browser callback that lands
// afterwards renders a failure page that says so instead of the generic
// "unknown or expired state". A state nobody is waiting for is left alone.
func (c *CallbackServer) InvalidateState(state, reason string) {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if _, exists := c.waiters[state]; !exists {
		return
	}
	delete(c.waiters, state)
	delete(c.issuerChecks, state)
	if c.invalidated == nil {
		c.invalidated = make(map[string]string)
	}
	if _, known := c.invalidated[state]; !known {
		c.invalidatedOrder = append(c.invalidatedOrder, state)
		for len(c.invalidatedOrder) > maxInvalidatedStates {
			delete(c.invalidated, c.invalidatedOrder[0])
			c.invalidatedOrder = c.invalidatedOrder[1:]
		}
	}
	c.invalidated[state] = reason
	c.logger.Warn("OAuth login invalidated while waiting for the callback",
		zap.String("state", StateFingerprint(state)),
		zap.String("reason", reason))
}

// invalidationReason returns why a state's flow was invalidated, "" when it
// was not.
func (c *CallbackServer) invalidationReason(state string) string {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	return c.invalidated[state]
}

// waiterCount reports how many flows are currently parked on this server.
// Used to decide whether a cached server may be torn down: replacing one that
// still has a waiter drops a live flow, whose browser then lands on a closed
// port (see StartCallbackServerOnHost).
func (c *CallbackServer) waiterCount() int {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	return len(c.waiters) + len(c.reserved)
}

// HasState reports whether a flow is currently waiting for this state.
func (c *CallbackServer) HasState(state string) bool {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	_, exists := c.waiters[state]
	return exists
}

// take removes the waiter for state together with its armed issuer
// expectation, atomically, so one callback alone can consume a flow. The
// waiter is single-use: a replayed callback cannot be delivered twice.
// Returns false when no flow is waiting.
func (c *CallbackServer) take(state string) (chan CallbackResult, IssuerExpectation, bool) {
	c.waitersMu.Lock()
	ch, exists := c.waiters[state]
	exp := c.issuerChecks[state]
	if exists {
		delete(c.waiters, state)
		delete(c.issuerChecks, state)
	}
	waiterCount := len(c.waiters)
	c.waitersMu.Unlock()

	if !exists {
		c.logger.Warn("OAuth callback carries a state no flow is waiting for",
			zap.String("state", StateFingerprint(state)),
			zap.Int("other_waiters", waiterCount))
		return nil, IssuerExpectation{}, false
	}
	return ch, exp, true
}

// send hands a result to a waiter channel taken by take.
func (c *CallbackServer) send(state string, ch chan CallbackResult, result CallbackResult) bool {
	select {
	case ch <- result:
		return true
	default:
		// Cannot happen: the channel is buffered and single-use.
		c.logger.Error("OAuth callback waiter channel unexpectedly full",
			zap.String("state", StateFingerprint(state)))
		return false
	}
}

// dropAllWaiters removes every registered waiter. Waiters unblock through their
// own context deadline; the channels are deliberately left unclosed so a parked
// flow never observes a zero-value callback as if it were a real one.
func (c *CallbackServer) dropAllWaiters() int {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()

	dropped := len(c.waiters)
	c.waiters = make(map[string]chan CallbackResult)
	c.issuerChecks = nil
	c.reserved = nil
	return dropped
}

// handleRequest is the callback listener's only handler: it logs the request,
// then either delivers a real callback or renders the debug page. A method
// rather than a closure in StartCallbackServerOnHost so the log fields it
// writes are reachable from a test without binding a listener; it reads c.Path,
// c.ServerName and c.Port, which are exactly the values the closure captured.
//
// SEC-01 follow-up: `path` goes through LogSafeRequestPath like every other
// field on this line. The callback path is normally a fixed, operator-
// configured value, so this closes an inconsistency rather than a demonstrated
// leak — but there is no mux in front of this handler (deliberately, see
// StartCallbackServer), so EVERY path reaches the log line including the ones
// that fall through to the debug page; the listener is a plain loopback HTTP
// server any local process can reach for the whole login window; and
// r.URL.Path arrives percent-DECODED, so an encoded `?apikey=<KEY>` or
// `Bearer <token>` in the request target lands here as the real thing.
func (c *CallbackServer) handleRequest(w http.ResponseWriter, r *http.Request) {
	c.logger.Info("📥 HTTP request received on callback server",
		zap.String("method", r.Method),
		zap.String("path", LogSafeRequestPath(r.URL.Path)),
		zap.String("query", LogSafeCallbackQuery(r.URL.RawQuery)),
		zap.String("user_agent", r.UserAgent()),
		zap.String("remote_addr", r.RemoteAddr))

	if r.URL.Path == c.Path {
		c.handleCallback(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	debugPage := fmt.Sprintf(`
		<html>
			<body>
				<h1>OAuth Callback Server Debug</h1>
				<p>Path: %s</p>
				<p>Expected: %s</p>
				<p>Server: %s</p>
				<p>Port: %d</p>
			</body>
		</html>
	`, html.EscapeString(r.URL.Path), html.EscapeString(c.Path), html.EscapeString(c.ServerName), c.Port)
	if _, err := w.Write([]byte(debugPage)); err != nil {
		c.logger.Error("Error writing debug page", zap.Error(err))
	}
}

// handleCallback handles OAuth callback requests
func (c *CallbackServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	c.handleCallbackWithFailureNotification(w, r, true)
}

func (c *CallbackServer) handleCallbackWithFailureNotification(w http.ResponseWriter, r *http.Request, notifyFailure bool) {
	// The remote callback reaches here without handleRequest, so this line
	// logs the query too (each value scrubbed by its name).
	c.logger.Info("🎯 OAuth callback received",
		zap.String("method", r.Method),
		zap.String("path", LogSafeRequestPath(r.URL.Path)),
		zap.String("query", LogSafeCallbackQuery(r.URL.RawQuery)),
		zap.String("remote_addr", r.RemoteAddr),
		zap.String("user_agent", r.UserAgent()))

	// Spec 135 FR-001: one strict parse before any waiter is taken, any
	// provider error is reported or any page is chosen.
	query, err := ParseCallbackQuery(r.URL.RawQuery)
	if err != nil {
		c.logger.Warn("❌ OAuth callback rejected before delivery", zap.Error(err))
		if notifyFailure {
			GetTokenStoreManager().RecordOAuthFailure(c.ServerName,
				fmt.Errorf("OAuth callback for server %q was rejected: %w", c.ServerName, err))
		}
		c.writePage(w, http.StatusBadRequest, callbackPage(callbackTitleFailed,
			fmt.Sprintf("The sign-in response was malformed (%s). Nothing was signed in. Start the login again from mcpproxy for '%s'.",
				err.Error(), c.ServerName)))
		return
	}
	c.handleParsedCallback(w, query, notifyFailure)
}

// handleParsedCallback routes a query ParseCallbackQuery accepted to the flow
// that minted its state and writes the browser page.
func (c *CallbackServer) handleParsedCallback(w http.ResponseWriter, query url.Values, notifyFailure bool) {
	params := query
	_, issPresent := query["iss"]

	// Log specific OAuth parameters
	// Issue #1158 (review round 2, finding B1): the authorization CODE is a
	// single-use credential exchangeable for an access token — it is masked
	// whole, since no part of it is diagnostic — and `state` is reduced to the
	// fingerprint the surrounding lines actually correlate on. `code_present`
	// keeps the one thing an operator debugging a callback needs from the code:
	// whether the provider sent one at all.
	c.logger.Info("🔍 OAuth callback parameters extracted",
		zap.Bool("code_present", params.Get("code") != ""),
		zap.String("code", callbackParamField("code", params.Get("code"))),
		zap.String("state", StateFingerprint(params.Get("state"))),
		// Spec 135 FR-005: the provider's error is reported only once the
		// issuer decision has passed (logged in the provider-error branch).
		zap.Bool("error_present", params.Get("error") != ""),
		zap.Bool("iss_present", issPresent),
		zap.Int("total_params", len(params)))

	state := params.Get("state")

	// Route the params to the flow that minted this state. A callback nobody is
	// waiting for is NOT delivered to some other flow and NOT reported to the
	// user as a success (issue #975).
	ch, issuerCheck, taken := c.take(state)
	if !taken {
		reason := fmt.Errorf("OAuth callback for server %q could not be delivered: state %s is unknown or expired "+
			"(the sign-in may have timed out, or it was started by a different mcpproxy session)", c.ServerName, StateFingerprint(state))
		c.logger.Error("❌ OAuth callback dropped - no flow is waiting for this state",
			zap.String("state", StateFingerprint(state)),
			// No flow, so no issuer decision: the provider error is not
			// reported (Spec 135 FR-005), only its presence.
			zap.Bool("error_present", params.Get("error") != ""))

		// Surface it to the operator instead of burying it in the log (issue
		// #975). A sign-in mcpproxy ended itself (the server was signed out,
		// restarted or replaced) is no failure of the server: only the page
		// below explains it.
		why := c.invalidationReason(state)
		if notifyFailure && why == "" {
			GetTokenStoreManager().RecordOAuthFailure(c.ServerName, reason)
		}

		message := fmt.Sprintf("mcpproxy is not waiting for this sign-in (unknown or expired state). "+
			"Nothing was signed in. Start the login again from mcpproxy for '%s'.", c.ServerName)
		if why != "" {
			message = fmt.Sprintf("This sign-in was invalidated before it could finish: %s. "+
				"Nothing was signed in. Start the login again from mcpproxy for '%s'.", why, c.ServerName)
		}
		c.writePage(w, http.StatusBadRequest, callbackPage(callbackTitleFailed, message))
		return
	}

	// The received iss is never logged: it is attacker-controlled free text
	// that no masker reliably covers (query, fragment, encodings). Logs say
	// only whether it was present.
	//
	// Spec 135 FR-003/FR-005: the issuer decision runs for the flow this
	// state selects, before the provider's error is reported and before the
	// page is chosen. A refusal reaches the flow as CallbackResult.Err, so
	// the code is never exchanged; the flow records it.
	if issuerCheck.Armed() {
		decision, issErr := DecideAuthorizationResponseIssuer(query, issuerCheck.Expected, issuerCheck.Skip)
		if issErr != nil {
			c.send(state, ch, CallbackResult{Query: query, Err: issErr})
			c.logger.Warn("❌ OAuth callback refused: the response's issuer does not match the flow",
				zap.String("state", StateFingerprint(state)),
				zap.String("expected_issuer_origin", issuerOriginOrUnknown(issuerCheck.Expected.Issuer)),
				zap.String("issuer_source", string(issuerCheck.Expected.Source)),
				zap.Bool("iss_present", issPresent))
			// Not recorded here: the flow that owns this state receives the
			// refusal and records it once, on the loopback and the remote
			// callback alike, under its own retirement rules.
			c.writePage(w, http.StatusBadRequest, callbackPage(callbackTitleFailed,
				fmt.Sprintf("The sign-in response could not be confirmed as coming from the expected authorization server (%s). "+
					"Nothing was signed in. Start the sign-in again from mcpproxy for '%s'.",
					issuerOriginOrUnknown(issuerCheck.Expected.Issuer), c.ServerName)))
			return
		}
		switch {
		case decision.Waived != "":
			c.logger.Warn("⚠️ OAuth callback issuer check waived; this login is not mix-up protected",
				zap.String("reason", decision.Waived),
				zap.String("state", StateFingerprint(state)),
				zap.String("expected_issuer_origin", issuerOriginOrUnknown(issuerCheck.Expected.Issuer)),
				zap.Bool("iss_present", issPresent))
		case issPresent && issuerCheck.Expected.Source == IssuerSourceSynthetic:
			// FR-004: a present iss on a synthetic flow is logged, never kept.
			c.logger.Info("OAuth callback carries an iss for an endpoint-override (synthetic) issuer; not used as provenance",
				zap.String("state", StateFingerprint(state)),
				zap.String("expected_issuer_origin", issuerOriginOrUnknown(issuerCheck.Expected.Issuer)))
		}
	}
	c.send(state, ch, CallbackResult{Query: query})

	c.logger.Info("✅ OAuth callback parameters delivered to the waiting flow",
		zap.String("state", StateFingerprint(state)))

	// The provider itself reported a failure: the flow was told, but the user
	// must not see a success page.
	if providerErr := params.Get("error"); providerErr != "" {
		c.logger.Warn("OAuth provider returned an error to the sign-in",
			zap.String("state", StateFingerprint(state)),
			zap.String("error", ScrubUpstreamText(providerErr)),
			zap.String("error_description", ScrubUpstreamText(params.Get("error_description"))))
		message := providerErr
		if desc := params.Get("error_description"); desc != "" {
			message = providerErr + ": " + desc
		}
		c.writePage(w, http.StatusBadRequest, callbackPage(
			callbackTitleFailed,
			fmt.Sprintf("The authorization server rejected the request (%s). You can close this window and try again.", message)))
		return
	}

	c.writePage(w, http.StatusOK, callbackPage(
		callbackTitleSuccess,
		"You can now close this window and return to the application."))
}

// writePage writes an HTML response for the callback browser window.
func (c *CallbackServer) writePage(w http.ResponseWriter, status int, page string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(page)); err != nil {
		c.logger.Error("Error writing OAuth callback response", zap.Error(err))
	}
}

// GetCallbackServer retrieves the callback server for a given server name
func (m *CallbackServerManager) GetCallbackServer(serverName string) (*CallbackServer, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	server, exists := m.servers[serverName]
	return server, exists
}

// GetCallbackServer is a global helper to access callback servers
func GetCallbackServer(serverName string) (*CallbackServer, bool) {
	return globalCallbackManager.GetCallbackServer(serverName)
}

// StopCallbackServer stops and removes the callback server for a given server name
func (m *CallbackServerManager) StopCallbackServer(serverName string) error {
	return m.StopCallbackServerWithLogger(serverName, nil)
}

// StopCallbackServerWithLogger is StopCallbackServer with the caller's logger.
// The signature is kept for its callers; the tear-down records are written
// through the stopped server's OWN recorded logger (Spec 105 FR-007,
// subject-bound routing), and the caller's logger is only the fallback for a
// server that recorded none. Stopping never adopts a logger as the manager
// logger: the manager serves every server, and the last-installed logger is a
// tee into whichever server's log file ran a flow last — pre-105 that is where
// another server's name, bind host, port and dropped-waiter count landed.
func (m *CallbackServerManager) StopCallbackServerWithLogger(serverName string, logger *zap.Logger) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.stopCallbackServerLocked(serverName, logger)
}

// stopCallbackServerLocked shuts the server down and removes it from the map.
// m.mu must be held. fallback is consulted only when the server recorded no
// logger of its own (every server started through StartCallbackServerOnHost
// records one); a nil fallback resolves to the manager logger.
func (m *CallbackServerManager) stopCallbackServerLocked(serverName string, fallback *zap.Logger) error {
	server, exists := m.servers[serverName]
	if !exists {
		return nil // Already stopped or never started
	}

	// Subject-bound (FR-007): the record concerns `server`, so it is written
	// through the logger recorded for that server at start — the tee into
	// ITS per-server log — never through whichever logger was installed last.
	// The recorded logger already carries server, bind_host and port as
	// context fields (StartCallbackServerOnHost), so the records below add
	// none of them; a fallback logger gets the same three fields once.
	logger := server.logger
	if logger == nil {
		logger = fallback
		if logger == nil {
			logger = m.logger
		}
		if logger == nil {
			logger = zap.L().Named(oauthCallbackLoggerName)
		}
		logger = logger.With(
			zap.String("server", serverName),
			zap.String("bind_host", server.BindHost),
			zap.Int("port", server.Port))
	}

	// Shutdown the server
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Server.Shutdown(ctx); err != nil {
		logger.Error("Error shutting down OAuth callback server", zap.Error(err))
	}
	// Shutdown closes only listeners Serve has registered. When the serving
	// goroutine has not run yet, the port would stay bound after this returns
	// and the next login could not reuse it. After Shutdown, Serve returns at
	// once, so this wait is short.
	if server.served != nil {
		select {
		case <-server.served:
		case <-ctx.Done():
			logger.Warn("OAuth callback server did not release its port in time")
		}
	}

	// Drop any registered waiters. They unblock on their own context deadline;
	// the channels are left unclosed so a parked flow never mistakes a
	// zero-value receive for a real callback.
	if dropped := server.dropAllWaiters(); dropped > 0 {
		logger.Warn("Stopped OAuth callback server while flows were still waiting",
			zap.Int("waiters", dropped))
	}
	server.markStopped()

	// Remove from map
	delete(m.servers, serverName)

	logger.Info("OAuth callback server stopped")

	return nil
}

// GetGlobalCallbackManager returns the global callback manager instance
func GetGlobalCallbackManager() *CallbackServerManager {
	return globalCallbackManager
}

// ManualLoginApplicable reports whether a user-requested OAuth sign-in can be
// started for the server at all. It is the preflight of every manual-login
// entry point (REST, CLI, tray, MCP), and it only rules out what can never
// work: a stdio server, and the test fixture gate.
//
// GH #1922: static headers are NOT a reason to refuse. The connection path
// tries a server's headers first and falls back to OAuth when the upstream
// rejects them (headers -> no-auth -> OAuth), so a server with a rejected
// static credential and no oauth block is parked awaiting sign-in and its
// health offers "Sign in". A config-only "headers are configured" veto here
// refused exactly that sign-in before any OAuth request was made. Whether the
// upstream really supports OAuth is the flow's own question (discovery,
// client registration), and it answers with a specific error.
func ManualLoginApplicable(serverConfig *config.ServerConfig) bool {
	logger := zap.L().Named("oauth")

	// Check if OAuth is disabled for tests
	if os.Getenv("MCPPROXY_DISABLE_OAUTH") == "true" {
		logger.Debug("OAuth disabled for tests", zap.String("server", serverConfig.Name))
		return false
	}

	// Only HTTP and SSE transports support OAuth
	if serverConfig.Protocol == "stdio" {
		logger.Debug("OAuth not supported for stdio protocol", zap.String("server", serverConfig.Name))
		return false
	}

	return true
}

// IsOAuthConfigured checks if server has OAuth configuration in config file
// This is mainly for informational purposes - we don't require pre-configuration
func IsOAuthConfigured(serverConfig *config.ServerConfig) bool {
	return serverConfig.OAuth != nil
}

// parseBaseURL extracts the base URL (scheme + host) from a full URL
func parseBaseURL(fullURL string) (string, error) {
	if fullURL == "" {
		return "", fmt.Errorf("empty URL")
	}

	// Handle URLs that might not have a scheme
	if !strings.HasPrefix(fullURL, "http://") && !strings.HasPrefix(fullURL, "https://") {
		fullURL = "https://" + fullURL
	}

	u, err := url.Parse(fullURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}

	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid URL: missing scheme or host")
	}

	return fmt.Sprintf("%s://%s", u.Scheme, u.Host), nil
}

// IsOAuthCapable determines if a server can use OAuth authentication
// Returns true if:
//  1. OAuth is explicitly configured in config, OR
//  2. Server uses HTTP-based protocol (OAuth auto-detection available)
func IsOAuthCapable(serverConfig *config.ServerConfig) bool {
	// Explicitly configured
	if serverConfig.OAuth != nil {
		return true
	}

	// Auto-detection available for HTTP-based protocols
	protocol := strings.ToLower(serverConfig.Protocol)
	switch protocol {
	case "http", "sse", "streamable-http", "auto":
		return true // OAuth can be auto-detected
	case "stdio":
		return false // OAuth not applicable for stdio
	default:
		// Unknown protocol - assume HTTP-based and try OAuth
		return true
	}
}

// prmScopeResult is the cached outcome of the RFC 9728 scope preflight.
type prmScopeResult struct {
	scopes []string
	prmURL string
}

// preflightPRMScopes runs the HEAD + Protected Resource Metadata scope discovery
// once per cache key. It logs only when it actually fetches.
func preflightPRMScopes(env Env, serverConfig *config.ServerConfig, ov discoveryOverrides, logger *zap.Logger) (prmScopeResult, error) {
	var res prmScopeResult
	resp, err := env.client(0).Head(serverConfig.URL)
	if err != nil {
		logger.Warn("Preflight request for WWW-Authenticate header failed; OAuth clients may not see login button",
			zap.String("server", serverConfig.Name),
			logSafeErrorField(err))
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		logger.Warn("Preflight request did not return 401; server did not advertise WWW-Authenticate metadata",
			zap.String("server", serverConfig.Name),
			zap.Int("status_code", resp.StatusCode))
		return res, fmt.Errorf("preflight returned HTTP %d", resp.StatusCode)
	}
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	metadataURL := ExtractResourceMetadataURL(wwwAuth)
	if metadataURL == "" {
		logger.Warn("WWW-Authenticate header missing resource_metadata; OAuth clients may refuse to launch browser until PRM exists",
			zap.String("server", serverConfig.Name),
			zap.Any("www_authenticate", resp.Header["Www-Authenticate"]))
		return res, errors.New("no resource_metadata in WWW-Authenticate")
	}
	globalDiscoveryCache.noteResourceMetadataURL(serverConfig.URL, metadataURL)
	res.prmURL = metadataURL

	prm, err := cachedPRM(env, serverConfig.URL, ov, metadataURL, 5*time.Second)
	if err != nil {
		logger.Debug("Protected Resource Metadata discovery failed",
			zap.String("server", serverConfig.Name),
			logSafeErrorField(err))
		return res, err
	}
	if len(prm.ScopesSupported) == 0 {
		logger.Warn("Protected Resource Metadata returned no scopes - some clients wait for this before showing OAuth UI",
			zap.String("server", serverConfig.Name),
			zap.String("metadata_url", logSafeURL(metadataURL)))
		return res, nil
	}
	res.scopes = prm.ScopesSupported
	logger.Info("✅ Auto-discovered OAuth scopes from Protected Resource Metadata (RFC 9728)",
		zap.String("server", serverConfig.Name),
		zap.String("metadata_url", logSafeURL(metadataURL)),
		zap.Strings("scopes", res.scopes))
	return res, nil
}

// discoverASScopesCached is the RFC 8414 scope fallback, read through the cache.
// With an explicit auth_server_metadata_url that document is the source.
func discoverASScopesCached(env Env, serverConfig *config.ServerConfig, ov discoveryOverrides, baseURL string, logger *zap.Logger) ([]string, error) {
	if ov.metadataURL != "" {
		doc, err := configuredMetadataDoc(env, serverConfig, ov, 5*time.Second)
		if err != nil {
			return nil, err
		}
		return doc.meta.ScopesSupported, nil
	}
	skip := skipIssuerValidation(serverConfig)
	scopes, err := cachedDiscover(globalDiscoveryCache, makeDiscoveryKey("as-scopes", serverConfig.URL, ov, baseURL, strconv.FormatBool(skip)), serverConfig.URL,
		func() ([]string, error) {
			return discoverScopesFromAuthorizationServer(env, baseURL, skip, 5*time.Second)
		})
	if asMetadataRefusal(err) == nil {
		return scopes, err
	}
	// The MCP origin serves another issuer's document, often a copy of the one
	// its Protected Resource Metadata names: read the scopes from that issuer.
	_, doc, _, refusal := preflightMetadataURL(env, serverConfig, ov, logger)
	if refusal != nil || doc == nil {
		return nil, err
	}
	return doc.meta.ScopesSupported, nil
}

// storedRegistration is the stored client registration with the authorization
// server it belongs to, without the tokens; nil when there is none or the row
// cannot be read.
func storedRegistration(db *storage.BoltDB, env Env, serverKey string) *storage.OAuthTokenRecord {
	rec, err := db.GetOAuthTokenBound(serverKey, env.Binding)
	if err != nil || rec == nil || rec.ClientID == "" {
		return nil
	}
	return &storage.OAuthTokenRecord{ClientID: rec.ClientID, ClientSecret: rec.ClientSecret,
		Issuer: rec.Issuer, DiscoveryTarget: rec.DiscoveryTarget, IssuerSource: rec.IssuerSource}
}

// metadataPreflight is the cached result of auth-server + metadata URL discovery.
type metadataPreflight struct {
	url    string
	doc    *asMetadataDoc
	waived bool // the issuer comparison was waived by the opt-out
	target string
	// provisional: an address asked before the one that answered gave no
	// clear answer (Snapshot.Provisional).
	provisional bool
}

// preflightMetadataURL finds the working AS metadata URL (and its document) for
// the configured server, once per cache key. The error is set only for a
// refused document (*MetadataIssuerMismatchError); a server without a usable
// document yields an empty URL and no error.
func preflightMetadataURL(env Env, serverConfig *config.ServerConfig, ov discoveryOverrides, logger *zap.Logger) (string, *asMetadataDoc, bool, error) {
	res, err := cachedPreflight(env, serverConfig, ov, logger)
	if asMetadataRefusal(err) != nil {
		return "", nil, false, err
	}
	if err != nil {
		return "", nil, false, nil
	}
	return res.url, res.doc, res.waived, nil
}

// cachedPreflight is the discovery behind preflightMetadataURL. Its error is a
// refusal or a *noMetadataError.
func cachedPreflight(env Env, serverConfig *config.ServerConfig, ov discoveryOverrides, logger *zap.Logger) (metadataPreflight, error) {
	key := preflightKey(serverConfig, ov)
	v, err := globalDiscoveryCache.doWith(key, serverConfig.URL, func() (any, time.Duration, []discoverySeed, error) {
		// First, try to discover the auth server URL from Protected Resource Metadata
		// This is necessary for servers like Smithery that use separate domains
		// The well-known metadata first: discoverAuthServerURL sends an
		// unauthenticated POST, which some servers count as a failed login.
		var authServerURL string
		// Without a clear answer about the Protected Resource Metadata, the
		// authorization server may be elsewhere.
		prmUnclear := env.ctx().Err() != nil
		if prm := wellKnownPRM(env, serverConfig.URL, ov, 5*time.Second, logger); prm != nil {
			if len(prm.AuthorizationServers) > 0 {
				authServerURL = prm.AuthorizationServers[0]
			}
		} else {
			var unclear bool
			authServerURL, unclear = discoverAuthServerURL(env, serverConfig.URL, 5*time.Second, func(prmURL string) (*ProtectedResourceMetadata, error) {
				// Record the advertised PRM URL so a later 401 that advertises a
				// different one invalidates this result (FR-026).
				globalDiscoveryCache.noteResourceMetadataURL(serverConfig.URL, prmURL)
				return cachedPRM(env, serverConfig.URL, ov, prmURL, 5*time.Second)
			})
			prmUnclear = prmUnclear || unclear
			if _, err := cachedPRM(env, serverConfig.URL, ov, wellKnownPRMURL(serverConfig.URL), 5*time.Second); err != nil && !saysNoDocument(err) {
				prmUnclear = true
			}
		}
		urlToUse := serverConfig.URL
		if authServerURL != "" {
			urlToUse = authServerURL
			logger.Info("Using discovered auth server URL for metadata discovery",
				zap.String("server", serverConfig.Name),
				zap.String("mcp_url", logSafeURL(serverConfig.URL)),
				zap.String("auth_server_url", logSafeURL(authServerURL)))
		}

		// Now find the working metadata URL using the auth server URL (or server URL as fallback)
		policy := issuerPolicy{named: authServerURL != "", skip: skipIssuerValidation(serverConfig)}
		found, err := searchMetadataDoc(env, urlToUse, policy, 10*time.Second)
		workingURL, doc, waived := found.url, found.doc, found.waived
		if asMetadataRefusal(err) != nil {
			logger.Warn("Authorization server metadata refused",
				zap.String("server", serverConfig.Name),
				zap.String("url_tried", logSafeURL(urlToUse)),
				logSafeErrorField(err))
			return nil, 0, nil, err
		}
		if err != nil {
			logger.Warn("Could not find working OAuth metadata URL",
				zap.String("server", serverConfig.Name),
				zap.String("url_tried", logSafeURL(urlToUse)),
				logSafeErrorField(err))
			var none *noMetadataError
			if prmUnclear && errors.As(err, &none) {
				none.absent = false
			}
			return nil, 0, nil, err
		}
		if waived {
			warnMetadataIssuerWaived(logger, serverConfig.Name, urlToUse, workingURL, doc.meta.Issuer)
		}
		logger.Info("Using validated OAuth metadata URL",
			zap.String("server", serverConfig.Name),
			zap.String("metadata_url", logSafeURL(workingURL)))
		// When the PRM step yielded no authorization server the result came from
		// the fallback on the MCP origin; that may be a transient PRM failure, so
		// keep it only for the failure TTL instead of pinning it for an hour.
		ttl := time.Duration(0)
		if authServerURL == "" {
			ttl = discoveryFailureTTL
		}
		// Seed the document cache so mcp-go's own metadata GET (served by the
		// transport wrapper) needs no second request. Stored atomically with this
		// result, so an invalidation that raced the fetch discards both.
		seeds := []discoverySeed{{key: asDocKey(serverConfig.URL, ov, workingURL), val: doc}}
		found.provisional = found.provisional || (authServerURL == "" && prmUnclear)
		return found, ttl, seeds, nil
	})
	if err != nil {
		return metadataPreflight{}, err
	}
	res, _ := v.(metadataPreflight)
	return res, nil
}

// derivedMetadataURL builds the RFC 8414 well-known URL from the origin of the
// first endpoint override that is set (authorization, token, registration), and
// returns that origin as the issuer.
func derivedMetadataURL(ov discoveryOverrides) (metadataURL, issuer string) {
	for _, raw := range []string{ov.authz, ov.token, ov.registration} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		issuer = u.Scheme + "://" + u.Host
		return issuer + wellKnownASSuffix, issuer
	}
	return "", ""
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
