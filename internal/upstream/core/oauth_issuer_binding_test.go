package core

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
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

// issuerRig is a connected-shaped client whose authorization server is as,
// built from the production OAuth config, with an expired stored token.
type issuerRig struct {
	as    *rotatingAuthServer
	db    *storage.BoltDB
	key   string
	c     *Client
	store client.TokenStore
}

var elsewhere = storage.OAuthIssuerBinding{Issuer: "https://as-a.example", Target: "https://as-a.example", Source: string(oauth.IssuerSourceDiscovered)}

// newIssuerRig: static selects the handler sub-path of the refresh, otherwise
// the stored registration is used.
func newIssuerRig(t *testing.T, static bool, secret string, bound storage.OAuthIssuerBinding) *issuerRig {
	t.Helper()
	r := &issuerRig{as: newRotatingAuthServer(t)}
	mcpSrv := newProtectedMCPServer(t, r.as)
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	r.db = db
	name := strings.NewReplacer("/", "-", "_", "-", " ", "-").Replace(strings.ToLower(t.Name()))
	stopCallbackServerAfterTest(t, name)
	sc := &config.ServerConfig{Name: name, URL: mcpSrv.URL, Protocol: "streamable-http", Enabled: true,
		OAuth: &config.OAuthConfig{AuthServerMetadataURL: r.as.srv.URL + "/.well-known/oauth-authorization-server"}}
	if static {
		sc.OAuth.ClientID, sc.OAuth.ClientSecret = "dcr-client", secret
	}
	r.key = oauth.GenerateServerKey(sc.Name, sc.URL)
	require.NoError(t, db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: r.key, DisplayName: name, AccessToken: "at-0", RefreshToken: "rt-0", TokenType: "Bearer",
		ExpiresAt: time.Now().Add(-time.Minute), ClientID: "dcr-client", CallbackPort: freePort(t),
		Issuer: bound.Issuer, DiscoveryTarget: bound.Target, IssuerSource: bound.Source,
	}))
	cfg, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{}, sc, db, zap.NewNop())
	require.NoError(t, err)
	r.c = &Client{config: sc, storage: db, logger: zap.NewNop()}
	hc, err := transport.CreateHTTPClient(r.c.httpTransportConfig(sc, cfg))
	require.NoError(t, err)
	r.c.client = hc
	r.c.bindOAuthRefresher(cfg)
	r.store = cfg.TokenStore
	return r
}

// freePort: a registration stored without a callback port is dropped when the
// OAuth config is built.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func (r *issuerRig) here() storage.OAuthIssuerBinding {
	return storage.OAuthIssuerBinding{Issuer: r.as.srv.URL, Target: r.as.srv.URL + "/.well-known/oauth-authorization-server", Source: string(oauth.IssuerSourceConfigured)}
}

func (r *issuerRig) record(t *testing.T) *storage.OAuthTokenRecord {
	t.Helper()
	rec, err := r.db.GetOAuthToken(r.key)
	require.NoError(t, err)
	return rec
}

// Spec 135 SC-002: a grant of server A is not sent to server B, on either
// refresh sub-path and either trigger.
func TestSwap_NoCredentialReachesNewAS_Refresh(t *testing.T) {
	for _, static := range []bool{true, false} {
		for _, trigger := range []string{"reactive", "proactive"} {
			t.Run(map[bool]string{true: "handler", false: "stored"}[static]+"/"+trigger, func(t *testing.T) {
				r := newIssuerRig(t, static, "", elsewhere)
				var err error
				if trigger == "reactive" {
					_, err = r.store.GetToken(context.Background())
				} else {
					err = r.c.RefreshOAuthTokenDirect(context.Background())
				}
				require.Error(t, err)
				var changed *oauth.IssuerChangedError
				require.ErrorAs(t, err, &changed)
				assert.Zero(t, r.as.tokenRequests.Load(), "nothing was sent to the new server")
				rec := r.record(t)
				assert.Equal(t, "rt-0", rec.RefreshToken)
				got, err := rec.IssuerBinding()
				require.NoError(t, err)
				assert.Equal(t, elsewhere, got)
				msg := r.c.oauthPendingMessage()
				assert.Contains(t, msg, "https://as-a.example → "+r.as.srv.URL, "a deferred sign-in says why")
				pending := &ErrOAuthPending{ServerName: "s", Message: msg}
				assert.Equal(t, diagnostics.OAuthIssuerChanged, pending.Code())
			})
		}
	}
}

