//go:build server

package broker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"go.uber.org/zap"
)

// defaultStateTTL bounds how long a pending connect flow may sit between the
// authorize redirect and the callback. After this window the state is rejected
// and garbage-collected (confused-deputy / replay hardening, FR-011).
const defaultStateTTL = 10 * time.Minute

// connectFlowObtainedVia tags credentials acquired through the per-user OAuth
// connect flow (Path B). It distinguishes them from token-exchange creds in
// the store and in audit output (FR-012).
const connectFlowObtainedVia = "connect_flow"

// ConnectorConfig is the resolved, per-upstream configuration the OAuthConnector
// needs to drive a standard authorization-code + PKCE flow against an upstream
// authorization server. It is assembled by callers (the REST layer, T8) from
// the per-server config.AuthBrokerConfig plus the gateway's own callback URL.
type ConnectorConfig struct {
	// ServerName / ServerURL identify the upstream and derive the store's
	// serverKey via oauth.GenerateServerKey (matches the existing scheme).
	ServerName string
	ServerURL  string
	// AuthorizationEndpoint is the upstream AS authorize URL the user is
	// redirected to for consent.
	AuthorizationEndpoint string
	// Issuer is the upstream AS issuer identifier, compared with the iss
	// parameter of the callback (Spec 135 US7). Empty: nothing to compare.
	Issuer string
	// TokenEndpoint is the upstream AS token URL used to exchange the auth code
	// and to refresh.
	TokenEndpoint string
	// ClientID / ClientSecret authenticate the gateway to the upstream AS. A
	// public client may leave ClientSecret empty (PKCE still protects the code).
	ClientID     string
	ClientSecret string
	// Scopes requested from the upstream AS.
	Scopes []string
	// RedirectURI is the gateway's own callback URL registered with the AS.
	RedirectURI string
	// Resource is the optional RFC 8707 audience the resulting token is scoped
	// to.
	Resource string
}

// validate checks the fields required to drive a connect flow.
func (c ConnectorConfig) validate() error {
	switch {
	case c.AuthorizationEndpoint == "":
		return fmt.Errorf("oauth connector: authorization_endpoint is required")
	case c.TokenEndpoint == "":
		return fmt.Errorf("oauth connector: token_endpoint is required")
	case c.ClientID == "":
		return fmt.Errorf("oauth connector: client_id is required")
	case c.RedirectURI == "":
		return fmt.Errorf("oauth connector: redirect_uri is required")
	}
	return nil
}

// pendingFlow tracks one in-flight connect flow between the authorize redirect
// and the callback. It binds the opaque state to the initiating user and the
// PKCE verifier so the callback can be matched back to its initiator
// (per-user state tracking, FR-011).
type pendingFlow struct {
	userID    string
	verifier  string
	createdAt time.Time
}

// OAuthConnector implements Path B of spec 074: a per-user, authorization-code
// + PKCE connect flow against an upstream authorization server that does not
// support token exchange. It issues authorize URLs, handles callbacks, persists
// the resulting per-user upstream credential encrypted (ObtainedVia=connect_flow),
// and refreshes transparently via the refresh token.
//
// One connector instance serves a single upstream; the store, however, is
// shared and isolates records per user.
type OAuthConnector struct {
	store     CredentialStore
	cfg       ConnectorConfig
	serverKey string
	client    *http.Client
	logger    *zap.Logger
	audit     AuditSink

	mu      sync.Mutex
	pending map[string]*pendingFlow

	// now and stateTTL are injectable for tests.
	now      func() time.Time
	stateTTL time.Duration
}

