package secret

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
)

var errSomeBackend = errors.New("some backend error")

// withLegacyProbe pins the pre-existing go-keyring probe path so tests that
// mock keyringGetFn do not depend on a real session bus.
func withLegacyProbe(t *testing.T) {
	t.Helper()
	orig := keyringStatusProbe
	keyringStatusProbe = func(context.Context, *KeyringProvider) (bool, string, keyringProbeOutcome) {
		return false, "", keyringProbeFallback
	}
	t.Cleanup(func() { keyringStatusProbe = orig })
}

// TestKeyringProvider_IsAvailableWithReason_Available pins that a healthy
// probe reports available with no reason (FR-065, GET /secrets/config).
func TestKeyringProvider_IsAvailableWithReason_Available(t *testing.T) {
	clearHeadlessEnv(t)
	withLegacyProbe(t)
	withKeyringMocks(t,
		func(service, user string) (string, error) { return "", keyring.ErrNotFound },
		nil, nil,
	)
	p := NewKeyringProvider()
	// This test is about the probe outcome, not the macOS write opt-in
	// (covered separately below), so force writes enabled.
	p.SetWritesEnabled(true)
	ok, reason := p.IsAvailableWithReason()
	if !ok {
		t.Fatal("expected available")
	}
	if reason != "" {
		t.Errorf("expected empty reason when available, got %q", reason)
	}
}

// TestKeyringProvider_IsAvailableWithReason_MacWriteGateNotOptedIn pins that
// on macOS, without the MCPPROXY_KEYRING_WRITE opt-in (or a tray-launched
// core setting it), IsAvailableWithReason reports UNAVAILABLE even when the
// read-only probe would succeed. This is a write-availability signal: the
// REST handler maps WriteGate() to keyring_available, and the CLI's pre-check
// in applySecretFlags before --secret-env/--secret-header calls this method.
// It must agree with what Store() will actually do: Store() unconditionally refuses with
// ErrKeyringUnavailable on macOS when writesEnabled() is false, regardless
// of probe health. Before this fix, IsAvailableWithReason ran only the
// read-only probe and ignored the write gate entirely, so it reported
// "available" right before the next Store() call failed.
func TestKeyringProvider_IsAvailableWithReason_MacWriteGateNotOptedIn(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS-only write gate")
	}
	clearHeadlessEnv(t)
	t.Setenv("MCPPROXY_KEYRING_WRITE", "")
	withKeyringMocks(t,
		func(service, user string) (string, error) { return "", keyring.ErrNotFound },
		nil, nil,
	)
	p := NewKeyringProvider()
	p.SetWritesEnabled(false) // explicit: no opt-in, as a headless `mcpproxy serve` would see

	ok, reason := p.IsAvailableWithReason()
	if ok {
		t.Fatal("expected unavailable when macOS keyring writes are not opted in, even though the read probe would succeed")
	}
	if reason == "" {
		t.Error("expected a non-empty reason explaining the write opt-in is missing")
	}

	// The write-availability signal must match what Store() actually does.
	err := p.Store(context.TODO(), Ref{Type: SecretTypeKeyring, Name: "gate_check"}, "value")
	if !errors.Is(err, ErrKeyringUnavailable) {
		t.Fatalf("expected Store() to also refuse with ErrKeyringUnavailable, got %v", err)
	}
}

// TestKeyringProvider_IsAvailableWithReason_MacWriteGateOptedIn pins that
// opting in via SetWritesEnabled(true) (what MCPPROXY_KEYRING_WRITE=1 does
// via writesEnabled()) restores the plain probe-based result on macOS.
func TestKeyringProvider_IsAvailableWithReason_MacWriteGateOptedIn(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS-only write gate")
	}
	clearHeadlessEnv(t)
	withKeyringMocks(t,
		func(service, user string) (string, error) { return "", keyring.ErrNotFound },
		nil, nil,
	)
	p := NewKeyringProvider()
	p.SetWritesEnabled(true)

	ok, reason := p.IsAvailableWithReason()
	if !ok {
		t.Fatal("expected available once macOS keyring writes are opted in")
	}
	if reason != "" {
		t.Errorf("expected empty reason when available, got %q", reason)
	}
}

// TestKeyringProvider_IsAvailableWithReason_CI pins the headless CI reason so
// the disabled secret toggle can explain itself instead of going silently
// dark.
func TestKeyringProvider_IsAvailableWithReason_CI(t *testing.T) {
	t.Setenv("CI", "true")
	p := NewKeyringProvider()
	ok, reason := p.IsAvailableWithReason()
	if ok {
		t.Fatal("expected unavailable in CI")
	}
	if reason == "" {
		t.Error("expected a non-empty reason in CI")
	}
}

