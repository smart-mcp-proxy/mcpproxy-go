package upstream

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// GH #2402. A stored access token is expired and the provider rejects the
// refresh token. A user-requested login used to die with "failed to get OAuth
// handler from error" because the refresh failure is not a 401 challenge.
// The login must still return an authorization URL.
func TestStartManualOAuthQuick_RejectedRefreshStillStartsAuthorization(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1")
	t.Setenv("CI", "")

	srv := oauthserver.Start(t, oauthserver.Options{})
	t.Cleanup(func() { _ = srv.Shutdown() })
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const name = "relogin-rejected-refresh"
	t.Cleanup(func() {
		if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
			_ = mgr.StopCallbackServer(name)
		}
	})

	m := NewManager(zap.NewNop(), &config.Config{}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.shutdownCancel() })
	require.NoError(t, m.AddServerConfig(name, &config.ServerConfig{
		Name: name, URL: srv.MCPURL, Protocol: "http", Enabled: false,
		OAuth: &config.OAuthConfig{Scopes: []string{"read"}},
	}))

	result, err := m.StartManualOAuthQuick(name)
	require.NoError(t, err)
	require.NotEmpty(t, result.AuthURL)
	completeTestSignIn(t, srv, result.AuthURL)

	key := oauth.GenerateServerKey(name, srv.MCPURL)
	require.Eventually(t, func() bool {
		rec, err := db.GetOAuthToken(key)
		return err == nil && rec != nil && rec.AccessToken != "" && rec.RefreshToken != ""
	}, 10*time.Second, 50*time.Millisecond, "the first sign-in must store an access and a refresh token")
	time.Sleep(2500 * time.Millisecond)

	rec, err := db.GetOAuthToken(key)
	require.NoError(t, err)
	rec.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, db.SaveOAuthToken(rec))
	// New Relic and similar providers answer the refresh grant with HTTP 403
	// access_denied rather than invalid_grant. That class is not terminal, so
	// the login probe sees a refresh failure instead of a 401 challenge.
	srv.Server.SetErrorMode(oauthserver.ErrorMode{TokenRefreshAccessDenied: true})

	result, err = m.StartManualOAuthQuick(name)
	require.NoError(t, err, "a manual login must start even when the stored refresh token is rejected")
	require.NotNil(t, result)
	require.NotEmpty(t, result.AuthURL)
	require.Contains(t, result.AuthURL, srv.AuthorizationEndpoint)
}
