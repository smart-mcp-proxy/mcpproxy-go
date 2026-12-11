package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpstreamServerRows_IdleSleep covers Spec 144 FR-028/FR-036: a sleeping
// server gets a neutral marker (not the healthy green check), the SLEEP column
// shows the effective timeout and its source, and off is spelled out.
func TestUpstreamServerRows_IdleSleep(t *testing.T) {
	rows := upstreamServerRows([]map[string]interface{}{
		{
			"name": "sleeper", "protocol": "stdio", "tool_count": 2,
			"idle_sleep_timeout_effective": "15m0s", "idle_sleep_timeout_source": "server",
			"health": map[string]interface{}{"level": "healthy", "admin_state": "enabled", "status": "sleeping", "summary": "Sleeping"},
		},
		{
			"name": "off", "protocol": "stdio", "tool_count": 0,
			"idle_sleep_timeout_effective": "0s", "idle_sleep_timeout_source": "default",
			"health": map[string]interface{}{"level": "healthy", "admin_state": "enabled", "status": "ready", "summary": "Online"},
		},
		{
			"name": "no-daemon-data", "protocol": "stdio",
			"health": map[string]interface{}{"level": "healthy", "admin_state": "enabled", "summary": "Online"},
		},
	})
	require.Len(t, rows, 3)

	assert.Equal(t, "💤", rows[0][0], "sleeping is neutral, not the green check")
	assert.Equal(t, "Sleeping", rows[0][4])
	assert.Equal(t, "15m0s (server)", rows[0][6])

	assert.Equal(t, "✅", rows[1][0])
	assert.Equal(t, "off (default)", rows[1][6])

	assert.Equal(t, "-", rows[2][6], "no idle data renders as a dash, not a fabricated value")
}
