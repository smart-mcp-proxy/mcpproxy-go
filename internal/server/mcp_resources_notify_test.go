package server

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// resListener is one client session on srv: its requests carry the session,
// so a resources/list registers it as a listener.
type resListener struct {
	sess *notifyingSession
	ctx  context.Context
}

func newResListener(t *testing.T, srv *mcpserver.MCPServer, base context.Context, id string) *resListener {
	t.Helper()
	sess := newNotifyingSession(id)
	require.NoError(t, srv.RegisterSession(base, sess))
	t.Cleanup(func() { srv.UnregisterSession(context.Background(), id) })
	return &resListener{sess: sess, ctx: srv.WithContext(base, sess)}
}

// resourcesListChanged counts the notifications/resources/list_changed queued
// on the session and empties its channel.
func (l *resListener) resourcesListChanged() int {
	n := 0
	for {
		select {
		case notif := <-l.sess.ch:
			if notif.Method == mcp.MethodNotificationResourcesListChanged {
				n++
			}
		default:
			return n
		}
	}
}

func addFixtureResource(env *resourceTestEnv, server, uri string) {
	env.upstreams[server].srv.AddResource(mcp.NewResource(uri, uri), func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "added"}}, nil
	})
}

// Spec 139 FR-026: the capability says listChanged (mcpproxy sends it
// itself), and still no subscribe until PR-3.
func TestResources_AdvertisesListChanged(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	for _, srv := range env.proxy.routingModeServers() {
		init := resInitialize(t, srv, adminCtx())
		res := init["result"].(map[string]any)["capabilities"].(map[string]any)["resources"].(map[string]any)
		assert.Equal(t, true, res["listChanged"])
		assert.NotContains(t, res, "subscribe")
	}
}

// Spec 139 FR-025: one list_changed per rebuild, only to listeners whose
// authorized view changed; a session that never listed resources, and a
// rebuild that changes nothing, send nothing. The SDK's own broadcast never
// fires.
func TestResources_ListChangedOnlyToChangedViews(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.server
	admin := newResListener(t, srv, adminCtx(), "admin-1")
	scoped := newResListener(t, srv, resTokenCtx(t, env, "alpha"), "scoped-1")
	idle := newResListener(t, srv, adminCtx(), "idle-1")
	for _, l := range []*resListener{admin, scoped, idle} {
		resInitialize(t, srv, l.ctx)
	}
	listedURIs(t, resRPC(t, srv, admin.ctx, "resources/list", `{}`))
	listedURIs(t, resRPC(t, srv, scoped.ctx, "resources/list", `{}`))

	env.proxy.RefreshResources()
	assert.Zero(t, admin.resourcesListChanged(), "nothing changed")
	assert.Zero(t, scoped.resourcesListChanged())

	addFixtureResource(env, "beta", "file:///new-beta.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, admin.resourcesListChanged(), "the administrator's view gained beta's resource")
	assert.Zero(t, scoped.resourcesListChanged(), "beta is outside the token's reach")
	assert.Zero(t, idle.resourcesListChanged(), "a session that never listed resources is not told")

	addFixtureResource(env, "alpha", "file:///new-alpha.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, admin.resourcesListChanged())
	assert.Equal(t, 1, scoped.resourcesListChanged())
	assert.Zero(t, idle.resourcesListChanged())

	// The next list returns the view the notification announced.
	assert.Contains(t, listedURIs(t, resRPC(t, srv, scoped.ctx, "resources/list", `{}`)),
		"mcpproxy://upstream/alpha/file:///new-alpha.md")
}

// A template change is a view change too.
func TestResources_ListChangedOnTemplateChange(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "tmpl-1")
	resInitialize(t, srv, l.ctx)
	listedTemplates(t, resRPC(t, srv, l.ctx, "resources/templates/list", `{}`))
	env.upstreams["alpha"].srv.AddResourceTemplate(mcp.NewResourceTemplate("notes://{id}", "notes"),
		func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) { return nil, nil })
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
}

// Switching the feature off at runtime empties every view: listeners are told.
func TestResources_ListChangedOnHotOff(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "off-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	env.proxy.config.AggregateUpstreamResources = false
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
}

// A listener whose credential is gone is dropped and told nothing more.
func TestResources_ListenerCredentialRevalidated(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, resTokenCtx(t, env, "alpha"), "revoked-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	require.Equal(t, 1, env.proxy.resourceListenerCount())

	require.NoError(t, env.proxy.storage.RevokeAgentToken("res-token"))
	addFixtureResource(env, "alpha", "file:///after-revoke.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged(), "a revoked credential is not notified")
	assert.Zero(t, env.proxy.resourceListenerCount(), "and its listener is dropped")
}

// A listener ends with its session.
func TestResources_ListenerEndsWithSession(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "gone-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	require.Equal(t, 1, env.proxy.resourceListenerCount())
	srv.UnregisterSession(context.Background(), "gone-1")
	assert.Zero(t, env.proxy.resourceListenerCount())
}

// The same session id under another credential is another listener: each is
// told about its own view only.
func TestResources_ListenerIdentityIncludesPrincipal(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.server
	sess := newNotifyingSession("shared-1")
	require.NoError(t, srv.RegisterSession(adminCtx(), sess))
	t.Cleanup(func() { srv.UnregisterSession(context.Background(), "shared-1") })
	adminView := srv.WithContext(adminCtx(), sess)
	tokenView := srv.WithContext(resTokenCtx(t, env, "alpha"), sess)
	listedURIs(t, resRPC(t, srv, adminView, "resources/list", `{}`))
	listedURIs(t, resRPC(t, srv, tokenView, "resources/list", `{}`))
	assert.Equal(t, 2, env.proxy.resourceListenerCount())

	addFixtureResource(env, "beta", "file:///beta-2.md")
	env.proxy.RefreshResources()
	n := 0
	for {
		select {
		case notif := <-sess.ch:
			if notif.Method == mcp.MethodNotificationResourcesListChanged {
				n++
			}
			continue
		case <-time.After(50 * time.Millisecond):
		}
		break
	}
	assert.Equal(t, 1, n, "only the administrator listener's view changed")
}

// resTokenCtx stores a real agent token scoped to servers and returns the
// context its validated request would carry.
func resTokenCtx(t *testing.T, env *resourceTestEnv, servers ...string) context.Context {
	t.Helper()
	key := []byte("0123456789abcdef0123456789abcdef")
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	tok := auth.AgentToken{Name: "res-token", AllowedServers: servers, Permissions: []string{auth.PermRead},
		ExpiresAt: time.Now().Add(time.Hour), CreatedAt: time.Now()}
	if existing, _ := env.proxy.storage.GetAgentTokenByName("res-token"); existing == nil {
		require.NoError(t, env.proxy.storage.CreateAgentToken(tok, raw, key))
		v, err := env.proxy.storage.ValidateAgentToken(raw, key)
		require.NoError(t, err)
		env.tokenCtx = auth.WithAuthContext(context.Background(), v.AuthContext())
	}
	return env.tokenCtx
}
