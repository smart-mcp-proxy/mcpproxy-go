package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qahooks"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// Spec 113 (113-a): OAuth refresh serialization. The reactive path (the token
// store mcp-go reads before every request) and the proactive path
// (RefreshOAuthTokenDirect) both run their refreshes as flights of
// oauth.DefaultRefreshCoordinator, with the same refresh function.

// isStaticOAuthClient reports whether the client id comes from oauth.client_id.
func (c *Client) isStaticOAuthClient() bool {
	return c.config != nil && c.config.OAuth != nil && c.config.OAuth.ClientID != ""
}

// staticClientSecret is oauth.client_secret (redacted from refresh errors).
func (c *Client) staticClientSecret() string {
	if c.config == nil || c.config.OAuth == nil {
		return ""
	}
	return c.config.OAuth.ClientSecret
}

// extraParamsClientID reports whether oauth.extra_params carries a client_id
// (injected into every token request by oauth.OAuthTransportWrapper).
func (c *Client) extraParamsClientID() bool {
	return c.extraParamValue("client_id") != ""
}

// extraParamValue returns oauth.extra_params[key] (case-insensitive key).
// OAuthTransportWrapper injects extra params into every token request, so a
// client_secret given there is a sent credential too.
func (c *Client) extraParamValue(key string) string {
	if c.config == nil || c.config.OAuth == nil {
		return ""
	}
	for k, v := range c.config.OAuth.ExtraParams {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// sentClientSecrets lists the configured and registered client credentials a
// token request through handler can carry, plus more, for removal from the text
// of its error.
func (c *Client) sentClientSecrets(handler *transport.OAuthHandler, more ...string) []string {
	return append(append(more, handler.GetClientSecret(), c.staticClientSecret()), c.extraParamCredentials()...)
}

// extraParamCredentials is the credential part of oauth.extra_params.
func (c *Client) extraParamCredentials() []string {
	if c.config == nil || c.config.OAuth == nil {
		return nil
	}
	return oauth.CredentialExtraParams(c.config.OAuth.ExtraParams)
}

// afterStoredDCRPersistHook, when set (tests only), runs after the stored-DCR
// refresh persisted its token and before the flight's final read.
var afterStoredDCRPersistHook func(server string)

// oauthRefreshFunc returns the one refresh function both triggers use (FR-003):
// mcp-go's handler.RefreshToken when the live handler has a client id (static
// clients, and DCR clients whose stored registration matches or is unknown),
// otherwise the stored DCR credentials. A refresh is never sent with an empty
// client_id.
func (c *Client) oauthRefreshFunc(handler *transport.OAuthHandler) oauth.RefreshFunc {
	return c.withRefreshReplay(c.oauthRefreshOnce(handler), func(ctx context.Context) (string, error) {
		metadata, err := handler.GetServerMetadata(ctx)
		if err != nil {
			return "", err
		}
		return metadata.TokenEndpoint, nil
	})
}

func (c *Client) oauthRefreshOnce(handler *transport.OAuthHandler) oauth.RefreshFunc {
	// Taken now: a reconnect may replace it while the refresh is running.
	source := c.issuerSource.Load()
	return func(ctx context.Context, rec *storage.OAuthTokenRecord) (*client.Token, error) {
		// Spec 116 PR4: live-QA park point (quickstart L4, -tags qa_hooks
		// only), then the early exit of a retired instance. The token
		// request itself runs on the instance's gated transport, which
		// refuses it too.
		if qahooks.ParkOAuth != nil {
			qahooks.ParkOAuth(c.config.Name)
		}
		if c.Gate().Retired() {
			return nil, dialgate.ErrRetired
		}
		handlerClientID := handler.GetClientID()
		switch {
		case handlerClientID != "" && (c.isStaticOAuthClient() || rec.ClientID == "" || rec.ClientID == handlerClientID),
			handlerClientID == "" && rec.ClientID == "" && c.extraParamsClientID():
			// The second case: a client id configured only through
			// oauth.extra_params is injected into the token request by
			// oauth.OAuthTransportWrapper, so the request is not sent with
			// an empty client_id.
			// Persists through the handler's token store, whose SaveToken
			// compare-and-swaps against the flight generation in ctx.
			// The endpoint is looked up first (the handler caches it), so
			// that a refresh that could not even find where to send its
			// request is not recorded as a failed token request (Spec 124
			// D5).
			metadata, metaErr := handler.GetServerMetadata(ctx)
			if metaErr != nil {
				return nil, oauth.MarkRefreshNotSent(fmt.Errorf("failed to get server metadata for %s: %w", c.config.Name, metaErr))
			} else if metadata == nil || metadata.TokenEndpoint == "" {
				return nil, oauth.MarkRefreshNotSent(fmt.Errorf("token endpoint not found in server metadata for %s", c.config.Name))
			}
			if err := c.ensureIssuerBound(source, handler, metadata, rec, true); err != nil {
				return nil, err
			}
			// mcp-go >= v1.3 refreshes only with issuer provenance. The row
			// was just checked against this metadata, by rules the library
			// does not know (target, overrides, the opt-out), so it gets the
			// issuer of the metadata it is using.
			sendCtx := c.markSend(oauth.WithRefreshProvenance(ctx, rec.RefreshToken, metadata.Issuer), handler, oauth.SendRefresh, metadata.TokenEndpoint,
				oauth.SentCredential{Name: "refresh_token", Value: rec.RefreshToken})
			tok, err := handler.RefreshToken(sendCtx, rec.RefreshToken)
			// mcp-go embeds the provider's error_description or raw body
			// in the error text; scrub it before it reaches logs/events.
			return tok, oauth.ScrubRefreshError(markIfRefused(err), c.sentClientSecrets(handler, rec.RefreshToken, rec.ClientSecret)...)
		case rec.ClientID != "" && c.storage != nil:
			return c.refreshWithStoredCredentials(ctx, source, handler, rec)
		default:
			return nil, oauth.ErrNoClientCredentials
		}
	}
}

// refreshWithStoredCredentials refreshes with the DCR client stored on the
// record and persists the result through one read-modify-write transaction
// that only applies while the stored grant is still the flight's generation
// (FR-006, FR-006a). It never writes back a record read before the network call.
func (c *Client) refreshWithStoredCredentials(ctx context.Context, source *issuerSource, handler *transport.OAuthHandler, rec *storage.OAuthTokenRecord) (*client.Token, error) {
	c.logger.Info("Using stored DCR credentials for token refresh",
		zap.String("server", c.config.Name),
		zap.String("client_id", rec.ClientID[:min(8, len(rec.ClientID))]+"..."))

	metadata, err := handler.GetServerMetadata(ctx)
	if err != nil {
		// No token request was sent: the activity log must not show this as
		// a failed refresh request (Spec 124 D5).
		return nil, oauth.MarkRefreshNotSent(fmt.Errorf("failed to get server metadata for %s: %w", c.config.Name, err))
	}
	if metadata.TokenEndpoint == "" {
		return nil, oauth.MarkRefreshNotSent(fmt.Errorf("token endpoint not found in server metadata for %s", c.config.Name))
	}

	if err := c.ensureIssuerBound(source, handler, metadata, rec, false); err != nil {
		return nil, err
	}

	newToken, err := c.refreshTokenWithStoredCredentials(ctx, metadata.TokenEndpoint, rec)
	if err != nil {
		return nil, err
	}

	serverKey := oauth.GenerateServerKey(c.config.Name, c.config.URL)
	gen, inFlight := oauth.FlightGeneration(ctx)
	discarded := false
	binding := c.CredentialBinding()
	// Spec 116 PR2b: bound to the instance's credential binding, so a
	// refresh of an instance a commit superseded persists nothing.
	oauth.BeforePersistHook(c.config.Name, binding)
	// See oauth.RefreshCoordinator.BeginTokenSaveFor (GH #1929).
	defer oauth.DefaultRefreshCoordinator().BeginTokenSaveFor(serverKey, binding)()
	if qahooks.ParkOAuthPersist != nil {
		qahooks.ParkOAuthPersist(c.config.Name)
	}
	var savedRec *storage.OAuthTokenRecord
	rtChanged := false
	written, err := c.storage.UpdateOAuthTokenIfBound(serverKey, c.config.Name, binding, func(cur *storage.OAuthTokenRecord) error {
		savedRec = cur
		if inFlight && !oauth.GenerationMatches(cur, gen) {
			discarded = true
			return storage.ErrSkipOAuthTokenUpdate
		}
		cur.AccessToken = newToken.AccessToken
		rtChanged = newToken.RefreshToken != "" && newToken.RefreshToken != cur.RefreshToken
		if newToken.RefreshToken != "" {
			cur.RefreshToken = newToken.RefreshToken
		}
		if newToken.TokenType != "" {
			cur.TokenType = newToken.TokenType
		}
		cur.ExpiresAt = newToken.ExpiresAt
		// Ensure DisplayName is set for legacy tokens that predate the DisplayName field.
		// Without this, CleanupOrphanedOAuthTokens could misclassify the token as orphaned.
		if cur.DisplayName == "" {
			cur.DisplayName = c.config.Name
		}
		return nil
	})
	if err != nil {
		oauth.LogTokenSave(ctx, c.oauthLogger(), c.config.Name, oauth.TokenSaveFailed, false)
		return nil, fmt.Errorf("failed to save refreshed token for %s: %w", c.config.Name, err)
	}

	refreshToken := newToken.RefreshToken
	if refreshToken == "" {
		refreshToken = rec.RefreshToken
	}
	tok := &client.Token{
		AccessToken:  newToken.AccessToken,
		RefreshToken: refreshToken,
		TokenType:    newToken.TokenType,
		ExpiresAt:    newToken.ExpiresAt,
	}
	if discarded {
		oauth.LogTokenSave(ctx, c.oauthLogger(), c.config.Name, oauth.TokenSaveSuperseded, false)
		c.logger.Info("Discarded a refresh result superseded by a newer grant",
			zap.String("server", c.config.Name))
		return tok, nil
	}
	if !written {
		oauth.LogTokenSave(ctx, c.oauthLogger(), c.config.Name, oauth.TokenSaveInstanceReplaced, false)
		c.logger.Info("Discarded a refreshed OAuth token for a server instance that was removed, replaced or reconfigured",
			zap.String("server", c.config.Name),
			zap.String("binding", binding.String()))
		return nil, fmt.Errorf("failed to save refreshed token for %s: %w", c.config.Name, oauth.ErrCredentialBindingStale)
	}

	// Sol r4 (#1621): report the revision this persist wrote (the record
	// passed to mutate carries it once written), so the flight serves this
	// record and a later same-access-token rewrite is not adopted.
	if savedRec != nil {
		oauth.NoteFlightSavedRevision(ctx, savedRec.Revision)
	}
	oauth.DefaultRefreshCoordinator().NoteTokenSavedFor(serverKey, binding)
	oauth.LogTokenSave(ctx, c.oauthLogger(), c.config.Name, oauth.TokenSaveSaved, rtChanged)
	oauth.GetTokenStoreManager().NotifyTokenSavedFor(c.config.Name, newToken.ExpiresAt, binding)
	if hook := afterStoredDCRPersistHook; hook != nil {
		hook(c.config.Name)
	}
	c.logger.Info("OAuth token refreshed via stored DCR credentials",
		zap.String("server", c.config.Name),
		zap.Time("new_expiry", newToken.ExpiresAt))
	return tok, nil
}

// oauthRefreshRequest builds the coordinator request for this server; the
// caller sets ObservedRefreshToken and Trigger.
//
// Spec 116 PR2b: the request carries the instance's credential binding, so
// it joins only flights of the same binding, loads only records written
// under it, and clears only the exact record the flight read.
func (c *Client) oauthRefreshRequest(serverKey string, handler *transport.OAuthHandler) oauth.RefreshRequest {
	binding := c.CredentialBinding()
	return oauth.RefreshRequest{
		Key:          serverKey,
		Binding:      binding,
		ServerName:   c.config.Name,
		Load:         func() (*storage.OAuthTokenRecord, error) { return c.storage.GetOAuthTokenBound(serverKey, binding) },
		Refresh:      c.oauthRefreshFunc(handler),
		StaticClient: c.isStaticOAuthClient(),
		ClearClientAt: func(rec *storage.OAuthTokenRecord) (bool, error) {
			return oauth.ClearClientIfBound(c.storage, serverKey, c.config.Name, binding, rec)
		},
		Logger: c.oauthLogger(),
	}
}

// bindOAuthRefresher binds the live mcp-go OAuth handler's refresh function to
// the token store handed to mcp-go (Spec 113 FR-002), so the store refreshes
// through the coordinator and mcp-go never runs its own unserialized refresh.
// It reads c.client without locking: callers hold c.mu (Connect paths) or own
// the client they just assigned.
func (c *Client) bindOAuthRefresher(oauthConfig *client.OAuthConfig) {
	if oauthConfig == nil || oauthConfig.TokenStore == nil {
		return
	}
	handler := extractOAuthHandler(c.client)
	if handler == nil {
		return
	}
	source := &issuerSource{handler: handler, config: oauthConfig}
	c.issuerSource.Store(source)
	c.signInRefused.Store(nil) // a new connection attempt checks again
	oauth.BindRefresher(oauthConfig.TokenStore, oauth.RefreshBinding{
		Refresh:      c.oauthRefreshFunc(handler),
		StaticClient: c.isStaticOAuthClient(),
		Check:        func(rec *storage.OAuthTokenRecord) error { return c.checkAccessToken(source, rec) },
		Logger:       c.oauthLogger(),
	})
}

// issuerSource pairs a live OAuth handler with the config it was built from,
// which holds the metadata snapshot the handler works with.
type issuerSource struct {
	handler *transport.OAuthHandler
	config  *client.OAuthConfig
}

// ensureIssuerBound allows a refresh of rec to be sent to metadata's server, or
// says why not (Spec 135 FR-009, FR-011). Call it after the metadata is
// loaded and right before the request. *rec may become the newly bound row.
// withSecrets: the request also carries the configured client secrets (FR-012).
func (c *Client) ensureIssuerBound(source *issuerSource, handler *transport.OAuthHandler, metadata *transport.AuthServerMetadata, rec *storage.OAuthTokenRecord, withSecrets bool) error {
	if c.storage == nil {
		return nil
	}
	check := c.issuerCheck()
	check.Secrets.TokenOrigin = oauth.EndpointOrigin(metadata.TokenEndpoint)
	var snap *oauth.Snapshot
	if source != nil {
		if source.handler != handler {
			return oauth.MarkRefreshNotSent(fmt.Errorf("the connection of %s was replaced while its token refresh started", c.config.Name))
		}
		snap = oauth.ConfigSnapshot(source.config)
	}
	if snap != nil {
		check.Current, check.Provisional = snap.Binding(), snap.Provisional()
	} else {
		// A handler this package did not build: its metadata is all there is.
		check.Current = storage.OAuthIssuerBinding{Issuer: metadata.Issuer, Target: metadata.Issuer, Source: string(oauth.IssuerSourceDiscovered)}
	}
	// The secrets are looked at first, so that a refusal binds nothing, and
	// recorded last, when the row does not stand in the way.
	var err error
	if withSecrets {
		err = c.ensureSecretsBound(check, false)
	}
	if err == nil {
		err = oauth.EnsureBound(c.storage, oauth.GenerateServerKey(c.config.Name, c.config.URL), c.config.Name, c.CredentialBinding(), rec, check)
	}
	if err == nil && withSecrets {
		err = c.ensureSecretsBound(check, true)
	}
	c.noteSignInRefused(err)
	return err
}

// ensureSecretsBound is oauth.EnsureSecretsBound for this server.
func (c *Client) ensureSecretsBound(check oauth.IssuerCheck, record bool) error {
	if c.storage == nil {
		return nil
	}
	return oauth.EnsureSecretsBound(c.storage, oauth.GenerateServerKey(c.config.Name, c.config.URL), c.config.Name, c.CredentialBinding(), check, record)
}

// secretsRefused returns why the configured client secrets cannot be used with
// the authorization server of snap, nil when nothing is known against it.
func (c *Client) secretsRefused(snap *oauth.Snapshot) error {
	if snap == nil {
		return nil
	}
	check := c.issuerCheck()
	check.Current, check.Provisional = snap.Binding(), snap.Provisional()
	check.Secrets.TokenOrigin = oauth.EndpointOrigin(snap.TokenEndpoint)
	return c.ensureSecretsBound(check, false)
}

// checkAccessToken decides whether the connection built from source may attach
// rec's access token to its requests. While the authorization server is not
// known (its metadata was unavailable), nothing speaks against the token.
func (c *Client) checkAccessToken(source *issuerSource, rec *storage.OAuthTokenRecord) error {
	if c.storage == nil {
		return nil
	}
	check := c.issuerCheck()
	if snap := oauth.ConfigSnapshot(source.config); snap != nil {
		check.Current, check.Provisional = snap.Binding(), snap.Provisional()
		check.Secrets.TokenOrigin = oauth.EndpointOrigin(snap.TokenEndpoint)
	}
	err := oauth.AccessTokenAllowed(c.storage, oauth.GenerateServerKey(c.config.Name, c.config.URL), c.config.Name, c.CredentialBinding(), rec, check)
	c.noteSignInRefused(err)
	if err == nil && !check.Current.IsZero() && !check.Provisional {
		// A sign-in bound before secrets were recorded: record them while it is
		// still there to say where they belong. The request carries no secret,
		// so the outcome does not matter to it.
		_ = c.ensureSecretsBound(check, true)
	}
	return err
}

// issuerCheck is the part of the check that comes from the configuration.
func (c *Client) issuerCheck() oauth.IssuerCheck {
	return oauth.IssuerCheck{
		Skip:    c.config.OAuth != nil && c.config.OAuth.SkipIssuerValidation != nil && *c.config.OAuth.SkipIssuerValidation,
		Secrets: storage.OAuthStaticSecrets{Values: oauth.ConfiguredClientSecrets(c.config.OAuth)},

		TokenEndpointConfigured: c.config.OAuth != nil && c.config.OAuth.TokenEndpoint != "",
	}
}

// noteSignInRefused keeps the reason of a refusal for the sign-in prompt, and
// forgets it once the stored sign-in passes again.
func (c *Client) noteSignInRefused(err error) {
	if refused := oauth.SignInRefused(err); refused != nil {
		c.signInRefused.Store(&refused)
		return
	}
	c.signInRefused.Store(nil)
}

// annotateCodeExchangeError applies the FR-009 one-re-registration rule to an
// authorization-code exchange failure of the login flow.
// handler is the OAuth handler that ran the exchange (its client id).
func (c *Client) annotateCodeExchangeError(handler *transport.OAuthHandler, err error) error {
	if err == nil {
		return nil
	}
	clientID := ""
	if handler != nil {
		clientID = handler.GetClientID()
	}
	return oauth.DefaultRefreshCoordinator().AnnotateCodeExchangeErrorFor(
		oauth.GenerateServerKey(c.config.Name, c.config.URL), c.CredentialBinding(), c.isStaticOAuthClient(), clientID, err)
}
