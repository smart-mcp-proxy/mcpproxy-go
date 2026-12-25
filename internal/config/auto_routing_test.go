package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 104: routing_mode "auto" and its token budget.

func TestAutoRouting_ModeIsAcceptedAndNotTheDefault(t *testing.T) {
	_, found := fieldError(t, &Config{RoutingMode: RoutingModeAuto}, "routing_mode")
	assert.False(t, found, "auto must be a valid routing mode")
	assert.Equal(t, RoutingModeAuto, ResolveRoutingMode(RoutingModeAuto))

	assert.Equal(t, RoutingModeRetrieveTools, ResolveRoutingMode(""), "unset still means retrieve_tools")
	assert.Equal(t, RoutingModeRetrieveTools, ResolveRoutingMode(DefaultConfig().RoutingMode))

	e, found := fieldError(t, &Config{RoutingMode: "bogus"}, "routing_mode")
	require.True(t, found)
	assert.Contains(t, e.Message, "auto")
}

func TestContextBudgetTokens_Validation(t *testing.T) {
	budget := func(n int) *Config { return &Config{ContextBudgetTokens: &n} }

	assert.Equal(t, 12000, (&Config{}).EffectiveContextBudgetTokens())
	assert.Equal(t, 12000, (*Config)(nil).EffectiveContextBudgetTokens())
	assert.Equal(t, 5000, budget(5000).EffectiveContextBudgetTokens())

	for _, c := range []*Config{{}, budget(1), budget(200000)} {
		_, found := fieldError(t, c, "context_budget_tokens")
		assert.False(t, found)
	}
	for _, n := range []int{0, -1} {
		_, found := fieldError(t, budget(n), "context_budget_tokens")
		assert.Truef(t, found, "%d must be rejected", n)
	}
}

func TestContextBudgetTokens_File(t *testing.T) {
	out, err := json.Marshal(&Config{})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "context_budget_tokens")

	load := func(t *testing.T, budget any) (*Config, error) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "mcp_config.json")
		doc := map[string]any{"listen": "127.0.0.1:0", "data_dir": dir}
		if budget != nil {
			doc["context_budget_tokens"] = budget
		}
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		return LoadFromFile(path)
	}

	t.Run("file value", func(t *testing.T) {
		cfg, err := load(t, 9000)
		require.NoError(t, err)
		assert.Equal(t, 9000, cfg.EffectiveContextBudgetTokens())
	})
	t.Run("explicit zero is an error, not the default", func(t *testing.T) {
		_, err := load(t, 0)
		require.ErrorContains(t, err, "context_budget_tokens")
	})
	t.Run("env wins and is not saved", func(t *testing.T) {
		t.Cleanup(ResetProcessOverrides)
		t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", "7000")
		cfg, err := load(t, 9000)
		require.NoError(t, err)
		assert.Equal(t, 7000, cfg.EffectiveContextBudgetTokens())
		assert.Equal(t, 9000, *PersistableConfig(cfg, "").ContextBudgetTokens)
	})
	t.Run("env stays effective after an edit, which is saved", func(t *testing.T) {
		t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", "7000")
		t.Cleanup(ResetProcessOverrides)
		cfg, err := load(t, 9000)
		require.NoError(t, err)
		edited := 11000
		cfg.ContextBudgetTokens = &edited
		assert.Equal(t, 7000, cfg.EffectiveContextBudgetTokens())
		assert.Equal(t, 11000, *PersistableConfig(cfg, "").ContextBudgetTokens)
	})
	for _, bad := range []string{"lots", "0", "-5", "12k", "99999999999999999999"} {
		t.Run("env "+bad+" is refused by name", func(t *testing.T) {
			// The refused load still records the env override for this
			// process; without the reset it leaks into whichever test the
			// shuffle runs next (TestContextBudgetTokens_Validation saw -1).
			t.Cleanup(ResetProcessOverrides)
			t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", bad)
			_, err := load(t, 9000)
			require.ErrorContains(t, err, "MCPPROXY_CONTEXT_BUDGET_TOKENS")
			require.ErrorContains(t, err, "context_budget_tokens")
		})
	}
}
