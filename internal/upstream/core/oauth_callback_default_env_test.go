package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2253: the client hands the global default to the OAuth layer.
func TestOAuthEnvCarriesGlobalCallbackBaseURL(t *testing.T) {
	c := &Client{config: &config.ServerConfig{Name: "s"}, globalConfig: &config.Config{OAuthCallbackBaseURL: "https://ha.example"}}
	assert.Equal(t, "https://ha.example", c.oauthEnv(context.Background()).DefaultCallbackBaseURL)

	bare := &Client{config: &config.ServerConfig{Name: "s"}}
	assert.Empty(t, bare.oauthEnv(context.Background()).DefaultCallbackBaseURL)
}

// A hot reload pushes the new global into a running client, so its next
// sign-in uses the same callback address as a transient login client built
// from the manager's current global config.
func TestOAuthEnvFollowsPushedGlobalCallbackBaseURL(t *testing.T) {
	c := &Client{config: &config.ServerConfig{Name: "s"}, globalConfig: &config.Config{OAuthCallbackBaseURL: "https://old.example"}}
	c.SetDefaultOAuthCallbackBaseURL("https://new.example")
	assert.Equal(t, "https://new.example", c.oauthEnv(context.Background()).DefaultCallbackBaseURL)
	c.SetDefaultOAuthCallbackBaseURL("")
	assert.Empty(t, c.oauthEnv(context.Background()).DefaultCallbackBaseURL, "clearing the global is pushed too")
}
