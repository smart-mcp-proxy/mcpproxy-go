package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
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
			return h.svc.Reset()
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
