package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDetectConfigChanges_Observability (MCP-835 / Codex finding #3): changing
// the observability usage cadence must be detected as a hot-reloadable change so
// ApplyConfig can push the new persist interval to the running ActivityService.
// SetUsagePersistInterval advertises hot-reload; the detector must back it.
func TestDetectConfigChanges_SecretFileDirsHotReloadable(t *testing.T) {
	a := config.SecretFileDirs{"/run/secrets"}
	b := config.SecretFileDirs{"/etc/mcpproxy/secrets"}
	old := &config.Config{DataDir: "/d", Listen: ":8080"}
	old.SecretFileDirs = &a
	changed := &config.Config{DataDir: "/d", Listen: ":8080"}
	changed.SecretFileDirs = &b
	result := DetectConfigChanges(old, changed)
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "secret_file_dirs")
	assert.False(t, result.RequiresRestart)
}

func TestDetectConfigChanges_Observability(t *testing.T) {
	base := &config.Config{
		Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
		Observability: &config.ObservabilityConfig{
			UsageCacheTTL:        config.Duration(5 * time.Second),
			UsagePersistInterval: config.Duration(30 * time.Second),
		},
	}
	changed := &config.Config{
		Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
		Observability: &config.ObservabilityConfig{
			UsageCacheTTL:        config.Duration(5 * time.Second),
			UsagePersistInterval: config.Duration(10 * time.Second),
		},
	}

	result := DetectConfigChanges(base, changed)
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "observability")
	assert.False(t, result.RequiresRestart, "cadence change is hot-reloadable")
}

// TestDetectConfigChanges_AggregateUpstreamPrompts (PR #973): a lone
// aggregate_upstream_prompts flip must be detected as a hot-reloadable change so
// ApplyConfig emits config.reloaded and RefreshPrompts (which reads the live
// snapshot) re-runs. Without this the toggle would be swallowed as "no changes
// detected" and take effect only on restart.
func TestDetectConfigChanges_AggregateUpstreamPrompts(t *testing.T) {
	mk := func(agg bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			AggregateUpstreamPrompts: agg,
		}
	}
	t.Run("toggle detected, hot-reloadable", func(t *testing.T) {
		result := DetectConfigChanges(mk(false), mk(true))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "aggregate_upstream_prompts")
		assert.False(t, result.RequiresRestart, "aggregation toggle must not require a restart")
	})
	t.Run("no change reports nothing", func(t *testing.T) {
		result := DetectConfigChanges(mk(true), mk(true))
		assert.NotContains(t, result.ChangedFields, "aggregate_upstream_prompts")
	})
}

// TestDetectConfigChanges_EnableSkills (spec 125): enable_skills is hot-applied,
// never restart-required, and a per-server expose_skills change is detected
// through the mcpServers clause.
func TestDetectConfigChanges_EnableSkills(t *testing.T) {
	mk := func(on bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			EnableSkills: on,
		}
	}
	t.Run("file reload: omitted vs explicit false is a change, omitted vs true is not", func(t *testing.T) {
		load := func(doc string) *config.Config {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
			cfg, err := config.LoadFromFile(path)
			require.NoError(t, err)
			return cfg
		}
		omitted := load(`{"listen":"127.0.0.1:8080"}`)
		explicitTrue := load(`{"listen":"127.0.0.1:8080","enable_skills":true}`)
		explicitFalse := load(`{"listen":"127.0.0.1:8080","enable_skills":false}`)
		assert.NotContains(t, DetectConfigChanges(omitted, explicitTrue).ChangedFields, "enable_skills")
		result := DetectConfigChanges(omitted, explicitFalse)
		assert.Contains(t, result.ChangedFields, "enable_skills")
		assert.False(t, result.RequiresRestart)
	})
	t.Run("toggle detected, hot-reloadable", func(t *testing.T) {
		result := DetectConfigChanges(mk(false), mk(true))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "enable_skills")
		assert.False(t, result.RequiresRestart, "enable_skills must not require a restart")
	})
	t.Run("no change reports nothing", func(t *testing.T) {
		result := DetectConfigChanges(mk(true), mk(true))
		assert.NotContains(t, result.ChangedFields, "enable_skills")
	})
	t.Run("per-server expose_skills change is detected, hot", func(t *testing.T) {
		off := false
		a, b := mk(true), mk(true)
		a.Servers = []*config.ServerConfig{{Name: "s", Protocol: "stdio", Enabled: true}}
		b.Servers = []*config.ServerConfig{{Name: "s", Protocol: "stdio", Enabled: true, ExposeSkills: &off}}
		result := DetectConfigChanges(a, b)
		assert.Contains(t, result.ChangedFields, "mcpServers")
		assert.False(t, result.RequiresRestart)
	})
}

// TestDetectConfigChanges_DiscoveryHealthIntervals (MCP-1189 / Codex finding #2):
// a global health_check_interval / tool_discovery_interval edit must be detected
// as a hot-reloadable change so ApplyConfig propagates the new cadence to the
// running upstream manager + managed clients. Without this, a lone interval edit
// would be reported as "no changes detected" (FR-012/SC-002).
func TestDetectConfigChanges_DiscoveryHealthIntervals(t *testing.T) {
	mk := func(health, discovery *config.Duration) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			HealthCheckInterval:   health,
			ToolDiscoveryInterval: discovery,
		}
	}

	t.Run("health_check_interval change detected", func(t *testing.T) {
		old45 := config.Duration(45 * time.Second)
		new10 := config.Duration(10 * time.Second)
		result := DetectConfigChanges(mk(&old45, nil), mk(&new10, nil))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "health_check_interval")
		assert.False(t, result.RequiresRestart, "interval change is hot-reloadable")
	})

	t.Run("tool_discovery_interval change detected", func(t *testing.T) {
		old5m := config.Duration(5 * time.Minute)
		new1m := config.Duration(1 * time.Minute)
		result := DetectConfigChanges(mk(nil, &old5m), mk(nil, &new1m))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "tool_discovery_interval")
		assert.False(t, result.RequiresRestart)
	})

	t.Run("setting from unset (nil -> value) detected", func(t *testing.T) {
		val := config.Duration(0) // disabling the loop
		result := DetectConfigChanges(mk(nil, nil), mk(&val, nil))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "health_check_interval")
	})

	t.Run("unchanged intervals not reported", func(t *testing.T) {
		same := config.Duration(45 * time.Second)
		other := config.Duration(45 * time.Second)
		result := DetectConfigChanges(mk(&same, nil), mk(&other, nil))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "health_check_interval")
	})
}

