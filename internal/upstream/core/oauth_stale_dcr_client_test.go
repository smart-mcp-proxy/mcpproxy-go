package core

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// Stale DCR client_id at login. Cloudflare's MCP OAuth servers delete DCR
// clients after a while; mcpproxy kept reusing the persisted client_id, the
// browser landed on HTTP 400 {"error":"invalid_request","error_description":
// "Invalid client_id"} and Cloudflare never redirected back, so the login
// hung with no signal. Before handing out the authorization URL for a
// PERSISTED DCR client_id, mcpproxy now probes it once (no redirects) and, if
// the client is rejected, re-registers exactly once.

type staleDCRFixture struct {
	srv  *oauthserver.ServerResult
	db   *storage.BoltDB
	name string
	key  string
}

func newStaleDCRFixture(t *testing.T, mode oauthserver.ErrorMode, name string) *staleDCRFixture {
	t.Helper()
	return newStaleDCRFixtureWithOptions(t, oauthserver.Options{ErrorMode: mode}, name)
}

func newStaleDCRFixtureWithOptions(t *testing.T, opts oauthserver.Options, name string) *staleDCRFixture {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1") // never open a browser from a test

	srv := startOAuthServer(t, opts)
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	stopCallbackServerAfterTest(t, name)

	return &staleDCRFixture{srv: srv, db: db, name: name, key: oauth.GenerateServerKey(name, srv.MCPURL)}
}

// seedPersistedClient stores a DCR registration the way a login months ago
// did: client id, the callback port and the exact redirect_uri it used.
func (f *staleDCRFixture) seedPersistedClient(t *testing.T, clientID string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", port, oauth.DefaultRedirectPath)
	require.NoError(t, f.db.UpdateOAuthClientCredentials(f.key, clientID, "", port, redirectURI))
}

func (f *staleDCRFixture) client(t *testing.T, oauthBlock *config.OAuthConfig) *Client {
	t.Helper()
	cfg := &config.ServerConfig{
		Name:     f.name,
		URL:      f.srv.MCPURL,
		Protocol: "http",
		Enabled:  true,
		OAuth:    oauthBlock,
	}
	c, err := NewClient(f.name, cfg, zap.NewNop(), nil, &config.Config{}, f.db, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })
	return c
}

func (f *staleDCRFixture) storedClientID(t *testing.T) string {
	t.Helper()
	id, _, _, _, err := f.db.GetOAuthClientCredentials(f.key)
	require.NoError(t, err)
	return id
}

func clientIDOf(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	return u.Query().Get("client_id")
}

func quickLogin(t *testing.T, c *Client) (*OAuthStartResult, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // ends the background callback waiter
	return c.StartOAuthFlowQuick(ctx)
}

func TestStaleDCRClient_LoginReRegistersOnce(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-reregister")
	f.seedPersistedClient(t, "dead-client")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	require.NotNil(t, result)

	newID := clientIDOf(t, result.AuthURL)
	assert.NotEmpty(t, newID)
	assert.NotEqual(t, "dead-client", newID, "the emitted authorization URL must carry the re-registered client_id")
	_, known := f.srv.Server.GetClient(newID)
	assert.True(t, known, "the new client_id must be one the authorization server registered")
	assert.Equal(t, newID, f.storedClientID(t), "the new registration must be persisted")
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount(), "exactly one re-registration")
	assert.EqualValues(t, 2, f.srv.Server.AuthorizeGETCount(), "one probe of the dead client, one of the fresh one")
}

func TestStaleDCRClient_StaticClientIDNeverProbedOrCleared(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-static")
	c := f.client(t, &config.OAuthConfig{ClientID: "static-unknown", Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	assert.Equal(t, "static-unknown", clientIDOf(t, result.AuthURL))
	assert.EqualValues(t, 0, f.srv.Server.AuthorizeGETCount(), "an operator static client_id is never probed")
	assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
}

func TestStaleDCRClient_FreshRegistrationNotProbed(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeRejectAllClientsJSON400: true}, "stale-dcr-fresh")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	assert.NotEmpty(t, clientIDOf(t, result.AuthURL))
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount())
	assert.EqualValues(t, 0, f.srv.Server.AuthorizeGETCount(), "a client registered in this same attempt is not probed")
}

