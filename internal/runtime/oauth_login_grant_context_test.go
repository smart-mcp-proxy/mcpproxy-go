package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 139 PR-2: a long-lived resource listener of a browser login is
// re-validated through the grant and the client's CURRENT binding, so a
// reassignment applies to the next notification, and a revoked login or a
// forgotten client ends it.
func TestGrantAuthContext_FollowsTheLiveBinding(t *testing.T) {
	fx := newOAuthFx(t)
	fx.loginNew("cursor", "ro")
	grants := fx.grants()
	require.Len(t, grants, 1)
	id := grants[0].GrantID

	ac, ok := fx.svc.GrantAuthContext(id)
	require.True(t, ok)
	assert.Equal(t, "ro", ac.ProfilePin)
	assert.Equal(t, auth.CredentialKindOAuth, ac.CredentialKind)
	assert.Equal(t, id, ac.GrantID)
	assert.Equal(t, "cursor", ac.ClientID)

	_, err := fx.clients.SetBinding(fx.ctx(), fx.actor(), "cursor", "rw", nil)
	require.NoError(t, err)
	ac, ok = fx.svc.GrantAuthContext(id)
	require.True(t, ok)
	assert.Equal(t, "rw", ac.ProfilePin, "the live binding, not the one at sign-in")

	_, ok = fx.svc.GrantAuthContext("no-such-grant")
	assert.False(t, ok)

	_, err = fx.clients.Forget(fx.ctx(), fx.actor(), "cursor", false)
	require.NoError(t, err)
	_, ok = fx.svc.GrantAuthContext(id)
	assert.False(t, ok, "a forgotten client's login ends")
}
