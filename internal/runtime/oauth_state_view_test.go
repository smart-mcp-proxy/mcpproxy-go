package runtime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// The server's oauth object reports the stored registration and whether the
// sign-in can be refreshed, and never a token or the registration's secret.
func TestGetAllServers_ReportsOAuthRegistrationWithoutSecrets(t *testing.T) {
	sc := oauthHTTP("o", "read")
	rt, _ := newSpec116Runtime(t, nil, sc)
	require.NoError(t, rt.storageManager.GetBoltDB().SaveOAuthToken(&storage.OAuthTokenRecord{
		ServerName: oauth.GenerateServerKey("o", sc.URL), DisplayName: "o",
		AccessToken: "access-token-value", RefreshToken: "refresh-token-value", TokenType: "Bearer",
		ExpiresAt: time.Now().Add(time.Hour),
		ClientID:  "dcr-client-id", ClientSecret: "dcr-client-secret-value",
		RedirectURI: "http://127.0.0.1:43123/oauth/callback",
	}))

	rt.Supervisor().StateView().UpdateServer("o", func(st *stateview.ServerStatus) {
		st.Name = "o"
		st.Config = rt.ConfigSnapshot().GetServer("o")
	})

	rows, err := rt.GetAllServers()
	require.NoError(t, err)
	var o map[string]interface{}
	for _, row := range rows {
		if row["name"] == "o" {
			o, _ = row["oauth"].(map[string]interface{})
		}
	}
	require.NotNil(t, o, "rows: %v", rows)
	assert.Equal(t, "dcr-client-id", o["registered_client_id"])
	assert.Equal(t, "http://127.0.0.1:43123/oauth/callback", o["registered_redirect_uri"])
	assert.Equal(t, true, o["has_refresh_token"])
	assert.NotContains(t, o, "discovery", "nothing was discovered in this process")

	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	for _, secret := range []string{"access-token-value", "refresh-token-value", "dcr-client-secret-value"} {
		assert.NotContains(t, string(raw), secret)
	}
}

// What discovery last found is reported under the server's oauth object.
func TestGetAllServers_ReportsOAuthDiscovery(t *testing.T) {
	found := map[string]interface{}{"issuer": "https://as.example.com", "token_endpoint": "https://as.example.com/token"}
	orig := lastOAuthDiscovery
	lastOAuthDiscovery = func(sc *config.ServerConfig) map[string]interface{} {
		if sc != nil && sc.Name == "o" {
			return found
		}
		return nil
	}
	t.Cleanup(func() { lastOAuthDiscovery = orig })
	o := oauthView(t, oauthHTTP("o", "read"), &storage.OAuthTokenRecord{AccessToken: "a", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)})
	assert.Equal(t, found, o["discovery"])
}

// oauthView returns the oauth object GetAllServers reports for sc after the
// given record is stored.
func oauthView(t *testing.T, sc *config.ServerConfig, rec *storage.OAuthTokenRecord) map[string]interface{} {
	t.Helper()
	rt, _ := newSpec116Runtime(t, nil, sc)
	rec.ServerName, rec.DisplayName = oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name
	require.NoError(t, rt.storageManager.GetBoltDB().SaveOAuthToken(rec))
	rt.Supervisor().StateView().UpdateServer(sc.Name, func(st *stateview.ServerStatus) {
		st.Name = sc.Name
		st.Config = rt.ConfigSnapshot().GetServer(sc.Name)
	})
	rows, err := rt.GetAllServers()
	require.NoError(t, err)
	for _, row := range rows {
		if row["name"] == sc.Name {
			o, _ := row["oauth"].(map[string]interface{})
			return o
		}
	}
	t.Fatalf("server %s not listed: %v", sc.Name, rows)
	return nil
}

// A registration left by a sign-in that never finished is reported, so it can
// be forgotten; a client configured in the oauth block is not a registration.
func TestGetAllServers_OAuthRegistrationCases(t *testing.T) {
	dcrOnly := oauthView(t, oauthHTTP("o", "read"), &storage.OAuthTokenRecord{
		ClientID: "dcr-client-id", ClientSecret: "dcr-client-secret-value", RedirectURI: "http://127.0.0.1:43123/oauth/callback",
	})
	require.NotNil(t, dcrOnly)
	assert.Equal(t, "dcr-client-id", dcrOnly["registered_client_id"])
	assert.NotContains(t, dcrOnly, "has_refresh_token")

	sc := oauthHTTP("s", "read")
	sc.OAuth.ClientID = "static-client"
	static := oauthView(t, sc, &storage.OAuthTokenRecord{
		AccessToken: "access-token-value", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), ClientID: "static-client",
	})
	require.NotNil(t, static)
	assert.NotContains(t, static, "registered_client_id", "a configured client is not a registration")
}
