package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// A reconnect whose token refresh meets a failing token endpoint must keep the
// stored sign-in: the 5xx is the provider's, not the MCP server's answer to a
// bad token. The connection recovers when the provider is back.
func TestOAuthReconnect_TokenEndpointOutageKeepsSignIn(t *testing.T) {
	cfg := fastRecoveryConfig()
	f := newRecoveryFixture(t, &cfg)
	c, key := signInOAuthServer(t, f, "oauth-refresh-outage")
	stale := expireToken(t, f, key)
	before, err := f.db.GetOAuthToken(key)
	require.NoError(t, err)

	f.srv.Server.SetErrorMode(oauthserver.ErrorMode{TokenServerError: true})
	require.NoError(t, c.Disconnect())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = c.Connect(ctx)
	require.Error(t, err)
	t.Logf("connect during the outage: %v", err)

	rec, err := f.db.GetOAuthToken(key)
	require.NoError(t, err, "the stored sign-in is kept")
	assert.Equal(t, before.RefreshToken, rec.RefreshToken)

	f.srv.Server.SetErrorMode(oauthserver.ErrorMode{})
	oauth.DefaultRefreshCoordinator().ClearTransientCooldown(key, c.CredentialBinding())
	require.Eventually(t, func() bool {
		if !c.IsConnected() && !c.IsConnecting() {
			_ = c.Connect(ctx)
		}
		return c.IsConnected()
	}, 30*time.Second, 100*time.Millisecond, "connects again without a new sign-in")
	rec, err = f.db.GetOAuthToken(key)
	require.NoError(t, err)
	assert.NotEqual(t, stale, rec.AccessToken, "with a refreshed token")
}

// A refresh token the provider rejects still asks for a new sign-in.
func TestOAuthReconnect_InvalidGrantStillNeedsSignIn(t *testing.T) {
	cfg := fastRecoveryConfig()
	f := newRecoveryFixture(t, &cfg)
	c, key := signInOAuthServer(t, f, "oauth-refresh-rejected")
	expireToken(t, f, key)

	f.srv.Server.SetErrorMode(oauthserver.ErrorMode{TokenInvalidGrant: true})
	require.NoError(t, c.Disconnect())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := c.Connect(ctx)
	require.ErrorContains(t, err, "OAuth authorization during MCP init failed", "the sign-in flow was started")
	assert.False(t, oauth.DefaultRefreshCoordinator().TransientlyFailing(key, c.CredentialBinding()))
}

// An MCP server that itself answers 500 to the token still has it cleared.
func TestOAuthReconnect_MCPServerErrorStillClearsToken(t *testing.T) {
	cfg := fastRecoveryConfig()
	f := newRecoveryFixture(t, &cfg)
	c, key := signInOAuthServer(t, f, "oauth-mcp-500")
	expireToken(t, f, key)

	crashing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer crashing.Close()
	require.NoError(t, c.Disconnect())
	f.relay.Down()
	f.relay.target = crashing.Listener.Addr().String()
	f.relay.Up()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.Error(t, c.Connect(ctx))
	_, err := f.db.GetOAuthToken(key)
	require.Error(t, err, "the token the MCP server crashes on is cleared")
}
