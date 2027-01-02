package core

import (
	"context"
	"net/url"
	"testing"
	"time"

	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

const configuredSecret = "configured-secret"

// pointAt gives r's server, in the same database, an OAuth block with the
// given secret and the authorization server as.
func (r *issuerRig) pointAt(t *testing.T, as *rotatingAuthServer, mutate func(*config.OAuthConfig)) {
	t.Helper()
	sc := *r.c.config
	block := *sc.OAuth
	block.AuthServerMetadataURL = as.srv.URL + "/.well-known/oauth-authorization-server"
	if mutate != nil {
		mutate(&block)
	}
	sc.OAuth = &block
	r.as = as
	r.c = &Client{config: &sc, storage: r.db, logger: zap.NewNop()}
}

// startSignIn goes as far as a sign-in does before the browser gets its URL.
func (r *issuerRig) startSignIn(t *testing.T) (h *uptransport.OAuthHandler, exp oauth.IssuerExpectation, verifier string, err error) {
	t.Helper()
	oauth.InvalidateDiscovery(r.c.config.URL)
	cfg, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{}, r.c.config, r.db, zap.NewNop())
	require.NoError(t, err)
	hc, err := transport.CreateHTTPClient(r.c.httpTransportConfig(r.c.config, cfg))
	require.NoError(t, err)
	h = extractOAuthHandler(hc)
	r.c.client = hc
	r.c.bindOAuthRefresher(cfg)
	verifier, err = uptransport.GenerateCodeVerifier()
	require.NoError(t, err)
	_, err = h.GetAuthorizationURL(context.Background(), "st", uptransport.GenerateCodeChallenge(verifier))
	require.NoError(t, err)
	exp, _, err = r.c.armIssuerCheck(context.Background(), h, cfg, nil, "st")
	return h, exp, verifier, err
}

func (r *issuerRig) finishSignIn(h *uptransport.OAuthHandler, exp oauth.IssuerExpectation, verifier string) error {
	_, err := r.c.exchangeAuthorizationCode(context.Background(), h, nil,
		url.Values{"code": {"c"}, "state": {"st"}, "iss": {exp.Expected.Issuer}}, exp, verifier)
	return err
}

func requireSecretRefused(t *testing.T, err error) {
	t.Helper()
	var changed *oauth.IssuerChangedError
	require.ErrorAs(t, err, &changed)
	assert.True(t, changed.ConfiguredSecret)
	assert.NotContains(t, err.Error(), configuredSecret)
	assert.Equal(t, diagnostics.OAuthIssuerChanged, diagnostics.Classify(err, diagnostics.ClassifierHints{}))
}

// Spec 135 FR-012, US2.11: a configured secret belongs to the server it was
// first sent to. Logging out does not change that, so a sign-in does not take
// it to another one, whether it is oauth.client_secret or an extra parameter.
func TestStaticProvenance_SurvivesLogout_SignInRefused(t *testing.T) {
	for name, asExtra := range map[string]bool{"client_secret": false, "extra_params": true} {
		t.Run(name, func(t *testing.T) {
			r := newIssuerRig(t, true, "", storage.OAuthIssuerBinding{})
			setSecret := func(o *config.OAuthConfig) {
				if asExtra {
					o.ExtraParams = map[string]string{"client_secret": configuredSecret}
				} else {
					o.ClientSecret = configuredSecret
				}
			}
			first := r.as
			r.pointAt(t, first, setSecret)
			_, _, _, err := r.startSignIn(t)
			require.NoError(t, err)
			require.NoError(t, r.c.RefreshOAuthTokenDirect(context.Background()), "the secret is used with the first server")
			require.NoError(t, r.db.DeleteOAuthToken(r.key))

			second := newRotatingAuthServer(t)
			r.pointAt(t, second, nil)
			_, _, _, err = r.startSignIn(t)
			requireSecretRefused(t, err)
			assert.Zero(t, second.tokenRequests.Load())
			r.c.signInRefused.Store(nil) // as after the next connect
			msg := r.c.oauthPendingMessage()
			assert.Contains(t, msg, "configured client credentials", "the next prompt says what to do")

			r.pointAt(t, first, nil)
			_, _, _, err = r.startSignIn(t)
			require.NoError(t, err, "the first server still gets it")

			r.pointAt(t, second, func(o *config.OAuthConfig) {
				if asExtra {
					o.ExtraParams = map[string]string{"client_secret": "new-secret"}
				} else {
					o.ClientSecret = "new-secret"
				}
			})
			h, exp, verifier, err := r.startSignIn(t)
			require.NoError(t, err, "a new secret is free to use")
			_ = r.finishSignIn(h, exp, verifier) // this server knows no codes
			assert.EqualValues(t, 1, second.tokenRequests.Load())
		})
	}
}

