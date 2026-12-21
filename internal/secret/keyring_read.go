package secret

import "errors"

var (
	ErrKeyringReadUnavailable = errors.New("keyring provider unavailable")
	ErrKeyringReadLocked      = errors.New("keyring locked; unlock the user keyring")
	ErrKeyringReadMissing     = errors.New("keyring entry missing or empty")
	ErrKeyringReadAmbiguous   = errors.New("keyring entry ambiguous")
)

// KeyringReadReason returns a bounded diagnostic code, never a secret value.
func KeyringReadReason(err error) string {
	switch {
	case errors.Is(err, ErrKeyringReadUnavailable):
		return "keyring_unavailable"
	case errors.Is(err, ErrKeyringReadLocked):
		return "keyring_locked"
	case errors.Is(err, ErrKeyringReadMissing):
		return "keyring_missing"
	case errors.Is(err, ErrKeyringReadAmbiguous):
		return "keyring_ambiguous"
	default:
		return ""
	}
}
