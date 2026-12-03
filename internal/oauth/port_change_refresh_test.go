package oauth

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// When the stored callback port is taken by another process, the callback
// server binds another one. Clearing the DCR registration then left the stored
// refresh token with no client to refresh with, so every refresh failed until
// the user signed in again. A public client is kept while a refresh token
// depends on it, records from before the exact redirect_uri was stored
// included; otherwise it is cleared as before.
func TestCallbackPortChangeKeepsRegistrationWithRefreshToken(t *testing.T) {
	for _, tc := range []struct {
		name         string
		refreshToken string
		clientSecret string
		legacy       bool
		wantClientID string
	}{
		{"refresh token stored", "rt-1", "", false, "dcr-client"},
		{"record without redirect_uri", "rt-1", "", true, "dcr-client"},
		{"no refresh token", "", "", false, ""},
		{"confidential client", "rt-1", "secret", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newUnreachableUpstream(t)
			store := setupTestStorage(t)
			serverName := "port-change-refresh"
			stopCallbackServer(t, serverName)
			serverURL := upstream.URL + "/mcp"
			serverKey := GenerateServerKey(serverName, serverURL)

			squatter, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = squatter.Close() })
			storedPort := squatter.Addr().(*net.TCPAddr).Port
			redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", storedPort, DefaultRedirectPath)
			if tc.legacy {
				redirectURI = ""
			}

			require.NoError(t, store.SaveOAuthToken(&storage.OAuthTokenRecord{
				ServerName:   serverKey,
				AccessToken:  "at-1",
				RefreshToken: tc.refreshToken,
				TokenType:    "Bearer",
				ExpiresAt:    time.Now().Add(time.Hour),
				ClientID:     "dcr-client",
				ClientSecret: tc.clientSecret,
				CallbackPort: storedPort,
				RedirectURI:  redirectURI,
			}))

			cfg, err := CreateOAuthConfigWithLogger(&config.ServerConfig{Name: serverName, URL: serverURL}, store, zap.NewNop())
			require.NoError(t, err)
			callback, ok := GetCallbackServer(serverName)
			require.True(t, ok)
			require.NotEqual(t, storedPort, callback.Port, "the stored port is taken, so the callback server moves")

			assert.Equal(t, tc.wantClientID, cfg.ClientID)
			rec, err := store.GetOAuthToken(serverKey)
			require.NoError(t, err)
			assert.Equal(t, tc.wantClientID, rec.ClientID)
			assert.Equal(t, tc.refreshToken, rec.RefreshToken, "the token itself is never touched")
		})
	}
}