// TestDetectConfigChanges_DeepScanSecurity (Spec 077 US3 / Codex finding #1):
// a lone security.deep_scan.* edit must be detected as a hot-reloadable change so
// ApplyConfig emits config.reloaded and the scanner service is re-gated without a
// restart. Without this the change fell through as "no changes detected".
func TestDetectConfigChanges_DeepScanSecurity(t *testing.T) {
	mk := func(enabled bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			Security: &config.SecurityConfig{
				DeepScan: &config.DeepScanConfig{Enabled: enabled},
			},
		}
	}

	t.Run("deep_scan.enabled toggle detected", func(t *testing.T) {
		result := DetectConfigChanges(mk(false), mk(true))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "security")
		assert.False(t, result.RequiresRestart, "deep-scan toggle is hot-reloadable")
		assert.True(t, result.AppliedImmediately)
	})

	t.Run("unchanged security not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(true), mk(true))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "security")
	})

	t.Run("scanners allow-list change detected", func(t *testing.T) {
		old := mk(true)
		next := mk(true)
		next.Security.DeepScan.Scanners = []string{"trivy"}
		result := DetectConfigChanges(old, next)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "security")
	})
}

// TestDetectConfigChanges_TPATrustRoot (Spec 101): the trust-root keys live in
// the security block, so an edit to them must be reported (and applied), while a
// []-vs-nil round trip of tpa_operator_signers (omitempty drops an empty slice,
// so the on-disk form is nil) must NOT count as a change.
func TestDetectConfigChanges_TPATrustRoot(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	mk := func(mut func(*config.SecurityConfig)) *config.Config {
		sc := &config.SecurityConfig{}
		if mut != nil {
			mut(sc)
		}
		return &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}, Security: sc}
	}

	t.Run("nil vs empty signers is not a change", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorSigners = nil }),
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorSigners = []string{} }),
		)
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "security")
	})

	t.Run("changed signer detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorSigners = []string{"AAAA"} }),
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorSigners = []string{"BBBB"} }),
		)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "security")
	})

	t.Run("changed baseline detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorBaseline = u(3) }),
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorBaseline = u(4) }),
		)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "security")
	})

	t.Run("absent vs explicit zero baseline detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(sc *config.SecurityConfig) { sc.TPAOperatorBaseline = u(0) }),
		)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "security")
	})
}

// TestDetectConfigChanges_TPARefresh (Spec 087 FR-016 / Spec 101 US3 B1): the
// refresh keys sit inside SecurityConfig, which is compared whole, so an edit
// to any of them must report `security` changed (the runtime then nudges the
// refresher, B8). Absent versus explicit values are distinct: an absent stale
// threshold means 30, an explicit 0 means never stale.
func TestDetectConfigChanges_TPARefresh(t *testing.T) {
	i := func(v int) *int { return &v }
	mk := func(mut func(*config.SecurityConfig)) *config.Config {
		sc := &config.SecurityConfig{}
		if mut != nil {
			mut(sc)
		}
		return &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}, Security: sc}
	}

	tests := []struct {
		name string
		old  func(*config.SecurityConfig)
		next func(*config.SecurityConfig)
	}{
		{
			name: "interval",
			old:  func(sc *config.SecurityConfig) { sc.TPARefreshInterval = config.Duration(24 * time.Hour) },
			next: func(sc *config.SecurityConfig) { sc.TPARefreshInterval = config.Duration(6 * time.Hour) },
		},
		{
			name: "interval absent vs set",
			old:  nil,
			next: func(sc *config.SecurityConfig) { sc.TPARefreshInterval = config.Duration(6 * time.Hour) },
		},
		{
			name: "fetch enabled",
			old:  nil,
			next: func(sc *config.SecurityConfig) { sc.TPAFetchEnabled = true },
		},
		{
			name: "fetch url",
			old:  func(sc *config.SecurityConfig) { sc.TPAFetchURL = "https://a.example.com/b.json" },
			next: func(sc *config.SecurityConfig) { sc.TPAFetchURL = "https://b.example.com/b.json" },
		},
		{
			name: "stale days",
			old:  func(sc *config.SecurityConfig) { sc.TPAStaleAfterDays = i(30) },
			next: func(sc *config.SecurityConfig) { sc.TPAStaleAfterDays = i(60) },
		},
		{
			name: "stale days absent vs explicit zero",
			old:  nil,
			next: func(sc *config.SecurityConfig) { sc.TPAStaleAfterDays = i(0) },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name+" change detected", func(t *testing.T) {
			result := DetectConfigChanges(mk(tc.old), mk(tc.next))
			require.True(t, result.Success)
			assert.Contains(t, result.ChangedFields, "security")
		})
	}

	t.Run("identical refresh keys are not a change", func(t *testing.T) {
		set := func(sc *config.SecurityConfig) {
			sc.TPARefreshInterval = config.Duration(6 * time.Hour)
			sc.TPAFetchEnabled = true
			sc.TPAFetchURL = "https://a.example.com/b.json"
			sc.TPAStaleAfterDays = i(0)
		}
		result := DetectConfigChanges(mk(set), mk(set))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "security")
	})
}

