//go:build !linux

package secret

import "context"

func readUpstreamKeyring(context.Context, *KeyringProvider, Ref) (string, error, bool) {
	return "", nil, false
}
