package oauth

import (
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