func TestStaleDCRClient_FreshClientAlsoRejected(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeRejectAllClientsJSON400: true}, "stale-dcr-reject-all")
	f.seedPersistedClient(t, "dead-client")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	_, err := quickLogin(t, c)
	require.Error(t, err)
	var flowErr *contracts.OAuthFlowError
	require.True(t, errors.As(err, &flowErr), "a structured OAuth flow error, got %T: %v", err, err)
	assert.Equal(t, contracts.OAuthErrorFlowFailed, flowErr.ErrorType)
	assert.Contains(t, flowErr.Message, "rejected")
	assert.Contains(t, flowErr.Message, "Invalid client_id")
	assert.NotEmpty(t, flowErr.Suggestion)
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount(), "never more than one re-registration per attempt")
	assert.EqualValues(t, 2, f.srv.Server.AuthorizeGETCount())
	assert.Empty(t, f.storedClientID(t), "a registration the server rejects is not kept")
}

func TestStaleDCRClient_ProbeFailureFailsOpen(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-probe-fail")
	f.seedPersistedClient(t, "dead-client")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	prev := authorizeProbeHTTPClient
	authorizeProbeHTTPClient = &http.Client{Transport: probeRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network unreachable")
	})}
	t.Cleanup(func() { authorizeProbeHTTPClient = prev })

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	assert.Equal(t, "dead-client", clientIDOf(t, result.AuthURL), "a failed probe changes nothing")
	assert.Equal(t, "dead-client", f.storedClientID(t))
	assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
}

func TestStaleDCRClient_LiveClientUntouched(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-live")
	live, err := f.srv.Server.RegisterClient(oauthserver.ClientConfig{
		RedirectURIs: []string{"http://127.0.0.1/oauth/callback"},
	})
	require.NoError(t, err)
	f.seedPersistedClient(t, live.ClientID)
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	assert.Equal(t, live.ClientID, clientIDOf(t, result.AuthURL))
	assert.Equal(t, live.ClientID, f.storedClientID(t))
	assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
	assert.EqualValues(t, 1, f.srv.Server.AuthorizeGETCount(), "one probe")
}

// newStaleDCRHelperHandler builds an mcp-go OAuth handler bound to the test
// server's metadata, as the transport would for a persisted client id. It
// sends the stored redirect_uri, so recovery probes instead of re-registering
// for a redirect_uri change.
func newStaleDCRHelperHandler(f *staleDCRFixture, clientID string) *uptransport.OAuthHandler {
	redirectURI := "http://127.0.0.1:1" + oauth.DefaultRedirectPath
	if _, _, _, stored, err := f.db.GetOAuthClientCredentials(f.key); err == nil && stored != "" {
		redirectURI = stored
	}
	return uptransport.NewOAuthHandler(uptransport.OAuthConfig{
		ClientID:              clientID,
		RedirectURI:           redirectURI,
		Scopes:                []string{"read"},
		AuthServerMetadataURL: f.srv.IssuerURL + "/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	})
}

// The helper itself, as handleOAuthAuthorization and
// handleOAuthAuthorizationWithResult call it (both block on a browser
// callback, so they are not driven end to end here).
func TestRecoverStaleDCRClient_Helper(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-helper")
	f.seedPersistedClient(t, "dead-client")
	c := &Client{
		config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
		logger:  zap.NewNop(),
		storage: f.db,
	}
	ctx := context.Background()

	t.Run("extra_params client_id override is never probed", func(t *testing.T) {
		h := newStaleDCRHelperHandler(f, "dead-client")
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)
		extra := map[string]string{"client_id": "operator-supplied"}
		authURL = c.applyExtraParamsToAuthURL(authURL, extra)

		got, err := c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", extra, "")
		require.NoError(t, err)
		assert.Equal(t, authURL, got)
		assert.EqualValues(t, 0, f.srv.Server.AuthorizeGETCount())
		assert.Equal(t, "dead-client", f.storedClientID(t))
	})

	t.Run("dead client re-registered, extra params kept on the rebuilt URL", func(t *testing.T) {
		h := newStaleDCRHelperHandler(f, "dead-client")
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)
		extra := map[string]string{"audience": "aud-1"}
		authURL = c.applyExtraParamsToAuthURL(authURL, extra)

		got, err := c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", extra, "corr")
		require.NoError(t, err)
		newID := clientIDOf(t, got)
		assert.NotEqual(t, "dead-client", newID)
		assert.Equal(t, newID, h.GetClientID())
		assert.Equal(t, newID, f.storedClientID(t))
		u, _ := url.Parse(got)
		assert.Equal(t, "aud-1", u.Query().Get("audience"))
		assert.Equal(t, "st", u.Query().Get("state"))
		assert.EqualValues(t, 1, f.srv.Server.RegistrationCount())
	})
}

