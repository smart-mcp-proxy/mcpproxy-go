package config

import (
	"encoding/json"
	"testing"
	"time"
)

func idleSleepDur(d time.Duration) *Duration {
	v := Duration(d)
	return &v
}

func hasValidationField(errs []ValidationError, field string) bool {
	for _, e := range errs {
		if e.Field == field {
			return true
		}
	}
	return false
}

// TestResolveIdleSleepTimeout covers per-server → global → default precedence
// and the explicit-zero override. v1 has no built-in default: unset = no sleep.
func TestResolveIdleSleepTimeout(t *testing.T) {
	cases := []struct {
		name   string
		global *Duration
		server *Duration
		want   time.Duration
	}{
		{"both unset → no sleep", nil, nil, 0},
		{"global set", idleSleepDur(15 * time.Minute), nil, 15 * time.Minute},
		{"server overrides global", idleSleepDur(15 * time.Minute), idleSleepDur(2 * time.Minute), 2 * time.Minute},
		{"server set, global unset", nil, idleSleepDur(2 * time.Minute), 2 * time.Minute},
		{"explicit global zero", idleSleepDur(0), nil, 0},
		{"explicit server zero overrides global", idleSleepDur(15 * time.Minute), idleSleepDur(0), 0},
		{"server positive overrides global zero", idleSleepDur(0), idleSleepDur(2 * time.Minute), 2 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{IdleSleepTimeout: tc.global}
			if got := c.ResolveIdleSleepTimeout(&ServerConfig{IdleSleepTimeout: tc.server}); got != tc.want {
				t.Errorf("ResolveIdleSleepTimeout = %v, want %v", got, tc.want)
			}
		})
	}
	// A nil server config must resolve via the global value.
	c := &Config{IdleSleepTimeout: idleSleepDur(15 * time.Minute)}
	if got := c.ResolveIdleSleepTimeout(nil); got != 15*time.Minute {
		t.Errorf("nil server: got %v, want 15m", got)
	}
}

// TestIdleSleepDefaults_AllKeysUnset pins the v1 default on the real decode
// path: no keys written means no sleep and reconnect_on_use keeps its
// historical opt-in false.
func TestIdleSleepDefaults_AllKeysUnset(t *testing.T) {
	raw := `{"mcpServers":[{"name":"s","enabled":true,"url":"http://localhost"}]}`
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	srv := cfg.Servers[0]
	if got := cfg.ResolveIdleSleepTimeout(srv); got != 0 {
		t.Errorf("timeout = %v, want 0 (no sleep)", got)
	}
	if srv.ReconnectOnUse {
		t.Error("reconnect_on_use must keep its historical default false")
	}
}

// TestIdleSleepDefaults_ExplicitBeatsDefaults proves the opt-out syntax: an
// explicit 0 disables the scope even under a positive global value.
func TestIdleSleepDefaults_ExplicitBeatsDefaults(t *testing.T) {
	var off Config
	if err := json.Unmarshal([]byte(`{"idle_sleep_timeout":"0s","mcpServers":[{"name":"s","enabled":true}]}`), &off); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := off.ResolveIdleSleepTimeout(off.Servers[0]); got != 0 {
		t.Errorf("explicit global 0 = %v, want disabled", got)
	}

	var perServerOff Config
	if err := json.Unmarshal([]byte(`{"idle_sleep_timeout":"15m","mcpServers":[{"name":"s","enabled":true,"idle_sleep_timeout":"0s"}]}`), &perServerOff); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := perServerOff.ResolveIdleSleepTimeout(perServerOff.Servers[0]); got != 0 {
		t.Errorf("explicit server 0 = %v, want disabled", got)
	}
}

// TestValidateIdleSleepTimeout covers {0} ∪ [1m, 24h] at both levels with JSON
// key names in every reported field.
func TestValidateIdleSleepTimeout(t *testing.T) {
	values := []struct {
		name    string
		value   time.Duration
		wantErr bool
	}{
		{"zero accepted", 0, false},
		{"one minute accepted", time.Minute, false},
		{"24h accepted", 24 * time.Hour, false},
		{"30s rejected", 30 * time.Second, true},
		{"negative rejected", -1, true},
		{"over 24h rejected", 25 * time.Hour, true},
	}
	for _, v := range values {
		for _, level := range []string{"global", "server"} {
			t.Run(level+"/"+v.name, func(t *testing.T) {
				c := DefaultConfig()
				field := "idle_sleep_timeout"
				if level == "server" {
					c.Servers = []*ServerConfig{{Name: "s"}}
					c.Servers[0].IdleSleepTimeout = idleSleepDur(v.value)
					field = "mcpServers[0].idle_sleep_timeout"
				} else {
					c.IdleSleepTimeout = idleSleepDur(v.value)
				}
				got := hasValidationField(c.ValidateDetailed(), field)
				if got != v.wantErr {
					t.Errorf("validation error for %s = %v, want %v", field, got, v.wantErr)
				}
			})
		}
	}
}

func TestCopyServerConfigIdleSleep(t *testing.T) {
	src := &ServerConfig{Name: "s", IdleSleepTimeout: idleSleepDur(15 * time.Minute)}
	dst := CopyServerConfig(src)
	if dst == src || dst.IdleSleepTimeout == src.IdleSleepTimeout {
		t.Fatal("copy must not alias the timeout pointer")
	}
	*dst.IdleSleepTimeout = Duration(time.Second)
	if src.IdleSleepTimeout.Duration() != 15*time.Minute {
		t.Errorf("mutating the copy changed the source: %v", src.IdleSleepTimeout.Duration())
	}

	// A nil pointer stays nil.
	empty := CopyServerConfig(&ServerConfig{})
	if empty.IdleSleepTimeout != nil {
		t.Errorf("empty copy must keep nil field: %+v", empty)
	}
}

// TestConnectionEquivalent_IdleSleepTimeoutExcluded proves that changing only
// sleep policy cannot trigger a reconnect.
func TestConnectionEquivalent_IdleSleepTimeoutExcluded(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ServerConfig)
	}{
		{"timeout", func(s *ServerConfig) { s.IdleSleepTimeout = idleSleepDur(time.Minute) }},
		{"timeout removed", func(s *ServerConfig) { s.IdleSleepTimeout = idleSleepDur(0) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := baseServer(), baseServer()
			if !ConnectionEquivalent(a, b) {
				t.Fatal("identical servers must be connection-equivalent")
			}
			tc.mutate(b)
			if !ConnectionEquivalent(a, b) {
				t.Errorf("sleep-only change (%s) must not force a reconnect", tc.name)
			}
		})
	}
}
