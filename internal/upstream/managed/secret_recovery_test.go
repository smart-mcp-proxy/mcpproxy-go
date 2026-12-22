//go:build linux

package managed

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

type probeKeyring struct {
	secret.Provider
	value string
	err   error
}

func (*probeKeyring) CanResolve(kind string) bool { return kind == secret.SecretTypeKeyring }
func (*probeKeyring) IsAvailable() bool           { return true }
func (p *probeKeyring) Resolve(context.Context, secret.Ref) (string, error) {
	return p.value, p.err
}

func TestSecretRecoveryProbeDiagnostics(t *testing.T) {
	r := secret.NewTestWildcardResolver()
	p := &probeKeyring{err: secret.ErrKeyringReadUnavailable}
	r.RegisterProvider(secret.SecretTypeKeyring, p)
	cfg := &config.ServerConfig{Name: "probe", Protocol: "http", URL: "http://127.0.0.1:1", Enabled: true,
		Headers: map[string]string{"X-Token": "${keyring:fixture}"}}
	c, err := NewClient(cfg.Name, cfg, zap.NewNop(), nil, &config.Config{}, nil, r)
	require.NoError(t, err)
	require.True(t, c.HasRecoverableSecrets())
	for _, tc := range []struct {
		value string
		cause error
		code  string
	}{
		{"", secret.ErrKeyringReadUnavailable, "keyring_unavailable"},
		{"", secret.ErrKeyringReadLocked, "keyring_locked"},
		{"", secret.ErrKeyringReadAmbiguous, "keyring_ambiguous"},
		{" \t ", nil, "keyring_missing"},
	} {
		p.value, p.err = tc.value, tc.cause
		if tc.cause != nil {
			p.err = fmt.Errorf("private provider detail: %w", tc.cause)
		}
		ready, err := c.ProbeUnresolvedSecrets(t.Context(), r.ForKeyringRecovery())
		require.False(t, ready)
		require.ErrorContains(t, err, tc.code)
		require.NotContains(t, err.Error(), "private provider detail")
		require.ErrorContains(t, c.GetConnectionInfo().LastError, tc.code)
	}
	p.value, p.err = "synthetic-token", nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.ProbeUnresolvedSecrets(ctx, r.ForKeyringRecovery())
	require.ErrorIs(t, err, context.Canceled)
	ready, err := c.ProbeUnresolvedSecrets(t.Context(), r.ForKeyringRecovery())
	require.NoError(t, err)
	require.True(t, ready)
	require.False(t, c.IsConnected(), "the probe must never connect the stale client")
}
