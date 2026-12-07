package config

import (
	"encoding/json"
	"strings"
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
// and the explicit-zero override.
func TestResolveIdleSleepTimeout(t *testing.T) {
	cases := []struct {
		name   string
		global *Duration
		server *Duration
		want   time.Duration
	}{
		{"both unset → built-in 15m", nil, nil, 15 * time.Minute},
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

// TestResolveMaxLifetime mirrors the timeout resolver for the independent
// age-based timer.
func TestResolveMaxLifetime(t *testing.T) {
	cases := []struct {
		name   string
		global *Duration
		server *Duration
		want   time.Duration
	}{
		{"both unset → off", nil, nil, 0},
		{"global set", idleSleepDur(time.Hour), nil, time.Hour},
		{"server overrides global", idleSleepDur(time.Hour), idleSleepDur(2 * time.Hour), 2 * time.Hour},
		{"explicit server zero overrides global", idleSleepDur(time.Hour), idleSleepDur(0), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{MaxLifetime: tc.global}
			if got := c.ResolveMaxLifetime(&ServerConfig{MaxLifetime: tc.server}); got != tc.want {
				t.Errorf("ResolveMaxLifetime = %v, want %v", got, tc.want)
			}
		})
	}
	c := &Config{MaxLifetime: idleSleepDur(time.Hour)}
	if got := c.ResolveMaxLifetime(nil); got != time.Hour {
		t.Errorf("nil server: got %v, want 1h", got)
	}
}

func TestResolveIdleSleepMode(t *testing.T) {
	cases := []struct {
		name        string
		global      string
		server      string
		serverTimer *Duration
		want        string
	}{
		{"unset → adaptive", "", "", nil, idleSleepModeAdaptive},
		{"global adaptive", idleSleepModeAdaptive, "", nil, idleSleepModeAdaptive},
		{"server overrides global", idleSleepModeAdaptive, idleSleepModeFixed, nil, idleSleepModeFixed},
		{"empty server inherits global", idleSleepModeAdaptive, "", nil, idleSleepModeAdaptive},
		{"explicit server timeout forces fixed", idleSleepModeAdaptive, idleSleepModeAdaptive, idleSleepDur(2 * time.Minute), idleSleepModeFixed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{IdleSleepMode: tc.global}
			sc := &ServerConfig{IdleSleepMode: tc.server, IdleSleepTimeout: tc.serverTimer}
			if got := c.ResolveIdleSleepMode(sc); got != tc.want {
				t.Errorf("ResolveIdleSleepMode = %q, want %q", got, tc.want)
			}
		})
	}
	c := &Config{IdleSleepMode: idleSleepModeAdaptive}
	if got := c.ResolveIdleSleepMode(nil); got != idleSleepModeAdaptive {
		t.Errorf("nil server: got %q, want adaptive", got)
	}
}

func TestResolveIdleSleepBounds(t *testing.T) {
	cases := []struct {
		name      string
		globalMin *Duration
		globalMax *Duration
		serverMin *Duration
		serverMax *Duration
		wantMin   time.Duration
		wantMax   time.Duration
	}{
		{"defaults", nil, nil, nil, nil, 15 * time.Minute, 2 * time.Hour},
		{"global overrides", idleSleepDur(5 * time.Minute), idleSleepDur(12 * time.Hour), nil, nil, 5 * time.Minute, 12 * time.Hour},
		{"server overrides global", idleSleepDur(5 * time.Minute), idleSleepDur(12 * time.Hour), idleSleepDur(2 * time.Minute), idleSleepDur(6 * time.Hour), 2 * time.Minute, 6 * time.Hour},
		{"explicit zero override", idleSleepDur(5 * time.Minute), nil, idleSleepDur(0), nil, 0, 2 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{IdleSleepMin: tc.globalMin, IdleSleepMax: tc.globalMax}
			sc := &ServerConfig{IdleSleepMin: tc.serverMin, IdleSleepMax: tc.serverMax}
			gotMin, gotMax := c.ResolveIdleSleepBounds(sc)
			if gotMin != tc.wantMin || gotMax != tc.wantMax {
				t.Errorf("bounds = (%v, %v), want (%v, %v)", gotMin, gotMax, tc.wantMin, tc.wantMax)
			}
		})
	}
	// A nil server config resolves via the global bounds.
	c := &Config{IdleSleepMin: idleSleepDur(3 * time.Minute), IdleSleepMax: idleSleepDur(8 * time.Hour)}
	gotMin, gotMax := c.ResolveIdleSleepBounds(nil)
	if gotMin != 3*time.Minute || gotMax != 8*time.Hour {
		t.Errorf("nil server bounds = (%v, %v)", gotMin, gotMax)
	}
}

