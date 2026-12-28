//go:build !linux

package secret

import "context"

// keyringStatusProbe is only non-interactive on Linux. Other platforms keep
// the existing go-keyring availability probe.
var keyringStatusProbe = func(context.Context, *KeyringProvider) (bool, string, keyringProbeOutcome) {
	return false, "", keyringProbeFallback
}
