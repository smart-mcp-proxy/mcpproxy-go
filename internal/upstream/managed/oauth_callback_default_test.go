package managed

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// Issue #2253: a hot reload of oauth_callback_base_url reaches the running
// core client, so the instance and a transient login client (built from the
// manager's current global) agree on the callback address.
func TestSetGlobalConfig_PushesOAuthCallbackBaseURL(t *testing.T) {
	sc := &config.ServerConfig{Name: "s", URL: "https://example.invalid/mcp", Protocol: "http"}
	cc, err := core.NewClient("s", sc, zap.NewNop(), nil, &config.Config{OAuthCallbackBaseURL: "https://old.example"}, nil, nil)
	require.NoError(t, err)
	mc := &Client{logger: zap.NewNop(), coreClient: cc}
	mc.SetGlobalConfig(&config.Config{OAuthCallbackBaseURL: "https://new.example"})
	assert.Equal(t, "https://new.example", cc.DefaultOAuthCallbackBaseURL())
	mc.SetGlobalConfig(nil)
	assert.Empty(t, cc.DefaultOAuthCallbackBaseURL())
}
