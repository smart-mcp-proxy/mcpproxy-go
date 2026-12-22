package managed

import (
	"context"
	"errors"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// HasRecoverableSecrets reports whether this instance needs the shared
// keyring probe budget. Ordinary connects never queue behind a locked bus.
func (mc *Client) HasRecoverableSecrets() bool {
	return mc != nil && mc.coreClient != nil && types.RecoverableSecretDependency(mc.coreClient.UnresolvedSecrets())
}

// TryBeginSecretRecovery reserves this instance before the manager waits
// for a shared keyring slot. On success, defer release through replacement.
func (mc *Client) TryBeginSecretRecovery() (release func(), ok bool) {
	if !mc.secretRecoveryMu.TryLock() {
		return nil, false
	}
	return mc.secretRecoveryMu.Unlock, true
}

// ProbeUnresolvedSecrets rechecks the dependency of an immutable failed
// instance. Only the generation-bound manager may replace it. A failed
// probe updates the diagnostic and retry time without another futile dial.
func (mc *Client) ProbeUnresolvedSecrets(parent context.Context, resolver *secret.Resolver) (bool, error) {
	if mc == nil || mc.coreClient == nil || resolver == nil ||
		mc.Unregistered() || mc.IsConnected() || mc.IsConnecting() ||
		mc.IsUserLoggedOut() {
		return false, nil
	}
	cfg, generation := mc.ConfigAt()
	if cfg == nil || !cfg.Enabled || cfg.Quarantined {
		return false, nil
	}
	var unresolved *core.UnresolvedSecretError
	if !errors.As(mc.coreClient.UnresolvedSecrets(), &unresolved) || !unresolved.RecoverableSecretDependency() {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// A lookup can block while an operator retires or restamps the client.
	// Recheck before each subsequent read and before publishing the result.
	stopped := func() bool {
		return mc.Unregistered() || mc.IsUserLoggedOut() || mc.Generation() != generation
	}
	failure := &core.UnresolvedSecretError{Server: unresolved.Server}
	for _, ref := range unresolved.Refs {
		if stopped() {
			return false, ErrConnectAborted
		}
		if ctx.Err() != nil {
			failure.Refs = append(failure.Refs, ref)
			continue
		}
		value, err := resolver.Resolve(ctx, secret.Ref{
			Type: ref.Type, Name: ref.Name, Original: ref.Reference,
		})
		if err != nil || value == "" {
			ref.Reason = secret.KeyringReadReason(err)
			failure.Refs = append(failure.Refs, ref)
		}
	}
	if parent.Err() != nil {
		return false, parent.Err()
	}
	if stopped() {
		return false, ErrConnectAborted
	}
	if len(failure.Refs) != 0 {
		mc.StateManager.SetError(failure)
		return false, failure
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return true, nil
}
