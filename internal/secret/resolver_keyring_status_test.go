package secret

import (
	"context"
	"encoding/json"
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
	writeGate      bool
	writeReason    string
	writeGateCalls int
	writeCtxCalls  int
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

func (p *statusKeyringProvider) WriteGate() (bool, string) {
	p.writeGateCalls++
	return p.writeGate, p.writeReason
}

func (p *statusKeyringProvider) WriteGateContext(context.Context) (bool, string) {
	p.writeCtxCalls++
	return p.writeGate, p.writeReason
}

func TestExtractConfigSecrets_KeyringUsesNonInteractiveReader(t *testing.T) {
	tests := []struct {
		name         string
		readHandled  bool
		readErr      error
		available    bool
		ctxAvailable bool
		resolveErr   error
		wantState    string
		wantResolve  int
	}{
		{name: "unlocked reader says set", readHandled: true, readErr: nil, ctxAvailable: true, wantState: KeyringSecretStateSet},
		{name: "locked reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadLocked, ctxAvailable: true, wantState: KeyringSecretStateUnknown},
		{name: "unavailable reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadUnavailable, ctxAvailable: true, wantState: KeyringSecretStateUnknown},
		{name: "ambiguous reader is unknown, not missing", readHandled: true, readErr: ErrKeyringReadAmbiguous, ctxAvailable: true, wantState: KeyringSecretStateUnknown},
		{name: "definitely missing is missing", readHandled: true, readErr: ErrKeyringReadMissing, ctxAvailable: true, wantState: KeyringSecretStateMissing},
		{name: "reader declines and provider available resolves", readHandled: false, available: true, ctxAvailable: true, wantState: KeyringSecretStateSet, wantResolve: 1},
		{name: "reader declines and not found is missing", readHandled: false, available: true, ctxAvailable: true, resolveErr: keyring.ErrNotFound, wantState: KeyringSecretStateMissing, wantResolve: 1},
		{name: "reader declines and backend error is unknown", readHandled: false, available: true, ctxAvailable: true, resolveErr: errSomeBackend, wantState: KeyringSecretStateUnknown, wantResolve: 1},
		{name: "status probe unavailable hides state without reader or resolve", readHandled: false, available: false, ctxAvailable: false, wantState: KeyringSecretStateUnknown, wantResolve: 0},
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
				writeGate:    true,
			}
			r := NewResolver()
			r.RegisterProvider("keyring", provider)

			cfg := struct {
				Token string
			}{Token: "${keyring:fixture}"}

			status, err := r.ExtractConfigSecrets(t.Context(), &cfg)
			require.NoError(t, err)
			require.Len(t, status.Secrets, 1)
			require.Equal(t, 1, provider.reasonCalls, "read availability is probed once for the snapshot")
			require.Equal(t, tt.ctxAvailable, status.KeyringReadAvailable)
			require.Equal(t, "probe-reason", status.KeyringReadReason)
			require.Empty(t, status.KeyringAvailable, "Extract leaves the write gate to the HTTP layer")
			secretStatus := status.Secrets[0]
			require.Equal(t, tt.wantState, secretStatus.State)
			require.Equal(t, tt.wantState == KeyringSecretStateSet, secretStatus.IsSet)
			require.Equal(t, tt.wantResolve, provider.resolveCalls)
			if !tt.ctxAvailable {
				require.Zero(t, provider.readCalls, "an unavailable read probe must not read individual entries")
				require.Zero(t, provider.availableCalls, "the status path must not run the interactive availability probe")
				return
			}
			if tt.readHandled {
				require.Equal(t, 1, provider.readCalls)
				require.Zero(t, provider.availableCalls, "status enumeration must not run the interactive availability probe")
			} else {
				// The reader is consulted but declines; the legacy read path follows.
				require.Equal(t, 1, provider.readCalls)
				require.Equal(t, 1, provider.availableCalls)
			}
		})
	}
}

func TestKeyringAvailability_SplitReadStatusAndWriteChecks(t *testing.T) {
	provider := &statusKeyringProvider{ctxAvailable: false, ctxReason: "locked", writeGate: false, writeReason: "headless"}
	r := NewResolver()
	r.RegisterProvider("keyring", provider)

	// The REST status path uses the context-aware, prompt-free READ probe.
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

	// The UI Add gate is deterministic and separate from both probes.
	ok, reason = r.KeyringWriteGate()
	require.False(t, ok)
	require.Equal(t, "headless", reason)
	require.Equal(t, 1, provider.writeGateCalls)
}

func TestKeyringAvailabilityContext_WithoutProvider(t *testing.T) {
	ok, reason := NewResolver().KeyringAvailabilityContext(t.Context())
	require.False(t, ok)
	require.NotEmpty(t, reason)
}

func TestKeyringWriteGateContext_ForwardsToProvider(t *testing.T) {
	provider := &statusKeyringProvider{writeGate: false, writeReason: "no service"}
	r := NewResolver()
	r.RegisterProvider("keyring", provider)

	ok, reason := r.KeyringWriteGateContext(t.Context())
	require.False(t, ok)
	require.Equal(t, "no service", reason)
	require.Equal(t, 1, provider.writeCtxCalls)
	require.Zero(t, provider.writeGateCalls)
}

func TestKeyringWriteGate_WithoutProvider(t *testing.T) {
	ok, reason := NewResolver().KeyringWriteGate()
	require.False(t, ok)
	require.NotEmpty(t, reason)
}

func TestKeyringSecretStatus_WireCompatibility(t *testing.T) {
	tests := []struct {
		state string
		isSet bool
	}{
		{KeyringSecretStateSet, true},
		{KeyringSecretStateMissing, false},
		{KeyringSecretStateUnknown, false},
	}

	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			status := KeyringSecretStatus{
				Ref:   Ref{Type: SecretTypeKeyring, Name: "fixture", Original: "${keyring:fixture}"},
				IsSet: tt.isSet,
				State: tt.state,
			}
			data, err := json.Marshal(status)
			require.NoError(t, err)

			var decoded struct {
				IsSet bool   `json:"is_set"`
				State string `json:"state"`
			}
			require.NoError(t, json.Unmarshal(data, &decoded))
			require.Equal(t, tt.isSet, decoded.IsSet, "old boolean clients must decode every state")
			require.Equal(t, tt.state, decoded.State)
		})
	}
}