func TestDetectConfigChanges(t *testing.T) {
	baseConfig := &config.Config{
		Listen:            "127.0.0.1:8080",
		DataDir:           "/test/data",
		APIKey:            "test-key",
		ToolsLimit:        15,
		ToolResponseLimit: 1000,
		CallToolTimeout:   config.Duration(60 * time.Second),
		Servers:           []*config.ServerConfig{},
		TLS: &config.TLSConfig{
			Enabled: false,
		},
	}

	tests := []struct {
		name                  string
		oldConfig             *config.Config
		newConfig             *config.Config
		expectSuccess         bool
		expectAppliedNow      bool
		expectRequiresRestart bool
		expectRestartReason   string
		expectChangedFields   []string
	}{
		{
			name:                  "no changes",
			oldConfig:             baseConfig,
			newConfig:             baseConfig,
			expectSuccess:         true,
			expectAppliedNow:      false,
			expectRequiresRestart: false,
			expectChangedFields:   []string{},
		},
		{
			name:      "listen address changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            ":9090", // Changed
				DataDir:           "/test/data",
				APIKey:            "test-key",
				ToolsLimit:        15,
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers:           []*config.ServerConfig{},
			},
			expectSuccess:         true,
			expectAppliedNow:      false,
			expectRequiresRestart: true,
			expectRestartReason:   "Listen address changed",
			expectChangedFields:   []string{"listen"},
		},
		{
			name:      "data directory changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/different/data", // Changed
				APIKey:            "test-key",
				ToolsLimit:        15,
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers:           []*config.ServerConfig{},
			},
			expectSuccess:         true,
			expectAppliedNow:      false,
			expectRequiresRestart: true,
			expectRestartReason:   "Data directory changed",
			expectChangedFields:   []string{"data_dir"},
		},
		{
			name:      "API key changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/test/data",
				APIKey:            "new-key", // Changed
				ToolsLimit:        15,
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers:           []*config.ServerConfig{},
			},
			expectSuccess:         true,
			expectAppliedNow:      false,
			expectRequiresRestart: true,
			expectRestartReason:   "API key changed",
			expectChangedFields:   []string{"api_key"},
		},
		{
			name:      "TLS configuration changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/test/data",
				APIKey:            "test-key",
				ToolsLimit:        15,
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers:           []*config.ServerConfig{},
				TLS: &config.TLSConfig{
					Enabled: true, // Changed
				},
			},
			expectSuccess:         true,
			expectAppliedNow:      false,
			expectRequiresRestart: true,
			expectRestartReason:   "TLS configuration changed",
			expectChangedFields:   []string{"tls"},
		},
		{
			name:      "hot-reloadable: ToolsLimit changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/test/data",
				APIKey:            "test-key",
				ToolsLimit:        20, // Changed
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers:           []*config.ServerConfig{},
				TLS: &config.TLSConfig{
					Enabled: false,
				},
			},
			expectSuccess:         true,
			expectAppliedNow:      true,
			expectRequiresRestart: false,
			expectChangedFields:   []string{"tools_limit"},
		},
		{
			name:      "hot-reloadable: servers changed",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/test/data",
				APIKey:            "test-key",
				ToolsLimit:        15,
				ToolResponseLimit: 1000,
				CallToolTimeout:   config.Duration(60 * time.Second),
				Servers: []*config.ServerConfig{ // Changed
					{
						Name:     "new-server",
						Protocol: "stdio",
						Command:  "echo",
						Enabled:  true,
					},
				},
				TLS: &config.TLSConfig{
					Enabled: false,
				},
			},
			expectSuccess:         true,
			expectAppliedNow:      true,
			expectRequiresRestart: false,
			expectChangedFields:   []string{"mcpServers"},
		},
		{
			name:      "multiple hot-reloadable changes",
			oldConfig: baseConfig,
			newConfig: &config.Config{
				Listen:            "127.0.0.1:8080",
				DataDir:           "/test/data",
				APIKey:            "test-key",
				ToolsLimit:        20,                                 // Changed
				ToolResponseLimit: 2000,                               // Changed
				CallToolTimeout:   config.Duration(120 * time.Second), // Changed
				Servers:           []*config.ServerConfig{},
				TLS: &config.TLSConfig{
					Enabled: false,
				},
			},
			expectSuccess:         true,
			expectAppliedNow:      true,
			expectRequiresRestart: false,
			expectChangedFields:   []string{"tools_limit", "tool_response_limit", "call_tool_timeout"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := DetectConfigChanges(tt.oldConfig, tt.newConfig)

			require.NotNil(t, result, "Result should not be nil")
			assert.Equal(t, tt.expectSuccess, result.Success, "Success mismatch")
			assert.Equal(t, tt.expectAppliedNow, result.AppliedImmediately, "AppliedImmediately mismatch")
			assert.Equal(t, tt.expectRequiresRestart, result.RequiresRestart, "RequiresRestart mismatch")

			if tt.expectRestartReason != "" {
				assert.Contains(t, result.RestartReason, tt.expectRestartReason, "RestartReason should contain expected text")
			}

			if len(tt.expectChangedFields) > 0 {
				for _, field := range tt.expectChangedFields {
					assert.Contains(t, result.ChangedFields, field, "ChangedFields should contain %s", field)
				}
			} else {
				assert.Empty(t, result.ChangedFields, "ChangedFields should be empty")
			}
		})
	}
}

func TestDetectConfigChangesNilConfigs(t *testing.T) {
	result := DetectConfigChanges(nil, nil)
	require.NotNil(t, result)
	assert.False(t, result.Success)

	cfg := &config.Config{
		Listen: ":8080",
	}

	result = DetectConfigChanges(cfg, nil)
	require.NotNil(t, result)
	assert.False(t, result.Success)

	result = DetectConfigChanges(nil, cfg)
	require.NotNil(t, result)
	assert.False(t, result.Success)
}

func TestFormatChangedFields(t *testing.T) {
	tests := []struct {
		name           string
		changedFields  []string
		expectedOutput string
	}{
		{
			name:           "no fields",
			changedFields:  []string{},
			expectedOutput: "none",
		},
		{
			name:           "one field",
			changedFields:  []string{"listen"},
			expectedOutput: "listen",
		},
		{
			name:           "two fields",
			changedFields:  []string{"listen", "api_key"},
			expectedOutput: "listen and api_key",
		},
		{
			name:           "three fields",
			changedFields:  []string{"listen", "api_key", "top_k"},
			expectedOutput: "listen, api_key, and 1 others",
		},
		{
			name:           "five fields",
			changedFields:  []string{"listen", "api_key", "top_k", "tools_limit", "logging"},
			expectedOutput: "listen, api_key, and 3 others",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &ConfigApplyResult{
				ChangedFields: tt.changedFields,
			}
			output := result.FormatChangedFields()
			assert.Equal(t, tt.expectedOutput, output)
		})
	}
}

// TestDetectConfigChanges_UpdateCheck (Spec 079 FR-012): an update_check
// {enabled,channel} edit must be detected as a hot-reloadable change so
// ApplyConfig re-gates the running updatecheck.Checker without a restart —
// otherwise a lone update_check edit reports "No configuration changes
// detected" and only takes effect on restart.
func TestDetectConfigChanges_UpdateCheck(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	mk := func(uc *config.UpdateCheckConfig) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			UpdateCheck: uc,
		}
	}

	t.Run("enabled flip detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(&config.UpdateCheckConfig{Enabled: boolPtr(false)}),
		)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "update_check")
		assert.False(t, result.RequiresRestart, "update_check change is hot-reloadable")
	})

	t.Run("channel switch detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(&config.UpdateCheckConfig{Channel: config.UpdateChannelStable}),
			mk(&config.UpdateCheckConfig{Channel: config.UpdateChannelRC}),
		)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "update_check")
	})

	t.Run("no change not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk(nil))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "update_check")
	})
}

// TestDetectConfigChanges_ToonOutput (spec 084 T021, FR-001): a lone
// toon_output / toon_min_savings_pct edit must be reported as a hot-reloadable
// change — the encoder reads the config fresh on every call, so the entries
// exist to acknowledge the reload instead of logging "no changes detected".
func TestDetectConfigChanges_ToonOutput(t *testing.T) {
	mk := func(mode string, pct int) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			ToonOutput: mode, ToonMinSavingsPct: pct,
		}
	}

	t.Run("toon_output change detected", func(t *testing.T) {
		result := DetectConfigChanges(mk("off", 15), mk("adaptive", 15))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "toon_output")
		assert.False(t, result.RequiresRestart, "toon_output is hot-reloadable")
	})

	t.Run("toon_min_savings_pct change detected", func(t *testing.T) {
		result := DetectConfigChanges(mk("adaptive", 15), mk("adaptive", 30))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "toon_min_savings_pct")
		assert.False(t, result.RequiresRestart)
	})

	t.Run("no toon change means not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk("adaptive", 15), mk("adaptive", 15))
		assert.NotContains(t, result.ChangedFields, "toon_output")
		assert.NotContains(t, result.ChangedFields, "toon_min_savings_pct")
	})
}

