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
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// SaveConfiguration rebuilds the JSON server list from
// UpstreamRecord rows, so every idle-sleep key must survive both the sync and
// async save doors and both conversion directions.
func TestIdleSleepVisibility_StorageRoundTrip(t *testing.T) {
	m, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	window := config.IdleWarmWindow{Start: "09:00", End: "17:00", Timezone: "UTC"}
	in := &config.ServerConfig{
		Name:                 "sleepy",
		Enabled:              true,
		ReconnectOnUse:       true,
		IdleSleepTimeout:     durationPtr(15 * time.Minute),
		MaxLifetime:          durationPtr(2 * time.Hour),
		IdleSleepMode:        "adaptive",
		IdleSleepMin:         durationPtr(time.Minute),
		IdleSleepMax:         durationPtr(12 * time.Hour),
		IdleSleepWarmWindows: []config.IdleWarmWindow{window},
	}
	require.NoError(t, m.SaveUpstreamServer(in))

	got, err := m.GetUpstreamServer("sleepy")
	require.NoError(t, err)
	require.NotNil(t, got.IdleSleepTimeout)
	assert.Equal(t, 15*time.Minute, got.IdleSleepTimeout.Duration())
	require.NotNil(t, got.MaxLifetime)
	assert.Equal(t, 2*time.Hour, got.MaxLifetime.Duration())
	assert.Equal(t, "adaptive", got.IdleSleepMode)
	require.NotNil(t, got.IdleSleepMin)
	assert.Equal(t, time.Minute, got.IdleSleepMin.Duration())
	require.NotNil(t, got.IdleSleepMax)
	assert.Equal(t, 12*time.Hour, got.IdleSleepMax.Duration())
	require.Equal(t, []config.IdleWarmWindow{window}, got.IdleSleepWarmWindows)

	// The stored row itself must carry the config JSON tags; without them a
	// later SaveConfiguration rebuild silently drops the keys.
	rec, err := m.GetBoltDB().GetUpstream("sleepy")
	require.NoError(t, err)
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	for _, key := range []string{
		"idle_sleep_timeout", "max_lifetime", "idle_sleep_mode",
		"idle_sleep_min", "idle_sleep_max", "idle_sleep_warm_windows",
	} {
		assert.Contains(t, string(raw), `"`+key+`"`)
	}

	// The async door builds its own record literal; it must copy the same six
	// fields or a REST/UI save would wipe them on the next sync save.
	asyncIn := &config.ServerConfig{
		Name:                 "async-sleepy",
		IdleSleepTimeout:     durationPtr(10 * time.Minute),
		MaxLifetime:          durationPtr(3 * time.Hour),
		IdleSleepMode:        "fixed",
		IdleSleepMin:         durationPtr(2 * time.Minute),
		IdleSleepMax:         durationPtr(6 * time.Hour),
		IdleSleepWarmWindows: []config.IdleWarmWindow{window},
	}
	am := storage.NewAsyncManager(m.GetBoltDB(), zap.NewNop().Sugar())
	am.Start()
	am.SaveServerAsync(asyncIn)
	am.Stop() // drains the queue

	asyncGot, err := m.GetUpstreamServer("async-sleepy")
	require.NoError(t, err)
	require.NotNil(t, asyncGot.IdleSleepTimeout)
	assert.Equal(t, 10*time.Minute, asyncGot.IdleSleepTimeout.Duration())
	require.NotNil(t, asyncGot.MaxLifetime)
	assert.Equal(t, 3*time.Hour, asyncGot.MaxLifetime.Duration())
	assert.Equal(t, "fixed", asyncGot.IdleSleepMode)
	require.NotNil(t, asyncGot.IdleSleepMin)
	assert.Equal(t, 2*time.Minute, asyncGot.IdleSleepMin.Duration())
	require.NotNil(t, asyncGot.IdleSleepMax)
	assert.Equal(t, 6*time.Hour, asyncGot.IdleSleepMax.Duration())
	assert.Equal(t, []config.IdleWarmWindow{window}, asyncGot.IdleSleepWarmWindows)
}

