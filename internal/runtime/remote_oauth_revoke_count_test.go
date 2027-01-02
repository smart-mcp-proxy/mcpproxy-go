package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Revoke, forget and reset report the logins they ended: a login that had
// already expired is not one of them, as the client list does not count it
// either (#2166).
func TestRemoteOAuth_RevokedCountSkipsExpiredLogins(t *testing.T) {
	ctx := context.Background()
	for name, op := range map[string]func(h *remoteHarness) (int, error){
		"revoke": func(h *remoteHarness) (int, error) { return h.svc.RevokeClientLogins(ctx, h.admin(), "chatgpt") },
		"forget": func(h *remoteHarness) (int, error) { return h.svc.ForgetClient(ctx, h.admin(), "chatgpt") },
		"reset": func(h *remoteHarness) (int, error) {
			h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
			return h.svc.Reset(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRemoteHarness(t)
			_, err := h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "dot-readonly")
			require.NoError(t, err)
			h.signIn("chatgpt")
			h.advance(OAuthRefreshTokenTTL + time.Hour) // the first login expires unused
			h.signIn("chatgpt")

			list, err := h.svc.ListClients()
			require.NoError(t, err)
			require.Len(t, list, 1)
			require.Equal(t, 1, list[0].Logins)

			n, err := op(h)
			require.NoError(t, err)
			require.Equal(t, 1, n, "only the live login is reported as revoked")
		})
	}
}

// clockMovingStore lets time pass while the reset's delete runs.
type clockMovingStore struct {
	RemoteOAuthStore
	during func()
}

func (s clockMovingStore) ResetRemoteOAuthState() ([]storage.RemoteOAuthGrant, error) {
	revoked, err := s.RemoteOAuthStore.ResetRemoteOAuthState()
	s.during()
	return revoked, err
}

// Reset counts the logins that were live when it ran: a login that expires
// while the delete commits was still a login the reset ended (#2220).
func TestRemoteOAuth_ResetCountsAtTheTimeOfTheDelete(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	h.signIn("chatgpt")
	h.advance(OAuthRefreshTokenTTL - time.Minute) // about to expire
	h.svc.store = clockMovingStore{RemoteOAuthStore: h.svc.store, during: func() { h.advance(2 * time.Minute) }}
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })

	n, err := h.svc.Reset(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n, "the login was live when the reset deleted it")
}

// Revoke and forget still end an expired login, which only the count leaves
// out: revoke marks it revoked and writes its revoke row, forget deletes it.
func TestRemoteOAuth_ExpiredLoginsAreStillRevokedAndDeleted(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*remoteHarness, *[]*storage.ActivityRecord) {
		h := newRemoteHarness(t)
		var rows []*storage.ActivityRecord
		h.svc.activity = func(r *storage.ActivityRecord) error { rows = append(rows, r); return nil }
		_, err := h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "dot-readonly")
		require.NoError(t, err)
		h.signIn("chatgpt")
		h.advance(OAuthRefreshTokenTTL + time.Hour) // the only login expires unused
		rows = nil
		return h, &rows
	}

	t.Run("revoke", func(t *testing.T) {
		h, rows := setup(t)
		n, err := h.svc.RevokeClientLogins(ctx, h.admin(), "chatgpt")
		require.NoError(t, err)
		require.Zero(t, n)
		grants, err := h.store.ListRemoteOAuthGrants("chatgpt")
		require.NoError(t, err)
		require.Len(t, grants, 1)
		require.True(t, grants[0].Revoked, "the expired login is revoked")
		require.Len(t, *rows, 1, "and gets its revoke row")
	})
	t.Run("forget", func(t *testing.T) {
		h, _ := setup(t)
		n, err := h.svc.ForgetClient(ctx, h.admin(), "chatgpt")
		require.NoError(t, err)
		require.Zero(t, n)
		grants, err := h.store.ListRemoteOAuthGrants("chatgpt")
		require.NoError(t, err)
		require.Empty(t, grants, "the expired login is deleted with its client")
	})
}
