package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// SC-012: the record counts the sessions opened and the decisions made.
func TestAutoTelemetry_CountsSessionsAndDecisions(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("zebra", "gallop"), readTool("yak", "graze")}, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "savanna", Servers: []string{"zebra"}}}
	})
	reg := telemetry.NewCounterRegistry()
	f.p.telemetryRegOverride = reg
	url := f.serve(t)
	assert.Equal(t, "none", reg.Snapshot().AutoRouting.UnscopedMeasurementBucket)

	first := connectAuto(t, url, "")
	second := connectAuto(t, url, "")
	got := reg.Snapshot().AutoRouting
	assert.EqualValues(t, 2, got.BindingsByRung[string(autoroute.DirectFull)])
	assert.EqualValues(t, 2, got.BindingsByReason[string(autoroute.Fitted)])
	assert.EqualValues(t, 1, got.VerdictDecisions, "the second session reuses the verdict")
	assert.Equal(t, "1", got.DistinctScopeLabels)
	assert.Equal(t, "le_12k", got.BudgetBucket)

	// A scoped session is another label and leaves the unscoped figure alone.
	measured := got.UnscopedMeasurementBucket
	assert.NotContains(t, []string{"none", "unavailable"}, measured)
	connectAuto(t, url, f.token(t, "meerkat", []string{auth.PermRead}, "zebra"))
	got = reg.Snapshot().AutoRouting
	assert.EqualValues(t, 3, got.BindingsByRung[string(autoroute.DirectFull)])
	assert.EqualValues(t, 2, got.VerdictDecisions)
	assert.Equal(t, "2_3", got.DistinctScopeLabels)
	assert.Equal(t, measured, got.UnscopedMeasurementBucket)

	data, err := json.Marshal(got)
	require.NoError(t, err)
	for _, name := range []string{"zebra", "yak", "gallop", "graze", "savanna", "meerkat"} {
		assert.NotContains(t, string(data), name)
	}

	// The unscoped verdict expired: one decision, from the token counts of before.
	// They are falsified, so counting again would show.
	reg.Reset()
	f.p.autoRouting.unbind(first.sid)
	f.p.autoRouting.unbind(second.sid)
	f.clock = f.clock.Add(25 * time.Hour)
	assert.Equal(t, "none", reg.Snapshot().AutoRouting.UnscopedMeasurementBucket)
	r := f.p.autoRouting
	r.countMu.Lock()
	for hash := range r.counts {
		r.counts[hash] += 1_000_000
	}
	r.countMu.Unlock()
	connectAuto(t, url, "")
	got = reg.Snapshot().AutoRouting
	assert.EqualValues(t, 1, got.VerdictDecisions)
	assert.Equal(t, "gt_200k", got.UnscopedMeasurementBucket)
}

func TestAutoTelemetry_AFallbackIsCounted(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	reg := telemetry.NewCounterRegistry()
	f.p.telemetryRegOverride = reg
	url := f.serve(t)
	connectAuto(t, url, "")

	f.p.autoRouting.maxResultSize = func() int { panic("boom") }
	connectAuto(t, url, "")

	got := reg.Snapshot().AutoRouting
	assert.EqualValues(t, 1, got.BindingsByReason[string(autoroute.MeasurementError)])
	assert.EqualValues(t, 1, got.BindingsByRung[string(autoroute.RetrieveCompact)])
	assert.EqualValues(t, 2, got.VerdictDecisions)
	assert.Equal(t, "unavailable", got.UnscopedMeasurementBucket)
}

// A session whose scope is not known is a decision, but not one more label.
func TestAutoTelemetry_WithoutAScope(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	reg := telemetry.NewCounterRegistry()
	f.p.telemetryRegOverride = reg
	url := f.serve(t)
	connectAuto(t, url, "")
	f.p.autoRouting.admissions = nil // observing the configuration panics
	connectAuto(t, url, "")

	got := reg.Snapshot().AutoRouting
	assert.EqualValues(t, 1, got.BindingsByReason[string(autoroute.MeasurementError)])
	assert.EqualValues(t, 2, got.VerdictDecisions)
	assert.Equal(t, "1", got.DistinctScopeLabels)
}

// FR-025: the heartbeat names the served mode, and only auto has the record.
func TestAutoTelemetry_HeartbeatOfTheRealServer(t *testing.T) {
	for _, mode := range []string{config.RoutingModeAuto, config.RoutingModeDirect} {
		t.Run(mode, func(t *testing.T) {
			gw := newFwdUpstream(t)
			env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("gw", gw.URL)}, func(cfg *config.Config, _ string) {
				cfg.RoutingMode = mode
			})
			connectAuto(t, env.baseURL()+"/mcp", "")
			payload := env.proxyServer.runtime.TelemetryService().BuildPayload()
			assert.Equal(t, mode, payload.RoutingMode)
			if mode != config.RoutingModeAuto {
				assert.Nil(t, payload.AutoRouting)
				return
			}
			require.NotNil(t, payload.AutoRouting)
			var sessions int64
			for _, n := range payload.AutoRouting.BindingsByRung {
				sessions += n
			}
			assert.EqualValues(t, 1, sessions)
			data, err := json.Marshal(payload)
			require.NoError(t, err)
			assert.NoError(t, telemetry.ScanForPII(data))
		})
	}
}
