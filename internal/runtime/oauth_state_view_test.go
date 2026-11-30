package runtime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
