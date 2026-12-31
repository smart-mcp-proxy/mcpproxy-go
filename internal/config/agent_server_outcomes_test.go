package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 128 FR-012: on unless turned off, and the environment override never
// reaches the file.
func TestConfig_AgentServerOutcomes(t *testing.T) {
	t.Cleanup(ResetProcessOverrides)
	ResetProcessOverrides()
	t.Setenv(EnvAgentServerOutcomes, "")

	var none *Config
	assert.True(t, none.AgentServerOutcomesEnabled())
	assert.True(t, DefaultConfig().AgentServerOutcomesEnabled())

	path := filepath.Join(t.TempDir(), "mcp_config.json")
	load := func() *Config {
		t.Helper()
		cfg, err := LoadFromFile(path)
		require.NoError(t, err)
		return cfg
	}
	onDisk := func() string {
		t.Helper()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(raw)
	}

	require.NoError(t, SaveConfig(DefaultConfig(), path))
	assert.NotContains(t, onDisk(), "agent_server_outcomes")

	for value, want := range map[string]bool{"false": false, "0": false, "true": true, "1": true, "nope": true} {
		ResetProcessOverrides()
		t.Setenv(EnvAgentServerOutcomes, value)
		cfg := load()
		assert.Equal(t, want, cfg.AgentServerOutcomesEnabled(), "env %q", value)
		require.NoError(t, SaveConfig(cfg, path))
		assert.NotContains(t, onDisk(), "agent_server_outcomes", "env %q must not be saved", value)
	}

	ResetProcessOverrides()
	t.Setenv(EnvAgentServerOutcomes, "")
	cfg := load()
	off := false
	cfg.AgentServerOutcomes = &off
	require.NoError(t, SaveConfig(cfg, path))
	assert.Contains(t, onDisk(), `"agent_server_outcomes": false`)
	assert.False(t, load().AgentServerOutcomesEnabled())

	t.Setenv(EnvAgentServerOutcomes, "true")
	assert.True(t, load().AgentServerOutcomesEnabled(), "the environment wins over the file")
}
