package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// The read doors mask callback_base_url with the leaf rule, so a client that
// sends the block back unedited must get the stored value, not a 400.
func TestUnmaskLiveOAuth_RevertsCallbackBaseURL(t *testing.T) {
	const stored = "https://proxy.example.com/ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	masked := LiveRedaction.Leaf("callback_base_url", stored)
	require.NotEqual(t, stored, masked, "the fixture must render masked")

	incoming := &config.OAuthConfig{CallbackBaseURL: masked}
	require.NoError(t, UnmaskLiveOAuth(incoming, &config.OAuthConfig{CallbackBaseURL: stored}))
	assert.Equal(t, stored, incoming.CallbackBaseURL)
}