// A registration stored for a callback URI with a password is re-registered,
// and the reason in the log does not show the password.
func TestRecoverStaleDCRClient_StoredURIWithPasswordNotLogged(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "stale-dcr-userinfo")
	f.seedPersistedClient(t, "old-client")
	h := newStaleDCRHelperHandler(f, "old-client")
	require.NoError(t, f.db.UpdateOAuthClientCredentials(f.key, "old-client", "", 7777, "http://cbuser:hunter2pw@localhost:7777/cb"))
	core, logs := observer.New(zap.DebugLevel)
	c := &Client{
		config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
		logger:  zap.New(core),
		storage: f.db,
	}
	authURL, err := h.GetAuthorizationURL(t.Context(), "st", "cc")
	require.NoError(t, err)
	_, err = c.recoverStaleDCRClient(t.Context(), h, expectationOf(t, h), "old-client", authURL, "st", "cc", nil, "corr")
	require.NoError(t, err)

	lines := logs.FilterMessageSnippet("cannot be used for this sign-in").All()
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0].ContextMap()["reason"], "http://localhost:7777/cb")
	for _, e := range logs.All() {
		assert.NotContains(t, fmt.Sprint(e.Message, e.ContextMap()), "hunter2pw")
		assert.NotContains(t, fmt.Sprint(e.Message, e.ContextMap()), "cbuser")
	}
}

// Review round 1 (opencode Sol 6.1) findings, each pinned by a test.
func TestRecoverStaleDCRClient_ReviewRound1(t *testing.T) {
	ctx := context.Background()
	newHelperClient := func(f *staleDCRFixture) *Client {
		return &Client{
			config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
			logger:  zap.NewNop(),
			storage: f.db,
		}
	}

	// A concurrent login already replaced the rejected registration: the
	// compare-and-clear finds a different id. This flow must not register yet
	// another client and overwrite the winner's credentials (which would pair
	// the winner's grant with the wrong client_id).
	t.Run("registration replaced concurrently is not overwritten", func(t *testing.T) {
		f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-concurrent")
		f.seedPersistedClient(t, "winner-client")
		c := newHelperClient(f)
		h := newStaleDCRHelperHandler(f, "dead-client")
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)

		_, err = c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", nil, "corr")
		require.Error(t, err, "a structured retry error, not a URL with yet another client")
		assert.Equal(t, "winner-client", f.storedClientID(t))
		assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
	})

	// An extra_params client_id equal to the persisted id would be re-applied
	// over the fresh client's id after re-registration, so the second probe
	// would test the dead id again and wrongly clear the fresh registration.
	// Any operator-supplied client_id in extra_params opts out of recovery.
	t.Run("extra_params client_id equal to the persisted id is never probed", func(t *testing.T) {
		f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-extra-same")
		f.seedPersistedClient(t, "dead-client")
		c := newHelperClient(f)
		h := newStaleDCRHelperHandler(f, "dead-client")
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)
		extra := map[string]string{"client_id": "dead-client"}
		authURL = c.applyExtraParamsToAuthURL(authURL, extra)

		got, err := c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", extra, "")
		require.NoError(t, err)
		assert.Equal(t, authURL, got)
		assert.EqualValues(t, 0, f.srv.Server.AuthorizeGETCount())
		assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
		assert.Equal(t, "dead-client", f.storedClientID(t))
	})
}

