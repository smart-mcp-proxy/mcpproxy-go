package secret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// statusKeyringProvider is a test provider that records whether the status
// path uses the non-interactive reader / reasoned context probe.
type statusKeyringProvider struct {
	available      bool
	availableCalls int
	resolveCalls   int
	readCalls      int
	readHandled    bool
	readErr        error
	reasonCalls    int
	ctxAvailable   bool
	ctxReason      string
}

func (p *statusKeyringProvider) CanResolve(string) bool { return true }

func (p *statusKeyringProvider) Resolve(context.Context, Ref) (string, error) {
	p.resolveCalls++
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

func (p *statusKeyringProvider) IsAvailableWithReasonContext(_ context.Context) (bool, string) {
	p.reasonCalls++
	return p.ctxAvailable, p.ctxReason
}

func TestExtractConfigSecrets_KeyringUsesNonInteractiveReader(t *testing.T) {
	tests := []struct {
		name        string
		readHandled bool
		readErr     error
		available   bool
		wantSet     bool
		wantResolve int
	}{
		{name: "unlocked reader says set", readHandled: true, readErr: nil, wantSet: true},
		{name: "locked reader says unset without availability probe", readHandled: true, readErr: ErrKeyringReadLocked, wantSet: false},
		{name: "reader unavailable says unset", readHandled: true, readErr: ErrKeyringReadUnavailable, wantSet: false},
		{name: "reader declines and provider available resolves", readHandled: false, available: true, wantSet: true, wantResolve: 1},
		{name: "reader declines and provider unavailable skips resolve", readHandled: false, available: false, wantSet: false, wantResolve: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &statusKeyringProvider{
				available:    tt.available,
				readHandled:  tt.readHandled,
				readErr:      tt.readErr,
				ctxAvailable: true,
			}
			r := NewResolver()
			r.RegisterProvider("keyring", provider)

			cfg := struct {
				Token string
			}{Token: "${keyring:fixture}"}

			status, err := r.ExtractConfigSecrets(t.Context(), &cfg)
			require.NoError(t, err)
			require.Len(t, status.Secrets, 1)
			require.Equal(t, tt.wantSet, status.Secrets[0].IsSet)
			require.Equal(t, tt.wantResolve, provider.resolveCalls)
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

func TestKeyringAvailabilityContext_PrefersContextProbe(t *testing.T) {
	provider := &statusKeyringProvider{ctxAvailable: false, ctxReason: "locked"}
	r := NewResolver()
	r.RegisterProvider("keyring", provider)

	ok, reason := r.KeyringAvailabilityContext(t.Context())
	require.False(t, ok)
	require.Equal(t, "locked", reason)
	require.Equal(t, 1, provider.reasonCalls)

	// The no-context wrapper must preserve the same answer for CLI callers.
	ok, reason = r.KeyringAvailability()
	require.False(t, ok)
	require.Equal(t, "locked", reason)
	require.Equal(t, 2, provider.reasonCalls)
}

func TestKeyringAvailabilityContext_WithoutProvider(t *testing.T) {
	ok, reason := NewResolver().KeyringAvailabilityContext(t.Context())
	require.False(t, ok)
	require.NotEmpty(t, reason)
}
