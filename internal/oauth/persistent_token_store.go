package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qahooks"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"

	"github.com/mark3labs/mcp-go/client"
	transport "github.com/mark3labs/mcp-go/client/transport"
	"go.uber.org/zap"
)

const (
	// TokenRefreshGracePeriod defines how long before expiration we should trigger a refresh.
	// This prevents race conditions where a token expires during an API call.
	// Setting this to 5 minutes allows proactive token refresh before expiration.
	TokenRefreshGracePeriod = 5 * time.Minute
)

// PersistentTokenStore implements client.TokenStore using BBolt storage
type PersistentTokenStore struct {
	serverName string // Original server name (used for RefreshManager)
	serverKey  string // Unique key combining server name and URL (used for storage)
	storage    *storage.BoltDB
	logger     *zap.Logger
	// saveLogger receives the one-line outcome of each SaveToken (GH
	// #1827): the server's OAuth logger, so it reaches main.log and the
	// server's own log. logger above is zap.L(), the no-op logger in this
	// binary. nil: no outcome line.
	saveLogger *zap.Logger

	// binding is set only on the store instance handed to mcp-go, once the
	// live OAuth handler exists (Spec 113 FR-002). Unbound stores keep the
	// read-only behaviour.
	binding atomic.Pointer[RefreshBinding]
	now     func() time.Time

	// cb is the committed credential binding of the upstream instance this
	// store belongs to (Spec 116 PR2b, #1607); zero for an unbound store
	// (the CLI, diagnostics). Reads ignore records of another binding, and
	// every write and clear is binding-conditional in storage.
	cb commitview.CredentialBinding
	// servedRev is the revision of the record GetToken last served. The 5xx
	// ClearToken deletes only that exact record (review R7.3).
	servedRev atomic.Uint64
}

// NewPersistentTokenStore creates a new persistent token store for a server.
// The store is unbound (see NewBoundPersistentTokenStore); the daemon uses
// unbound stores only to read.
func NewPersistentTokenStore(serverName, serverURL string, storage *storage.BoltDB) client.TokenStore {
	return newPersistentTokenStore(serverName, serverURL, storage, commitview.CredentialBinding{})
}

// NewBoundPersistentTokenStore is the token store of an upstream instance
// built for the committed credential binding b (Spec 116 PR2b): it serves
// only records written under b, and its saves and clears land only while
// the server's row still carries b. A store whose instance a commit removed,
// replaced or re-bound therefore cannot re-create, reuse or erase the
// credentials of whatever serves the name now.
func NewBoundPersistentTokenStore(serverName, serverURL string, storage *storage.BoltDB, b commitview.CredentialBinding) client.TokenStore {
	return newPersistentTokenStore(serverName, serverURL, storage, b)
}

// NewBoundPersistentTokenStoreWithLogger is NewBoundPersistentTokenStore whose
// saves each leave one "OAuth token save finished" line on logger (GH #1827).
func NewBoundPersistentTokenStoreWithLogger(serverName, serverURL string, storage *storage.BoltDB, b commitview.CredentialBinding, logger *zap.Logger) client.TokenStore {
	p := newPersistentTokenStore(serverName, serverURL, storage, b)
	p.saveLogger = logger
	return p
}

func newPersistentTokenStore(serverName, serverURL string, storage *storage.BoltDB, b commitview.CredentialBinding) *PersistentTokenStore {
	// Create unique key combining server name and URL to handle servers with same name but different URLs
	serverKey := GenerateServerKey(serverName, serverURL)

	return &PersistentTokenStore{
		serverName: serverName,
		serverKey:  serverKey,
		storage:    storage,
		logger:     zap.L().Named("persistent-token-store").With(zap.String("server", serverName), zap.String("server_key", serverKey)),
		now:        time.Now,
		cb:         b,
	}
}

// CredentialBinding returns the binding the store is bound to (zero when
// unbound).
func (p *PersistentTokenStore) CredentialBinding() commitview.CredentialBinding { return p.cb }

func (p *PersistentTokenStore) bindRefresher(b *RefreshBinding) { p.binding.Store(b) }

func (p *PersistentTokenStore) loadRecord() (*storage.OAuthTokenRecord, error) {
	return p.storage.GetOAuthTokenBound(p.serverKey, p.cb)
}

