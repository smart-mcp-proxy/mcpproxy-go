package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestApplyServerUpdates_OAuth(t *testing.T) {
	existing := &config.ServerConfig{Name: "ha", OAuth: &config.OAuthConfig{ClientID: "a", ClientSecret: "s", RedirectURI: "http://127.0.0.1:1/cb"}}

	applyServerUpdates(existing, &config.ServerConfig{Name: "ha"})
	require.NotNil(t, existing.OAuth)
	assert.Equal(t, "s", existing.OAuth.ClientSecret, "an update without oauth leaves the block alone")

	applyServerUpdates(existing, &config.ServerConfig{Name: "ha", OAuth: &config.OAuthConfig{ClientID: "b"}})
	assert.Equal(t, &config.OAuthConfig{ClientID: "b"}, existing.OAuth, "a present block replaces the stored one")

	removal := &config.ServerConfig{Name: "ha"}
	removal.MarkOAuthRemoved()
	applyServerUpdates(existing, removal)
	assert.Nil(t, existing.OAuth, "a removal mark deletes the block")
}
