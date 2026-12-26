package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// Issue #2445: a signed-in server whose URL holds a ${env:...} reference was
// reported as not authenticated, because the status lookup keyed the stored
// token on the configured URL instead of the resolved one.
func TestGetAllServers_ReportsAuthenticatedForAURLWithAReference(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	referenceURLServer(t, rt, "status-ref")
	client, ok := rt.upstreamManager.GetClient("status-ref")
	require.True(t, ok)
	markConnected(t, rt, client.GetConfig(), 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)

	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-ref" {
			found = s
		}
	}
	require.NotNil(t, found, "server missing from the list: %v", servers)
	assert.Equal(t, true, found["authenticated"], "signed-in server reported as not authenticated: %v", found)
}

func TestGetAllServers_ReportsAuthenticatedForALiteralURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	sc := &config.ServerConfig{
		Name:     "status-literal",
		URL:      "https://upstream.example.invalid/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	saveLiveToken(t, rt, oauth.GenerateServerKey(sc.Name, sc.URL), sc.Name, "access-A", "refresh-A")
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	markConnected(t, rt, sc, 3)

	servers, err := rt.GetAllServers()
	require.NoError(t, err)
	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-literal" {
			found = s
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, true, found["authenticated"])
}

// Issue #2461 (gap 1): disabling a signed-in server unregisters its upstream
// client, so GetAllServers must still find the stored OAuth token using the
// manager's remembered resolved key for that configured URL without
// re-resolving secret references.
func TestGetAllServers_ReportsAuthenticatedForDisabledServerWithReferenceURL(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	referenceURLServer(t, rt, "status-disabled-ref")
	client, ok := rt.upstreamManager.GetClient("status-disabled-ref")
	require.True(t, ok)

	disabledCfg := *client.GetConfig()
	disabledCfg.Enabled = false
	require.NoError(t, rt.storageManager.SaveUpstreamServer(&disabledCfg))
	rt.upstreamManager.RemoveServer("status-disabled-ref")
	_, stillRegistered := rt.upstreamManager.GetClient("status-disabled-ref")
	require.False(t, stillRegistered, "disabled server should have no live client")
	rt.Supervisor().StateView().UpdateServer(disabledCfg.Name, func(s *stateview.ServerStatus) {
		s.Name = disabledCfg.Name
		s.Config = &disabledCfg
		s.Enabled = false
		s.Connected = false
		s.State = "disabled"
	})

	servers, err := rt.GetAllServers()
	require.NoError(t, err)

	var found map[string]interface{}
	for _, s := range servers {
		if s["name"] == "status-disabled-ref" {
			found = s
		}
	}
	require.NotNil(t, found, "disabled server missing from the list: %v", servers)
	assert.Equal(t, true, found["authenticated"], "disabled signed-in server reported as not authenticated: %v", found)
}

// Issue #2461 (gap 2): when a server's URL is edited concurrently, a lookup
// for the old snapshot URL must not be paired with the new client's resolved
// OAuth key.
func TestOAuthServerKeyForURL_DoesNotPairOldURLWithNewClientKey(t *testing.T) {
	rt := newStaleTokenRuntime(t)
	resolvedOld, _ := referenceURLServer(t, rt, "status-url-edit")

	t.Setenv("TOKEN_KEY_TENANT_NEW", "team-b")
	updated := &config.ServerConfig{
		Name:     "status-url-edit",
		URL:      "https://upstream.example.invalid/${env:TOKEN_KEY_TENANT_NEW}/mcp",
		Protocol: "http",
		Enabled:  true,
	}
	resolvedNew := oauth.GenerateServerKey(updated.Name, "https://upstream.example.invalid/team-b/mcp")
	require.NoError(t, rt.upstreamManager.AddServerConfig(updated.Name, updated))

	// Asking for the new configured URL returns the new client's resolved key.
	assert.Equal(t, resolvedNew, rt.upstreamManager.OAuthServerKeyForURL(updated.Name, updated.URL))

	// Asking for an old snapshot URL must NOT return the new client's key.
	oldSnapshotURL := "https://upstream.example.invalid/${env:TOKEN_KEY_TENANT}/mcp"
	gotForOld := rt.upstreamManager.OAuthServerKeyForURL(updated.Name, oldSnapshotURL)
	assert.NotEqual(t, resolvedNew, gotForOld)
	assert.NotEqual(t, resolvedOld, gotForOld)
	assert.Equal(t, oauth.GenerateServerKey(updated.Name, oldSnapshotURL), gotForOld)
}