// GenerateServerKey creates a unique key for a server by combining name and URL
// Exported for use by connection.go when persisting DCR credentials
func GenerateServerKey(serverName, serverURL string) string {
	// Create a unique identifier by combining server name and URL
	combined := fmt.Sprintf("%s|%s", serverName, serverURL)

	// Generate SHA256 hash for consistent length and uniqueness
	hash := sha256.Sum256([]byte(combined))
	hashStr := hex.EncodeToString(hash[:])

	// Return first 16 characters of hash for readability (still highly unique)
	key := fmt.Sprintf("%s_%s", serverName, hashStr[:16])

	// Log key generation for debugging server key mismatches
	zap.L().Debug("Generated OAuth server key",
		zap.String("server_name", serverName),
		zap.String("server_url", logSafeURL(serverURL)),
		zap.String("generated_key", key))

	return key
}

// GetToken retrieves the OAuth token from persistent storage
func (p *PersistentTokenStore) GetToken(ctx context.Context) (*client.Token, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tok, ok := refreshProvenanceToken(ctx); ok {
		return tok, nil // mcp-go's RefreshToken inside mcpproxy's own refresh
	}

	p.logger.Debug("🔍 Loading OAuth token from persistent storage",
		zap.String("server_name", p.serverName),
		zap.String("server_key", p.serverKey))

	record, err := p.storage.GetOAuthTokenBound(p.serverKey, p.cb)
	if IsTokenUndecryptable(err) {
		// Spec 123 FR-031: not ErrNoToken. mcp-go starts its authorization
		// flow on ErrNoToken and passes any other error through, so the
		// connection reports MCPX_OAUTH_TOKEN_UNDECRYPTABLE instead of
		// offering a login that could not overwrite the row.
		p.logger.Warn("Stored OAuth token cannot be decrypted",
			zap.String("server_name", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Error(err))
		return nil, TokenUndecryptableError(p.serverName, err)
	}
	if err != nil {
		p.logger.Debug("❌ No stored OAuth token found",
			zap.String("server_name", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Error(err))
		return nil, transport.ErrNoToken
	}

	// DCR (Dynamic Client Registration) creates a minimal record with only
	// client credentials but no access token. Treat these as "no token" to
	// prevent scanForNewTokens() from triggering reconnect loops (issue #305).
	if record.AccessToken == "" {
		p.logger.Debug("⏳ OAuth record exists but has no access token (DCR-only), treating as no token",
			zap.String("server_name", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Bool("has_client_id", record.ClientID != ""))
		return nil, transport.ErrNoToken
	}

	b := p.binding.Load()
	if b != nil {
		// May bind the record, which gives it a new revision.
		if err := b.allowed(record, p.loadRecord); err != nil {
			return nil, err
		}
	}
	p.servedRev.Store(record.Revision)

	if b != nil {
		tok, servedRev, refreshed, err := reactiveTokenOutcome(ctx, p.now, reactiveTarget{
			key: p.serverKey, name: p.serverName, logger: p.logger,
			binding: p.cb,
			load:    p.loadRecord,
			clearAt: func(rec *storage.OAuthTokenRecord) (bool, error) {
				return clearClientIfBound(p.storage, p.serverKey, p.serverName, p.cb, rec)
			},
		}, record, b)
		// Any successful refresh persisted a new record revision, even one
		// that returned the same access token with a new expiry or refresh
		// token (Sol r2 on #1621), so the served revision follows it. It is
		// the revision the refresh flight itself read or wrote, never a
		// re-read here: a same-binding replacement that rewrote the record
		// since, even with the same access token, must not be adopted and
		// then erased by this store's clear (Sol r3 on #1621).
		if err == nil && refreshed {
			if hook := oauthAfterReactiveRefreshHook; hook != nil {
				hook(p.serverName, p.cb)
			}
			p.servedRev.Store(servedRev)
		}
		return tok, err
	}

	now := time.Now()
	// A zero ExpiresAt means the authorization server did not return an `expires_in`
	// claim. Treat such tokens as never-expiring (matches Go's oauth2 convention and
	// HasValidToken/HasPersistedToken) instead of perpetually-expired.
	hasExpiry := !record.ExpiresAt.IsZero()
	timeUntilExpiry := time.Duration(0)
	isExpired := false
	needsRefresh := false
	if hasExpiry {
		timeUntilExpiry = record.ExpiresAt.Sub(now)
		isExpired = now.After(record.ExpiresAt)
		needsRefresh = timeUntilExpiry < TokenRefreshGracePeriod
	}

	// Log token status for debugging
	switch {
	case !hasExpiry:
		p.logger.Debug("✅ OAuth token has no expiration, treating as long-lived",
			zap.String("server_key", p.serverKey),
			zap.Bool("has_refresh_token", record.RefreshToken != ""))
	case isExpired:
		p.logger.Warn("⚠️ OAuth token has expired and needs refresh",
			zap.String("server_key", p.serverKey),
			zap.Time("expires_at", record.ExpiresAt),
			zap.Duration("expired_since", -timeUntilExpiry),
			zap.Bool("has_refresh_token", record.RefreshToken != ""))
	case needsRefresh:
		p.logger.Info("⏰ OAuth token will expire soon, proactive refresh recommended",
			zap.String("server_key", p.serverKey),
			zap.Time("expires_at", record.ExpiresAt),
			zap.Duration("time_until_expiry", timeUntilExpiry),
			zap.Duration("grace_period", TokenRefreshGracePeriod),
			zap.Bool("has_refresh_token", record.RefreshToken != ""))
	default:
		p.logger.Debug("✅ OAuth token is valid and not expiring soon",
			zap.String("server_key", p.serverKey),
			zap.Time("expires_at", record.ExpiresAt),
			zap.Duration("time_until_expiry", timeUntilExpiry),
			zap.Bool("has_refresh_token", record.RefreshToken != ""))
	}

	// Join scopes back into space-separated string
	scope := strings.Join(record.Scopes, " ")

	// Adjust ExpiresAt to trigger proactive refresh within grace period
	// This prevents race conditions where tokens expire during API calls
	//
	// IMPORTANT: Only apply grace period if the token has enough remaining lifetime.
	// For short-lived tokens (e.g., 30 seconds), subtracting 5 minutes would make
	// them appear expired immediately, causing unnecessary re-authentication.
	adjustedExpiresAt := record.ExpiresAt
	if timeUntilExpiry > TokenRefreshGracePeriod {
		// Token has enough lifetime - apply full grace period for proactive refresh
		adjustedExpiresAt = record.ExpiresAt.Add(-TokenRefreshGracePeriod)
		p.logger.Debug("Applied grace period adjustment for proactive refresh",
			zap.Duration("grace_period", TokenRefreshGracePeriod),
			zap.Time("original_expires_at", record.ExpiresAt),
			zap.Time("adjusted_expires_at", adjustedExpiresAt))
	} else if timeUntilExpiry > 0 {
		// Token is short-lived but not yet expired - use actual expiration
		// This allows the token to be used until it actually expires
		p.logger.Debug("Skipping grace period for short-lived token",
			zap.Duration("time_until_expiry", timeUntilExpiry),
			zap.Duration("grace_period", TokenRefreshGracePeriod),
			zap.Time("expires_at", record.ExpiresAt))
	}
	// If timeUntilExpiry <= 0, token is already expired - adjustedExpiresAt stays as record.ExpiresAt

	token := &client.Token{
		AccessToken:  record.AccessToken,
		RefreshToken: record.RefreshToken,
		TokenType:    record.TokenType,
		ExpiresAt:    adjustedExpiresAt,
		Scope:        scope,
	}

	// Log token metadata for debugging (using the new logging utility)
	LogTokenMetadata(p.logger, TokenMetadata{
		TokenType:       record.TokenType,
		ExpiresAt:       record.ExpiresAt,
		ExpiresIn:       timeUntilExpiry,
		Scope:           scope,
		HasRefreshToken: record.RefreshToken != "",
	})

	// Warn if returning an expired token without a refresh token - mcp-go cannot refresh this
	if isExpired && record.RefreshToken == "" {
		p.logger.Warn("⚠️ Returning expired token WITHOUT refresh_token - refresh will fail",
			zap.String("server_name", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Time("expired_at", record.ExpiresAt))
	} else if record.RefreshToken == "" {
		p.logger.Warn("⚠️ Token has no refresh_token - cannot be refreshed when it expires",
			zap.String("server_name", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Time("expires_at", record.ExpiresAt))
	}

	// Return the token - mcp-go library will check IsExpired() and handle refresh if needed
	// For long-lived tokens, we subtract the grace period from ExpiresAt to trigger refresh earlier
	// For short-lived tokens, we use the actual expiration to avoid falsely marking them as expired
	return token, nil
}

// SaveToken stores the OAuth token to persistent storage
func (p *PersistentTokenStore) SaveToken(ctx context.Context, token *client.Token) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// A refresh flight's response is stored even when the flight's deadline
	// passed right after it was read: the provider has already rotated the
	// grant, so dropping the pair would leave only the consumed refresh token
	// (GH #1827). The generation check below still refuses it once a sign-in,
	// a logout or another flight changed the stored grant.
	flightGen, inFlight := FlightGeneration(ctx)
	if err := ctx.Err(); err != nil && !inFlight {
		// The request ended (a cancelled sign-in) after the response arrived.
		LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveCancelled, false)
		return err
	}

	now := time.Now()
	timeUntilExpiry := token.ExpiresAt.Sub(now)

	p.logger.Info("💾 Saving OAuth token to persistent storage",
		zap.String("server_key", p.serverKey),
		zap.String("token_type", token.TokenType),
		zap.Time("expires_at", token.ExpiresAt),
		zap.Duration("valid_for", timeUntilExpiry),
		zap.Bool("has_refresh_token", token.RefreshToken != ""),
		zap.String("scope", token.Scope))

	// Parse scopes from token.Scope (space-separated string)
	var scopes []string
	if token.Scope != "" {
		scopes = strings.Split(token.Scope, " ")
	}

	// Spec 113 FR-006: one read-modify-write transaction. Fields this write
	// does not own — the DCR credentials (ClientID, ClientSecret,
	// CallbackPort, RedirectURI) saved by UpdateOAuthClientCredentials, and
	// Created — keep the values they have inside the transaction, so a
	// concurrent DCR write is never lost.
	// FR-006a: a token produced by a refresh flight is only written while the
	// stored grant is still the one that flight started from.
	// A login's code exchange (WithLoginClient) instead owns the client
	// registration too: its token and the client it was issued to are written
	// in this same transaction, so a concurrent login can never leave this
	// token next to its own client_id (the next refresh would be rejected).
	//
	// Spec 116 PR2b: the write is bound to the instance's credential
	// binding. An instance a commit removed, replaced or re-bound (an OAuth
	// config change) whose code exchange or refresh was already past its
	// network round-trip writes nothing: the removal purge or the OAuth
	// clear raised the row's binding in the same transaction as the delete.
	login, isLogin := loginClientFrom(ctx)
	discarded := false
	loginEnded := false
	// A successful token response is being stored: from here until the
	// coordinator has been told (NoteTokenSavedFor below), it must not report
	// the credential as transiently failing (GH #1929).
	defer DefaultRefreshCoordinator().BeginTokenSaveFor(p.serverKey, p.cb)()
	if hook := oauthBeforePersistHook; hook != nil {
		hook(p.serverName, p.cb)
	}
	if qahooks.ParkOAuthPersist != nil {
		qahooks.ParkOAuthPersist(p.serverName)
	}
	var savedRec *storage.OAuthTokenRecord
	rtChanged := false
	written, err := p.storage.UpdateOAuthTokenIfBound(p.serverKey, p.serverName, p.cb, func(rec *storage.OAuthTokenRecord) error {
		// A sign-in whose own deadline passed first keeps that cause when
		// the logout cancels it, so any ended sign-in is refused.
		if SignedOutDuringLogin(ctx) || (isLogin && ctx.Err() != nil) {
			loginEnded = true
			return storage.ErrSkipOAuthTokenUpdate
		}
		if inFlight && !GenerationMatches(rec, flightGen) {
			discarded = true
			return storage.ErrSkipOAuthTokenUpdate
		}
		rtChanged = token.RefreshToken != "" && rec.RefreshToken != token.RefreshToken
		savedRec = rec                 // the write assigns its revision to rec
		rec.DisplayName = p.serverName // Actual server name (for RefreshManager)
		rec.AccessToken = token.AccessToken
		rec.RefreshToken = token.RefreshToken
		rec.TokenType = token.TokenType
		rec.ExpiresAt = token.ExpiresAt
		rec.Scopes = scopes
		// Spec 135: a login's grant belongs to the server it was made with.
		applyLoginIssuer(ctx, rec, !isLogin)
		if isLogin {
			rec.ClientID = login.ClientID
			rec.ClientSecret = login.ClientSecret
			if login.CallbackPort > 0 {
				rec.CallbackPort = login.CallbackPort
			}
			if login.RedirectURI != "" {
				rec.RedirectURI = login.RedirectURI
			}
		}
		return nil
	})
	if err != nil {
		LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveFailed, false)
		p.logger.Error("❌ Failed to save OAuth token to persistent storage",
			zap.String("server", p.serverName),
			zap.String("server_key", p.serverKey),
			zap.Error(err))
		if IsTokenUndecryptable(err) {
			// Spec 123 FR-013: the bound writer refused to replace a row it
			// cannot read; the stored bytes are unchanged.
			return fmt.Errorf("failed to save OAuth token: %w", TokenUndecryptableError(p.serverName, err))
		}
		return fmt.Errorf("failed to save OAuth token: %w", err)
	}
	if loginEnded {
		LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveCancelled, false)
		return fmt.Errorf("failed to save OAuth token: %w", context.Cause(ctx))
	}
	if discarded {
		LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveSuperseded, false)
		p.logger.Info("Discarded a refresh result superseded by a newer grant",
			zap.String("server", p.serverName),
			zap.String("server_key", p.serverKey))
		return nil
	}
	if !written {
		LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveInstanceReplaced, false)
		p.logger.Info("Discarded an OAuth token for a server instance that was removed, replaced or reconfigured",
			zap.String("server", p.serverName),
			zap.String("binding", p.cb.String()))
		return fmt.Errorf("failed to save OAuth token: %w", ErrCredentialBindingStale)
	}
	if savedRec != nil {
		noteFlightSavedRevision(ctx, savedRec.Revision)
	}
	DefaultRefreshCoordinator().NoteTokenSavedFor(p.serverKey, p.cb)
	LogTokenSave(ctx, p.saveLogger, p.serverName, TokenSaveSaved, rtChanged)

	p.logger.Info("✅ OAuth token saved to persistent storage successfully",
		zap.String("server", p.serverName),
		zap.String("server_key", p.serverKey),
		zap.Duration("valid_for", timeUntilExpiry))

	// Log token metadata for debugging (using the standard logging utility)
	LogTokenMetadata(p.logger, TokenMetadata{
		TokenType:       token.TokenType,
		ExpiresAt:       token.ExpiresAt,
		ExpiresIn:       timeUntilExpiry,
		Scope:           token.Scope,
		HasRefreshToken: token.RefreshToken != "",
	})

	// Notify RefreshManager about the new token so it can schedule proactive refresh
	// Use serverName (not serverKey) so RefreshManager can look up the actual server
	globalTokenStoreManager.NotifyTokenSavedFor(p.serverName, token.ExpiresAt, p.cb)

	return nil
}