// NewOAuthConnector builds a connector for one upstream. It returns an error if
// the configuration is missing fields required to run a connect flow. A nil
// audit sink disables audit emission (no-op).
func NewOAuthConnector(store CredentialStore, cfg ConnectorConfig, logger *zap.Logger, audit AuditSink) (*OAuthConnector, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	if audit == nil {
		audit = nopAuditSink{}
	}
	return &OAuthConnector{
		store:     store,
		cfg:       cfg,
		serverKey: oauth.GenerateServerKey(cfg.ServerName, cfg.ServerURL),
		client:    &http.Client{Transport: oauth.GuardedTransport(nil), Timeout: 30 * time.Second, CheckRedirect: oauth.CredentialCheckRedirect},
		logger:    logger.Named("oauth-connector").With(zap.String("server", cfg.ServerName)),
		audit:     audit,
		pending:   make(map[string]*pendingFlow),
		now:       time.Now,
		stateTTL:  defaultStateTTL,
	}, nil
}

// emitConnect records a secret-free connect-flow audit event (spec 074 T10). An
// empty reason marks success; a non-empty reason marks failure. The reason is a
// fixed, coarse label chosen by the caller — never a raw upstream error body —
// so the audit log never captures secret material (FR-029).
func (c *OAuthConnector) emitConnect(ctx context.Context, userID, reason string) {
	ev := AuditEvent{
		UserID:     userID,
		ServerName: c.cfg.ServerName,
		Method:     AuditMethodConnect,
		Action:     AuditActionConnect,
		Outcome:    AuditOutcomeSuccess,
		RequestID:  auditRequestID(ctx),
	}
	if reason != "" {
		ev.Outcome = AuditOutcomeFailure
		ev.Reason = reason
	}
	c.audit.RecordBrokerEvent(ctx, ev)
}

// ServerKey returns the store key this connector persists credentials under.
func (c *OAuthConnector) ServerKey() string { return c.serverKey }

// HasPendingFlow reports whether this connector currently holds at least one
// in-flight connect flow (a state issued by BuildAuthorizationURL and not yet
// consumed by Complete/Deny or expired). A cache that evicts connectors by
// age alone can drop one mid-flow out from under its user, turning their
// upcoming callback into a spurious invalid-state failure; callers use this
// to prefer evicting an idle connector instead (cross-review round 8, chunk 3
// P2).
func (c *OAuthConnector) HasPendingFlow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gcExpiredLocked()
	return len(c.pending) > 0
}

// BuildAuthorizationURL starts a connect flow for userID. It generates a PKCE
// verifier/challenge and an opaque state, records the pending flow, and returns
// the upstream authorize URL (to which the gateway redirects the user) plus the
// state token. Explicit per-user consent at the AS plus the unguessable state
// is the confused-deputy avoidance required by FR-011.
func (c *OAuthConnector) BuildAuthorizationURL(userID string) (authURL, state string, err error) {
	if userID == "" {
		return "", "", fmt.Errorf("oauth connector: userID is required")
	}
	verifier, err := randomURLSafe(32)
	if err != nil {
		return "", "", fmt.Errorf("oauth connector: generate verifier: %w", err)
	}
	state, err = randomURLSafe(32)
	if err != nil {
		return "", "", fmt.Errorf("oauth connector: generate state: %w", err)
	}
	challenge := codeChallengeS256(verifier)

	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.cfg.ClientID},
		"redirect_uri":          {c.cfg.RedirectURI},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if len(c.cfg.Scopes) > 0 {
		params.Set("scope", strings.Join(c.cfg.Scopes, " "))
	}
	if c.cfg.Resource != "" {
		params.Set("resource", c.cfg.Resource)
	}

	sep := "?"
	if strings.Contains(c.cfg.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	authURL = c.cfg.AuthorizationEndpoint + sep + params.Encode()
	if err := oauth.CheckAuthorizationURL(authURL, c.cfg.AuthorizationEndpoint, c.cfg.ClientID); err != nil {
		return "", "", fmt.Errorf("oauth connector: %w", err)
	}

	c.mu.Lock()
	c.gcExpiredLocked()
	c.pending[state] = &pendingFlow{userID: userID, verifier: verifier, createdAt: c.now()}
	c.mu.Unlock()
	return authURL, state, nil
}

