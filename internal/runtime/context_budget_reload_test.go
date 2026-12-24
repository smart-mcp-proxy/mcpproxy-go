package runtime

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 104 FR-002: a hand edit the environment overrides is named in the log.
func TestReload_NamesABudgetEditTheEnvironmentOverrides(t *testing.T) {
	t.Cleanup(config.ResetProcessOverrides)
	t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", "777")
	rt, cfgPath := newPendingRestartRuntime(t)
	core, logs := observer.New(zap.WarnLevel)
	rt.logger = zap.New(core)

	reload := func(budget int) int {
		t.Helper()
		edited := config.DefaultConfig()
		edited.Listen, edited.DataDir = "127.0.0.1:8080", filepath.Dir(cfgPath)
		edited.ContextBudgetTokens = &budget
		require.NoError(t, config.SaveConfig(edited, cfgPath))
		require.NoError(t, rt.ReloadConfiguration())
		return logs.FilterMessageSnippet("context_budget_tokens in the config file has no effect").Len()
	}
	first := reload(12000)
	assert.Equal(t, first+1, reload(9000))
	assert.Equal(t, first+1, reload(9000), "nothing changed")
}