// TestDetectConfigChanges_DockerIsolationRoundTripNoFalsePositive (QA API-PATCH):
// the PATCH /api/v1/config handler round-trips the live config through JSON,
// which collapses DefaultDockerIsolationConfig's ExtraArgs []string{} to nil
// via omitempty. That artifact must not surface as a "docker_isolation" change.
func TestDetectConfigChanges_DockerIsolationRoundTripNoFalsePositive(t *testing.T) {
	old := &config.Config{DockerIsolation: config.DefaultDockerIsolationConfig()}

	b, err := json.Marshal(old) // simulate handlePatchConfig's round-trip
	require.NoError(t, err)
	var next config.Config
	require.NoError(t, json.Unmarshal(b, &next))
	next.ToonOutput = "always"
	next.ToonMinSavingsPct = 1

	result := DetectConfigChanges(old, &next)
	require.True(t, result.Success)
	assert.NotContains(t, result.ChangedFields, "docker_isolation",
		"docker_isolation was not patched — nil vs []string{} ExtraArgs is a JSON round-trip artifact, not a change")
	assert.ElementsMatch(t, []string{"toon_output", "toon_min_savings_pct"}, result.ChangedFields)
}

// TestDetectConfigChanges_DockerIsolationRealChangeStillDetected: real
// docker_isolation edits must still be detected through jsonEqual.
func TestDetectConfigChanges_DockerIsolationRealChangeStillDetected(t *testing.T) {
	old := &config.Config{DockerIsolation: config.DefaultDockerIsolationConfig()}
	next := &config.Config{DockerIsolation: config.DefaultDockerIsolationConfig()}
	next.DockerIsolation.Enabled = true
	result := DetectConfigChanges(old, next)
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "docker_isolation")
}

// TestDetectConfigChanges_ToolResponseMode (Spec 085 T015, ⟲#1a): an API
// apply that changes ONLY tool_response_mode must be detected as a
// hot-reloadable change — without a detector clause the apply computes empty
// ChangedFields and is swallowed as "no changes detected", so the mode never
// takes effect (FR-015).
func TestDetectConfigChanges_ToolResponseMode(t *testing.T) {
	mk := func(mode string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			ToolResponseMode: mode,
		}
	}

	t.Run("only tool_response_mode differs -> detected, hot-reloadable", func(t *testing.T) {
		result := DetectConfigChanges(mk(""), mk(config.ToolResponseModeCompact))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "tool_response_mode")
		assert.False(t, result.RequiresRestart, "serialization mode is hot-reloadable")
	})

	t.Run("flip back compact -> full detected", func(t *testing.T) {
		result := DetectConfigChanges(mk(config.ToolResponseModeCompact), mk(config.ToolResponseModeFull))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "tool_response_mode")
	})

	t.Run("unchanged mode not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(config.ToolResponseModeFull), mk(config.ToolResponseModeFull))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "tool_response_mode")
	})
}

// GH #898: a lone trusted_hosts edit must be reported as a hot-reloadable
// change — hostValidationMiddleware reads the live snapshot per request, so
// the entry exists to acknowledge the reload instead of logging "no changes
// detected". nil vs []string{} (the PATCH round-trip artifact) must not be
// reported as a change.
func TestDetectConfigChanges_TrustedHosts(t *testing.T) {
	mk := func(hosts []string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			TrustedHosts: hosts,
		}
	}

	t.Run("trusted_hosts change detected", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk([]string{"mcp.example.com"}))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "trusted_hosts")
		assert.False(t, result.RequiresRestart, "trusted_hosts is hot-reloadable")
	})

	t.Run("nil vs empty slice not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk([]string{}))
		assert.NotContains(t, result.ChangedFields, "trusted_hosts")
	})

	t.Run("unchanged list not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk([]string{"a.example.com"}), mk([]string{"a.example.com"}))
		assert.NotContains(t, result.ChangedFields, "trusted_hosts")
	})
}

// TestDetectConfigChanges_ConcurrencyLimits (spec 093, FR-021): the global
// aggregate limiter fields and the per-server default set must be reported as
// hot-reloadable changes, otherwise a lone limit edit falls through as
// "no changes detected" and the limiter registry is never re-applied.
// Per-server overrides ride the Servers DeepEqual clause.
func TestDetectConfigChanges_ConcurrencyLimits(t *testing.T) {
	mk := func(mutate func(*config.Config)) *config.Config {
		c := &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	intp := func(v int) *int { return &v }
	durp := func(d time.Duration) *config.Duration { v := config.Duration(d); return &v }

	t.Run("max_concurrent_requests change detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) { c.MaxConcurrentRequests = intp(10) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "max_concurrent_requests")
		assert.False(t, result.RequiresRestart, "concurrency limits are hot-reloadable")
	})

	t.Run("queue_size change detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(func(c *config.Config) { c.MaxConcurrentRequests = intp(10); c.QueueSize = intp(1) }),
			mk(func(c *config.Config) { c.MaxConcurrentRequests = intp(10); c.QueueSize = intp(5) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "queue_size")
	})

	t.Run("queue_timeout change detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(func(c *config.Config) { c.QueueTimeout = durp(30 * time.Second) }),
			mk(func(c *config.Config) { c.QueueTimeout = durp(5 * time.Second) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "queue_timeout")
	})

	t.Run("server_concurrency_defaults change detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) {
				c.ServerConcurrencyDefaults = &config.ConcurrencyDefaults{MaxConcurrentRequests: intp(5)}
			}))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "server_concurrency_defaults")
	})

	t.Run("unchanged limits not reported", func(t *testing.T) {
		build := func() *config.Config {
			return mk(func(c *config.Config) {
				c.MaxConcurrentRequests = intp(10)
				c.QueueSize = intp(5)
				c.QueueTimeout = durp(30 * time.Second)
				c.ServerConcurrencyDefaults = &config.ConcurrencyDefaults{MaxConcurrentRequests: intp(5)}
			})
		}
		result := DetectConfigChanges(build(), build())
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "max_concurrent_requests")
		assert.NotContains(t, result.ChangedFields, "queue_size")
		assert.NotContains(t, result.ChangedFields, "queue_timeout")
		assert.NotContains(t, result.ChangedFields, "server_concurrency_defaults")
	})
}