// CheckIssuer applies RFC 9207 to a callback query when the operator named the
// issuer (Spec 135 US7): a present iss must equal it exactly. An absent one is
// accepted, because static config cannot say that the server sends it. Callers
// run it before they report the response's error or exchange its code.
func (c *OAuthConnector) CheckIssuer(q url.Values) error {
	if c.cfg.Issuer == "" {
		return nil
	}
	_, err := oauth.DecideAuthorizationResponseIssuer(q, oauth.ExpectedIssuer{
		Issuer: c.cfg.Issuer,
		Source: oauth.IssuerSourceConfigured,
	}, false)
	return err
}

// Complete handles a successful callback. It validates state (must be a known,
// unexpired, one-time pending flow), exchanges the code for an upstream token
// using the bound PKCE verifier, and stores the per-user credential encrypted
// with ObtainedVia=connect_flow. The state is consumed regardless of outcome so
// it cannot be replayed.
func (c *OAuthConnector) Complete(ctx context.Context, state, code string) (*UpstreamCredential, error) {
	flow, err := c.consume(state)
	if err != nil {
		// State unknown/expired: the user is not yet identified for attribution.
		c.emitConnect(ctx, "", "invalid or expired state")
		return nil, err
	}
	if code == "" {
		c.emitConnect(ctx, flow.userID, "missing authorization code")
		return nil, fmt.Errorf("oauth connector: empty authorization code")
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.cfg.RedirectURI},
		"client_id":     {c.cfg.ClientID},
		"code_verifier": {flow.verifier},
	}
	tok, err := c.postToken(ctx, form, code, flow.verifier)
	if err != nil {
		c.emitConnect(ctx, flow.userID, "token endpoint exchange failed")
		return nil, err
	}

	cred := c.credentialFromToken(tok, "")
	if err := c.store.Put(flow.userID, c.serverKey, cred); err != nil {
		c.emitConnect(ctx, flow.userID, "credential persistence failed")
		return nil, fmt.Errorf("oauth connector: persist credential: %w", err)
	}
	c.logger.Info("stored per-user upstream credential via connect flow",
		zap.String("user_id", flow.userID))
	c.emitConnect(ctx, flow.userID, "")
	return cred, nil
}

// Deny handles a denied or failed callback (e.g. the AS returned
// error=access_denied). It clears the pending flow and stores nothing.
func (c *OAuthConnector) Deny(state, reason string) error {
	c.mu.Lock()
	var userID string
	if f, ok := c.pending[state]; ok {
		userID = f.userID
	}
	delete(c.pending, state)
	c.mu.Unlock()
	c.logger.Info("connect flow denied by user", zap.String("reason", reason))
	// reason is the AS-supplied error code (e.g. "access_denied") — secret-free.
	c.emitConnect(context.Background(), userID, "connect denied: "+reason)
	return nil
}

// oauthTokenResponse is the subset of the OAuth token endpoint response we
// consume.
type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// postToken sends a form-encoded request to the upstream token endpoint and
// decodes the response. The gateway authenticates with client_secret when set.
func (c *OAuthConnector) postToken(ctx context.Context, form url.Values, code, verifier string) (*oauthTokenResponse, error) {
	if c.cfg.ClientSecret != "" {
		form.Set("client_secret", c.cfg.ClientSecret)
	}
	ctx = oauth.WithTokenSend(ctx, oauth.SendExchange, c.cfg.TokenEndpoint, c.cfg.ClientID, c.cfg.ClientSecret,
		oauth.SentCredential{Name: "code", Value: code}, oauth.SentCredential{Name: "code_verifier", Value: verifier})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("oauth connector: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		// *url.Error quotes the configured URL with its query, and the callback
		// handler logs this error.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("oauth connector: token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("oauth connector: read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, sanitizedTokenEndpointError(resp.StatusCode, body)
	}

	var tok oauthTokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("oauth connector: parse token response: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("oauth connector: token response missing access_token")
	}
	return &tok, nil
}

