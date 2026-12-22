package upstream

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// GetStats is the fallback upstream_stats producer (the StateView path in
// internal/server.Server.GetUpstreamStats is the one that normally runs). It
// must carry the same `sleeping` marker: a sleeping server is intentionally
// disconnected, and without the marker /api/v1/status describes it as broken
// while /api/v1/servers reports it sleeping.
func TestGetStats_CarriesSleepingMarker(t *testing.T) {
	manager, _ := newStatsManager(t, &config.ServerConfig{
		Name: "sleepy", Protocol: "stdio", Command: "true", Enabled: true,
	}, &config.Config{})
	manager.SetSleepingChecker(func(name string) bool { return name == "sleepy" })

	servers, ok := manager.GetStats()["servers"].(map[string]interface{})
	require.True(t, ok)
	entry, ok := servers["sleepy"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, true, entry["sleeping"])

	manager.SetSleepingChecker(func(string) bool { return false })
	entry, ok = manager.GetStats()["servers"].(map[string]interface{})["sleepy"].(map[string]interface{})
	require.True(t, ok)
	_, hasKey := entry["sleeping"]
	assert.False(t, hasKey, "awake servers keep the existing entry shape")
}