// Review round 2 (opencode Sol 6.1) findings, each pinned by a test.
func TestRecoverStaleDCRClient_ReviewRound2(t *testing.T) {
	ctx := context.Background()

	// Another login saves its own registration WHILE this recovery's DCR call
	// is in flight (after the compare-and-clear). The recovered client must
	// not overwrite it.
	t.Run("registration saved during re-registration is not overwritten", func(t *testing.T) {
		var f *staleDCRFixture
		var once sync.Once
		f = newStaleDCRFixtureWithOptions(t, oauthserver.Options{
			ErrorMode: oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true},
			OnRegister: func() {
				once.Do(func() {
					require.NoError(t, f.db.UpdateOAuthClientCredentials(f.key, "concurrent-winner", "", 1, "http://127.0.0.1:1"+oauth.DefaultRedirectPath))
				})
			},
		}, "stale-dcr-race-after-clear")
		f.seedPersistedClient(t, "dead-client")
		c := &Client{
			config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
			logger:  zap.NewNop(),
			storage: f.db,
		}
		h := newStaleDCRHelperHandler(f, "dead-client")
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)

		_, err = c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", nil, "corr")
		require.Error(t, err, "sign in again: another login's registration is now stored")
		assert.Equal(t, "concurrent-winner", f.storedClientID(t))
	})

	// mcp-go keeps the old client_secret in memory when a re-registration
	// returns none, then sends it with the new client_id at code exchange. A
	// rejected CONFIDENTIAL registration is therefore cleared and the user
	// is asked to sign in again (a fresh handler registers cleanly), rather
	// than re-registering on the handler that still holds the old secret.
	t.Run("rejected confidential registration is cleared, not re-registered in place", func(t *testing.T) {
		f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-secret")
		f.seedPersistedClient(t, "dead-client")
		c := &Client{
			config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
			logger:  zap.NewNop(),
			storage: f.db,
		}
		h := uptransport.NewOAuthHandler(uptransport.OAuthConfig{
			ClientID:              "dead-client",
			ClientSecret:          "old-secret",
			RedirectURI:           "http://127.0.0.1:1" + oauth.DefaultRedirectPath,
			Scopes:                []string{"read"},
			AuthServerMetadataURL: f.srv.IssuerURL + "/.well-known/oauth-authorization-server",
			PKCEEnabled:           true,
		})
		authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
		require.NoError(t, err)

		_, err = c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", nil, "corr")
		require.Error(t, err)
		assert.Equal(t, "", f.storedClientID(t), "the rejected registration is removed")
		assert.EqualValues(t, 0, f.srv.Server.RegistrationCount())
	})
}

// Review round 3 (opencode Sol 6.1): the ORDINARY DCR branch (no stored
// client) must not overwrite a registration another login stored while this
// login's DCR call was in flight — otherwise the other login's grant ends up
// paired with this login's client_id. The REST/CLI login path is not
// serialized with background connection flows by the OAuth coordinator.
func TestStaleDCRClient_OrdinaryDCRDoesNotOverwriteConcurrentRegistration(t *testing.T) {
	var f *staleDCRFixture
	var once sync.Once
	f = newStaleDCRFixtureWithOptions(t, oauthserver.Options{
		OnRegister: func() {
			once.Do(func() {
				require.NoError(t, f.db.UpdateOAuthClientCredentials(f.key, "concurrent-winner", "", 1, "http://127.0.0.1:1"+oauth.DefaultRedirectPath))
			})
		},
	}, "stale-dcr-ordinary-race")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	_, err := quickLogin(t, c)
	require.Error(t, err, "sign in again: another login's registration is now stored")
	assert.Equal(t, "concurrent-winner", f.storedClientID(t))
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount())
}

// Every authorize-URL path must abort (not continue with a client storage no
// longer holds) when its ordinary DCR registration was superseded.
func TestDCRSupersededHandledInAllAuthorizePaths(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "connection_oauth.go", nil, 0)
	require.NoError(t, err)
	want := map[string]bool{
		"getAuthorizationURLQuick":           false,
		"handleOAuthAuthorization":           false,
		"handleOAuthAuthorizationWithResult": false,
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if _, tracked := want[fn.Name.Name]; !tracked {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "errDCRRegistrationSuperseded" {
				want[fn.Name.Name] = true
			}
			return true
		})
	}
	for name, handled := range want {
		assert.True(t, handled, "%s must handle errDCRRegistrationSuperseded", name)
	}
}