// ClearToken removes the OAuth token from persistent storage. It deletes
// only the exact record this store last served (its revision) and only while
// the server's row still carries the store's binding (Spec 116 PR2b, review
// R6.2, R7.3): the 5xx recovery of an instance a commit superseded, or of an
// instance whose replacement rewrote the record meanwhile, erases nothing.
func (p *PersistentTokenStore) ClearToken() error {
	p.logger.Info("🗑️ Clearing OAuth token from persistent storage",
		zap.String("server_key", p.serverKey))

	if hook := oauthBeforeClearHook; hook != nil {
		hook(p.serverName, p.cb, "token")
	}
	deleted, err := p.storage.DeleteOAuthTokenIfBound(p.serverKey, p.serverName, p.cb, p.servedRev.Load())
	if err != nil {
		p.logger.Error("❌ Failed to clear OAuth token from persistent storage",
			zap.String("server_key", p.serverKey),
			zap.Error(err))
		return fmt.Errorf("failed to clear OAuth token: %w", err)
	}
	if !deleted {
		p.logger.Debug("oauth clear skipped: binding mismatch or record changed since it was read",
			zap.String("server_key", p.serverKey),
			zap.String("binding", p.cb.String()))
		return nil
	}

	p.logger.Info("✅ OAuth token cleared from persistent storage successfully",
		zap.String("server_key", p.serverKey))
	return nil
}

