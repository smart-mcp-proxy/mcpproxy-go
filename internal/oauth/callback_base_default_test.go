package oauth

import (
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/stretchr/testify/assert"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2253: the global oauth_callback_base_url reaches the OAuth config
// through Env, and the per-server value (or the "loopback" opt-out) wins.
func TestCreateOAuthConfig_GlobalCallbackBaseURL(t *testing.T) {
	const global = "https://ha.example:8447"
	for _, tc := range []struct {
		name  string
		oauth *config.OAuthConfig
		want  func(loopback string) string
	}{
		{"inherits with no oauth block", nil, func(string) string { return global + "/oauth/callback/cb-default-inherit-nil" }},
		{"inherits with empty value", &config.OAuthConfig{ClientID: "static", Scopes: []string{"read"}}, func(string) string { return global + "/oauth/callback/cb-default-inherit-empty" }},
		{"per-server wins", &config.OAuthConfig{ClientID: "static", Scopes: []string{"read"}, CallbackBaseURL: "https://own.example"}, func(string) string { return "https://own.example/oauth/callback/cb-default-own" }},
		{"opt-out keeps loopback", &config.OAuthConfig{ClientID: "static", Scopes: []string{"read"}, CallbackBaseURL: config.OAuthCallbackBaseURLLoopback}, func(l string) string { return l }},
	} {
		name := map[string]string{
			"inherits with no oauth block": "cb-default-inherit-nil",
			"inherits with empty value":    "cb-default-inherit-empty",
			"per-server wins":              "cb-default-own",
			"opt-out keeps loopback":       "cb-default-optout",
		}[tc.name]
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { _ = GetGlobalCallbackManager().StopCallbackServer(name) })
			sc := &config.ServerConfig{Name: name, URL: "http://127.0.0.1:1/mcp", OAuth: tc.oauth}
			cfg, _, err := CreateOAuthConfigWithEnv(Env{DefaultCallbackBaseURL: global}, sc, nil, zap.NewNop())
			require.NoError(t, err)
			require.NotNil(t, cfg)
			cb, ok := GetCallbackServer(name)
			require.True(t, ok)
			require.Equal(t, tc.want(cb.RedirectURI), cfg.RedirectURI)
			require.Equal(t, cfg.RedirectURI, cb.EffectiveRedirectURI())
		})
	}
}

// Without a global the behaviour is unchanged: loopback unless the server
// sets its own value.
func TestCreateOAuthConfig_NoGlobalCallbackBaseURL(t *testing.T) {
	name := "cb-default-none"
	t.Cleanup(func() { _ = GetGlobalCallbackManager().StopCallbackServer(name) })
	sc := &config.ServerConfig{Name: name, URL: "http://127.0.0.1:1/mcp", OAuth: &config.OAuthConfig{ClientID: "static", Scopes: []string{"read"}}}
	cfg, _, err := CreateOAuthConfigWithEnv(Env{}, sc, nil, zap.NewNop())
	require.NoError(t, err)
	cb, ok := GetCallbackServer(name)
	require.True(t, ok)
	require.Equal(t, cb.RedirectURI, cfg.RedirectURI)
}

// Review round 2 (issue #2253): a live change of the global callback origin
// moves a signed-in server's redirect URI without signing it out. The stored
// refresh token works only with the client it was issued to and a refresh
// sends no redirect_uri, so the registration is kept while a public client's
// refresh grant needs it (as for a callback port change); a sign-in on the
// new address re-registers (recoverStaleDCRClient). Otherwise it is cleared
// for re-registration as before.
func TestCallbackBaseChangeKeepsRegistrationWithRefreshToken(t *testing.T) {
	for _, tc := range []struct {
		name         string
		refreshToken string
		clientSecret string
		wantClientID string
	}{
		{"refresh token stored", "rt-1", "", "dcr-client"},
		{"no refresh token", "", "", ""},
		{"confidential client", "rt-1", "secret", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newUnreachableUpstream(t)
			store := setupTestStorage(t)
			serverName := "callback-base-change-refresh"
			stopCallbackServer(t, serverName)
			serverURL := upstream.URL + "/mcp"
			serverKey := GenerateServerKey(serverName, serverURL)

			require.NoError(t, store.SaveOAuthToken(&storage.OAuthTokenRecord{
				ServerName:   serverKey,
				AccessToken:  "at-1",
				RefreshToken: tc.refreshToken,
				TokenType:    "Bearer",
				ExpiresAt:    time.Now().Add(time.Hour),
				ClientID:     "dcr-client",
				ClientSecret: tc.clientSecret,
				CallbackPort: 43219,
				RedirectURI:  "https://old.example/oauth/callback/" + serverName,
			}))

			cfg, _, err := CreateOAuthConfigWithEnv(Env{DefaultCallbackBaseURL: "https://new.example"}, &config.ServerConfig{Name: serverName, URL: serverURL}, store, zap.NewNop())
			require.NoError(t, err)
			require.Equal(t, "https://new.example/oauth/callback/"+serverName, cfg.RedirectURI)

			assert.Equal(t, tc.wantClientID, cfg.ClientID)
			rec, err := store.GetOAuthToken(serverKey)
			require.NoError(t, err)
			assert.Equal(t, tc.wantClientID, rec.ClientID)
			assert.Equal(t, tc.refreshToken, rec.RefreshToken, "the token itself is never touched")
		})
	}
}
