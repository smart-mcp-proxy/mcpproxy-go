package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// OAuthLoginService is the runtime half of the browser login for MCP clients
// (Spec 132): registration, the authorization request and its consent
// decision, the token endpoint's exchange and refresh, access-token
// authentication, and the admin revoke of one login.
//
// LOCK ORDER (one rule, no cycles). Every path that pairs a storage write with
// the in-memory request store takes the runtime's bindingWriteMu FIRST and the
// request store's own mutex second:
//
//		bindingWriteMu  ->  configCommitMu (Exchange only)  ->  mcplogin.Store.mu  ->  storage.Manager.mu
//
//	  - Exchange takes bindingWriteMu BEFORE calling Store.Consume, and its commit
//	    callback (which Consume runs under Store.mu) does NOT take bindingWriteMu
//	    again. That is why the callback may do the guard check and the storage
//	    commit: the lock above it is already held.
//	  - Revoke-client, forget-client and RevokeGrant hold bindingWriteMu (their
//	    own services take it) and then call Store.CancelForClient, the same order.
//	  - Approve holds bindingWriteMu while it validates the choice and calls
//	    Store.Approve, the same order.
//	  - The turn-off cancellation (beginDisable from the config commit) takes
//	    lifecycleMu and then Store.mu. It needs no bindingWriteMu: it is one
//	    in-memory step, atomic with Consume through Store.mu, and may run while the
//	    caller already holds bindingWriteMu (MutateConfig) or does not (reload).
//	  - Nothing holding Store.mu ever acquires bindingWriteMu (the commit callback
//	    never does), so the two cannot be taken in opposite orders.
//
// The switch-off boundary adds one lock, lifecycleMu, with the full order
//
//	bindingWriteMu -> configCommitMu -> lifecycleMu -> {Runtime.mu | Store.mu}
//
// BeginAuthorization holds lifecycleMu only across "Enabled() -> Store.Create"
// (Enabled reads Runtime.mu, Create takes Store.mu: both are leaves below it)
// and never takes bindingWriteMu, configCommitMu, storage or any disk I/O under
// it. The commit holds it from CancelAll until the new config is published, so
// a request admitted before the switch-off is created before CancelAll runs
// (and cancelled by it), and one admitted after sees the switch off. Exchange's
// commit callback holds Store.mu and reads Runtime.mu through the guard, but no
// path holds Runtime.mu and then waits for Store.mu or lifecycleMu.
//
// Approve's finalisation (final status check, activity row, event, redirect)
// runs under lifecycleMu taken AFTER bindingWriteMu, so a switch-off cannot
// interleave with it; it does one storage write (the activity row) under it, and
// the switch-off commit only waits for that. The lazy token key is created before
// reqMu is taken (auth.GetOrCreateHMACKey is atomic): reqMu is never held across
// I/O, so existingRequests (and the switch-off) never wait on it.
//
// THE EXCHANGE FENCE. A file reload commits without bindingWriteMu, so Exchange
// takes bindingWriteMu, then configCommitMu (the lock every config publication
// holds), then Store.mu and storage, reads ONE config snapshot inside that
// section and uses it for every check. Publication is thereby fenced: a config
// change completes before the exchange starts (its checks refuse) or starts after
// the grant is stored (an ordinary change over an existing login). It is safe
// because no path holding configCommitMu waits for bindingWriteMu (MutateConfig
// and GuardedApplyConfig take bindingWriteMu BEFORE the commit; no commit hook,
// publish hook or callback calls a service that takes it), and the commit path
// never calls Exchange or Store.Consume. Key creation, token minting, events and
// notifier callbacks stay outside the fence.
type OAuthLoginService struct {
	store   OAuthLoginStore
	hmacKey func() ([]byte, error)
	cfg     func() *config.Config
	guard   func() BindingGuard
	// activity writes a profile_change row; publish emits an SSE event.
	activity func(*storage.ActivityRecord) error
	publish  func(Event)
	now      func() time.Time
	mu       sync.Locker
	logger   *zap.Logger
	// commitLock is the lock every config publication holds (the runtime's
	// configCommitMu); nil in tests that build the service without a runtime.
	commitLock sync.Locker

	notifier BindingNotifier
	// policyBind is the runtime's Spec 149 binding step (ApplyPolicyBinding).
	policyBind func(*auth.AuthContext) *auth.AuthContext
	// adminAudit receives one record per login an administrator revokes
	// (Spec 133); nil writes none.
	adminAudit *adminAuditHolder

	// presence: see OAuthLoginDeps.Presence.
	presence func() map[string]time.Time

	// reqs is built on first use, because building it needs the token key and
	// creating that key writes a file: a default-off install must not.
	reqMu sync.Mutex
	reqs  *mcplogin.Store

	// lifecycleMu is the switch-off boundary (see the lock-order note): held
	// across "enabled check -> Store.Create" in BeginAuthorization and across
	// "CancelAll -> config published" in the commit.
	lifecycleMu sync.Mutex
	// test hooks, nil in production.
	testHookBeginAfterEnabled func()
	testHookApproveAfterStore func()
	testHookApproveFinalising func()
	testHookBeforeCommit      func()
	testHookBeforeRotateLock  func()
	testHookInRotate          func()

	// disableEpoch counts switch-offs (beginDisable); see DisableEpoch.
	disableEpoch atomic.Uint64

	everUsed  bool // positive results only
	everMu    sync.Mutex
	touchMu   sync.Mutex
	lastTouch map[string]time.Time
}