// The three authorization-URL emission paths are near-duplicates; all three
// must run the stale-client recovery (they change in lockstep).
func TestRecoverStaleDCRClient_CalledFromAllAuthorizePaths(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "connection_oauth.go", nil, 0)
	require.NoError(t, err)
	want := map[string]bool{
		"getAuthorizationURLQuick":           false,
		"handleOAuthAuthorization":           false,
		"handleOAuthAuthorizationWithResult": false,
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if _, tracked := want[fn.Name.Name]; !tracked {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "recoverStaleDCRClient" {
					want[fn.Name.Name] = true
				}
			}
			return true
		})
	}
	for name, called := range want {
		assert.True(t, called, "%s must call recoverStaleDCRClient", name)
	}
}

type probeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f probeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Review round 5 (opencode Sol 6.1): a login that exchanged its code and then
// paused before markOAuthComplete must not, on resuming, write its client id
// over a registration another login stored and completed with in between
// (that would leave the other login's token next to this login's client).
func TestPersistCompletedDCRCredentials_DoesNotOverwriteAnotherClient(t *testing.T) {
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	const name, srvURL = "completion-race", "https://example.com/mcp"
	key := oauth.GenerateServerKey(name, srvURL)
	stored := func() string {
		id, _, _, _, err := db.GetOAuthClientCredentials(key)
		require.NoError(t, err)
		return id
	}
	c := &Client{config: &config.ServerConfig{Name: name, URL: srvURL}, logger: zap.NewNop(), storage: db}

	// Nothing stored: saved.
	c.persistCompletedDCRCredentials("client-a", "")
	assert.Equal(t, "client-a", stored())

	// Same client: refreshed in place.
	c.persistCompletedDCRCredentials("client-a", "")
	assert.Equal(t, "client-a", stored())

	// Another login stored client-b: left in place.
	require.NoError(t, db.UpdateOAuthClientCredentials(key, "client-b", "", 1, "r"))
	c.persistCompletedDCRCredentials("client-a", "")
	assert.Equal(t, "client-b", stored())

	// Operator static client_id: written as before (never a DCR race).
	cs := &Client{config: &config.ServerConfig{Name: name, URL: srvURL, OAuth: &config.OAuthConfig{ClientID: "static-id"}}, logger: zap.NewNop(), storage: db}
	cs.persistCompletedDCRCredentials("static-id", "")
	assert.Equal(t, "static-id", stored())
}

// A registration kept through a callback port change (so its refresh token
// stayed usable) was created for the old redirect_uri. A sign-in on the new
// port must re-register instead of sending the old client_id with a
// redirect_uri a strict provider rejects.
func TestStaleDCRClient_SignInOnNewPortReRegisters(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			testSignInOnNewPortReRegisters(t, legacy)
		})
	}
}

// legacy: the record predates storing the exact redirect_uri (port only).
func testSignInOnNewPortReRegisters(t *testing.T, legacy bool) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "kept-dcr-new-port")
	squatter, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = squatter.Close() })
	port := squatter.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", port, oauth.DefaultRedirectPath)
	if legacy {
		redirectURI = ""
	}
	require.NoError(t, f.db.SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName:   f.key,
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
		TokenType:    "Bearer",
		ClientID:     "kept-client",
		CallbackPort: port,
		RedirectURI:  redirectURI,
	}))
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	result, err := quickLogin(t, c)
	require.NoError(t, err)
	newID := clientIDOf(t, result.AuthURL)
	assert.NotEqual(t, "kept-client", newID)
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount(), "exactly one re-registration")
	assert.EqualValues(t, 1, f.srv.Server.AuthorizeGETCount(), "only the fresh client is probed")
	rec, err := f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	assert.Equal(t, "kept-client", rec.ClientID, "until the sign-in completes, the stored refresh token keeps its client")
	assert.Equal(t, "rt-1", rec.RefreshToken)

	status, body := browserApprove(t, f.srv, result.AuthURL)
	require.Equal(t, http.StatusOK, status, body)
	require.Eventually(t, func() bool {
		rec, err := f.db.GetOAuthToken(f.key)
		return err == nil && rec.ClientID == newID && rec.RefreshToken != "rt-1"
	}, 10*time.Second, 20*time.Millisecond, "the exchange stores the new client with the new token")
	rec, err = f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	assert.NotEqual(t, port, rec.CallbackPort, "the new registration records the port it was made for")
	// Exact match: the redirect_uri registered, sent and stored are one string.
	registered, ok := f.srv.Server.GetClient(newID)
	require.True(t, ok)
	sent := authURLParam(result.AuthURL, "redirect_uri")
	assert.Equal(t, []string{sent}, registered.RedirectURIs)
	assert.Equal(t, sent, rec.RedirectURI)
}