// TestDetectConfigChanges_HTTPTimeouts (GH #965): the three global HTTP server
// timeouts are baked into http.Server at bind time, so a change is
// restart-required — and the comparison is on the RESOLVED values, so writing
// out a key at its built-in default ("120s" read / "120s" write / "180s" idle) is
// correctly reported as "no change" instead of forcing a pointless restart.
func TestDetectConfigChanges_HTTPTimeouts(t *testing.T) {
	mk := func(mutate func(*config.Config)) *config.Config {
		c := &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	durp := func(d time.Duration) *config.Duration { v := config.Duration(d); return &v }

	t.Run("http_write_timeout nil→30s requires restart", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) { c.HTTPWriteTimeout = durp(30 * time.Second) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "http_write_timeout")
		assert.True(t, result.RequiresRestart)
		assert.False(t, result.AppliedImmediately)
		assert.Contains(t, result.RestartReason, "HTTP server timeouts")
	})

	t.Run("http_read_timeout nil→30s requires restart", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) { c.HTTPReadTimeout = durp(30 * time.Second) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "http_read_timeout")
		assert.True(t, result.RequiresRestart)
	})

	t.Run("http_idle_timeout nil→30s requires restart", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) { c.HTTPIdleTimeout = durp(30 * time.Second) }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "http_idle_timeout")
		assert.True(t, result.RequiresRestart)
	})

	t.Run("nil→explicit built-in defaults is not a change", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(nil),
			mk(func(c *config.Config) {
				c.HTTPReadTimeout = durp(120 * time.Second)
				c.HTTPWriteTimeout = durp(120 * time.Second)
				c.HTTPIdleTimeout = durp(180 * time.Second)
			}))
		require.True(t, result.Success)
		assert.False(t, result.RequiresRestart, "writing out the defaults must not force a restart")
		assert.NotContains(t, result.ChangedFields, "http_read_timeout")
		assert.NotContains(t, result.ChangedFields, "http_write_timeout")
		assert.NotContains(t, result.ChangedFields, "http_idle_timeout")
	})
}

// TestDetectConfigChanges_CodeExecution (Spec 096 FR-004): the code-execution
// knobs are read per execution via the live config snapshot, so an edit that
// touches only one of them must be reported as a hot-reloadable change instead
// of being swallowed as "No configuration changes detected".
func TestDetectConfigChanges_CodeExecution(t *testing.T) {
	mk := func(mutate func(*config.Config)) *config.Config {
		cfg := &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			CodeExecutionTimeoutMs:    120000,
			CodeExecutionMaxToolCalls: 0,
			CodeExecutionPoolSize:     10,
			CodeExecutionMaxParallel:  8,
		}
		if mutate != nil {
			mutate(cfg)
		}
		return cfg
	}

	changes := map[string]func(*config.Config){
		"code_execution_max_parallel":   func(c *config.Config) { c.CodeExecutionMaxParallel = 16 },
		"code_execution_timeout_ms":     func(c *config.Config) { c.CodeExecutionTimeoutMs = 60000 },
		"code_execution_max_tool_calls": func(c *config.Config) { c.CodeExecutionMaxToolCalls = 5 },
	}

	for name, mutate := range changes {
		t.Run(name, func(t *testing.T) {
			result := DetectConfigChanges(mk(nil), mk(mutate))
			require.True(t, result.Success)
			assert.Contains(t, result.ChangedFields, "code_execution")
			assert.False(t, result.RequiresRestart, "code execution settings are hot-reloadable")
		})
	}

	t.Run("code_execution_pool_size requires a restart", func(t *testing.T) {
		// The JS runtime pool is sized once at server construction and never
		// resized in-process; claiming hot application would leave the old
		// concurrency cap silently in force.
		result := DetectConfigChanges(mk(nil), mk(func(c *config.Config) { c.CodeExecutionPoolSize = 20 }))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "code_execution_pool_size")
		assert.NotContains(t, result.ChangedFields, "code_execution")
		assert.True(t, result.RequiresRestart)
		assert.Contains(t, result.RestartReason, "code_execution_pool_size")
	})

	t.Run("unchanged settings are not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk(nil))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "code_execution")
		assert.NotContains(t, result.ChangedFields, "code_execution_pool_size")
	})
}

// TestDetectConfigChanges_EnableCodeExecution (UX audit F16): the Settings page
// states that changes save instantly, and the enable_code_execution field
// carries no "restart" badge. Before this clause the toggle contributed nothing
// to ChangedFields, so the field the user actually flipped was never named back
// to them — the toast reported whatever else the round-trip had (falsely)
// flagged. The tool surface now rebuilds off the live snapshot on
// config.reloaded, so the change genuinely applies hot.
func TestDetectConfigChanges_EnableCodeExecution(t *testing.T) {
	mk := func(on bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			EnableCodeExecution: on,
		}
	}

	t.Run("off to on is a hot-reloadable change", func(t *testing.T) {
		result := DetectConfigChanges(mk(false), mk(true))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "enable_code_execution")
		assert.False(t, result.RequiresRestart, "the tool surface is rebuilt on config.reloaded")
		assert.True(t, result.AppliedImmediately)
	})

	t.Run("on to off is a hot-reloadable change", func(t *testing.T) {
		result := DetectConfigChanges(mk(true), mk(false))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "enable_code_execution")
		assert.False(t, result.RequiresRestart)
	})

	t.Run("unchanged is not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(true), mk(true))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "enable_code_execution")
	})
}

// TestDetectConfigChanges_ServersRoundTripNoFalsePositive (UX audit F16): the
// PATCH /api/v1/config handler round-trips the LIVE config through JSON before
// merging the patch, so newCfg.Servers is a decoded copy while oldCfg.Servers is
// the in-memory slice. reflect.DeepEqual saw those as different — `Created`
// carries a monotonic reading and a *time.Location in memory but not after an
// RFC3339 decode, and `omitempty` collapses empty Args/Env/Headers to nil — so
// EVERY patch reported "mcpServers" as changed. That both mislabelled
// changed_fields in the UI (the audit's own symptom) and triggered a spurious
// full upstream reload/reconnect on every settings save.
func TestDetectConfigChanges_ServersRoundTripNoFalsePositive(t *testing.T) {
	now := time.Now()
	old := &config.Config{
		Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
		Servers: []*config.ServerConfig{
			{
				Name:     "github",
				URL:      "https://api.github.com/mcp",
				Protocol: "http",
				Enabled:  true,
				Args:     []string{},
				Env:      map[string]string{},
				Headers:  map[string]string{},
				Created:  now,
				Updated:  now,
			},
		},
	}

	b, err := json.Marshal(old) // simulate handlePatchConfig's round-trip
	require.NoError(t, err)
	var next config.Config
	require.NoError(t, json.Unmarshal(b, &next))
	// The user patched exactly one unrelated scalar.
	next.EnableCodeExecution = !old.EnableCodeExecution

	result := DetectConfigChanges(old, &next)
	require.True(t, result.Success)
	assert.NotContains(t, result.ChangedFields, "mcpServers",
		"mcpServers was not patched — the JSON round-trip is not a change")
	assert.Equal(t, []string{"enable_code_execution"}, result.ChangedFields)
}