// TestKeyringProvider_IsAvailableWithReason_ProbeFails pins the generic probe
// failure reason.
func TestKeyringProvider_IsAvailableWithReason_ProbeFails(t *testing.T) {
	clearHeadlessEnv(t)
	withLegacyProbe(t)
	withKeyringMocks(t,
		func(service, user string) (string, error) { return "", errSomeBackend },
		nil, nil,
	)
	p := NewKeyringProvider()
	ok, reason := p.IsAvailableWithReason()
	if ok {
		t.Fatal("expected unavailable when the probe fails")
	}
	if reason == "" {
		t.Error("expected a non-empty reason when the probe fails")
	}
}

// TestKeyringProvider_WritePreflightKeepsLegacyProbe pins that the CLI write
// preflight (IsAvailableWithReason) still runs the prompt-capable go-keyring
// probe even though the REST status path uses the non-interactive probe.
func TestKeyringProvider_WritePreflightKeepsLegacyProbe(t *testing.T) {
	clearHeadlessEnv(t)
	withProbeOutcome(t, true, "", keyringProbeAvailable)
	withKeyringMocks(t,
		func(_, _ string) (string, error) { return "", errSomeBackend },
		nil, nil,
	)
	p := NewKeyringProvider()
	p.SetWritesEnabled(true)

	ok, reason := p.IsAvailableWithReason()
	require.False(t, ok, "legacy write preflight must keep the go-keyring probe result")
	require.NotEmpty(t, reason)

	okCtx, reasonCtx := p.IsAvailableWithReasonContext(t.Context())
	require.True(t, okCtx, "status probe outcome must remain available")
	require.Empty(t, reasonCtx)
}

// TestResolver_KeyringAvailability pins that the resolver forwards to the
// registered keyring provider's reasoned probe.
func TestResolver_KeyringAvailability(t *testing.T) {
	t.Setenv("CI", "true")
	r := NewTestWildcardResolver()
	ok, reason := r.KeyringAvailability()
	if ok {
		t.Fatal("expected unavailable in CI")
	}
	if reason == "" {
		t.Error("expected a non-empty reason")
	}
}

// withProbeOutcome replaces the platform status probe for unit tests.
func withProbeOutcome(t *testing.T, available bool, reason string, outcome keyringProbeOutcome) {
	t.Helper()
	orig := keyringStatusProbe
	keyringStatusProbe = func(context.Context, *KeyringProvider) (bool, string, keyringProbeOutcome) {
		return available, reason, outcome
	}
	t.Cleanup(func() { keyringStatusProbe = orig })
}

// TestKeyringProvider_ReasonedProbeRefreshesAvailabilityCache pins cache
// coherence: a successful non-interactive probe must clear a stale
// unavailable cache so writes recover after unlock, while a definitive
// locked/unavailable answer must not poison the cache itself (the write
// guard keeps its existing probe behaviour).
func TestKeyringProvider_ReasonedProbeRefreshesAvailabilityCache(t *testing.T) {
	clearHeadlessEnv(t)
	p := NewKeyringProvider()
	p.SetWritesEnabled(true)

	p.markUnavailable()
	withProbeOutcome(t, true, "", keyringProbeAvailable)
	ok, _ := p.IsAvailableWithReasonContext(t.Context())
	if !ok {
		t.Fatal("expected available from the probe")
	}
	if p.isKnownUnavailable() {
		t.Fatal("successful probe must clear a stale unavailable cache")
	}

	p.markAvailable()
	withProbeOutcome(t, false, "locked", keyringProbeLocked)
	ok, reason := p.IsAvailableWithReasonContext(t.Context())
	if ok {
		t.Fatal("expected unavailable for a locked collection")
	}
	if reason == "" {
		t.Fatal("expected a reason for a locked collection")
	}
	if p.isKnownUnavailable() {
		t.Fatal("locked probe must not mark the write cache unavailable")
	}
}

// TestKeyringProvider_WriteGateDesktopAllowsExplicitWrites ensures an idle or
// not-yet-activated desktop Secret Service is not treated as a deterministic
// Store refusal. The gate deliberately performs no Get probe.
func TestKeyringProvider_WriteGateDesktopAllowsExplicitWrites(t *testing.T) {
	clearHeadlessEnv(t)
	p := NewKeyringProvider()
	if runtime.GOOS == "darwin" {
		p.SetWritesEnabled(true)
	}

	ok, reason := p.WriteGate()
	require.True(t, ok, "desktop write gate should permit an explicit write attempt: %s", reason)
	require.Empty(t, reason)
}
