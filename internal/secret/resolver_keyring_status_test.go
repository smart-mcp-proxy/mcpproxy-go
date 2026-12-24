package secret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
)

// statusKeyringProvider is a test provider that records whether the status
// path uses the non-interactive reader / reasoned probes.
type statusKeyringProvider struct {
	available      bool
	availableCalls int
	resolveCalls   int
	resolveErr     error
	readCalls      int
	readHandled    bool
	readErr        error
	reasonCalls    int
	legacyCalls    int
	ctxAvailable   bool
	ctxReason      string
}

func (p *statusKeyringProvider) CanResolve(string) bool { return true }

func (p *statusKeyringProvider) Resolve(context.Context, Ref) (string, error) {
	p.resolveCalls++
	if p.resolveErr != nil {
		return "", p.resolveErr
	}
	return "synthetic", nil
}

func (p *statusKeyringProvider) Store(context.Context, Ref, string) error { return nil }
func (p *statusKeyringProvider) Delete(context.Context, Ref) error        { return nil }
func (p *statusKeyringProvider) List(context.Context) ([]Ref, error)      { return nil, nil }

func (p *statusKeyringProvider) IsAvailable() bool {
	p.availableCalls++
	return p.available
}

func (p *statusKeyringProvider) readUpstreamSecret(_ context.Context, _ Ref) (string, error, bool) {
	p.readCalls++
	return "", p.readErr, p.readHandled
}

func (p *statusKeyringProvider) IsAvailableWithReason() (bool, string) {
	p.legacyCalls++
	return p.available, "legacy"
}

func (p *statusKeyringProvider) IsAvailableWithReasonContext(_ context.Context) (bool, string) {
	p.reasonCalls++
	return p.ctxAvailable, p.ctxReason
}

func TestExtractConfigSecrets_KeyringUsesNonInteractiveReader(t *testing.T) {
	tests := []struct {
		name         string
		readHandled  bool
		readErr      error
		available    bool
		ctxAvailable bool
		resolveErr   error
		wantState    *bool
		wantResolve  int
	}{
		{name: "unlocked reader says set", readHandled: true, readErr: nil, ctxAvailable: true, wantState: boolPtr(true)},
		{name: "locked reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadLocked, ctxAvailable: true, wantState: nil},
		{name: "unavailable reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadUnavailable, ctxAvailable: true, wantState: nil},
		{name: "ambiguous reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadAmbiguous, ctxAvailable: true, wantState: nil},
		{name: "definitely missing is false", readHandled: true, readErr: ErrKeyringReadMissing, ctxAvailable: true, wantState: boolPtr(false)},
		{name: "reader declines and provider available resolves", readHandled: false, available: true, ctxAvailable: true, wantState: boolPtr(true), wantResolve: 1},
		{name: "reader declines and not found is false", readHandled: false, available: true, ctxAvailable: true, resolveErr: keyring.ErrNotFound, wantState: boolPtr(false), wantResolve: 1},
		{name: "reader declines and backend error is unknown", readHandled: false, available: true, ctxAvailable: true, resolveErr: errSomeBackend, wantState: nil, wantResolve: 1},
		{name: "status probe unavailable hides state without reader or resolve", readHandled: false, available: false, ctxAvailable: false, wantState: nil, wantResolve: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &statusKeyringProvider{
				available:    tt.available,
				readHandled:  tt.readHandled,
				readErr:      tt.readErr,
				resolveErr:   tt.resolveErr,
				ctxAvailable: tt.ctxAvailable,
				ctxReason:    "probe-reason",
			}
			r := NewResolver()
			r.RegisterProvider("keyring", provider)

			cfg := struct {
				Token string
			}{Token: "${keyring:fixture}"}

			status, err := r.ExtractConfigSecrets(t.Context(), &cfg)
			require.NoError(t, err)
			require.Len(t, status.Secrets, 1)
			require.Equal(t, 1, provider.reasonCalls, "availability is probed once for the snapshot")
			require.Equal(t, tt.ctxAvailable, status.KeyringAvailable)
			require.Equal(t, "probe-reason", status.KeyringReason)
			if tt.wantState == nil {
				require.Nil(t, status.Secrets[0].IsSet)
			} else {
				require.NotNil(t, status.Secrets[0].IsSet)
				require.Equal(t, *tt.wantState, *status.Secrets[0].IsSet)
			}
			require.Equal(t, tt.wantResolve, provider.resolveCalls)
			if !tt.ctxAvailable {
				require.Zero(t, provider.readCalls, "an unavailable write gate must not read individual entries")
				require.Zero(t, provider.availableCalls, "the status path must not run the interactive availability probe")
				return
			}
			if tt.readHandled {
				require.Equal(t, 1, provider.readCalls)
				require.Zero(t, provider.availableCalls, "status enumeration must not run the interactive availability probe")
			} else {
				// The reader is consulted but declines; the legacy path follows.
				require.Equal(t, 1, provider.readCalls)
				require.Equal(t, 1, provider.availableCalls)
			}
		})
	}
}

func TestKeyringAvailability_SplitStatusAndWriteChecks(t *testing.T) {
	provider := &statusKeyringProvider{ctxAvailable: false, ctxReason: "locked"}
	r := NewResolver()
	r.RegisterProvider("keyring", provider)

	// The REST status path uses the context-aware, prompt-free probe.
	ok, reason := r.KeyringAvailabilityContext(t.Context())
	require.False(t, ok)
	require.Equal(t, "locked", reason)
	require.Equal(t, 1, provider.reasonCalls)
	require.Zero(t, provider.legacyCalls)

	// The CLI write preflight keeps the legacy interactive check.
	ok, reason = r.KeyringAvailability()
	require.False(t, ok)
	require.Equal(t, "legacy", reason)
	require.Equal(t, 1, provider.legacyCalls)
	require.Equal(t, 1, provider.reasonCalls, "the legacy check must not call the context probe")
}

func TestKeyringAvailabilityContext_WithoutProvider(t *testing.T) {
	ok, reason := NewResolver().KeyringAvailabilityContext(t.Context())
	require.False(t, ok)
	require.NotEmpty(t, reason)
}