// RefreshBinding is what a token store needs to refresh through the
// RefreshCoordinator on its own (Spec 113 FR-002). It is bound by core once
// the live mcp-go OAuth handler exists.
type RefreshBinding struct {
	// Refresh performs the network refresh (handler or stored-DCR sub-path).
	Refresh RefreshFunc
	// StaticClient is true when the client id comes from oauth.client_id.
	StaticClient bool
	// Check decides whether the record's access token may be handed out
	// (Spec 135 FR-009): nil, a refusal (SignInRefused), or a passing error.
	// It may replace *rec with the row it wrote. nil: no check.
	Check func(rec *storage.OAuthTokenRecord) error
	// Logger receives the reactive flight's start and finish lines (GH
	// #1827); nil uses the coordinator's logger.
	Logger *zap.Logger
}

// allowed runs Check on rec before its access token is handed out. A passing
// error (the row could not be written) does not stop a token that is still the
// stored one: nothing is sent to an authorization server here.
func (b *RefreshBinding) allowed(rec *storage.OAuthTokenRecord, load func() (*storage.OAuthTokenRecord, error)) error {
	if b.Check == nil {
		return nil
	}
	err := b.Check(rec)
	switch {
	case err == nil:
		return nil
	case SignInRefused(err) != nil:
		return fmt.Errorf("%w: %w", transport.ErrOAuthAuthorizationRequired, err)
	case IsTokenUndecryptable(err):
		return err
	case !accessTokenStillStored(load, rec):
		return fmt.Errorf("%w: %w", ErrTokenRefreshTransient, err)
	}
	if b.Logger != nil {
		b.Logger.Warn("Could not record the authorization server of the stored sign-in; continuing to use its access token", logSafeErrorField(err))
	}
	return nil
}