// tokenErrorResponse is the OAuth 2.0 error body (RFC 6749 §5.2). Only the
// machine-readable error code is ever surfaced; error_description may reflect
// caller-supplied input and is treated as untrusted (never returned to callers).
type tokenErrorResponse struct {
	ErrorCode        string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// rfc6749TokenErrorCodes is the closed set of error codes a token endpoint may
// legitimately return per RFC 6749 §5.2. Any value outside this set is treated
// as untrusted AS-controlled free text (which could echo secrets or caller
// input) and is dropped rather than surfaced.
var rfc6749TokenErrorCodes = map[string]struct{}{
	"invalid_request":        {},
	"invalid_client":         {},
	"invalid_grant":          {},
	"unauthorized_client":    {},
	"unsupported_grant_type": {},
	"invalid_scope":          {},
}

// sanitizedTokenEndpointError maps a non-200 token-endpoint response onto a safe
// error that names only the HTTP status and, when present, an allowlisted OAuth
// error code. The raw response body and error_description are deliberately
// dropped: a malicious or misconfigured authorization server can embed access
// tokens, refresh tokens, client details, or echoed request data there, and
// that error string is logged on the connect path (FR-029 / SC-005).
func sanitizedTokenEndpointError(status int, body []byte) error {
	var te tokenErrorResponse
	_ = json.Unmarshal(body, &te)
	if _, ok := rfc6749TokenErrorCodes[te.ErrorCode]; ok {
		return fmt.Errorf("oauth connector: token endpoint returned %d, error %q", status, te.ErrorCode)
	}
	return fmt.Errorf("oauth connector: token endpoint returned %d", status)
}

// credentialFromToken maps a token response into a stored UpstreamCredential.
// fallbackRefresh is used when the response omits a refresh token (so a
// non-rotating AS does not drop the user's refresh capability).
func (c *OAuthConnector) credentialFromToken(tok *oauthTokenResponse, fallbackRefresh string) *UpstreamCredential {
	tokenType := tok.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	refresh := tok.RefreshToken
	if refresh == "" {
		refresh = fallbackRefresh
	}
	var expiresAt time.Time
	if tok.ExpiresIn > 0 {
		expiresAt = c.now().Add(time.Duration(tok.ExpiresIn) * time.Second).UTC()
	}
	var scopes []string
	if tok.Scope != "" {
		scopes = strings.Fields(tok.Scope)
	}
	return &UpstreamCredential{
		Type:         "oauth2",
		AccessToken:  tok.AccessToken,
		RefreshToken: refresh,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
		TokenType:    tokenType,
		Audience:     c.cfg.Resource,
		ObtainedVia:  connectFlowObtainedVia,
		UpdatedAt:    c.now().UTC(),
	}
}

// consume validates and removes a pending flow by state. It rejects unknown and
// expired states; a returned flow has been deleted so state is single-use.
func (c *OAuthConnector) consume(state string) (*pendingFlow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	flow, ok := c.pending[state]
	if !ok {
		return nil, fmt.Errorf("oauth connector: unknown or already-used state")
	}
	delete(c.pending, state)
	if c.now().Sub(flow.createdAt) > c.stateTTL {
		return nil, fmt.Errorf("oauth connector: state expired")
	}
	return flow, nil
}

// gcExpiredLocked drops expired pending flows. Caller holds c.mu.
func (c *OAuthConnector) gcExpiredLocked() {
	cutoff := c.now().Add(-c.stateTTL)
	for k, v := range c.pending {
		if v.createdAt.Before(cutoff) {
			delete(c.pending, k)
		}
	}
}

// randomURLSafe returns nBytes of cryptographically-random data, base64url
// (no padding) encoded — suitable for PKCE verifiers and opaque state tokens.
func randomURLSafe(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// codeChallengeS256 computes the PKCE S256 challenge for a verifier.
func codeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