// OAuthLoginStore is the storage surface the service needs; *storage.Manager
// implements it.
type OAuthLoginStore interface {
	ListAgentTokens() ([]auth.AgentToken, error)
	GetAgentTokenByName(name string) (*auth.AgentToken, error)
	CreateOAuthRegistration(reg storage.OAuthRegistration) error
	GetOAuthRegistration(id string) (*storage.OAuthRegistration, error)
	MarkOAuthRegistrationAuthorized(id string, at time.Time) error
	CommitOAuthLogin(in storage.CommitLoginInput) (storage.OAuthGrant, error)
	GetOAuthGrant(id string) (*storage.OAuthGrant, error)
	ListOAuthGrants() ([]storage.OAuthGrant, error)
	ListOAuthGrantsForClient(clientID string) ([]storage.OAuthGrant, error)
	AuthenticateOAuthAccess(accessHash string, now time.Time) (*storage.OAuthGrant, error)
	RotateOAuthRefresh(grantID, presentedSecretHash, newRefreshHash, newRefreshPrefix, newAccessHash string, now time.Time, accessTTL, refreshTTL time.Duration) (storage.RefreshOutcome, storage.OAuthGrant, error)
	RevokeOAuthGrant(id, reason string, now time.Time) (bool, error)
	RevokeOAuthGrantReport(id, reason string, now time.Time) (*storage.RevokedLogin, error)
	ClientAuditName(clientID string) (ref string, idExplicit bool, err error)
	TouchOAuthGrant(id string, lastUsedAt time.Time, observedName string) error
	GetOAuthClientBinding(clientID string) (*storage.OAuthClientBinding, error)
	ListOAuthClientBindings() (map[string]storage.OAuthClientBinding, error)
	CurrentClientBinding(clientID string) (pin, mode string, found bool, err error)
	ClientBindingRevision(clientID string) (string, error)
	OAuthLoginEverUsed() (bool, error)
}

// Token lifetimes of a browser login (research R6).
const (
	OAuthAccessTokenTTL  = time.Hour
	OAuthRefreshTokenTTL = 30 * 24 * time.Hour
)

