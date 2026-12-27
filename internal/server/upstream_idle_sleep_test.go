package server

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// TestBuildPatchConfig_IdleSleepTimeout is the MCP half of FR-037: a value
// sets the override, JSON null clears it (remove marker, because a nil pointer
// alone means "keep"), and an omitted key leaves it alone.
func TestBuildPatchConfig_IdleSleepTimeout(t *testing.T) {
	proxy, _ := createTestProxyWithRuntime(t, nil)
	existing := &config.ServerConfig{Name: "srv", Protocol: "stdio", Enabled: true}

	t.Run("value sets", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "idle_sleep_timeout": "5m"},
		}}
		patch, _, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.NoError(t, err)
		require.NotNil(t, patch.IdleSleepTimeout)
		assert.Equal(t, 5*time.Minute, patch.IdleSleepTimeout.Duration())
	})

	t.Run("null clears", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "idle_sleep_timeout": nil},
		}}
		patch, opts, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.NoError(t, err)
		assert.Nil(t, patch.IdleSleepTimeout)
		assert.True(t, opts.ShouldRemove("idle_sleep_timeout"), "null must become a remove marker")
	})

	t.Run("omitted leaves alone", func(t *testing.T) {
		req := mcp.CallToolRequest{Params: mcp.CallToolParams{
			Arguments: map[string]interface{}{"operation": "patch", "name": "srv", "enabled": true},
		}}
		patch, opts, err := proxy.buildPatchConfigFromRequest(req, existing)
		require.NoError(t, err)
		assert.Nil(t, patch.IdleSleepTimeout)
		assert.False(t, opts.ShouldRemove("idle_sleep_timeout"))
	})
}

// TestUpstreamServers_IdleSleepTimeout drives the real add/patch door and
// checks the stored record: no key is invented on add, a value sticks, null
// clears, and an unrelated patch keeps the value.
func TestUpstreamServers_IdleSleepTimeout(t *testing.T) {
	p := createTestMCPProxyServer(t)
	ctx := context.Background()

	t.Run("add without the key invents nothing", func(t *testing.T) {
		res, err := p.handleAddUpstream(ctx, fwdRequest(map[string]interface{}{
			"name": "plain", "command": "uvx",
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, fwdResultText(t, res))
		got, err := p.storage.GetUpstreamServer("plain")
		require.NoError(t, err)
		assert.Nil(t, got.IdleSleepTimeout, "FR-034: a server created without the key carries none")
	})

	res, err := p.handleAddUpstream(ctx, fwdRequest(map[string]interface{}{
		"name": "sleeper", "command": "uvx", "idle_sleep_timeout": "15m",
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, fwdResultText(t, res))

	stored := func(t *testing.T) *config.IdleSleepDuration {
		t.Helper()
		sc, err := p.storage.GetUpstreamServer("sleeper")
		require.NoError(t, err)
		return sc.IdleSleepTimeout
	}
	require.NotNil(t, stored(t))
	assert.Equal(t, 15*time.Minute, stored(t).Duration())

	// An unrelated patch keeps the override.
	res, _, err = p.handlePatchUpstream(ctx, fwdRequest(map[string]interface{}{
		"operation": "patch", "name": "sleeper", "enabled": true,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, fwdResultText(t, res))
	require.NotNil(t, stored(t))
	assert.Equal(t, 15*time.Minute, stored(t).Duration())

	// Explicit null clears it back to unset.
	res, _, err = p.handlePatchUpstream(ctx, fwdRequest(map[string]interface{}{
		"operation": "patch", "name": "sleeper", "idle_sleep_timeout": nil,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, fwdResultText(t, res))
	assert.Nil(t, stored(t), "null clears the override")
}

// TestUpstreamServers_AddIdleSleepTimeoutBounds is the MCP add door of the
// same bound every write door applies: {0} ∪ [1m, 24h]. A 30s value is
// refused, while 0s (explicit off) and 1m persist.
func TestUpstreamServers_AddIdleSleepTimeoutBounds(t *testing.T) {
	p := createTestMCPProxyServer(t)
	ctx := context.Background()

	for _, bad := range []string{"30s", "25h"} {
		res, err := p.handleAddUpstream(ctx, fwdRequest(map[string]interface{}{
			"name": "bad-" + bad, "command": "uvx", "idle_sleep_timeout": bad,
		}))
		require.NoError(t, err)
		require.True(t, res.IsError, "add must reject %s: %s", bad, fwdResultText(t, res))
		assert.Contains(t, fwdResultText(t, res), "idle_sleep_timeout")
	}

	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"0s", 0},
		{"1m", time.Minute},
	} {
		name := "ok-" + tc.value
		res, err := p.handleAddUpstream(ctx, fwdRequest(map[string]interface{}{
			"name": name, "command": "uvx", "idle_sleep_timeout": tc.value,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, fwdResultText(t, res))
		sc, err := p.storage.GetUpstreamServer(name)
		require.NoError(t, err)
		require.NotNil(t, sc.IdleSleepTimeout, "add must persist %s", tc.value)
		assert.Equal(t, tc.want, sc.IdleSleepTimeout.Duration())
	}
}