// TestIdleSleepDefaults_AllKeysUnset pins the user's default-on contract on
// the real decode path: no keys written means adaptive, 15m, [15m,2h],
// reconnect_on_use true, while max_lifetime stays off.
func TestIdleSleepDefaults_AllKeysUnset(t *testing.T) {
	raw := `{"mcpServers":[{"name":"s","enabled":true,"url":"http://localhost"}]}`
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	srv := cfg.Servers[0]
	if got := cfg.ResolveIdleSleepTimeout(srv); got != 15*time.Minute {
		t.Errorf("timeout = %v, want 15m", got)
	}
	if got := cfg.ResolveIdleSleepMode(srv); got != idleSleepModeAdaptive {
		t.Errorf("mode = %q, want adaptive", got)
	}
	min, max := cfg.ResolveIdleSleepBounds(srv)
	if min != 15*time.Minute || max != 2*time.Hour {
		t.Errorf("bounds = (%v, %v), want (15m, 2h)", min, max)
	}
	if got := cfg.ResolveMaxLifetime(srv); got != 0 {
		t.Errorf("max_lifetime = %v, want 0 (off)", got)
	}
	if !srv.ReconnectOnUse {
		t.Error("reconnect_on_use must default to true so the sleep guard can fire")
	}
}

// TestIdleSleepDefaults_ExplicitBeatsDefaults proves the opt-out syntax: an
// explicit 0 disables that scope, and an explicit per-server timer forces
// fixed mode even against a global adaptive setting.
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

	var fixed Config
	if err := json.Unmarshal([]byte(`{"idle_sleep_mode":"adaptive","mcpServers":[{"name":"s","enabled":true,"idle_sleep_timeout":"2m"}]}`), &fixed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := fixed.ResolveIdleSleepMode(fixed.Servers[0]); got != idleSleepModeFixed {
		t.Errorf("mode = %q, want fixed (explicit server timeout)", got)
	}

	var optOut Config
	if err := json.Unmarshal([]byte(`{"mcpServers":[{"name":"s","enabled":true,"reconnect_on_use":false}]}`), &optOut); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if optOut.Servers[0].ReconnectOnUse {
		t.Error("explicit reconnect_on_use:false must beat the default true")
	}
}

