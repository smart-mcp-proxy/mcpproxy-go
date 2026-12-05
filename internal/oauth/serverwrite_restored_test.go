package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Every value the revert restored is cleared and named; values the caller
// sent itself are kept.
func TestClearRestoredOAuthValues(t *testing.T) {
	stored := &config.OAuthConfig{
		ClientID:     "kept-client",
		ClientSecret: "s3cr3t-value-abcdef",
		RedirectURI:  "http://127.0.0.1:8765/cb?access_token=ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		ExtraParams:  map[string]string{"api_key": "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "resource": "https://r.example"},
	}
	sent := &config.OAuthConfig{
		ClientID:     "new-client",
		ClientSecret: LiveRedaction.Leaf("client_secret", stored.ClientSecret),
		RedirectURI:  LiveRedaction.Leaf("redirect_uri", stored.RedirectURI),
		ExtraParams: map[string]string{
			"api_key":  LiveRedaction.Leaf("api_key", stored.ExtraParams["api_key"]),
			"resource": "https://r.example",
		},
	}
	restored := *sent
	restored.ExtraParams = map[string]string{"api_key": sent.ExtraParams["api_key"], "resource": "https://r.example"}
	require.NoError(t, UnmaskLiveOAuth(&restored, stored))
	require.Equal(t, stored.RedirectURI, restored.RedirectURI, "the fixture must revert")
	require.Equal(t, stored.ExtraParams["api_key"], restored.ExtraParams["api_key"], "the fixture must revert")

	cleared, names := ClearRestoredOAuthValues(sent, &restored)
	assert.Equal(t, []string{"oauth.client_secret", "oauth.redirect_uri", "oauth.extra_params.api_key"}, names)
	assert.Empty(t, cleared.ClientSecret)
	assert.Empty(t, cleared.RedirectURI)
	assert.Equal(t, "new-client", cleared.ClientID)
	assert.Equal(t, map[string]string{"api_key": "", "resource": "https://r.example"}, cleared.ExtraParams, "the key stays, so a rule about the key still fires")
	assert.Equal(t, stored.RedirectURI, restored.RedirectURI, "the input is not modified")

	same, none := ClearRestoredOAuthValues(nil, &restored)
	assert.Same(t, &restored, same)
	assert.Empty(t, none)
}
