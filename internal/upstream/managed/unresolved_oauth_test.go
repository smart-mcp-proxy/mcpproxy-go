package managed

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// Issue #2396: logout revokes with the client secret the config resolved to.
// Whether that secret resolved does not depend on the transport, so a server
// with a command and a URL (classified as stdio, signed in through its URL)
// has the verdict too. The resolved value itself looks like a reference here:
// without the verdict, revocation was skipped.
func TestUnresolvedOAuthCredentials_EveryTransport(t *testing.T) {
	t.Setenv("LOGOUT_TEST_SECRET", "rotated-${env:OTHER}-value")
	for name, sc := range map[string]config.ServerConfig{
		"http":                 {Protocol: "http", URL: "https://x.example/mcp"},
		"auto with a command":  {Protocol: "auto", URL: "https://x.example/mcp", Command: "true"},
		"stdio":                {Protocol: "stdio", URL: "https://x.example/mcp", Command: "true"},
		"no protocol, command": {URL: "https://x.example/mcp", Command: "true"},
	} {
		t.Run(name, func(t *testing.T) {
			build := func(clientID, clientSecret string) *Client {
				cfg := sc
				cfg.Name = "s"
				cfg.OAuth = &config.OAuthConfig{ClientID: clientID, ClientSecret: clientSecret}
				mc, err := NewClient("s", &cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
				require.NoError(t, err)
				return mc
			}

			mc := build("id", "${env:LOGOUT_TEST_SECRET}")
			require.Equal(t, "rotated-${env:OTHER}-value", mc.ResolvedConfig().OAuth.ClientSecret)
			got, ok := mc.UnresolvedOAuthCredentials()
			assert.True(t, ok, "the secret was resolved, so there is a verdict")
			assert.Equal(t, oauth.UnresolvedClientCredentials{}, got)

			got, ok = build("id", "${env:LOGOUT_TEST_MISSING}").UnresolvedOAuthCredentials()
			assert.True(t, ok)
			assert.Equal(t, oauth.UnresolvedClientCredentials{ClientSecret: true}, got)

			got, ok = build("${env:LOGOUT_TEST_MISSING}", "s").UnresolvedOAuthCredentials()
			assert.True(t, ok)
			assert.Equal(t, oauth.UnresolvedClientCredentials{ClientID: true}, got)
		})
	}
}

// Without a resolver nothing was resolved: there is no verdict, and logout
// checks the values instead.
func TestUnresolvedOAuthCredentials_NoResolver(t *testing.T) {
	cfg := &config.ServerConfig{Name: "s", Protocol: "http", URL: "https://x.example/mcp",
		OAuth: &config.OAuthConfig{ClientSecret: "${env:X}"}}
	mc, err := NewClient("s", cfg, zap.NewNop(), nil, &config.Config{}, nil, nil)
	require.NoError(t, err)
	_, ok := mc.UnresolvedOAuthCredentials()
	assert.False(t, ok)

	_, ok = (*Client)(nil).UnresolvedOAuthCredentials()
	assert.False(t, ok)
}
