package config

import "reflect"

// ConnectionEquivalent reports whether two snapshots of the same server carry
// identical CONNECTION settings — everything that decides how mcpproxy dials or
// spawns the upstream.
//
// It is the supervisor's "did the user change something?" predicate. That used
// to be a five-field comparison (URL, protocol, command, enabled, quarantined),
// which was harmless only because a server that should be connected but wasn't
// eventually got an ActionConnect anyway. Since GH #1145 a permanently failed
// server is parked and that fallback no longer fires, so a missed field is a
// user who fixes their `args` — or points `isolation.image` at an image that
// actually has the toolchain — and never sees the server come back.
//
// Deliberately EXCLUDED: Name (identity, keyed elsewhere), Created, and Updated.
// Updated is rewritten by unrelated config writes (quarantine bookkeeping, tool
// hashes), so including it would reconnect every server on the next tick.
// Also excluded are settings that do not affect the connection itself — trust
// mode, tool allow/deny lists, concurrency limits, output formatting — which are
// applied in place without a redial. This function is an ALLOWLIST: any field
// absent from the comparison below is excluded. The idle-sleep settings
// (idle_sleep_timeout, max_lifetime, idle_sleep_mode, idle_sleep_min,
// idle_sleep_max, idle_sleep_warm_windows) and wake_timeout are deliberately
// absent so changing only sleep policy cannot force a reconnect.
// Do not add them here without changing that contract.
func ConnectionEquivalent(a, b *ServerConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL &&
		a.Protocol == b.Protocol &&
		a.Command == b.Command &&
		a.WorkingDir == b.WorkingDir &&
		a.Enabled == b.Enabled &&
		a.Quarantined == b.Quarantined &&
		a.LauncherWaitTimeout == b.LauncherWaitTimeout &&
		equalStringSlice(a.Args, b.Args) &&
		equalStringMap(a.Env, b.Env) &&
		equalStringMap(a.Headers, b.Headers) &&
		equalDurationPtr(a.InitTimeout, b.InitTimeout) &&
		// Declared to the upstream at initialize.
		equalStringSlice(a.ClientFeatures, b.ClientFeatures) &&
		// The service wait is checked when the server connects.
		equalStringSlice(a.DependsOn, b.DependsOn) &&
		reflect.DeepEqual(a.OAuth, b.OAuth) &&
		reflect.DeepEqual(a.Isolation, b.Isolation)
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

func equalDurationPtr(a, b *Duration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