// stillAllowed is allowed for a token handed out after a refresh flight: it
// must be the stored one, and pass the check as the row is now.
func (b *RefreshBinding) stillAllowed(load func() (*storage.OAuthTokenRecord, error), accessToken string) error {
	cur, err := load()
	if err != nil || cur == nil || accessToken == "" || cur.AccessToken != accessToken {
		return fmt.Errorf("%w: OAuth token changed during refresh", ErrTokenRefreshTransient)
	}
	if err := b.allowed(cur, load); err != nil {
		return err
	}
	if cur.AccessToken != accessToken { // the check reloaded the row
		return fmt.Errorf("%w: OAuth token changed during refresh", ErrTokenRefreshTransient)
	}
	return nil
}

type refreshBindable interface {
	bindRefresher(b *RefreshBinding)
}

// BindRefresher binds b to store if the store supports reactive refresh
// (PersistentTokenStore, or the CLI in-memory store). Binding again replaces
// the previous binding (reconnects create a new handler). It reports whether
// the store was bound.
func BindRefresher(store client.TokenStore, b RefreshBinding) bool {
	if b.Refresh == nil {
		return false
	}
	rb, ok := store.(refreshBindable)
	if !ok {
		return false
	}
	rb.bindRefresher(&b)
	return true
}

// shortTokenRefreshMargin caps the refresh margin of tokens whose lifetime is
// shorter than TokenRefreshGracePeriod.
const shortTokenRefreshMargin = 30 * time.Second

