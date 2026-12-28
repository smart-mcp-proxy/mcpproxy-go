//go:build darwin

package secret

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
)

// On macOS, read-only status must keep working when the tray/CLI write opt-in
// is absent. The write gate may disable Add, but it must not turn a readable
// keychain reference into "unknown".
func TestDarwinStatusReadResolvesWithoutWriteOptIn(t *testing.T) {
	clearHeadlessEnv(t)
	t.Setenv("MCPPROXY_KEYRING_WRITE", "")
	withLegacyProbe(t)
	withKeyringMocks(t,
		func(_, user string) (string, error) {
			if user == keyringProbeKey {
				return "", keyring.ErrNotFound
			}
			if user == "read-only-ref" {
				return "secret-value", nil
			}
			return "", keyring.ErrNotFound
		},
		nil, nil,
	)

	p := NewKeyringProvider()
	p.SetWritesEnabled(false)

	readOK, readReason := p.IsAvailableWithReasonContext(t.Context())
	require.True(t, readOK, "read probe should succeed without write opt-in: %s", readReason)

	writeOK, writeReason := p.WriteGate()
	require.False(t, writeOK, "write gate must still refuse outside the opted-in tray")
	require.NotEmpty(t, writeReason)

	r := NewResolver()
	r.RegisterProvider("keyring", p)
	cfg := struct {
		Token   string
		Missing string
	}{
		Token:   "${keyring:read-only-ref}",
		Missing: "${keyring:missing-ref}",
	}

	status, err := r.ExtractConfigSecrets(t.Context(), &cfg)
	require.NoError(t, err)
	require.Len(t, status.Secrets, 2)
	require.Equal(t, KeyringSecretStateSet, status.Secrets[0].State)
	require.True(t, status.Secrets[0].IsSet, "wire boolean must remain true for a readable entry")
	require.Equal(t, KeyringSecretStateMissing, status.Secrets[1].State)
	require.False(t, status.Secrets[1].IsSet, "a not-found entry must remain a definite missing state")
	require.True(t, status.KeyringReadAvailable)
}