// TestDetectConfigChanges_ServersRealChangeStillDetected: real server edits must
// still be detected through the round-trip-tolerant comparison.
func TestDetectConfigChanges_ServersRealChangeStillDetected(t *testing.T) {
	mk := func(url string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			Servers: []*config.ServerConfig{
				{Name: "github", URL: url, Protocol: "http", Enabled: true},
			},
		}
	}

	t.Run("field edit", func(t *testing.T) {
		result := DetectConfigChanges(mk("https://a/mcp"), mk("https://b/mcp"))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "mcpServers")
	})

	t.Run("server added", func(t *testing.T) {
		next := mk("https://a/mcp")
		next.Servers = append(next.Servers, &config.ServerConfig{Name: "second", URL: "https://c/mcp"})
		result := DetectConfigChanges(mk("https://a/mcp"), next)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "mcpServers")
	})

	t.Run("server removed", func(t *testing.T) {
		old := mk("https://a/mcp")
		next := mk("https://a/mcp")
		next.Servers = nil
		result := DetectConfigChanges(old, next)
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "mcpServers")
	})

	t.Run("no servers on either side is not a change", func(t *testing.T) {
		old := &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}}
		next := &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			Servers: []*config.ServerConfig{},
		}
		result := DetectConfigChanges(old, next)
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "mcpServers")
	})
}

// TestDetectConfigChanges_DirectToolResponseMode (Spec 102 T066/FR-014): an
// apply that changes ONLY direct_tool_response_mode must be detected.
//
// Without a clause the apply computes empty ChangedFields, is swallowed as "no
// changes detected", and never emits config.reloaded — so the guarded rebuild
// downstream is never reached and the operator's flip silently does nothing
// until the next servers.changed. The two axes are independent: moving one must
// not report the other.
func TestDetectConfigChanges_DirectToolResponseMode(t *testing.T) {
	mk := func(direct, retrieve string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			DirectToolResponseMode: direct,
			ToolResponseMode:       retrieve,
		}
	}

	t.Run("only direct_tool_response_mode differs -> detected, hot-reloadable", func(t *testing.T) {
		result := DetectConfigChanges(mk("", ""), mk(config.DirectToolResponseModeDeferred, ""))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "direct_tool_response_mode")
		assert.False(t, result.RequiresRestart, "serialization mode is hot-reloadable")
	})

	t.Run("flip back deferred -> full detected", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(config.DirectToolResponseModeDeferred, ""),
			mk(config.DirectToolResponseModeFull, ""))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "direct_tool_response_mode")
	})

	t.Run("unchanged mode not reported", func(t *testing.T) {
		result := DetectConfigChanges(
			mk(config.DirectToolResponseModeFull, ""),
			mk(config.DirectToolResponseModeFull, ""))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "direct_tool_response_mode")
	})

	t.Run("the two axes are independent", func(t *testing.T) {
		// Moving the retrieve axis must not report the direct one…
		retrieveOnly := DetectConfigChanges(mk("", ""), mk("", config.ToolResponseModeCompact))
		assert.Contains(t, retrieveOnly.ChangedFields, "tool_response_mode")
		assert.NotContains(t, retrieveOnly.ChangedFields, "direct_tool_response_mode")

		// …and vice versa. A shared clause would make an operator's edit to one
		// surface rebuild the other.
		directOnly := DetectConfigChanges(mk("", ""), mk(config.DirectToolResponseModeDeferred, ""))
		assert.Contains(t, directOnly.ChangedFields, "direct_tool_response_mode")
		assert.NotContains(t, directOnly.ChangedFields, "tool_response_mode")
	})

	t.Run("an unrelated edit reports neither", func(t *testing.T) {
		before := mk(config.DirectToolResponseModeDeferred, config.ToolResponseModeCompact)
		after := mk(config.DirectToolResponseModeDeferred, config.ToolResponseModeCompact)
		after.DebugSearch = !before.DebugSearch
		result := DetectConfigChanges(before, after)
		assert.NotContains(t, result.ChangedFields, "direct_tool_response_mode")
	})
}

// Cross-model review: "" and "full" are the same mode, so normalizing one to
// the other is NOT a change. Reporting it makes the apply result claim a field
// moved when nothing did — the rebuild guard downstream would suppress the
// churn, but the caller is still told wrong.
func TestDetectConfigChanges_DirectToolResponseModeEmptyEqualsFull(t *testing.T) {
	mk := func(mode string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			DirectToolResponseMode: mode,
		}
	}

	for _, tc := range []struct{ from, to string }{
		{"", config.DirectToolResponseModeFull},
		{config.DirectToolResponseModeFull, ""},
	} {
		result := DetectConfigChanges(mk(tc.from), mk(tc.to))
		require.True(t, result.Success)
		assert.NotContainsf(t, result.ChangedFields, "direct_tool_response_mode",
			"%q -> %q is the same mode spelled two ways", tc.from, tc.to)
	}

	// Still detected when it really moves.
	real := DetectConfigChanges(mk(""), mk(config.DirectToolResponseModeDeferred))
	assert.Contains(t, real.ChangedFields, "direct_tool_response_mode")
}

// The retrieve axis has the same ""-means-"full" contract as the direct axis
// above, so it needs the same normalized comparison. It shipped comparing raw
// strings; exposing "full" as an explicit choice in the Settings form made an
// explicit-vs-absent round trip reachable from the UI.
func TestDetectConfigChanges_ToolResponseModeEmptyEqualsFull(t *testing.T) {
	mk := func(mode string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			ToolResponseMode: mode,
		}
	}

	for _, tc := range []struct{ from, to string }{
		{"", config.ToolResponseModeFull},
		{config.ToolResponseModeFull, ""},
	} {
		result := DetectConfigChanges(mk(tc.from), mk(tc.to))
		require.True(t, result.Success)
		assert.NotContainsf(t, result.ChangedFields, "tool_response_mode",
			"%q -> %q is the same mode spelled two ways", tc.from, tc.to)
	}

	// Still detected when it really moves, in both directions.
	assert.Contains(t,
		DetectConfigChanges(mk(""), mk(config.ToolResponseModeCompact)).ChangedFields,
		"tool_response_mode")
	assert.Contains(t,
		DetectConfigChanges(mk(config.ToolResponseModeCompact), mk(config.ToolResponseModeFull)).ChangedFields,
		"tool_response_mode")

	// Normalizing one axis must not leak into the other.
	assert.NotContains(t,
		DetectConfigChanges(mk(""), mk(config.ToolResponseModeCompact)).ChangedFields,
		"direct_tool_response_mode")
}

