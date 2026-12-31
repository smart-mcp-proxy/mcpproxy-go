package oauth

import (
	"context"
	"errors"
)

// ErrSignedOutDuringLogin is the cancellation cause of a sign-in whose server
// was signed out while it was in progress (issue #2488). Nothing that sign-in
// obtains afterwards may be stored.
var ErrSignedOutDuringLogin = errors.New("the server was signed out while this sign-in was in progress; start the sign-in again")

// CheckNotSignedOut returns ErrSignedOutDuringLogin when a logout ended the
// sign-in ctx belongs to (see SignedOutDuringLogin).
func CheckNotSignedOut(ctx context.Context) error {
	if SignedOutDuringLogin(ctx) {
		return ErrSignedOutDuringLogin
	}
	return nil
}

// SignedOutDuringLogin reports whether ctx belongs to a sign-in that a logout
// ended. The logout cancels first and clears the stored state second, so a
// write that checks this inside its storage transaction either commits before
// the clear, which then deletes it, or is refused.
func SignedOutDuringLogin(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), ErrSignedOutDuringLogin)
}
