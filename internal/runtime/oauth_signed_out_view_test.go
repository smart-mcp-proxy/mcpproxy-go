package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func oauthRow(t *testing.T, rt *Runtime, sc *config.ServerConfig, state, lastError string) (map[string]interface{}, *contracts.HealthStatus) {
	t.Helper()
	rt.Supervisor().StateView().UpdateServer(sc.Name, func(st *stateview.ServerStatus) {
		st.Name = sc.Name
		st.Config = sc
		st.Enabled = true
		st.State = state
		st.LastError = lastError
	})
	rows, err := rt.GetAllServers()
	require.NoError(t, err)
	for _, row := range rows {
		if row["name"] == sc.Name {
			h, ok := row["health"].(*contracts.HealthStatus)
			require.True(t, ok, "health is %T", row["health"])
			return row, h
		}
	}
	t.Fatalf("server %s not listed", sc.Name)
	return nil, nil
}

// Issue #2488: after Forget on a server whose OAuth was discovered (no oauth
// block), nothing on disk said it was an OAuth server any more, so it lost its
// sign-in button until a reconnect detected OAuth again.
func TestGetAllServers_ForgottenDiscoveredServerStillOffersSignIn(t *testing.T) {
	as := newLogoutAS(t)
	sc := as.serverConfig("o")
	sc.OAuth = nil
	rt := newStaleTokenRuntime(t)
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))

	// A logout that removed nothing says nothing about OAuth.
	_, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)
	row, _ := oauthRow(t, rt, sc, "disconnected", "")
	assert.Nil(t, row["oauth"], "a server that never used OAuth is not reported as one")

	saveLiveToken(t, rt, oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name, "access-A", "refresh-A")
	_, err = rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)

	row, h := oauthRow(t, rt, sc, "disconnected", "")
	require.NotNil(t, row["oauth"])
	assert.Equal(t, true, row["oauth"].(map[string]interface{})["autodiscovery"])
	assert.Equal(t, "none", row["oauth_status"])
	assert.Equal(t, false, row["authenticated"])
	assert.Equal(t, health.ActionLogin, h.Action)
	assert.Equal(t, "Logged out", h.Summary)
}

// A record left by an earlier login does not turn a server with a static
// Authorization header into an OAuth server when it is cleared.
func TestGetAllServers_ForgottenStaleRecordOfAStaticHeaderServer(t *testing.T) {
	as := newLogoutAS(t)
	sc := as.serverConfig("o")
	sc.OAuth = nil
	sc.Headers = map[string]string{"Authorization": "Bearer static-value"}
	rt := newStaleTokenRuntime(t)
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	saveLiveToken(t, rt, oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name, "access-A", "refresh-A")
	_, err := rt.TriggerOAuthLogout(sc.Name)
	require.NoError(t, err)

	row, h := oauthRow(t, rt, sc, "disconnected", "")
	assert.Nil(t, row["oauth"])
	assert.Equal(t, health.ActionRestart, h.Action)
}

// Issue #2488: an unreachable server whose error text mentions a token was
// reported as having refused the sign-in.
func TestGetAllServers_NetworkErrorIsNotARefusedSignIn(t *testing.T) {
	const prefix = `failed to connect: all authentication strategies failed, last error: OAuth: Post "https://up.example.com/mcp?token=***": `

	sc := oauthHTTP("o", "read")
	rt, _ := newSpec116Runtime(t, nil, sc)
	require.NoError(t, rt.storageManager.GetBoltDB().SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: oauth.GenerateServerKey(sc.Name, sc.URL), DisplayName: sc.Name,
		AccessToken: "a", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour),
	}))

	for _, cause := range []string{
		"dial tcp 192.0.2.1:443: connect: connection refused",
		"tls: failed to verify certificate: x509: certificate has expired or is not yet valid",
		"net/http: TLS handshake timeout",
	} {
		row, h := oauthRow(t, rt, sc, "error", prefix+cause)
		assert.Equal(t, "authenticated", row["oauth_status"], cause)
		assert.NotEqual(t, health.ActionLogin, h.Action, cause)
	}

	row, _ := oauthRow(t, rt, sc, "error", "401 Unauthorized: invalid token")
	assert.Equal(t, "error", row["oauth_status"], "a real refusal is still shown")
}
