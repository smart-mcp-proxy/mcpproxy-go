package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestResolveWakeTimeout pins the wake budget's per-server → global → 60s
// precedence and the InitTimeout-style asymmetry: a resolved value <= 0 maps
// back to the default, so a typo can never remove the wait entirely.
func TestResolveWakeTimeout(t *testing.T) {
	cases := []struct {
		name   string
		global *Duration
		server *Duration
		want   time.Duration
	}{
		{"both unset → 60s", nil, nil, 60 * time.Second},
		{"global set", durPtr(90 * time.Second), nil, 90 * time.Second},
		{"server overrides global", durPtr(90 * time.Second), durPtr(2 * time.Second), 2 * time.Second},
		{"server set, global unset", nil, durPtr(3 * time.Second), 3 * time.Second},
		{"global zero → default", durPtr(0), nil, 60 * time.Second},
		{"server zero → default", durPtr(90 * time.Second), durPtr(0), 60 * time.Second},
		{"negative → default", nil, durPtr(-5 * time.Second), 60 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{WakeTimeout: tc.global}
			if got := c.ResolveWakeTimeout(&ServerConfig{WakeTimeout: tc.server}); got != tc.want {
				t.Errorf("ResolveWakeTimeout = %v, want %v", got, tc.want)
			}
		})
	}
	c := &Config{WakeTimeout: durPtr(5 * time.Second)}
	if got := c.ResolveWakeTimeout(nil); got != 5*time.Second {
		t.Errorf("nil server: got %v, want 5s", got)
	}
}

// TestValidateWakeTimeoutBounds covers 0s (use default), [1s, 5m] and the
// independent rejection window at both config levels. Sleep bounds are
// deliberately [1m, 24h], so 5m is valid here and 30s invalid there.
func TestValidateWakeTimeoutBounds(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*Config)
		field     string
		wantError bool
	}{
		{"unset accepted", func(c *Config) {}, "", false},
		{"0s accepted as default", func(c *Config) { c.WakeTimeout = durPtr(0) }, "", false},
		{"1s accepted", func(c *Config) { c.WakeTimeout = durPtr(time.Second) }, "", false},
		{"5m accepted", func(c *Config) { c.WakeTimeout = durPtr(5 * time.Minute) }, "", false},
		{"500ms rejected", func(c *Config) { c.WakeTimeout = durPtr(500 * time.Millisecond) }, "wake_timeout", true},
		{"over 5m rejected", func(c *Config) { c.WakeTimeout = durPtr(6 * time.Minute) }, "wake_timeout", true},
		{"negative rejected", func(c *Config) { c.WakeTimeout = durPtr(-time.Second) }, "wake_timeout", true},
		{"per-server rejected", func(c *Config) {
			c.Servers = []*ServerConfig{{Name: "s", WakeTimeout: durPtr(10 * time.Minute)}}
		}, "mcpServers[0].wake_timeout", true},
		{"per-server accepted", func(c *Config) {
			c.Servers = []*ServerConfig{{Name: "s", WakeTimeout: durPtr(30 * time.Second)}}
		}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mutate(c)
			errs := c.ValidateDetailed()
			got := hasValidationField(errs, tc.field)
			if got != tc.wantError {
				t.Errorf("wake_timeout error = %v, want %v (errors: %+v, field %q)", got, tc.wantError, errs, tc.field)
			}
			if tc.wantError {
				for _, e := range errs {
					if e.Field == tc.field && !strings.Contains(e.Message, "use default") {
						t.Errorf("error must explain 0s: %+v", e)
					}
				}
			}
		})
	}
}

// TestWakeTimeoutJSONRoundTrip proves the snake_case key survives the config
// document path used by the Settings UI and the per-server editor.
func TestWakeTimeoutJSONRoundTrip(t *testing.T) {
	raw := `{"wake_timeout":"90s","mcpServers":[{"name":"s","wake_timeout":"2s"}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := c.ResolveWakeTimeout(c.Servers[0]); got != 2*time.Second {
		t.Errorf("per-server wake_timeout = %v, want 2s", got)
	}
	if got := c.ResolveWakeTimeout(nil); got != 90*time.Second {
		t.Errorf("global wake_timeout = %v, want 90s", got)
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// Duration marshals canonically ("90s" → "1m30s").
	if !strings.Contains(string(encoded), `"wake_timeout":"1m30s"`) ||
		!strings.Contains(string(encoded), `"wake_timeout":"2s"`) {
		t.Errorf("wake_timeout lost on encode: %s", encoded)
	}
}

// TestCopyAndMergeWakeTimeout guards against a config patch silently dropping
// the override (a snapshot must not share the pointer either).
func TestCopyAndMergeWakeTimeout(t *testing.T) {
	base := &ServerConfig{Name: "s", WakeTimeout: durPtr(2 * time.Second)}
	copied := CopyServerConfig(base)
	if copied.WakeTimeout == base.WakeTimeout {
		t.Fatal("CopyServerConfig aliased the wake_timeout pointer")
	}
	merged, diff, err := MergeServerConfig(base, &ServerConfig{WakeTimeout: durPtr(3 * time.Second)}, DefaultMergeOptions())
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged.WakeTimeout == nil || merged.WakeTimeout.Duration() != 3*time.Second {
		t.Errorf("merged wake_timeout = %v, want 3s", merged.WakeTimeout)
	}
	if diff == nil || diff.Modified["wake_timeout"].Path != "wake_timeout" {
		t.Errorf("merge diff must name wake_timeout: %+v", diff)
	}
	unchanged, _, err := MergeServerConfig(base, &ServerConfig{Enabled: true}, DefaultMergeOptions())
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if unchanged.WakeTimeout == nil || unchanged.WakeTimeout.Duration() != 2*time.Second {
		t.Errorf("unrelated patch wiped wake_timeout: %v", unchanged.WakeTimeout)
	}
}
