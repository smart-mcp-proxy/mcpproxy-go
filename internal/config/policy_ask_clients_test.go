package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 149 FR-052: policy_ask_clients defaults to the tested clients, a list
// replaces the default, and an empty list means unset (omitempty drops it on
// the next write, so it must not mean "nobody").
func TestEffectivePolicyAskClients(t *testing.T) {
	var nilCfg *Config
	assert.Equal(t, []string{"claude-code", "codex"}, nilCfg.EffectivePolicyAskClients())
	assert.Equal(t, []string{"claude-code", "codex"}, (&Config{}).EffectivePolicyAskClients())
	assert.Equal(t, []string{"claude-code", "codex"}, (&Config{PolicyAskClients: []string{}}).EffectivePolicyAskClients())
	assert.Equal(t, []string{"cursor"}, (&Config{PolicyAskClients: []string{"cursor"}}).EffectivePolicyAskClients())

	var c Config
	require.NoError(t, json.Unmarshal([]byte(`{"policy_ask_clients":["codex"]}`), &c))
	assert.Equal(t, []string{"codex"}, c.EffectivePolicyAskClients())
	out, err := json.Marshal(&Config{PolicyAskClients: []string{}})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "policy_ask_clients")
}