// TestValidateIdleSleepFields covers {0} ∪ [1m, 24h] for every duration key at
// both levels, the mode enum and warm-window syntax, with JSON key names in
// every reported field.
func TestValidateIdleSleepFields(t *testing.T) {
	type durationSetter struct {
		key    string
		global func(*Config, *Duration)
		server func(*ServerConfig, *Duration)
	}
	setters := []durationSetter{
		{"idle_sleep_timeout", func(c *Config, d *Duration) { c.IdleSleepTimeout = d }, func(s *ServerConfig, d *Duration) { s.IdleSleepTimeout = d }},
		{"max_lifetime", func(c *Config, d *Duration) { c.MaxLifetime = d }, func(s *ServerConfig, d *Duration) { s.MaxLifetime = d }},
		{"idle_sleep_min", func(c *Config, d *Duration) { c.IdleSleepMin = d }, func(s *ServerConfig, d *Duration) { s.IdleSleepMin = d }},
		{"idle_sleep_max", func(c *Config, d *Duration) { c.IdleSleepMax = d }, func(s *ServerConfig, d *Duration) { s.IdleSleepMax = d }},
	}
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
	for _, setter := range setters {
		for _, v := range values {
			for _, level := range []string{"global", "server"} {
				name := setter.key + "/" + level + "/" + v.name
				t.Run(name, func(t *testing.T) {
					c := DefaultConfig()
					field := setter.key
					if level == "server" {
						c.Servers = []*ServerConfig{{Name: "s"}}
						setter.server(c.Servers[0], idleSleepDur(v.value))
						field = "mcpServers[0]." + setter.key
					} else {
						setter.global(c, idleSleepDur(v.value))
					}
					got := hasValidationField(c.ValidateDetailed(), field)
					if got != v.wantErr {
						t.Errorf("validation error for %s = %v, want %v", field, got, v.wantErr)
					}
				})
			}
		}
	}

	goodWindow := []IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "UTC"}}
	manyWindows := make([]IdleWarmWindow, 9)
	for i := range manyWindows {
		manyWindows[i] = IdleWarmWindow{Start: "09:00", End: "10:00", Timezone: "UTC"}
	}
	cases := []struct {
		name      string
		mode      string
		windows   []IdleWarmWindow
		wantField string
	}{
		{"mode empty inherits", "", goodWindow, ""},
		{"mode fixed", idleSleepModeFixed, goodWindow, ""},
		{"mode adaptive", idleSleepModeAdaptive, goodWindow, ""},
		{"mode bad", "sometimes", goodWindow, "idle_sleep_mode"},
		{"eight windows accepted", "", manyWindows[:8], ""},
		{"nine windows rejected", "", manyWindows, "idle_sleep_warm_windows"},
		{"bad start", "", []IdleWarmWindow{{Start: "24:00", End: "23:00", Timezone: "UTC"}}, "idle_sleep_warm_windows[0].start"},
		{"bad minute", "", []IdleWarmWindow{{Start: "09:60", End: "10:00", Timezone: "UTC"}}, "idle_sleep_warm_windows[0].start"},
		{"bad end", "", []IdleWarmWindow{{Start: "09:00", End: "9:00", Timezone: "UTC"}}, "idle_sleep_warm_windows[0].end"},
		{"end before start", "", []IdleWarmWindow{{Start: "10:00", End: "09:00", Timezone: "UTC"}}, "idle_sleep_warm_windows[0].end"},
		{"end equals start", "", []IdleWarmWindow{{Start: "10:00", End: "10:00", Timezone: "UTC"}}, "idle_sleep_warm_windows[0].end"},
		{"bad timezone", "", []IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "Mars/Olympus"}}, "idle_sleep_warm_windows[0].timezone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			c.IdleSleepMode = tc.mode
			c.IdleSleepWarmWindows = tc.windows
			got := hasValidationField(c.ValidateDetailed(), tc.wantField)
			if tc.wantField == "" && len(c.ValidateDetailed()) != 0 {
				t.Errorf("unexpected idle-sleep validation errors: %+v", c.ValidateDetailed())
			}
			if tc.wantField != "" && !got {
				t.Errorf("missing error field %q in %+v", tc.wantField, c.ValidateDetailed())
			}
		})
	}

	// Per-server mode and windows use the JSON key with the server prefix.
	c := DefaultConfig()
	c.Servers = []*ServerConfig{{Name: "s", IdleSleepMode: "sometimes", IdleSleepWarmWindows: goodWindow}}
	errs := c.ValidateDetailed()
	if !hasValidationField(errs, "mcpServers[0].idle_sleep_mode") {
		t.Errorf("missing per-server mode error: %+v", errs)
	}
	c.Servers[0].IdleSleepMode = ""
	c.Servers[0].IdleSleepWarmWindows = []IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "Mars/Olympus"}}
	errs = c.ValidateDetailed()
	if !hasValidationField(errs, "mcpServers[0].idle_sleep_warm_windows[0].timezone") {
		t.Errorf("missing per-server window error: %+v", errs)
	}
}