// With a configured secret a sign-in alone is not the answer.
func TestSwap_ConfiguredSecretAsksForConfiguration(t *testing.T) {
	r := newIssuerRig(t, true, "configured-secret", elsewhere)
	err := r.c.RefreshOAuthTokenDirect(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "client credentials")
	assert.NotContains(t, err.Error(), "configured-secret")
	assert.Zero(t, r.as.tokenRequests.Load())
}

// FR-011, US3: an upgrade keeps users signed in. The row is bound by its first
// refresh, and that write does not make the refresh look superseded.
func TestUpgrade_LegacyRowsBindOnFirstUse_Refresh(t *testing.T) {
	for _, static := range []bool{true, false} {
		t.Run(map[bool]string{true: "handler", false: "stored"}[static], func(t *testing.T) {
			r := newIssuerRig(t, static, "", storage.OAuthIssuerBinding{})
			tok, err := r.store.GetToken(context.Background())
			require.NoError(t, err)
			assert.Equal(t, "at-1", tok.AccessToken)
			assert.EqualValues(t, 1, r.as.tokenRequests.Load())
			rec := r.record(t)
			assert.Equal(t, "rt-1", rec.RefreshToken)
			got, err := rec.IssuerBinding()
			require.NoError(t, err)
			assert.Equal(t, r.here(), got)
			assert.False(t, rec.MixUpProtected)
		})
	}
}

// The address the sign-in is for is the one it is stored with.
func TestLogin_StoresItsIssuerBinding(t *testing.T) {
	f := newStaleDCRFixtureWithOptions(t, oauthserver.Options{IssMode: oauthserver.IssCorrect, AdvertiseIss: true}, "login-stores-binding")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})
	result, err := quickLogin(t, c)
	require.NoError(t, err)
	status, body := browserApprove(t, f.srv, result.AuthURL)
	require.Equal(t, http.StatusOK, status, body)
	rec := waitForToken(t, f, "")
	got, err := rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, f.srv.IssuerURL, got.Issuer)
	assert.NotEmpty(t, got.Target)
	assert.True(t, rec.MixUpProtected)
}

func waitForToken(t *testing.T, f *staleDCRFixture, old string) *storage.OAuthTokenRecord {
	t.Helper()
	var rec *storage.OAuthTokenRecord
	require.Eventually(t, func() bool {
		r, err := f.db.GetOAuthToken(f.key)
		if err != nil || r.AccessToken == "" || r.AccessToken == old {
			return false
		}
		rec = r
		return true
	}, 10*time.Second, 20*time.Millisecond)
	return rec
}

// After the server changed, signing in again works: a new client is
// registered, the other server's client id and secret are not used, and the
// stored grant stays until the new one is complete.
func TestSwap_SignInAgainRegistersAndReplaces(t *testing.T) {
	f := newStaleDCRFixtureWithOptions(t, oauthserver.Options{IssMode: oauthserver.IssCorrect, AdvertiseIss: true}, "swap-sign-in-again")
	require.NoError(t, f.db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: f.key, DisplayName: f.name,
		AccessToken: "at-a", RefreshToken: "rt-a", ClientID: "client-a", ClientSecret: "secret-a", CallbackPort: freePort(t), ExpiresAt: time.Now().Add(-time.Hour),
		Issuer: elsewhere.Issuer, DiscoveryTarget: elsewhere.Target, IssuerSource: elsewhere.Source}))
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	newID := clientIDOf(t, result.AuthURL)
	assert.NotEqual(t, "client-a", newID)
	assert.Equal(t, "client-a", f.storedClientID(t), "an abandoned sign-in leaves the stored grant as it was")

	status, body := browserApprove(t, f.srv, result.AuthURL)
	require.Equal(t, http.StatusOK, status, body)
	rec := waitForToken(t, f, "at-a")
	assert.Equal(t, newID, rec.ClientID)
	assert.NotEqual(t, "secret-a", rec.ClientSecret)
	got, err := rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, f.srv.IssuerURL, got.Issuer)
}