// The code exchange is what sends the secret, so it checks again and is what
// records the server.
func TestStaticProvenance_ExchangeChecksAndRecords(t *testing.T) {
	r := newIssuerRig(t, true, configuredSecret, storage.OAuthIssuerBinding{})
	require.NoError(t, r.db.DeleteOAuthToken(r.key))
	first, second := r.as, newRotatingAuthServer(t)
	a := *r
	h, exp, verifier, err := a.startSignIn(t)
	require.NoError(t, err)
	b := *r
	b.pointAt(t, second, nil)
	hb, expB, verifierB, err := b.startSignIn(t)
	require.NoError(t, err, "an abandoned sign-in decides nothing")

	_ = a.finishSignIn(h, exp, verifier)
	require.EqualValues(t, 1, first.tokenRequests.Load())
	requireSecretRefused(t, b.finishSignIn(hb, expB, verifierB))
	assert.Zero(t, second.tokenRequests.Load())
}

// A stored sign-in of another server says where the secret was used before
// that was recorded.
func TestStaticProvenance_TakenFromAnEarlierBoundSignIn(t *testing.T) {
	r := newIssuerRig(t, true, configuredSecret, elsewhere)
	_, _, _, err := r.startSignIn(t)
	requireSecretRefused(t, err)
}

// Serving an access token that has not expired is a first use too.
func TestStaticProvenance_UnexpiredTokenRecordsIt(t *testing.T) {
	r := newIssuerRig(t, true, configuredSecret, storage.OAuthIssuerBinding{})
	require.NoError(t, r.db.UpdateOAuthToken(r.key, func(rec *storage.OAuthTokenRecord) error {
		rec.ExpiresAt = time.Now().Add(time.Hour)
		return nil
	}))
	tok, err := r.store.GetToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "at-0", tok.AccessToken)
	require.NoError(t, r.db.DeleteOAuthToken(r.key))
	r.pointAt(t, newRotatingAuthServer(t), nil)
	_, _, _, err = r.startSignIn(t)
	requireSecretRefused(t, err)
}

// A client without a secret signs in to the new server as before.
func TestStaticProvenance_PublicClientNotAffected(t *testing.T) {
	r := newIssuerRig(t, true, "", elsewhere)
	_, _, _, err := r.startSignIn(t)
	require.NoError(t, err)
}

// The sign-in a user starts reports the refusal and opens nothing.
func TestStaticProvenance_StartedSignInReportsIt(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "static-secret-login")
	c := f.client(t, &config.OAuthConfig{ClientID: "cid", ClientSecret: configuredSecret, Scopes: []string{"read"}})
	_, err := f.db.BindOAuthStaticSecrets(f.key, f.name, c.CredentialBinding(), storage.OAuthStaticSecrets{Values: []string{configuredSecret}}, elsewhere)
	require.NoError(t, err)
	result, err := quickLogin(t, c)
	requireSecretRefused(t, err)
	if result != nil {
		assert.Empty(t, result.AuthURL)
	}
	assert.EqualValues(t, 0, f.srv.Server.TokenRequestCount())
}

// A sign-in bound before secrets were recorded: using it records the secret,
// so that a logout afterwards does not lose where it belongs.
func TestStaticProvenance_BoundSignInRecordsItOnUse(t *testing.T) {
	for name, use := range map[string]func(t *testing.T, r *issuerRig){
		"refresh": func(t *testing.T, r *issuerRig) {
			require.NoError(t, r.c.RefreshOAuthTokenDirect(context.Background()))
		},
		"access token": func(t *testing.T, r *issuerRig) {
			r.update(t, expiresIn(time.Hour))
			_, err := r.store.GetToken(context.Background())
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newIssuerRig(t, true, configuredSecret, storage.OAuthIssuerBinding{})
			r.update(t, bindRow(r.here()))
			use(t, r)
			require.NoError(t, r.db.DeleteOAuthToken(r.key))
			r.pointAt(t, newRotatingAuthServer(t), nil)
			_, _, _, err := r.startSignIn(t)
			requireSecretRefused(t, err)
		})
	}
}

// oauth.token_endpoint decides where the secret goes, whatever the issuer is.
func TestStaticProvenance_TokenEndpointOverride(t *testing.T) {
	for name, pinAuthorize := range map[string]bool{"both endpoints": true, "token endpoint only": false} {
		t.Run(name, func(t *testing.T) {
			r := newIssuerRig(t, true, configuredSecret, storage.OAuthIssuerBinding{})
			first, second := r.as, newRotatingAuthServer(t)
			tokenAt := func(as *rotatingAuthServer) func(o *config.OAuthConfig) {
				return func(o *config.OAuthConfig) {
					o.TokenEndpoint = as.srv.URL + "/token"
					if pinAuthorize {
						o.AuthorizationEndpoint = first.srv.URL + "/authorize"
					}
				}
			}
			r.pointAt(t, first, tokenAt(first))
			_, _, _, err := r.startSignIn(t)
			require.NoError(t, err)
			require.NoError(t, r.c.RefreshOAuthTokenDirect(context.Background()))
			require.NoError(t, r.db.DeleteOAuthToken(r.key))

			r.pointAt(t, first, tokenAt(second))
			_, _, _, err = r.startSignIn(t)
			requireSecretRefused(t, err)
			assert.Contains(t, err.Error(), second.srv.URL)
			assert.Zero(t, second.tokenRequests.Load())

			r.pointAt(t, first, tokenAt(first))
			_, _, _, err = r.startSignIn(t)
			require.NoError(t, err)
		})
	}
}