// needsReactiveRefresh applies the refresh margin (FR-002): the grace period
// for normal tokens; for tokens shorter than the grace period, half their
// lifetime capped at 30 s, so a short token is not refreshed on every request.
// The lifetime is estimated from the record's Updated time.
func needsReactiveRefresh(rec *storage.OAuthTokenRecord, now time.Time) bool {
	if rec.ExpiresAt.IsZero() {
		return false
	}
	remaining := rec.ExpiresAt.Sub(now)
	var lifetime time.Duration
	if !rec.Updated.IsZero() {
		lifetime = rec.ExpiresAt.Sub(rec.Updated)
	}
	if lifetime <= 0 || lifetime > TokenRefreshGracePeriod {
		return remaining < TokenRefreshGracePeriod
	}
	margin := lifetime / 2
	if margin > shortTokenRefreshMargin {
		margin = shortTokenRefreshMargin
	}
	return remaining < margin
}

// accessTokenStillStored reports whether the store still holds rec's access
// token (it was not cleared or replaced while a refresh flight ran).
func accessTokenStillStored(load func() (*storage.OAuthTokenRecord, error), rec *storage.OAuthTokenRecord) bool {
	cur, err := load()
	return err == nil && cur != nil && cur.AccessToken != "" && cur.AccessToken == rec.AccessToken
}

// afterRefreshFlightHook, when set (tests only), runs when a reactive refresh
// flight has returned, before its token is checked.
var afterRefreshFlightHook func()

type reactiveTarget struct {
	key, name string
	logger    *zap.Logger
	binding   commitview.CredentialBinding
	load      func() (*storage.OAuthTokenRecord, error)
	clearAt   func(rec *storage.OAuthTokenRecord) (bool, error)
}

