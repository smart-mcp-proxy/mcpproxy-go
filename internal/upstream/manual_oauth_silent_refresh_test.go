package upstream

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// silentRefreshFixture is a manager whose server already holds a token from a
// completed sign-in, with the access token expired and the refresh token
// still good: the state in which a new sign-in's own initialize refreshes the
// token silently (GH #2193).
type silentRefreshFixture struct {
	srv  *oauthserver.ServerResult
	db   *storage.BoltDB
	m    *Manager
	name string
	key  string
}

func newSilentRefreshFixture(t *testing.T, name string, oauthBlock *config.OAuthConfig) *silentRefreshFixture {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1")
	t.Setenv("CI", "")

	srv := oauthserver.Start(t, oauthserver.Options{})
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() {
		if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
			_ = mgr.StopCallbackServer(name)
		}
	})

	// Disabled: no managed connection (and so no refresh of its own) runs
	// beside the sign-ins this test drives.
	m := NewManager(zap.NewNop(), &config.Config{}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.shutdownCancel() })
	require.NoError(t, m.AddServerConfig(name, &config.ServerConfig{
		Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: false, OAuth: oauthBlock,
	}))
	f := &silentRefreshFixture{srv: srv, db: db, m: m, name: name, key: oauth.GenerateServerKey(name, srv.MCPURL)}

	// First sign-in, completed: leaves an access and a refresh token.
	result, err := m.StartManualOAuthQuick(name)
	require.NoError(t, err)
	require.NotEmpty(t, result.AuthURL)
	completeTestSignIn(t, srv, result.AuthURL)
	require.Eventually(t, func() bool {
		rec, err := db.GetOAuthToken(f.key)
		return err == nil && rec != nil && rec.AccessToken != "" && rec.RefreshToken != ""
	}, 10*time.Second, 50*time.Millisecond, "the first sign-in must store an access and a refresh token")
	// Its watcher reacts within one tick; let it finish before the next login.
	time.Sleep(2500 * time.Millisecond)

	// Expire the access token; the refresh token stays valid.
	rec, err := db.GetOAuthToken(f.key)
	require.NoError(t, err)
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, db.SaveOAuthToken(rec))
	return f
}

func (f *silentRefreshFixture) accessToken(t *testing.T) string {
	t.Helper()
	rec, err := f.db.GetOAuthToken(f.key)
	require.NoError(t, err)
	require.NotNil(t, rec)
	return rec.AccessToken
}

// GH #2193 item 1. A sign-in started while the refresh token still works
// refreshes the expired access token during its own initialize. The watcher
// took that new token for "this login finished" and cancelled the callback
// wait, so the user who then approved in the browser was told mcpproxy was
// not waiting. The wait must end only on this login's own code exchange.
func TestStartManualOAuthQuick_SilentRefreshDoesNotEndLogin(t *testing.T) {
	f := newSilentRefreshFixture(t, "relogin-silent-refresh", &config.OAuthConfig{Scopes: []string{"read"}})
	expired := f.accessToken(t)

	result, err := f.m.StartManualOAuthQuick(f.name)
	require.NoError(t, err)
	require.NotEmpty(t, result.AuthURL)

	// Precondition: the sign-in's own initialize refreshed the token.
	refreshed := f.accessToken(t)
	require.NotEqual(t, expired, refreshed, "the sign-in's initialize must have refreshed the expired token")

	// Let the watcher tick (2 s): the old code cancelled the wait here.
	time.Sleep(3 * time.Second)

	completeTestSignIn(t, f.srv, result.AuthURL)
	require.Eventually(t, func() bool {
		return f.accessToken(t) != refreshed
	}, 10*time.Second, 50*time.Millisecond, "the token from this sign-in must be stored")
}

// GH #2193 item 2. A server with no oauth block that holds a stored OAuth
// token: the sign-in's initialize succeeds (after a silent refresh), and the
// login was refused as "no authentication required", so a user could not
// sign in again (to switch accounts, say). A user-requested login on a server
// with a stored token must start a real authorization.
func TestStartManualOAuthQuick_StoredTokenNoOAuthBlockStartsAuthorization(t *testing.T) {
	f := newSilentRefreshFixture(t, "relogin-no-oauth-block", nil)

	result, err := f.m.StartManualOAuthQuick(f.name)
	require.NoError(t, err, "a user-requested sign-in on a server with a stored token must start")
	require.NotNil(t, result)
	require.NotEmpty(t, result.AuthURL)
	assert.Contains(t, result.AuthURL, f.srv.AuthorizationEndpoint)
	// Compare with the token after the sign-in's own silent refresh, so only
	// this sign-in's code exchange can satisfy the check below.
	before := f.accessToken(t)

	completeTestSignIn(t, f.srv, result.AuthURL)
	require.Eventually(t, func() bool {
		tok := f.accessToken(t)
		return tok != "" && tok != before
	}, 10*time.Second, 50*time.Millisecond, "the token from this sign-in must be stored")
}
