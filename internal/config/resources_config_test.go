package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 139 FR-001: aggregate_upstream_resources is off by default.
func TestAggregateUpstreamResources_DefaultOff(t *testing.T) {
	assert.False(t, DefaultConfig().AggregateUpstreamResources)
}

func TestAggregateUpstreamResources_JSONKey(t *testing.T) {
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(`{"aggregate_upstream_resources":true}`), &cfg))
	assert.True(t, cfg.AggregateUpstreamResources)
	out, err := json.Marshal(&cfg)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"aggregate_upstream_resources":true`)
}

// Spec 139 FR-002: expose_resources is tri-state and omitted when absent.
func TestServerConfig_ExposeResources_RoundTrip(t *testing.T) {
	f, tr := false, true
	for name, val := range map[string]*bool{"absent": nil, "false": &f, "true": &tr} {
		t.Run(name, func(t *testing.T) {
			out, err := json.Marshal(ServerConfig{Name: "s", ExposeResources: val})
			require.NoError(t, err)
			var decoded ServerConfig
			require.NoError(t, json.Unmarshal(out, &decoded))
			if val == nil {
				assert.NotContains(t, string(out), "expose_resources")
				assert.Nil(t, decoded.ExposeResources)
				return
			}
			require.NotNil(t, decoded.ExposeResources)
			assert.Equal(t, *val, *decoded.ExposeResources)
		})
	}
}

// Spec 139 FR-002: a patch sets the override (false included) and records a
// diff entry; an absent patch value leaves the base untouched.
func TestMergeServerConfig_ExposeResources(t *testing.T) {
	f := false
	base := &ServerConfig{Name: "s"}
	merged, diff, err := MergeServerConfig(base, &ServerConfig{Name: "s", ExposeResources: &f}, DefaultMergeOptions())
	require.NoError(t, err)
	require.NotNil(t, merged.ExposeResources)
	assert.False(t, *merged.ExposeResources)
	assert.Contains(t, diff.Modified, "expose_resources")

	again, diff2, err := MergeServerConfig(merged, &ServerConfig{Name: "s"}, DefaultMergeOptions())
	require.NoError(t, err)
	require.NotNil(t, again.ExposeResources)
	assert.False(t, *again.ExposeResources)
	assert.NotContains(t, diff2.Modified, "expose_resources")
}