// The metadata was unavailable when the config was built, so the stored
// registration was loaded before it was known to belong to another server. The
// sign-in stops before its URL or the client secret goes anywhere.
func TestArmIssuerCheck_RefusesAForeignRegistration(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		r := newIssuerRig(t, false, "", elsewhere)
		bound := elsewhere
		if !foreign {
			bound = r.here()
		}
		rebind := func(b storage.OAuthIssuerBinding) {
			require.NoError(t, r.db.UpdateOAuthToken(r.key, func(rec *storage.OAuthTokenRecord) error {
				rec.ClientSecret = "secret-a"
				rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = b.Issuer, b.Target, b.Source
				return nil
			}))
		}
		rebind(bound)
		r.as.metadataDown.Store(true)
		oauth.InvalidateDiscovery(r.c.config.URL)
		cfg, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{}, r.c.config, r.db, zap.NewNop())
		require.NoError(t, err)
		require.Equal(t, "dcr-client", cfg.ClientID, "nothing is known against it yet")
		// A concurrent sign-in replaces the row; the handler keeps what it read.
		rebind(r.here())
		r.as.metadataDown.Store(false)
		oauth.InvalidateDiscovery(r.c.config.URL)
		hc, err := transport.CreateHTTPClient(r.c.httpTransportConfig(r.c.config, cfg))
		require.NoError(t, err)
		exp, _, err := r.c.armIssuerCheck(context.Background(), extractOAuthHandler(hc), cfg, nil, "st")
		if foreign {
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "secret-a")
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, r.here(), exp.Binding)
	}
}

// The config was built from a legacy row during an outage; another handler's
// refresh then bound that same registration.
func TestArmIssuerCheck_SeesABindingCommittedLater(t *testing.T) {
	r := newIssuerRig(t, false, "", storage.OAuthIssuerBinding{})
	r.as.metadataDown.Store(true)
	oauth.InvalidateDiscovery(r.c.config.URL)
	cfg, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{}, r.c.config, r.db, zap.NewNop())
	require.NoError(t, err)
	require.Equal(t, "dcr-client", cfg.ClientID)
	require.NoError(t, r.db.UpdateOAuthToken(r.key, func(rec *storage.OAuthTokenRecord) error {
		rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = elsewhere.Issuer, elsewhere.Target, elsewhere.Source
		return nil
	}))
	r.as.metadataDown.Store(false)
	oauth.InvalidateDiscovery(r.c.config.URL)
	hc, err := transport.CreateHTTPClient(r.c.httpTransportConfig(r.c.config, cfg))
	require.NoError(t, err)
	_, _, err = r.c.armIssuerCheck(context.Background(), extractOAuthHandler(hc), cfg, nil, "st")
	require.Error(t, err)
}

// Both servers may assign the same client id, so the id alone does not say
// whose row it is.
func TestPersistDCR_SameIDOfAnotherServer_RowKept(t *testing.T) {
	r := newIssuerRig(t, false, "", elsewhere)
	_, err := r.c.persistDCRRegistration(context.Background(), "dcr-client", "secret-b", r.here())
	require.NoError(t, err)
	assert.Empty(t, r.record(t).ClientSecret)
	_, err = r.c.persistDCRRegistration(context.Background(), "dcr-client", "secret-a", elsewhere)
	require.NoError(t, err)
	assert.Equal(t, "secret-a", r.record(t).ClientSecret)
}

// A reconnect during a refresh does not change which metadata the refresh is
// checked against.
func TestRefresh_ReconnectKeepsItsOwnSnapshot(t *testing.T) {
	r := newIssuerRig(t, false, "", storage.OAuthIssuerBinding{})
	refresh := r.c.oauthRefreshFunc(r.c.GetOAuthHandler())
	r.c.issuerSource.Store(&issuerSource{})
	_, err := refresh(context.Background(), r.record(t))
	require.NoError(t, err)
	got, err := r.record(t).IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, r.here(), got)

	sent := r.as.tokenRequests.Load()
	_, err = r.c.oauthRefreshFunc(r.c.GetOAuthHandler())(context.Background(), r.record(t))
	require.Error(t, err, "a handler whose snapshot is gone sends nothing")
	assert.True(t, oauth.RefreshWasNotSent(err))
	assert.Equal(t, sent, r.as.tokenRequests.Load())
}

