package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2253: the global default is pushed to running upstream clients, so a
// change applies to the next sign-in without a restart, and it does not hide
// other fields changed in the same apply.
func TestDetectConfigChanges_OAuthCallbackBaseURLHotReloadable(t *testing.T) {
	old := &config.Config{DataDir: "/d", Listen: ":8080"}
	changed := &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example", ToolsLimit: 7}
	result := DetectConfigChanges(old, changed)
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "oauth_callback_base_url")
	assert.Contains(t, result.ChangedFields, "tools_limit", "a sibling change in the same apply is still reported")
	assert.False(t, result.RequiresRestart)
	assert.True(t, result.AppliedImmediately)

	same := DetectConfigChanges(changed, &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example", ToolsLimit: 7})
	assert.NotContains(t, same.ChangedFields, "oauth_callback_base_url")
	assert.False(t, same.RequiresRestart)
}

func TestDetectConfigChanges_OAuthCallbackBaseURLTrailingSlashIsNoChange(t *testing.T) {
	a := &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example"}
	b := &config.Config{DataDir: "/d", Listen: ":8080", OAuthCallbackBaseURL: "https://ha.example/"}
	assert.NotContains(t, DetectConfigChanges(a, b).ChangedFields, "oauth_callback_base_url")
}