// The promise of keeping the client through a port change: a sign-in on the
// new port that is abandoned after re-registering leaves the stored refresh
// token usable, so an expired access token still refreshes.
func TestStaleDCRClient_RefreshAfterAbandonedSignInOnNewPort(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "kept-dcr-abandoned")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	// A real first sign-in, so the stored refresh token belongs to a client
	// the authorization server knows.
	first, err := quickLogin(t, c)
	require.NoError(t, err)
	status, body := browserApprove(t, f.srv, first.AuthURL)
	require.Equal(t, http.StatusOK, status, body)
	var rec *storage.OAuthTokenRecord
	require.Eventually(t, func() bool {
		rec, err = f.db.GetOAuthToken(f.key)
		return err == nil && rec.RefreshToken != "" && rec.CallbackPort > 0
	}, 10*time.Second, 20*time.Millisecond)
	oldID := rec.ClientID

	// Another process takes the stored port, and the access token expires.
	require.NoError(t, oauth.GetGlobalCallbackManager().StopCallbackServer(f.name))
	var squatter net.Listener
	require.Eventually(t, func() bool {
		squatter, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", rec.CallbackPort))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	t.Cleanup(func() { _ = squatter.Close() })
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, f.db.SaveOAuthToken(rec))

	// A sign-in on the new port re-registers, then the user walks away.
	second, err := quickLogin(t, c)
	require.NoError(t, err)
	newID := clientIDOf(t, second.AuthURL)
	require.NotEqual(t, oldID, newID)

	rec, err = f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	require.Equal(t, oldID, rec.ClientID)
	// As bindOAuthRefresher does: the handler with the config it works from.
	handler := newStaleDCRHelperHandler(f, newID)
	c.issuerSource.Store(&issuerSource{handler: handler, config: c.issuerSource.Load().config})
	tok, err := c.oauthRefreshOnce(handler)(context.Background(), rec)
	require.NoError(t, err, "the refresh token was issued to the stored client and must still refresh")
	assert.NotEmpty(t, tok.AccessToken)
}