// TestDetectConfigChanges_RoutingModeRequiresRestart: /mcp is bound to ONE
// mcp-go server instance at startup and registered on an http.ServeMux, which
// cannot re-register a pattern — so a routing_mode change genuinely cannot take
// effect on a running proxy.
//
// Before this clause the field was absent from detection entirely, which was
// worse than silent: an API apply answered "No configuration changes detected"
// while writing the new value to disk, so /api/v1/status, /api/v1/routing,
// `mcpproxy doctor` and the Web UI header all reported the configured intent
// while /mcp kept serving the old surface — and the Web UI showed a green
// success toast, because its warning branch keys on RequiresRestart.
func TestDetectConfigChanges_RoutingModeRequiresRestart(t *testing.T) {
	mk := func(mode string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			RoutingMode: mode,
		}
	}

	t.Run("a change is detected AND flagged for restart", func(t *testing.T) {
		result := DetectConfigChanges(mk(config.RoutingModeRetrieveTools), mk(config.RoutingModeDirect))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "routing_mode",
			"the field must be reported, or the caller is told nothing changed")
		assert.True(t, result.RequiresRestart,
			"/mcp cannot rebind its routing mode on a running proxy")
		assert.False(t, result.AppliedImmediately)
		assert.NotEmpty(t, result.RestartReason, "the operator must be told WHY a restart is needed")
	})

	t.Run("an unchanged mode is not reported", func(t *testing.T) {
		result := DetectConfigChanges(mk(config.RoutingModeDirect), mk(config.RoutingModeDirect))
		require.True(t, result.Success)
		assert.NotContains(t, result.ChangedFields, "routing_mode")
		assert.False(t, result.RequiresRestart)
	})

	t.Run("it does not drag the serialization axes with it", func(t *testing.T) {
		// The serialization axes ARE hot-reloadable. A routing_mode change must
		// not make them look like they need a restart too, or an operator flips
		// one and is told to restart for no reason.
		before := mk(config.RoutingModeDirect)
		after := mk(config.RoutingModeDirect)
		after.DirectToolResponseMode = config.DirectToolResponseModeDeferred

		result := DetectConfigChanges(before, after)
		assert.Contains(t, result.ChangedFields, "direct_tool_response_mode")
		assert.NotContains(t, result.ChangedFields, "routing_mode")
		assert.False(t, result.RequiresRestart, "a serialization flip is hot-reloadable")
		assert.True(t, result.AppliedImmediately)
	})
}

// TestDetectConfigChanges_RoutingModeNormalization: routing_mode documents ""
// as meaning retrieve_tools, exactly like its two serialization neighbours,
// which both normalize before comparing. The routing_mode clause compared raw
// strings, so an apply whose body simply OMITS routing_mode (a hand-written
// config, a CLI apply, any client that does not round-trip every key) was
// reported as a restart-required routing change to a mode that is the one
// already being served — and the empty value was then persisted, at which point
// /api/v1/routing normalizes it back and reports nothing pending. Two surfaces
// contradicting each other over a change that never happened.
func TestDetectConfigChanges_RoutingModeNormalization(t *testing.T) {
	t.Run("empty vs explicit default is not a change", func(t *testing.T) {
		old := &config.Config{RoutingMode: config.RoutingModeRetrieveTools}
		next := &config.Config{RoutingMode: ""}
		result := DetectConfigChanges(old, next)
		assert.False(t, result.RequiresRestart, "omitting routing_mode must not force a restart")
		assert.NotContains(t, result.ChangedFields, "routing_mode")
	})

	t.Run("explicit default vs empty is not a change either", func(t *testing.T) {
		old := &config.Config{RoutingMode: ""}
		next := &config.Config{RoutingMode: config.RoutingModeRetrieveTools}
		result := DetectConfigChanges(old, next)
		assert.False(t, result.RequiresRestart)
		assert.NotContains(t, result.ChangedFields, "routing_mode")
	})

	t.Run("a real mode change still requires a restart", func(t *testing.T) {
		old := &config.Config{RoutingMode: ""}
		next := &config.Config{RoutingMode: config.RoutingModeDirect}
		result := DetectConfigChanges(old, next)
		assert.True(t, result.RequiresRestart)
		assert.Contains(t, result.ChangedFields, "routing_mode")
	})
}

// Spec 107 FR-027 (T047): trusted_proxies is live — reported as a changed
// field, never restart-pinned; nil vs empty is not a change (omitempty).
func TestDetectConfigChanges_TrustedProxies(t *testing.T) {
	mk := func(list []string) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			TrustedProxies: list,
		}
	}

	t.Run("trusted_proxies change detected live", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk([]string{"10.0.0.0/8"}))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "trusted_proxies")
		assert.False(t, result.RequiresRestart, "trusted_proxies is hot-reloadable")
		assert.True(t, result.AppliedImmediately)
	})

	t.Run("nil vs empty slice not reported", func(t *testing.T) {
		assert.NotContains(t, DetectConfigChanges(mk(nil), mk([]string{})).ChangedFields, "trusted_proxies")
	})

	t.Run("unchanged list not reported", func(t *testing.T) {
		assert.NotContains(t, DetectConfigChanges(mk([]string{"::1"}), mk([]string{"::1"})).ChangedFields, "trusted_proxies")
	})
}

// Spec 107 T108/T109: audit_log is bound at sink construction, so an edit is
// reported restart-pinned, never applied immediately.
func TestDetectConfigChanges_AuditLog_RestartPinned(t *testing.T) {
	mk := func(a *config.AuditLogConfig) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			AuditLog: a,
		}
	}
	trueVal := true

	t.Run("nil to explicit block requires restart", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk(&config.AuditLogConfig{Enabled: &trueVal, Stdout: &trueVal}))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "audit_log")
		assert.True(t, result.RequiresRestart)
		assert.False(t, result.AppliedImmediately)
		assert.Equal(t, "audit_log is bound at sink construction", result.RestartReason)
	})

	t.Run("unchanged block not reported", func(t *testing.T) {
		a := &config.AuditLogConfig{Enabled: &trueVal, Stdout: &trueVal}
		b := &config.AuditLogConfig{Enabled: &trueVal, Stdout: &trueVal}
		assert.NotContains(t, DetectConfigChanges(mk(a), mk(b)).ChangedFields, "audit_log")
	})

	t.Run("nil to nil not reported", func(t *testing.T) {
		assert.NotContains(t, DetectConfigChanges(mk(nil), mk(nil)).ChangedFields, "audit_log")
	})
}