// reactiveToken is GetToken for a refresher-bound store. It refreshes through
// the coordinator when the token is inside its refresh margin and returns the
// token with ExpiresAt zeroed: mcp-go's Token.IsExpired treats a zero expiry
// as never expiring, so OAuthHandler.getValidToken never starts its own,
// unserialized refresh. Expiry is owned by mcpproxy; the persisted record
// keeps the real expires_at, and an upstream 401 still triggers the existing
// authorization-required path.
func reactiveToken(ctx context.Context, clock func() time.Time, t reactiveTarget, rec *storage.OAuthTokenRecord, b *RefreshBinding) (*client.Token, error) {
	tok, _, _, err := reactiveTokenOutcome(ctx, clock, t, rec, b)
	return tok, err
}

// reactiveTokenOutcome is reactiveToken that also reports whether a refresh
// flight succeeded (and so persisted a new record revision), whatever the
// refreshed access token is, and the revision of the record whose token the
// flight handed out (RefreshCoordinator.DoServed).
func reactiveTokenOutcome(ctx context.Context, clock func() time.Time, t reactiveTarget, rec *storage.OAuthTokenRecord, b *RefreshBinding) (*client.Token, uint64, bool, error) {
	tok := tokenFromRecord(rec)
	refreshed := false
	var servedRev uint64
	now := clock()
	expired := !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt)

	if needsReactiveRefresh(rec, now) {
		if rec.RefreshToken == "" {
			if expired {
				return nil, 0, false, fmt.Errorf("%w: access token expired and no refresh token is stored", transport.ErrOAuthAuthorizationRequired)
			}
		} else {
			if hook := oauthBeforeRefreshDoHook; hook != nil {
				hook(t.name, t.binding)
			}
			newTok, newRev, _, err := DefaultRefreshCoordinator().DoServed(ctx, RefreshRequest{
				Key: t.key, Binding: t.binding, ServerName: t.name, ObservedRefreshToken: rec.RefreshToken,
				Trigger: RefreshTriggerReactive, Load: t.load, Refresh: b.Refresh,
				StaticClient: b.StaticClient, ClearClientAt: t.clearAt, Logger: b.Logger,
			})
			if afterRefreshFlightHook != nil {
				afterRefreshFlightHook()
			}
			if err != nil {
				// The flight may have taken a while: judge "still valid" by
				// the time it returned, not when this caller arrived.
				expired = !rec.ExpiresAt.IsZero() && !clock().Before(rec.ExpiresAt)
			}
			switch {
			case err == nil:
				// It can be the token of a row someone else stored meanwhile.
				if b.Check != nil {
					if err := b.stillAllowed(t.load, newTok.AccessToken); err != nil {
						return nil, 0, false, err
					}
				}
				tok = newTok
				servedRev = newRev
				refreshed = true
			case ctx.Err() != nil:
				return nil, 0, false, ctx.Err()
			case asIssuerChanged(err) != nil || isUnusableSignIn(err):
				// The access token belongs to the replaced authorization
				// server too, or to an unknown one, so it is not served even
				// while still valid.
				return nil, 0, false, fmt.Errorf("%w: %w", transport.ErrOAuthAuthorizationRequired, err)
			case !expired:
				// A logout (or a login) may have replaced the record while the
				// flight ran, or the flight learned which authorization server
				// this is: the pre-flight check does not count any more.
				if allowedErr := b.stillAllowed(t.load, rec.AccessToken); allowedErr != nil {
					return nil, 0, false, fmt.Errorf("%w (after a failed refresh: %w)", allowedErr, err)
				}
				// The current access token still works; keep serving it and
				// let the next request (or the proactive schedule) retry.
				if t.logger != nil {
					t.logger.Warn("OAuth refresh failed; access token still valid, continuing to use it",
						zap.Time("expires_at", rec.ExpiresAt), zap.Error(ScrubRefreshError(err)))
				}
			case errIsTerminal(err):
				return nil, 0, false, fmt.Errorf("%w: %w", transport.ErrOAuthAuthorizationRequired, err)
			case errors.Is(err, ErrTokenRefreshTransient):
				return nil, 0, false, err
			default:
				return nil, 0, false, fmt.Errorf("%w: %w", ErrTokenRefreshTransient, err)
			}
		}
	}

	out := *tok
	out.ExpiresAt = time.Time{}
	return &out, servedRev, refreshed, nil
}

