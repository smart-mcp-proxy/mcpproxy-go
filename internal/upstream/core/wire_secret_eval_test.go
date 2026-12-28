package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func newWireFlagTestClient(t *testing.T, sc *config.ServerConfig) *Client {
	t.Helper()
	logger := zap.NewNop()
	db := makeTempDB(t, logger)
	resolver := makeResolverWithMock(&MockSecretProvider{})
	c, err := NewClientWithOptions("wire-flag", sc, logger, &config.LogConfig{}, &config.Config{}, db, false, resolver)
	require.NoError(t, err)
	return c
}

// Issue #2396: the HTTP-wire unresolved-secret verdict is only computed for
// HTTP-family transports. A stdio-detected client must report the evaluation
// as unavailable so logout revocation falls back to its own value check.
func TestWireSecretsEvaluated_FollowsTransport(t *testing.T) {
	stdio := &config.ServerConfig{Name: "stdio-server", Protocol: "stdio", Command: "echo"}
	cStdio := newWireFlagTestClient(t, stdio)
	assert.False(t, cStdio.WireSecretsEvaluated())

	http := &config.ServerConfig{Name: "http-server", Protocol: "http", URL: "https://example.com/mcp"}
	cHTTP := newWireFlagTestClient(t, http)
	assert.True(t, cHTTP.WireSecretsEvaluated())
}

func TestWireSecretsEvaluated_NilReceiver(t *testing.T) {
	var c *Client
	assert.False(t, c.WireSecretsEvaluated())
}
