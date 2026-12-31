package runtime

import (
	"fmt"
	"os"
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

// The watcher takes a file that matches memory for mcpproxy's own save. An
// edit of only the overridden budget looks the same, and must still be named.
func TestConfigWatcher_NamesABudgetEditTheEnvironmentOverrides(t *testing.T) {
	config.ResetProcessOverrides()
	t.Cleanup(config.ResetProcessOverrides)
	t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", "777")
	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	write := func(budget int, comment string) {
		t.Helper()
		text := fmt.Sprintf(`{"listen":"127.0.0.1:0","data_dir":%q,"context_budget_tokens":%d}%s`, filepath.Dir(cfgPath), budget, comment)
		require.NoError(t, os.WriteFile(cfgPath, []byte(text), 0o600))
	}
	write(12000, "")
	cfg, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	core, logs := observer.New(zap.InfoLevel)
	rt, err := New(cfg, cfgPath, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	warnings := func() int {
		return logs.FilterMessageSnippet("context_budget_tokens in the config file has no effect").Len()
	}
	reloads := func() int { return logs.FilterMessage("Reloading configuration from disk").Len() }

	step := func(wantWarnings int, msg string) {
		t.Helper()
		rt.reloadFromDiskIfChanged(cfgPath)
		assert.Equal(t, wantWarnings, warnings(), msg)
	}

	write(777, "")
	step(0, "the value the environment sets, first")
	require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(
		`{"listen":"127.0.0.1:0","data_dir":%q,"context_budget_tokens":777,"tools_limit":7}`, filepath.Dir(cfgPath))), 0o600))
	step(0, "an edit of another field")
	require.Equal(t, 1, reloads(), "premise: that edit reloads")
	require.Equal(t, 7, rt.Config().ToolsLimit)
	write(12000, "")
	step(1, "back to the first value")
	rt.fileBudgetSeen.Store(nil)
	logs.TakeAll()

	write(9000, "")
	step(1, "a new value")
	step(1, "the same file again")
	assert.Zero(t, reloads(), "an edit without effect reconnects nothing")
	write(9000, " // note")
	step(1, "a comment")
	write(777, "")
	step(1, "the value the environment sets")
	write(777, " // note")
	step(1, "a comment beside it")
	write(5000, "")
	step(2, "another new value")

	// A budget saved through the API is mcpproxy's own write.
	desired, err := rt.GetDesiredConfig()
	require.NoError(t, err)
	next := *desired
	budget := 8000
	next.ContextBudgetTokens = &budget
	_, err = rt.ApplyConfig(&next, cfgPath)
	require.NoError(t, err)
	onDisk, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.Contains(t, string(onDisk), "8000", "premise: the save reached the file")
	step(2, "an own save")
	rt.clearSelfWrites()
	require.NoError(t, os.WriteFile(cfgPath, append(onDisk, []byte("// note\n")...), 0o600))
	step(2, "a comment after an own save")
}