// Spec 112: the global client-header-forwarding switch is hot-reloadable and
// compared as a RESOLVED bool, so nil and an explicit true are the same.
func TestDetectConfigChanges_ForwardClientHeaders(t *testing.T) {
	tr, fl := true, false
	mk := func(v *bool) *config.Config {
		return &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}, ForwardClientHeaders: v}
	}

	t.Run("on to off is detected without a restart", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk(&fl))
		require.True(t, result.Success)
		assert.Contains(t, result.ChangedFields, "forward_client_headers")
		assert.False(t, result.RequiresRestart)
	})
	t.Run("nil and explicit true are not a change", func(t *testing.T) {
		result := DetectConfigChanges(mk(nil), mk(&tr))
		assert.NotContains(t, result.ChangedFields, "forward_client_headers")
	})
	t.Run("off to nil is detected", func(t *testing.T) {
		result := DetectConfigChanges(mk(&fl), mk(nil))
		assert.Contains(t, result.ChangedFields, "forward_client_headers")
	})
}

// TestDetectConfigChanges_AdvertiseUpstreamServers: a lone
// advertise_upstream_servers flip is a hot-reloadable change, and unset vs
// explicit true (the same resolved value) is not.
func TestDetectConfigChanges_AdvertiseUpstreamServers(t *testing.T) {
	mk := func(v *bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			AdvertiseUpstreamServers: v,
		}
	}
	off, on := false, true
	result := DetectConfigChanges(mk(nil), mk(&off))
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "advertise_upstream_servers")
	assert.False(t, result.RequiresRestart)

	assert.NotContains(t, DetectConfigChanges(mk(nil), mk(&on)).ChangedFields, "advertise_upstream_servers")
}

func TestDetectConfigChanges_Issue1466Residuals(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Listen:  "127.0.0.1:8080",
			DataDir: "/d",
			TLS:     &config.TLSConfig{},
		}
	}

	t.Run("require_mcp_auth toggle detected hot-reloadable", func(t *testing.T) {
		oldCfg := base()
		oldCfg.RequireMCPAuth = false
		newCfg := base()
		newCfg.RequireMCPAuth = true

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"require_mcp_auth"}, result.ChangedFields)
		assert.False(t, result.RequiresRestart)
		assert.True(t, result.AppliedImmediately)
	})

	t.Run("quarantine_enabled toggle detected hot-reloadable", func(t *testing.T) {
		oldCfg := base()
		disabled := false
		newCfg := base()
		newCfg.QuarantineEnabled = &disabled

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"quarantine_enabled"}, result.ChangedFields)
		assert.False(t, result.RequiresRestart)
	})

	t.Run("init_timeout change detected hot-reloadable", func(t *testing.T) {
		oldCfg := base()
		dur := config.Duration(45 * time.Second)
		newCfg := base()
		newCfg.InitTimeout = &dur

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"init_timeout"}, result.ChangedFields)
		assert.False(t, result.RequiresRestart)
	})

	t.Run("max_result_size_chars change detected hot-reloadable", func(t *testing.T) {
		oldCfg := base()
		val := 250000
		newCfg := base()
		newCfg.MaxResultSizeChars = &val

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"max_result_size_chars"}, result.ChangedFields)
		assert.False(t, result.RequiresRestart)
	})

	t.Run("forward_proxy_env change detected hot-reloadable", func(t *testing.T) {
		oldCfg := base()
		oldCfg.ForwardProxyEnv = false
		newCfg := base()
		newCfg.ForwardProxyEnv = true

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"forward_proxy_env"}, result.ChangedFields)
		assert.False(t, result.RequiresRestart)
	})

	t.Run("debug_search change detected restart-gated", func(t *testing.T) {
		oldCfg := base()
		oldCfg.DebugSearch = false
		newCfg := base()
		newCfg.DebugSearch = true

		result := DetectConfigChanges(oldCfg, newCfg)
		require.True(t, result.Success)
		assert.Equal(t, []string{"debug_search"}, result.ChangedFields)
		assert.True(t, result.RequiresRestart)
	})
}

// The server certificate is built once when the listener starts, so a change
// to tls.extra_sans, tls.cert_file or tls.key_file needs a restart.
func TestDetectConfigChanges_TLSCertSettingsRequireRestart(t *testing.T) {
	cfgWith := func(tls config.TLSConfig) *config.Config {
		return &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &tls}
	}
	base := config.TLSConfig{Enabled: true}

	cases := map[string]config.TLSConfig{
		"extra_sans": {Enabled: true, ExtraSANs: []string{"mcp.internal"}},
		"cert_file":  {Enabled: true, CertFile: "/run/secrets/tls.crt"},
		"key_file":   {Enabled: true, KeyFile: "/run/secrets/tls.key"},
	}
	for name, changed := range cases {
		t.Run(name, func(t *testing.T) {
			res := DetectConfigChanges(cfgWith(base), cfgWith(changed))
			assert.True(t, res.RequiresRestart)
			assert.Equal(t, []string{"tls"}, res.ChangedFields)
		})
	}

	t.Run("nil and empty extra_sans are the same", func(t *testing.T) {
		res := DetectConfigChanges(cfgWith(base), cfgWith(config.TLSConfig{Enabled: true, ExtraSANs: []string{}}))
		assert.False(t, res.RequiresRestart)
	})
}

// Spec 104: a lone budget edit must reach config.reloaded, and spelling out the
// default is not a change.
func TestDetectConfigChanges_ContextBudgetTokens(t *testing.T) {
	mk := func(budget *int) *config.Config {
		return &config.Config{Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{}, ContextBudgetTokens: budget}
	}
	n := func(v int) *int { return &v }

	moved := DetectConfigChanges(mk(nil), mk(n(5000)))
	assert.Contains(t, moved.ChangedFields, "context_budget_tokens")
	assert.False(t, moved.RequiresRestart)

	same := DetectConfigChanges(mk(nil), mk(n(12000)))
	assert.NotContains(t, same.ChangedFields, "context_budget_tokens")
}

// Spec 128: agent_server_outcomes is read per request; a lone flip is a
// hot-reloadable change, and unset equals true.
func TestDetectConfigChanges_AgentServerOutcomes(t *testing.T) {
	mk := func(v *bool) *config.Config {
		return &config.Config{
			Listen: "127.0.0.1:8080", DataDir: "/d", TLS: &config.TLSConfig{},
			AgentServerOutcomes: v,
		}
	}
	off, on := false, true
	result := DetectConfigChanges(mk(nil), mk(&off))
	require.True(t, result.Success)
	assert.Contains(t, result.ChangedFields, "agent_server_outcomes")
	assert.False(t, result.RequiresRestart)

	assert.NotContains(t, DetectConfigChanges(mk(nil), mk(&on)).ChangedFields, "agent_server_outcomes")
}
