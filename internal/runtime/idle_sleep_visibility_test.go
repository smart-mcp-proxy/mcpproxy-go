package runtime

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// SaveConfiguration rebuilds the JSON server list from
// UpstreamRecord rows, so the idle-sleep timeout must survive both the sync
// and async save doors and both conversion directions.
func TestIdleSleepVisibility_StorageRoundTrip(t *testing.T) {
	m, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	in := &config.ServerConfig{
		Name:             "sleepy",
		Enabled:          true,
		ReconnectOnUse:   true,
		IdleSleepTimeout: durationPtr(15 * time.Minute),
	}
	require.NoError(t, m.SaveUpstreamServer(in))

	got, err := m.GetUpstreamServer("sleepy")
	require.NoError(t, err)
	require.NotNil(t, got.IdleSleepTimeout)
	assert.Equal(t, 15*time.Minute, got.IdleSleepTimeout.Duration())

	// The stored row itself must carry the config JSON tag; without it a
	// later SaveConfiguration rebuild silently drops the key.
	rec, err := m.GetBoltDB().GetUpstream("sleepy")
	require.NoError(t, err)
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"idle_sleep_timeout"`)

	// The async door builds its own record literal; it must copy the same
	// field or a REST/UI save would wipe it on the next sync save.
	asyncIn := &config.ServerConfig{
		Name:             "async-sleepy",
		IdleSleepTimeout: durationPtr(10 * time.Minute),
	}
	am := storage.NewAsyncManager(m.GetBoltDB(), zap.NewNop().Sugar())
	am.Start()
	am.SaveServerAsync(asyncIn)
	am.Stop() // drains the queue

	asyncGot, err := m.GetUpstreamServer("async-sleepy")
	require.NoError(t, err)
	require.NotNil(t, asyncGot.IdleSleepTimeout)
	assert.Equal(t, 10*time.Minute, asyncGot.IdleSleepTimeout.Duration())
}

func durationPtr(d time.Duration) *config.IdleSleepDuration {
	v := config.IdleSleepDuration(d)
	return &v
}

// Sleeping is a marker, not a new actor state. Tools stay
// readable while asleep; only a real disconnect clears them.
func TestIdleSleepVisibility_StateViewSleepingKeepsTools(t *testing.T) {
	view := stateview.New()
	view.UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Enabled = true
		st.Connected = false
		st.Sleeping = true
		st.State = "disconnected"
		st.Tools = []stateview.ToolInfo{{Name: "lookup"}}
		st.ToolCount = 1
	})

	asleep := view.Snapshot().Servers["sleepy"]
	require.NotNil(t, asleep)
	assert.True(t, asleep.Sleeping)
	assert.Equal(t, "disconnected", asleep.State)
	require.Len(t, asleep.Tools, 1)
	assert.Equal(t, "lookup", asleep.Tools[0].Name)
	assert.Equal(t, 1, asleep.ToolCount)

	view.UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Sleeping = false
		st.Tools = nil
		st.ToolCount = 0
	})
	awake := view.Snapshot().Servers["sleepy"]
	assert.False(t, awake.Sleeping)
	assert.Empty(t, awake.Tools)
	assert.Zero(t, awake.ToolCount)
}

// The REST DTO omits the key when the server is awake.
func TestIdleSleepVisibility_ContractSerialization(t *testing.T) {
	awake, err := json.Marshal(contracts.Server{Name: "awake"})
	require.NoError(t, err)
	assert.NotContains(t, string(awake), "sleeping")

	asleep, err := json.Marshal(contracts.Server{Name: "sleepy", Sleeping: true})
	require.NoError(t, err)
	assert.Contains(t, string(asleep), `"sleeping":true`)
}

// The runtime status projection that backs REST/SSE/MCP must
// carry the same marker; an awake server must not gain the key.
func TestIdleSleepVisibility_RuntimeProjectionCarriesSleeping(t *testing.T) {
	// Enabled: a disabled server short-circuits health to "Disabled" before
	// the sleeping branch, which would hide the very projection under test.
	awakeCfg := manualStdio("awake", false)
	awakeCfg.Enabled = true
	sleepyCfg := manualStdio("sleepy", false)
	sleepyCfg.Enabled = true
	rt, _ := newSpec116Runtime(t, nil, awakeCfg, sleepyCfg)
	// The boot fixture may not have emitted an event for every configured
	// server; seed both statuses so the projection has an awake control row.
	rt.Supervisor().StateView().UpdateServer("awake", func(st *stateview.ServerStatus) {
		st.Name = "awake"
		st.Enabled = true
		st.Sleeping = false
	})
	rt.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Enabled = true
		st.Sleeping = true
		st.Tools = []stateview.ToolInfo{{Name: "lookup"}}
		st.ToolCount = 1
	})

	rows, err := rt.GetAllServers()
	require.NoError(t, err)
	byName := make(map[string]map[string]interface{}, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		byName[name] = row
	}
	require.Contains(t, byName, "sleepy")
	require.Contains(t, byName, "awake")
	assert.Equal(t, true, byName["sleepy"]["sleeping"])
	assert.Equal(t, 1, byName["sleepy"]["tool_count"])
	_, hasKey := byName["awake"]["sleeping"]
	assert.False(t, hasKey, "awake servers keep the existing payload shape")

	// Spec 144 FR-025: the same row's health object must carry the sleeping
	// verdict, not the disconnected/error one. This map backs REST and the SSE
	// servers.changed embed, and the tray/CLI/doctor read the REST form of it.
	sleepyHealth, ok := byName["sleepy"]["health"].(*contracts.HealthStatus)
	require.True(t, ok, "the projection always carries a health object")
	assert.Equal(t, health.StatusSleeping, sleepyHealth.Status)
	assert.Equal(t, health.LevelHealthy, sleepyHealth.Level)
	assert.True(t, sleepyHealth.Usable)
	assert.Equal(t, "Sleeping — starts on the next call", sleepyHealth.Summary)
	assert.Equal(t, health.ActionNone, sleepyHealth.Action)

	awakeHealth, ok := byName["awake"]["health"].(*contracts.HealthStatus)
	require.True(t, ok)
	assert.NotEqual(t, health.StatusSleeping, awakeHealth.Status,
		"an awake server must not inherit the sleeping verdict")
}

// The GLOBAL idle-sleep timeout must survive the
// runtime's SaveConfiguration/ConfigService file rewrite and a fresh
// LoadFromFile — not just the storage-row path asserted above. LoadFromFile
// also runs Config.Validate, so a dropped or malformed key fails the reload.
func TestIdleSleepVisibility_GlobalKeysSurviveConfigSaveReload(t *testing.T) {
	rt, cfgPath := newSpec116Runtime(t, func(cfg *config.Config) {
		cfg.IdleSleepTimeout = durationPtr(15 * time.Minute)
	})

	require.NoError(t, rt.SaveConfiguration())

	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"idle_sleep_timeout"`, "idle_sleep_timeout must survive SaveConfiguration")

	reloaded, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	require.NoError(t, reloaded.Validate(), "round-tripped global idle-sleep setting must validate")
	require.NotNil(t, reloaded.IdleSleepTimeout)
	assert.Equal(t, 15*time.Minute, reloaded.IdleSleepTimeout.Duration())
}

// A lone edit of the global idle-sleep timeout is
// hot-reloadable, so DetectConfigChanges must report exactly that JSON key
// instead of answering "No configuration changes detected".
func TestIdleSleepVisibility_DetectConfigChangesReportsLoneGlobalKey(t *testing.T) {
	base := config.DefaultConfig()
	cases := []struct {
		key    string
		mutate func(*config.Config)
	}{
		{"idle_sleep_timeout", func(c *config.Config) { c.IdleSleepTimeout = durationPtr(15 * time.Minute) }},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			oldCfg := cloneRuntimeConfig(t, base)
			edited := cloneRuntimeConfig(t, base)
			tc.mutate(edited)

			result := DetectConfigChanges(oldCfg, edited)
			require.Equal(t, []string{tc.key}, result.ChangedFields)
			assert.True(t, result.AppliedImmediately)
			assert.False(t, result.RequiresRestart)
		})
	}
}