// mcp-go replaces the refresh error with its own "authorization required", so
// the connect attempt has to bring the reason back.
func TestSwap_ConnectReportsTheChange(t *testing.T) {
	for _, protocol := range []string{"http", "sse"} {
		for name, left := range map[string]time.Duration{"expired": -time.Hour, "due": 6 * time.Second, "not due": time.Hour} {
			t.Run(protocol+"/"+name, func(t *testing.T) { connectReportsTheChange(t, protocol, left) })
		}
	}
}

func connectReportsTheChange(t *testing.T, protocol string, left time.Duration) {
	f := newStaleDCRFixtureWithOptions(t, oauthserver.Options{}, "swap-connect-"+protocol)
	require.NoError(t, f.db.SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: f.key, DisplayName: f.name,
		AccessToken: "at-a", RefreshToken: "rt-a", ClientID: "client-a", CallbackPort: freePort(t), ExpiresAt: time.Now().Add(left),
		Issuer: elsewhere.Issuer, DiscoveryTarget: elsewhere.Target, IssuerSource: elsewhere.Source}))
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})
	c.config.Protocol = protocol
	if left > 0 && left < time.Minute {
		time.Sleep(left/2 + 200*time.Millisecond) // a short token is due for a refresh at half its life
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.Connect(ctx)
	require.Error(t, err)
	assert.True(t, IsOAuthPending(err), err.Error())
	assert.Equal(t, diagnostics.OAuthIssuerChanged, diagnostics.Classify(err, diagnostics.ClassifierHints{}), err.Error())
	assert.EqualValues(t, 0, f.srv.Server.TokenRequestCount())
}

// update changes the stored row.
func (r *issuerRig) update(t *testing.T, change func(rec *storage.OAuthTokenRecord)) {
	t.Helper()
	require.NoError(t, r.db.UpdateOAuthToken(r.key, func(rec *storage.OAuthTokenRecord) error { change(rec); return nil }))
}

func bindRow(b storage.OAuthIssuerBinding) func(rec *storage.OAuthTokenRecord) {
	return func(rec *storage.OAuthTokenRecord) {
		rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = b.Issuer, b.Target, b.Source
	}
}

func expiresIn(d time.Duration) func(rec *storage.OAuthTokenRecord) {
	return func(rec *storage.OAuthTokenRecord) { rec.ExpiresAt = time.Now().Add(d) }
}

// FR-009: once the authorization server changed, the access token of the old
// one is not attached either, whether or not a refresh is due.
func TestSwap_AccessTokenNotServed(t *testing.T) {
	for name, change := range map[string]func(rec *storage.OAuthTokenRecord){
		"not due":          expiresIn(time.Hour),
		"no expiry":        func(rec *storage.OAuthTokenRecord) { rec.ExpiresAt = time.Time{} },
		"no refresh token": func(rec *storage.OAuthTokenRecord) { expiresIn(time.Hour)(rec); rec.RefreshToken = "" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newIssuerRig(t, false, "", elsewhere)
			r.update(t, change)
			_, err := r.store.GetToken(context.Background())
			var changed *oauth.IssuerChangedError
			require.ErrorAs(t, err, &changed)
			assert.ErrorIs(t, err, uptransport.ErrOAuthAuthorizationRequired)
			assert.Zero(t, r.as.tokenRequests.Load())
			assert.Contains(t, r.c.oauthPendingMessage(), "https://as-a.example → "+r.as.srv.URL)

			// The old server is back: nothing was lost.
			r.update(t, bindRow(r.here()))
			tok, err := r.store.GetToken(context.Background())
			require.NoError(t, err)
			assert.Equal(t, "at-0", tok.AccessToken)
			assert.NotContains(t, r.c.oauthPendingMessage(), "as-a.example")
		})
	}
}