// OAuthLoginDeps wires an OAuthLoginService. Zero values are safe in tests:
// Now defaults to time.Now, Mu to a private mutex, Guard to the conservative
// evaluator, Logger to a no-op, Requests to a store built on first use.
type OAuthLoginDeps struct {
	Store    OAuthLoginStore
	HMACKey  func() ([]byte, error)
	Config   func() *config.Config
	Guard    func() BindingGuard
	Activity func(*storage.ActivityRecord) error
	Publish  func(Event)
	Now      func() time.Time
	Mu       sync.Locker
	Logger   *zap.Logger
	// Requests is the in-memory request and code store (tests inject one with
	// a fake clock).
	Requests *mcplogin.Store
	// ConfigCommitLock fences the token exchange against config publication
	// (see exchangeFenced). Nil is allowed.
	ConfigCommitLock sync.Locker
	// Presence returns when each MCP clientInfo.name was last seen by this
	// installation (onboarding state); nil is allowed. It only breaks a tie
	// between clients that one reported name matches.
	Presence func() map[string]time.Time
}

// NewOAuthLoginService builds the service.
func NewOAuthLoginService(d OAuthLoginDeps) *OAuthLoginService {
	s := &OAuthLoginService{
		store: d.Store, hmacKey: d.HMACKey, cfg: d.Config, guard: d.Guard, activity: d.Activity,
		publish: d.Publish, now: d.Now, mu: d.Mu, logger: d.Logger, reqs: d.Requests, commitLock: d.ConfigCommitLock, presence: d.Presence,
		lastTouch: map[string]time.Time{},
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.mu == nil {
		s.mu = &sync.Mutex{}
	}
	if s.guard == nil {
		s.guard = func() BindingGuard { return ConservativeBindingGuard{} }
	}
	if s.logger == nil {
		s.logger = zap.NewNop()
	}
	if s.cfg == nil {
		s.cfg = func() *config.Config { return nil }
	}
	return s
}

// OAuthLoginService returns the runtime's browser-login service (Spec 132).
func (r *Runtime) OAuthLoginService() *OAuthLoginService { return r.oauthLoginService }

// SetNotifier installs the live-session notifier (the server).
func (s *OAuthLoginService) SetNotifier(n BindingNotifier) { s.notifier = n }

// DisableEpoch is the number of times the feature was switched off since the
// process started. A request authenticated at an older epoch predates a
// switch-off, even when the feature is on again. A lock-free read.
func (s *OAuthLoginService) DisableEpoch() uint64 { return s.disableEpoch.Load() }

// Enabled reports whether the feature is on in the live configuration.
func (s *OAuthLoginService) Enabled() bool {
	c := s.cfg()
	return c != nil && c.MCPOAuthEnabled
}

// EverUsed reports whether a browser login was ever stored. Only a positive
// answer is cached: the marker is never cleared, a negative one can change. A
// storage read error answers true (fail closed, never cached).
func (s *OAuthLoginService) EverUsed() bool {
	s.everMu.Lock()
	defer s.everMu.Unlock()
	if s.everUsed {
		return true
	}
	used, err := s.store.OAuthLoginEverUsed()
	if err != nil {
		// Fail closed: an unreadable marker is read as "used", so a used and
		// switched-off install never falls back to the previous behaviour.
		s.logger.Warn("cannot read the browser-login marker; treating the feature as used", zap.Error(err))
		return true
	}
	s.everUsed = used
	return used
}

// requests returns the request store, building it on first use.
func (s *OAuthLoginService) requests() (*mcplogin.Store, error) {
	if st := s.existingRequests(); st != nil {
		return st, nil
	}
	// The key may be created on disk (atomically, see auth.GetOrCreateHMACKey):
	// do that OUTSIDE reqMu, so existingRequests, and with it the switch-off
	// path, never waits on key I/O. Then install the store under reqMu,
	// double-checked: two racing builders hold the same key.
	key, err := s.hmacKey()
	if err != nil {
		return nil, err
	}
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if s.reqs == nil {
		s.reqs = mcplogin.NewStore(key, s.now)
	}
	return s.reqs, nil
}

// existingRequests returns the request store when one was ever built.
func (s *OAuthLoginService) existingRequests() *mcplogin.Store {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	return s.reqs
}

// --- cancellation ------------------------------------------------------------

// CancelAll cancels every pending and approved-but-unconsumed request (the
// feature is being turned off). It takes the request store's mutex only (see
// the lock-order note): it may run under bindingWriteMu or without it.
func (s *OAuthLoginService) CancelAll(reason string) int {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.cancelAllLocked(reason, nil)
}

// beginDisable is the switch-off boundary: it takes the lifecycle lock, cancels
// every request and returns the release the caller runs AFTER the new config
// is visible. A BeginAuthorization either created its request before this ran
// (and it is cancelled here) or waits and then sees the switch off. The audit
// records of the approved requests go to out (nil records none).
func (s *OAuthLoginService) beginDisable(reason string, out *adminOutbox) (release func()) {
	s.lifecycleMu.Lock()
	// Pending and approved sign-in requests are cancelled here, before the new
	// configuration is published. If the publish then FAILS the feature stays on
	// and those requests stay cancelled: acceptable, the client starts again.
	s.cancelAllLocked(reason, out)
	return s.lifecycleMu.Unlock
}

// disablePublished counts a switch-off once the disabled configuration is
// visible. The commit calls it after a SUCCESSFUL publish only (a failed one
// leaves the feature on and must not end live streams). A request that
// authenticated under the previous, enabled configuration therefore captured an
// epoch lower than the one read after this point, even across a quick off -> on.
// An atomic, read without any lock.
func (s *OAuthLoginService) disablePublished() { s.disableEpoch.Add(1) }

// cancelAllLocked snapshots the pending ids and cancels everything in one
// request-store critical section (s.lifecycleMu held).
func (s *OAuthLoginService) cancelAllLocked(reason string, out *adminOutbox) int {
	reqs := s.existingRequests()
	if reqs == nil {
		return 0
	}
	pending, approved, n := reqs.CancelAllReport()
	if out != nil {
		for _, c := range approved {
			s.recordLoginDecision(out, audit.ActionLoginCancel, c.RequestID, c.ClientID, c.At)
		}
	}
	for _, id := range pending {
		s.publishDecided(id, string(mcplogin.StatusCancelled))
	}
	if n > 0 {
		s.logger.Info("cancelled browser sign-in requests", zap.Int("count", n), zap.String("reason", reason))
	}
	return n
}

// CancelForClient cancels the pending and approved requests that target the
// client, by address or by decision. Callers hold bindingWriteMu (revoke and
// forget run under it), so an exchange either completed before them or finds
// its request cancelled. It returns the audit records (Spec 133) of the
// approved requests among them; the caller writes them after its locks.
func (s *OAuthLoginService) CancelForClient(clientID string) []AdminRecord {
	reqs := s.existingRequests()
	if reqs == nil {
		return nil
	}
	var ids []string
	for _, p := range reqs.ListPending() {
		if p.PathClient == clientID {
			ids = append(ids, p.ID)
		}
	}
	approved, _ := reqs.CancelForClientReport(clientID)
	for _, id := range ids {
		s.publishDecided(id, string(mcplogin.StatusCancelled))
	}
	out := adminOutbox{}
	for _, c := range approved {
		s.recordLoginDecision(&out, audit.ActionLoginCancel, c.RequestID, c.ClientID, c.At)
	}
	return out.recs
}

func (s *OAuthLoginService) publishDecided(requestID, status string) {
	if s.publish != nil {
		s.publish(newEvent(EventTypeOAuthAuthorizationDecided, map[string]any{"request_id": requestID, "status": status}))
	}
}

// --- registration --------------------------------------------------------------

// ErrOAuthFeatureDisabled is the refusal of a public entry point while browser
// login is off. The HTTP layer maps it to 404.
var ErrOAuthFeatureDisabled = errors.New("browser login is disabled")

// canonicalResource is THE resource identity: a resource that parses as an
// OAuth address on origin becomes origin + mcplogin.ResourcePath(client) (no
// trailing slash); anything else is returned unchanged, so it matches nothing.
// Stored and compared in this form everywhere.
func canonicalResource(origin, resource string) string {
	if clientID, _, ok := mcplogin.ParseResource(origin, resource); ok {
		return origin + mcplogin.ResourcePath(clientID)
	}
	return resource
}

// Register validates an RFC 7591 request and stores a pending registration.
// The first return is the 201 body; the second a refusal shaped for the
// client; the third an internal failure.
func (s *OAuthLoginService) Register(ctx context.Context, req mcplogin.RegistrationRequest) (map[string]any, *mcplogin.RegError, error) {
	if !s.Enabled() {
		return nil, nil, ErrOAuthFeatureDisabled // the HTTP layer answers 404; nothing is written
	}
	reg, regErr := mcplogin.ValidateRegistration(req)
	if regErr != nil {
		return nil, regErr, nil
	}
	id, err := mcplogin.NewClientID()
	if err != nil {
		return nil, nil, err
	}
	reg.ClientID = id
	now := s.now().UTC()
	if err := s.store.CreateOAuthRegistration(storage.OAuthRegistration{
		ClientID: id, ReportedName: reg.ClientName, RedirectURIs: reg.RedirectURIs,
		SoftwareID: reg.SoftwareID, SoftwareVersion: reg.SoftwareVersion,
		TokenEndpointAuthMethod: reg.TokenEndpointAuthMethod, GrantTypes: reg.GrantTypes, CreatedAt: now,
	}); err != nil {
		return nil, nil, err
	}
	s.adminAudit.record(ctx, AdminRecord{
		At: now, Action: audit.ActionLoginRegister, Target: audit.LoginRegistrationTarget(id),
		Decider: &Decider{Kind: DeciderAnonymous},
	})
	return reg.Response(now), nil, nil
}

// --- tokens ----------------------------------------------------------------------

// TokenInput is a token request, after the HTTP layer parsed the form. Origin
// is the origin of THIS request (mcplogin.Origin).
type TokenInput struct {
	Origin       string
	Code         string
	RedirectURI  string
	ClientID     string // the registration's client_id
	CodeVerifier string
	RefreshToken string
	Resource     string
}

// TokenResult is a successful token answer.
type TokenResult struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

// Token error codes (contracts/oauth-endpoints.md).
const (
	TokenErrInvalidGrant  = "invalid_grant"
	TokenErrInvalidTarget = "invalid_target"
	TokenErrServer        = "server_error"
)

// TokenError is a refusal of the token endpoint: always 400 except
// server_error. Descriptions are deliberately uniform: they never tell which
// check failed.
type TokenError struct {
	Code        string
	Description string
}

func (e *TokenError) Error() string { return e.Code + ": " + e.Description }

var (
	errInvalidGrant  = &TokenError{Code: TokenErrInvalidGrant, Description: "the grant is invalid, expired or revoked"}
	errInvalidTarget = &TokenError{Code: TokenErrInvalidTarget, Description: "the resource does not match the approved one"}
	errTokenServer   = &TokenError{Code: TokenErrServer, Description: "the server could not complete the request"}
)

// errExchangeRefused is how an exchange re-check says "invalid_grant".
var errExchangeRefused = errors.New("oauth exchange refused")

// newTokenSet mints the access and refresh tokens of a grant.
type tokenSet struct {
	access, refresh                        string
	accessHash, refreshHash, refreshPrefix string
	displayPrefix                          string
}

func newTokenSet(key []byte, grantID string) (*tokenSet, error) {
	access, err := mcplogin.NewAccessToken()
	if err != nil {
		return nil, err
	}
	refresh, secret, err := mcplogin.NewRefreshToken(key, grantID)
	if err != nil {
		return nil, err
	}
	return &tokenSet{
		access: access, refresh: refresh,
		accessHash:    mcplogin.HashSecret(key, mcplogin.KindAccess, access),
		refreshHash:   mcplogin.HashSecret(key, mcplogin.KindRefresh, secret),
		refreshPrefix: mcplogin.DisplayPrefix(refresh),
		displayPrefix: mcplogin.DisplayPrefix(access),
	}, nil
}

func (t *tokenSet) result() TokenResult {
	return TokenResult{
		AccessToken: t.access, TokenType: "Bearer", ExpiresIn: int(OAuthAccessTokenTTL / time.Second),
		RefreshToken: t.refresh,
	}
}

// Exchange is the authorization-code grant. It is where the login is STORED
// (research R15): the request's origin is compared with the stored issuer
// first (a mismatch consumes nothing), then, under bindingWriteMu and the
// request store's single-use boundary, the PKCE verifier, client, redirect URI
// and resource are checked, the guard is re-run over the decided candidate and
// storage.CommitOAuthLogin re-checks the registration, the new-client id and
// the binding revision in one transaction. Any failed check answers
// invalid_grant (invalid_target for a resource mismatch) with nothing stored.
func (s *OAuthLoginService) Exchange(ctx context.Context, in TokenInput) (TokenResult, *TokenError) {
	// Advisory early exit: a disabled install must not create a key file. The
	// authoritative check is made on the one config snapshot taken below.
	if !s.Enabled() {
		return TokenResult{}, errInvalidGrant
	}
	// Everything that may touch the key file or mint secrets happens BEFORE the
	// config-commit lock is taken.
	reqs, err := s.requests()
	if err != nil {
		s.logger.Error("browser login: cannot build the request store", zap.Error(err))
		return TokenResult{}, errTokenServer
	}
	key, err := s.hmacKey()
	if err != nil {
		s.logger.Error("browser login: cannot read the token key", zap.Error(err))
		return TokenResult{}, errTokenServer
	}
	grantID, err := mcplogin.NewGrantID()
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	ts, err := newTokenSet(key, grantID)
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	// Events and notifier callbacks run after every lock is released.
	var after []func()
	res, terr := s.exchangeFenced(ctx, in, reqs, ts, grantID, &after)
	for _, f := range after {
		f()
	}
	return res, terr
}

// exchangeFenced is the part of Exchange that runs inside the fence:
// bindingWriteMu, then configCommitMu (the lock every config publication,
// including a file reload, holds), then the request store and storage. With
// publication fenced a config change either completed before the exchange
// started (its checks see it and refuse) or starts after the grant is stored (an
// ordinary config change over an existing login, covered by the funnel's guard
// and repin logic). ONE config snapshot is read inside the fence and used for
// every check of this exchange.
func (s *OAuthLoginService) exchangeFenced(ctx context.Context, in TokenInput, reqs *mcplogin.Store, ts *tokenSet, grantID string, after *[]func()) (TokenResult, *TokenError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLock != nil {
		s.commitLock.Lock()
		defer s.commitLock.Unlock()
	}
	cfg := s.cfg()
	if cfg == nil || !cfg.MCPOAuthEnabled {
		return TokenResult{}, errInvalidGrant
	}

	var (
		grant   storage.OAuthGrant
		decided mcplogin.Decision
		target  bool
		report  storage.CommitLoginReport
		burned  string // the request whose code this exchange consumed, and when
		burnAt  time.Time
	)
	commit := func(req mcplogin.Request) (string, error) {
		decided, burned, burnAt = req.Decision, req.ID, s.now()
		// (the origin was already compared inside the store, before consumption)
		if !mcplogin.VerifyS256(in.CodeVerifier, req.CodeChallenge) ||
			in.ClientID != req.RegistrationID || in.RedirectURI != req.RedirectURI {
			return "", errExchangeRefused
		}
		if in.Resource != "" && canonicalResource(in.Origin, in.Resource) != req.Resource {
			target = true
			return "", errExchangeRefused
		}
		now := s.now().UTC()
		// A new client's profile must still exist: a later profile of the same
		// name must never apply silently to a decision made about another one.
		if req.Decision.NewClient && req.Decision.Profile != "" && !profileConfigured(cfg, req.Decision.Profile) {
			s.writeDecisionRow(ctx, profile.ChangeDeny, req, "profile_gone", now)
			return "", errExchangeRefused
		}
		if err := s.recheckGuard(cfg, req.Decision); err != nil {
			s.writeDecisionRow(ctx, profile.ChangeDeny, req, "guard", now)
			return "", errExchangeRefused
		}
		if h := s.testHookBeforeCommit; h != nil {
			h()
		}
		stored, err := s.store.CommitOAuthLogin(storage.CommitLoginInput{
			Grant: storage.OAuthGrant{
				GrantID: grantID, RegistrationID: req.RegistrationID, Client: req.Decision.ClientID,
				RedirectURI: req.RedirectURI, Resource: req.Resource, Issuer: req.Issuer,
				RefreshHash: ts.refreshHash, RefreshPrefix: ts.refreshPrefix, AccessHash: ts.accessHash,
				AccessExpiresAt: now.Add(OAuthAccessTokenTTL), RefreshExpiresAt: now.Add(OAuthRefreshTokenTTL),
				ApprovedAt: now, ApprovedBy: storage.OAuthActor{Kind: req.Decision.ActorKind, Name: req.Decision.ActorName},
				DisplayPrefix: ts.displayPrefix,
			},
			Client: req.Decision.ClientID, NewClient: req.Decision.NewClient,
			Pin: req.Decision.Profile, Mode: req.Decision.Mode, DisplayName: req.Decision.DisplayName,
			ExpectedBindingRevision: req.Decision.BindingRevision, ReplaceGrantID: req.Decision.ReplaceGrantID, Now: now,
			Report: &report,
		})
		if err != nil {
			reason := ""
			switch {
			case errors.Is(err, storage.ErrOAuthBindingChanged):
				reason = "binding_changed"
			case errors.Is(err, storage.ErrOAuthClientExists):
				reason = "client_exists"
			case errors.Is(err, storage.ErrOAuthRegistrationGone):
				reason = "registration_gone"
			}
			if reason == "" {
				return "", err // a storage failure: not a refusal
			}
			s.writeDecisionRow(ctx, profile.ChangeDeny, req, reason, now)
			return "", errExchangeRefused
		}
		grant = stored
		return grantID, nil
	}

	// The store compares the origin with the issuer kept on the code (also on
	// its tombstone) BEFORE consumption and replay handling.
	req, replayedGrant, err := reqs.ConsumeAt(in.Code, in.Origin, commit)
	switch {
	case err == nil:
	case errors.Is(err, mcplogin.ErrCodeOriginMismatch):
		return TokenResult{}, errInvalidGrant
	case errors.Is(err, mcplogin.ErrCodeReused):
		// A code presented again inside the tombstone window revokes the login
		// it produced. An empty grant id means the first presentation stored
		// nothing: there is nothing to revoke.
		*after = append(*after, s.revokeReplayedCode(ctx, replayedGrant)...)
		return TokenResult{}, errInvalidGrant
	default:
		if burned != "" {
			// Nothing was stored, but the approved code no longer works.
			*after = append(*after, func() { s.recordExchangeFailed(ctx, burned, decided.ClientID, burnAt) })
		}
		if target {
			return TokenResult{}, errInvalidTarget
		}
		if errors.Is(err, errExchangeRefused) || errors.Is(err, mcplogin.ErrCodeUnknown) {
			return TokenResult{}, errInvalidGrant
		}
		s.logger.Error("browser login: token exchange failed", zap.Error(err))
		return TokenResult{}, errTokenServer
	}

	s.writeGrantRow(ctx, profile.ChangeIssue, grant, decided, "")
	*after = append(*after, func() {
		s.recordLoginIssue(ctx, req, grant, report)
		s.publishGrantChanged(grant, profile.ChangeIssue, req.Decision.Profile)
		if s.notifier != nil && decided.ReplaceGrantID != "" {
			s.notifier.NotifyBindingChanged(auth.ClientTokenName(grant.Client))
		}
	})
	return ts.result(), nil
}
