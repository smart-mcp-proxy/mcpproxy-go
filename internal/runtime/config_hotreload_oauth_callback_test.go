package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2253: upstream clients capture the global default when they are
// built, so a change is reported as needing a restart instead of being
// swallowed as "no changes" or claimed as applied.
func TestDetectConfigChanges_OAuthCallbackBaseURLRequiresRestart(t *testing.T) {
	old := &config.Config{DataDir: "/d", Listen: ":8080"}
	changed := &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example"}
	result := DetectConfigChanges(old, changed)
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "oauth_callback_base_url")
	assert.True(t, result.RequiresRestart)
	assert.False(t, result.AppliedImmediately)
	assert.Contains(t, result.RestartReason, "oauth_callback_base_url")

	same := DetectConfigChanges(changed, &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example"})
	assert.NotContains(t, same.ChangedFields, "oauth_callback_base_url")
	assert.False(t, same.RequiresRestart)
}