// A refresh failure that is remembered sends nothing, so the refresh path's own
// check does not run; the token is checked all the same.
func TestSwap_RememberedRefreshFailureDoesNotServe(t *testing.T) {
	r := newIssuerRig(t, false, "", storage.OAuthIssuerBinding{})
	r.update(t, bindRow(r.here()))
	r.update(t, func(rec *storage.OAuthTokenRecord) {
		expiresIn(time.Minute)(rec)
		rec.Created = time.Now().Add(-time.Hour)
		rec.Updated = rec.Created
	})
	r.as.mu.Lock()
	r.as.revoked = true
	r.as.mu.Unlock()
	require.Error(t, r.c.RefreshOAuthTokenDirect(context.Background()))
	sent := r.as.tokenRequests.Load()
	tok, err := r.store.GetToken(context.Background())
	require.NoError(t, err, "a valid token of the same server is still used")
	assert.Equal(t, "at-0", tok.AccessToken)

	r.update(t, bindRow(elsewhere))
	_, err = r.store.GetToken(context.Background())
	var changed *oauth.IssuerChangedError
	require.ErrorAs(t, err, &changed)
	assert.Equal(t, sent, r.as.tokenRequests.Load())
}

// A row whose server is recorded incompletely cannot be attributed to one. The
// user is told, instead of a retry that would be refused again.
func TestAccessToken_IncompleteBindingNotServed(t *testing.T) {
	r := newIssuerRig(t, false, "", storage.OAuthIssuerBinding{Issuer: "https://as-a.example"})
	r.update(t, expiresIn(time.Hour))
	_, err := r.store.GetToken(context.Background())
	require.ErrorIs(t, err, uptransport.ErrOAuthAuthorizationRequired)
	assert.Contains(t, r.c.oauthPendingMessage(), "recorded incompletely")
}

// FR-011, US3: the first use binds a row of an older version and keeps the user
// signed in. The store's 5xx clear still finds the row it served.
func TestUpgrade_LegacyRowsBindOnFirstUse_AccessToken(t *testing.T) {
	r := newIssuerRig(t, false, "", storage.OAuthIssuerBinding{})
	r.update(t, expiresIn(time.Hour))
	before := r.record(t)
	tok, err := r.store.GetToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "at-0", tok.AccessToken)
	assert.Zero(t, r.as.tokenRequests.Load())
	rec := r.record(t)
	got, err := rec.IssuerBinding()
	require.NoError(t, err)
	assert.Equal(t, r.here(), got)
	assert.Equal(t, before.Updated, rec.Updated, "a token's age does not change")

	_, err = r.store.GetToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, rec.Revision, r.record(t).Revision, "bound once")
	require.NoError(t, r.store.(interface{ ClearToken() error }).ClearToken())
	_, err = r.db.GetOAuthToken(r.key)
	assert.Error(t, err)
}

// An outage of the metadata is not a change: a valid token keeps working, and
// is checked as soon as the authorization server is known.
func TestAccessToken_MetadataOutage(t *testing.T) {
	r := newIssuerRig(t, false, "", elsewhere)
	r.update(t, expiresIn(time.Hour))
	r.as.metadataDown.Store(true)
	oauth.InvalidateDiscovery(r.c.config.URL)
	cfg, _, err := oauth.CreateOAuthConfigWithEnv(oauth.Env{}, r.c.config, r.db, zap.NewNop())
	require.NoError(t, err)
	hc, err := transport.CreateHTTPClient(r.c.httpTransportConfig(r.c.config, cfg))
	require.NoError(t, err)
	r.c.client = hc
	r.c.bindOAuthRefresher(cfg)
	tok, err := cfg.TokenStore.GetToken(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "at-0", tok.AccessToken)

	r.as.metadataDown.Store(false)
	oauth.InvalidateDiscovery(r.c.config.URL)
	_, err = extractOAuthHandler(hc).GetServerMetadata(context.Background())
	require.NoError(t, err)
	_, err = cfg.TokenStore.GetToken(context.Background())
	var changed *oauth.IssuerChangedError
	require.ErrorAs(t, err, &changed)
}