// coordinatedMemoryTokenStore is the CLI in-memory token store (no BBolt).
// Once bound it refreshes through the RefreshCoordinator keyed by server name
// (Spec 113 FR-014); unbound it behaves like client.MemoryTokenStore.
type coordinatedMemoryTokenStore struct {
	serverName string
	mu         sync.Mutex // serializes the FR-006a compare-and-swap in SaveToken
	inner      *client.MemoryTokenStore
	binding    atomic.Pointer[RefreshBinding]
	// savedAt (UnixNano) is when the current token was saved. It is the
	// record's Updated time, from which needsReactiveRefresh estimates the
	// lifetime of short tokens; without it a 60 s token would be inside the
	// 5 min grace margin on every request.
	savedAt atomic.Int64
}

func newCoordinatedMemoryTokenStore(serverName string) *coordinatedMemoryTokenStore {
	return &coordinatedMemoryTokenStore{serverName: serverName, inner: client.NewMemoryTokenStore()}
}

func (m *coordinatedMemoryTokenStore) key() string { return "cli:" + m.serverName }

func (m *coordinatedMemoryTokenStore) bindRefresher(b *RefreshBinding) { m.binding.Store(b) }

func (m *coordinatedMemoryTokenStore) loadRecord() (*storage.OAuthTokenRecord, error) {
	tok, err := m.inner.GetToken(context.Background())
	if err != nil {
		return nil, err
	}
	return m.record(tok), nil
}

func (m *coordinatedMemoryTokenStore) record(tok *client.Token) *storage.OAuthTokenRecord {
	rec := recordFromToken(m.key(), m.serverName, tok)
	if ns := m.savedAt.Load(); ns != 0 {
		rec.Updated = time.Unix(0, ns)
	}
	return rec
}

// GetToken implements client.TokenStore.
func (m *coordinatedMemoryTokenStore) GetToken(ctx context.Context) (*client.Token, error) {
	if tok, ok := refreshProvenanceToken(ctx); ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return tok, nil // mcp-go's RefreshToken inside mcpproxy's own refresh
	}
	tok, err := m.inner.GetToken(ctx)
	if err != nil {
		return nil, err
	}
	b := m.binding.Load()
	if b == nil {
		return tok, nil
	}
	return reactiveToken(ctx, time.Now, reactiveTarget{key: m.key(), name: m.serverName, load: m.loadRecord},
		m.record(tok), b)
}

// SaveToken implements client.TokenStore.
func (m *coordinatedMemoryTokenStore) SaveToken(ctx context.Context, token *client.Token) error {
	m.mu.Lock()
	if gen, inFlight := FlightGeneration(ctx); inFlight {
		if cur, err := m.loadRecord(); err != nil || !GenerationMatches(cur, gen) {
			m.mu.Unlock()
			return nil // superseded by a newer grant (FR-006a)
		}
	}
	defer DefaultRefreshCoordinator().BeginTokenSaveFor(m.key(), commitview.CredentialBinding{})()
	err := m.inner.SaveToken(ctx, token)
	if err == nil {
		m.savedAt.Store(time.Now().UnixNano())
	}
	m.mu.Unlock()
	if err == nil {
		DefaultRefreshCoordinator().NoteTokenSavedFor(m.key(), commitview.CredentialBinding{})
	}
	return err
}

func recordFromToken(key, name string, tok *client.Token) *storage.OAuthTokenRecord {
	var scopes []string
	if tok.Scope != "" {
		scopes = strings.Split(tok.Scope, " ")
	}
	return &storage.OAuthTokenRecord{
		ServerName: key, DisplayName: name,
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.TokenType,
		ExpiresAt: tok.ExpiresAt, Scopes: scopes,
	}
}

// LoginClient is the client registration a login's code exchange used. A
// zero CallbackPort or empty RedirectURI keeps the stored value.
type LoginClient struct {
	ClientID     string
	ClientSecret string
	CallbackPort int
	RedirectURI  string
}

type loginClientKey struct{}

// WithLoginClient marks ctx as a login's code exchange that used lc: a token
// SaveToken persists under it is stored together with lc in one transaction.
// An empty lc.ClientID carries no registration and leaves the stored one.
func WithLoginClient(ctx context.Context, lc LoginClient) context.Context {
	return context.WithValue(ctx, loginClientKey{}, lc)
}

func loginClientFrom(ctx context.Context) (LoginClient, bool) {
	lc, ok := ctx.Value(loginClientKey{}).(LoginClient)
	return lc, ok && lc.ClientID != ""
}