func durationPtr(d time.Duration) *config.Duration {
	v := config.Duration(d)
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
	rt, _ := newSpec116Runtime(t, nil, manualStdio("awake", false), manualStdio("sleepy", false))
	// The boot fixture may not have emitted an event for every configured
	// server; seed both statuses so the projection has an awake control row.
	rt.Supervisor().StateView().UpdateServer("awake", func(st *stateview.ServerStatus) {
		st.Name = "awake"
		st.Sleeping = false
	})
	rt.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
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
}

// The six GLOBAL idle-sleep keys must survive the
// runtime's SaveConfiguration/ConfigService file rewrite and a fresh
// LoadFromFile — not just the storage-row path asserted above. LoadFromFile
// also runs Config.Validate, so a dropped or malformed key fails the reload.
func TestIdleSleepVisibility_GlobalKeysSurviveConfigSaveReload(t *testing.T) {
	window := config.IdleWarmWindow{Start: "09:00", End: "17:00", Timezone: "UTC"}
	rt, cfgPath := newSpec116Runtime(t, func(cfg *config.Config) {
		cfg.IdleSleepTimeout = durationPtr(15 * time.Minute)
		cfg.MaxLifetime = durationPtr(2 * time.Hour)
		cfg.IdleSleepMode = "adaptive"
		cfg.IdleSleepMin = durationPtr(time.Minute)
		cfg.IdleSleepMax = durationPtr(12 * time.Hour)
		cfg.IdleSleepWarmWindows = []config.IdleWarmWindow{window}
	})

	require.NoError(t, rt.SaveConfiguration())

	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	for _, key := range []string{
		"idle_sleep_timeout", "max_lifetime", "idle_sleep_mode",
		"idle_sleep_min", "idle_sleep_max", "idle_sleep_warm_windows",
	} {
		assert.Contains(t, string(raw), `"`+key+`"`, "%s must survive SaveConfiguration", key)
	}

	reloaded, err := config.LoadFromFile(cfgPath)
	require.NoError(t, err)
	require.NoError(t, reloaded.Validate(), "round-tripped global idle-sleep settings must validate")
	require.NotNil(t, reloaded.IdleSleepTimeout)
	assert.Equal(t, 15*time.Minute, reloaded.IdleSleepTimeout.Duration())
	require.NotNil(t, reloaded.MaxLifetime)
	assert.Equal(t, 2*time.Hour, reloaded.MaxLifetime.Duration())
	assert.Equal(t, "adaptive", reloaded.IdleSleepMode)
	require.NotNil(t, reloaded.IdleSleepMin)
	assert.Equal(t, time.Minute, reloaded.IdleSleepMin.Duration())
	require.NotNil(t, reloaded.IdleSleepMax)
	assert.Equal(t, 12*time.Hour, reloaded.IdleSleepMax.Duration())
	assert.Equal(t, []config.IdleWarmWindow{window}, reloaded.IdleSleepWarmWindows)
}

// A lone edit of any global idle-sleep key is
// hot-reloadable, so DetectConfigChanges must report exactly that JSON key
// instead of answering "No configuration changes detected".
func TestIdleSleepVisibility_DetectConfigChangesReportsLoneGlobalKey(t *testing.T) {
	base := config.DefaultConfig()
	cases := []struct {
		key    string
		mutate func(*config.Config)
	}{
		{"idle_sleep_timeout", func(c *config.Config) { c.IdleSleepTimeout = durationPtr(15 * time.Minute) }},
		{"max_lifetime", func(c *config.Config) { c.MaxLifetime = durationPtr(2 * time.Hour) }},
		{"idle_sleep_mode", func(c *config.Config) { c.IdleSleepMode = "adaptive" }},
		{"idle_sleep_min", func(c *config.Config) { c.IdleSleepMin = durationPtr(2 * time.Minute) }},
		{"idle_sleep_max", func(c *config.Config) { c.IdleSleepMax = durationPtr(20 * time.Hour) }},
		{"idle_sleep_warm_windows", func(c *config.Config) {
			c.IdleSleepWarmWindows = []config.IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "UTC"}}
		}},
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