// TestValidateIdleSleepViaValidate proves the boot-compatible Validate() door
// rejects a bad mode and names the JSON key.
func TestValidateIdleSleepViaValidate(t *testing.T) {
	c := DefaultConfig()
	c.IdleSleepMode = "sometimes"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "idle_sleep_mode") {
		t.Errorf("Validate() error = %v, want idle_sleep_mode error", err)
	}
}

func TestCopyServerConfigIdleSleep(t *testing.T) {
	src := &ServerConfig{
		Name:                 "s",
		IdleSleepTimeout:     idleSleepDur(15 * time.Minute),
		MaxLifetime:          idleSleepDur(6 * time.Hour),
		IdleSleepMode:        idleSleepModeAdaptive,
		IdleSleepMin:         idleSleepDur(2 * time.Minute),
		IdleSleepMax:         idleSleepDur(12 * time.Hour),
		IdleSleepWarmWindows: []IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "UTC"}},
	}
	dst := CopyServerConfig(src)
	if dst == src || dst.IdleSleepMode != src.IdleSleepMode {
		t.Fatal("copy did not carry the mode")
	}
	pairs := []struct {
		name string
		a, b *Duration
	}{
		{"timeout", src.IdleSleepTimeout, dst.IdleSleepTimeout},
		{"lifetime", src.MaxLifetime, dst.MaxLifetime},
		{"min", src.IdleSleepMin, dst.IdleSleepMin},
		{"max", src.IdleSleepMax, dst.IdleSleepMax},
	}
	for _, p := range pairs {
		if p.a == p.b {
			t.Errorf("%s pointer is aliased", p.name)
		}
	}
	*dst.IdleSleepTimeout = Duration(time.Second)
	*dst.MaxLifetime = Duration(time.Second)
	*dst.IdleSleepMin = Duration(time.Second)
	*dst.IdleSleepMax = Duration(time.Second)
	dst.IdleSleepWarmWindows[0].Start = "08:00"
	if src.IdleSleepTimeout.Duration() != 15*time.Minute || src.MaxLifetime.Duration() != 6*time.Hour ||
		src.IdleSleepMin.Duration() != 2*time.Minute || src.IdleSleepMax.Duration() != 12*time.Hour ||
		src.IdleSleepWarmWindows[0].Start != "09:00" {
		t.Errorf("mutating the copy changed the source: %+v", src)
	}

	// Nil pointers and nil slices stay nil.
	empty := CopyServerConfig(&ServerConfig{})
	if empty.IdleSleepTimeout != nil || empty.MaxLifetime != nil || empty.IdleSleepMin != nil ||
		empty.IdleSleepMax != nil || empty.IdleSleepWarmWindows != nil {
		t.Errorf("empty copy must keep nil fields: %+v", empty)
	}
}

// TestConnectionEquivalent_IdleSleepFieldsAreExcluded proves that changing only
// sleep policy cannot trigger a reconnect.
func TestConnectionEquivalent_IdleSleepFieldsAreExcluded(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ServerConfig)
	}{
		{"timeout", func(s *ServerConfig) { s.IdleSleepTimeout = idleSleepDur(time.Minute) }},
		{"timeout removed", func(s *ServerConfig) { s.IdleSleepTimeout = idleSleepDur(0) }},
		{"max lifetime", func(s *ServerConfig) { s.MaxLifetime = idleSleepDur(time.Hour) }},
		{"mode", func(s *ServerConfig) { s.IdleSleepMode = idleSleepModeAdaptive }},
		{"min", func(s *ServerConfig) { s.IdleSleepMin = idleSleepDur(2 * time.Minute) }},
		{"max", func(s *ServerConfig) { s.IdleSleepMax = idleSleepDur(20 * time.Hour) }},
		{"warm windows", func(s *ServerConfig) {
			s.IdleSleepWarmWindows = []IdleWarmWindow{{Start: "09:00", End: "17:00", Timezone: "UTC"}}
		}},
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
