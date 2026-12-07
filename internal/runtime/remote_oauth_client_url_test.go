package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// The address a user pastes into ChatGPT, Codex or claude.ai is built in one
// place, the client view: public origin + /mcp/oauth/<client-id>, and only
// while remote mode is on with a usable public origin.
func TestRemoteOAuth_ClientViewMCPURL(t *testing.T) {
	h := newRemoteHarness(t)
	ctx := context.Background()
	created, err := h.svc.CreateClient(ctx, h.admin(), "chatgpt", "", "dot-readonly")
	require.NoError(t, err)
	require.Equal(t, remoteOriginT+"/mcp/oauth/chatgpt", created.MCPURL)

	list, err := h.svc.ListClients()
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, remoteOriginT+"/mcp/oauth/chatgpt", list[0].MCPURL)

	// A blocked profile does not change the address: the state says why.
	h.setConfig(func(c *config.Config) { c.Profiles[0].AllowRemote = nil })
	v, err := h.svc.ClientView("chatgpt")
	require.NoError(t, err)
	require.False(t, v.Usable)
	require.Equal(t, remoteOriginT+"/mcp/oauth/chatgpt", v.MCPURL)

	// Remote mode off, or browser login off: no address, never a broken one.
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = false })
	v, err = h.svc.ClientView("chatgpt")
	require.NoError(t, err)
	require.Empty(t, v.MCPURL)
	h.setConfig(func(c *config.Config) { c.RemoteOAuth.Enabled = true; c.MCPOAuthEnabled = false })
	v, err = h.svc.ClientView("chatgpt")
	require.NoError(t, err)
	require.Empty(t, v.MCPURL)
	h.setConfig(func(c *config.Config) { c.MCPOAuthEnabled = true; c.RemoteOAuth.PublicOrigin = "" })
	v, err = h.svc.ClientView("chatgpt")
	require.NoError(t, err)
	require.Empty(t, v.MCPURL)
}