// GH #2193 item 4: the test above refreshes while the abandoned sign-in's
// callback waiter is still pending, and its second sign-in's initialize
// refreshes the expired token itself. Here the second sign-in starts with a
// valid token, is abandoned completely (its wait has ended and its state is
// gone), and only then does the access token expire: the refresh must still
// use the stored old client, which the refresh token was issued to.
func TestStaleDCRClient_RefreshAfterFullyAbandonedSignIn(t *testing.T) {
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{}, "kept-dcr-fully-abandoned")
	c := f.client(t, &config.OAuthConfig{Scopes: []string{"read"}})

	first, err := quickLogin(t, c)
	require.NoError(t, err)
	status, body := browserApprove(t, f.srv, first.AuthURL)
	require.Equal(t, http.StatusOK, status, body)
	var rec *storage.OAuthTokenRecord
	require.Eventually(t, func() bool {
		rec, err = f.db.GetOAuthToken(f.key)
		return err == nil && rec.RefreshToken != "" && rec.CallbackPort > 0
	}, 10*time.Second, 20*time.Millisecond)
	// The token row is written during the exchange, before the flow marks
	// itself finished; the next sign-in on this client must wait for that.
	select {
	case exchanged := <-first.Done():
		require.True(t, exchanged)
	case <-time.After(10 * time.Second):
		t.Fatal("the first sign-in did not finish")
	}
	oldID := rec.ClientID
	validAccess := rec.AccessToken

	// Another process takes the stored port; the access token is still valid.
	require.NoError(t, oauth.GetGlobalCallbackManager().StopCallbackServer(f.name))
	var squatter net.Listener
	require.Eventually(t, func() bool {
		squatter, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", rec.CallbackPort))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	t.Cleanup(func() { _ = squatter.Close() })

	// A sign-in on the new port re-registers, then is abandoned for good.
	ctx, cancel := context.WithCancel(context.Background())
	second, err := c.StartOAuthFlowQuick(ctx)
	require.NoError(t, err)
	newID := clientIDOf(t, second.AuthURL)
	require.NotEqual(t, oldID, newID)
	cancel()
	select {
	case exchanged, ok := <-second.Done():
		require.True(t, ok)
		require.False(t, exchanged, "an abandoned sign-in exchanged nothing")
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned sign-in's wait did not end")
	}
	cb, ok := oauth.GetCallbackServer(f.name)
	if ok {
		assert.False(t, cb.HasState(stateOf(t, second.AuthURL)), "the abandoned sign-in's state must be gone")
	}

	rec, err = f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	require.Equal(t, oldID, rec.ClientID, "the abandoned sign-in stored nothing")
	require.Equal(t, validAccess, rec.AccessToken, "the second sign-in did not refresh the valid token")

	// Only now does the access token expire.
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, f.db.SaveOAuthToken(rec))
	// As bindOAuthRefresher does: the handler with the config it works from.
	handler := newStaleDCRHelperHandler(f, newID)
	c.issuerSource.Store(&issuerSource{handler: handler, config: c.issuerSource.Load().config})
	tok, err := c.oauthRefreshOnce(handler)(context.Background(), rec)
	require.NoError(t, err, "the refresh token was issued to the stored client and must still refresh")
	assert.NotEmpty(t, tok.AccessToken)
	rec, err = f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	assert.Equal(t, oldID, rec.ClientID, "the refresh keeps the stored client")
}

func stateOf(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	return u.Query().Get("state")
}

// GH #2193 item 3: a refresh that found the provider had deleted the client
// clears the stored registration between this sign-in's read of it and its
// compare-and-clear. Nothing replaced the registration, so this sign-in must
// re-register as if it had cleared it itself, not ask for a second sign-in.
func TestRecoverStaleDCRClient_ClearedConcurrentlyReRegisters(t *testing.T) {
	ctx := context.Background()
	f := newStaleDCRFixture(t, oauthserver.ErrorMode{AuthorizeUnknownClientJSON400: true}, "stale-dcr-cleared-meanwhile")
	f.seedPersistedClient(t, "dead-client")
	c := &Client{
		config:  &config.ServerConfig{Name: f.name, URL: f.srv.MCPURL, Protocol: "http"},
		logger:  zap.NewNop(),
		storage: f.db,
	}
	h := newStaleDCRHelperHandler(f, "dead-client")
	authURL, err := h.GetAuthorizationURL(ctx, "st", "cc")
	require.NoError(t, err)

	restore := oauth.SetBindingTestHooks(oauth.BindingTestHooks{
		BeforeClear: func(server string, b commitview.CredentialBinding, op string) {
			if server != f.name || op != "dcr_client" {
				return
			}
			// The refresh's own clear of the deleted client lands first.
			cleared, err := f.db.ClearOAuthClientIfBoundAndClientID(f.key, f.name, b, "dead-client")
			require.NoError(t, err)
			require.True(t, cleared)
		},
	})
	t.Cleanup(restore)

	recovered, err := c.recoverStaleDCRClient(ctx, h, expectationOf(t, h), "dead-client", authURL, "st", "cc", nil, "corr")
	require.NoError(t, err, "a registration cleared (not replaced) meanwhile must not stop the sign-in")
	newID := clientIDOf(t, recovered)
	assert.NotEmpty(t, newID)
	assert.NotEqual(t, "dead-client", newID)
	assert.Equal(t, newID, f.storedClientID(t), "the new registration must be persisted")
	assert.EqualValues(t, 1, f.srv.Server.RegistrationCount())
}
