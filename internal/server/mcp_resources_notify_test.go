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
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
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

// A session belongs to the principal that initialized it: another
// credential presenting the same session id registers no listener, so the
// session's one stream never carries a change that is only the other's.
func TestResources_SessionOwnedByItsPrincipal(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "shared-1")
	resInitialize(t, srv, l.ctx)
	tokenView := srv.WithContext(resTokenCtx(t, env, "alpha"), l.sess)
	listedURIs(t, resRPC(t, srv, tokenView, "resources/list", `{}`))
	assert.Zero(t, env.proxy.resourceListenerCount(), "another principal on the owner's session registers nothing")
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	assert.Equal(t, 1, env.proxy.resourceListenerCount())
	addFixtureResource(env, "beta", "file:///beta-2.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged(), "the owner is told about its own view")
}

// A list on a session that already ended registers nothing.
func TestResources_EndedSessionNotRegistered(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "ended-1")
	resInitialize(t, srv, l.ctx)
	srv.UnregisterSession(context.Background(), "ended-1")
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	assert.Zero(t, env.proxy.resourceListenerCount())
}

// Hot off with a view that was already empty tells nothing: the wire lists
// are the same.
func TestResources_HotOffWithEmptyViewIsSilent(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, resTokenCtx(t, env), "empty-1") // reaches no server
	resInitialize(t, srv, l.ctx)
	assert.Empty(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)))
	assert.Empty(t, listedTemplates(t, resRPC(t, srv, l.ctx, "resources/templates/list", `{}`)))
	env.proxy.config.AggregateUpstreamResources = false
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged())
}

// A resources/list answer does not mark the templates as seen: a template
// change listed only through resources/list is still announced.
func TestResources_ListHalvesTrackedApart(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "halves-1")
	resInitialize(t, srv, l.ctx)
	listedTemplates(t, resRPC(t, srv, l.ctx, "resources/templates/list", `{}`))
	env.upstreams["alpha"].srv.AddResourceTemplate(mcp.NewResourceTemplate("notes://{id}", "notes"),
		func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) { return nil, nil })
	// Publish without notifying, then let the client poll only the other half.
	env.proxy.resourceListeners.mu.Lock()
	saved := env.proxy.resourceListeners.m
	env.proxy.resourceListeners.m = nil
	env.proxy.resourceListeners.mu.Unlock()
	env.proxy.RefreshResources()
	env.proxy.resourceListeners.mu.Lock()
	env.proxy.resourceListeners.m = saved
	env.proxy.resourceListeners.mu.Unlock()
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	env.proxy.notifyResourceListeners()
	assert.Equal(t, 1, l.resourcesListChanged(), "the template change is still announced")
}

// A credential revoked while the view is computed is not told.
func TestResources_RevokedBeforeSend(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, resTokenCtx(t, env, "alpha"), "late-revoke-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	setResourceHook(t, &testHookResourceNotifyBeforeSend, func() {
		require.NoError(t, env.proxy.storage.RevokeAgentToken("res-token"))
	})
	addFixtureResource(env, "alpha", "file:///late.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged())
	assert.Zero(t, env.proxy.resourceListenerCount())
}

// A list whose view was computed before a rebuild published is computed
// again, so it does not answer older than the rebuild.
func TestResources_FirstListRacingARebuild(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "race-1")
	resInitialize(t, srv, l.ctx)
	setResourceHook(t, &testHookResourceListBeforeRegister, func() {
		testHookResourceListBeforeRegister = nil
		addFixtureResource(env, "alpha", "file:///raced.md")
		env.proxy.RefreshResources()
	})
	got := listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	assert.Contains(t, got, "mcpproxy://upstream/alpha/file:///raced.md", "the answer is the rebuilt view")
	assert.Zero(t, l.resourcesListChanged(), "and the client already has it")
	addFixtureResource(env, "alpha", "file:///after.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged(), "later changes are announced")
}

// An existing listener whose list races a rebuild is told about the rebuild
// and answered with the rebuilt view.
func TestResources_ExistingListenerListRacingARebuild(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "race-2")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	setResourceHook(t, &testHookResourceListBeforeRegister, func() {
		testHookResourceListBeforeRegister = nil
		addFixtureResource(env, "alpha", "file:///raced-2.md")
		env.proxy.RefreshResources()
	})
	got := listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	assert.Contains(t, got, "mcpproxy://upstream/alpha/file:///raced-2.md")
	assert.LessOrEqual(t, l.resourcesListChanged(), 1)
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged(), "an unchanged rebuild says nothing")
}

// A listener authenticated by the global API key is bound to the key the
// request presented: rotating the key ends it, and a request without that
// record registers nothing.
func TestResources_APIKeyListenerBoundToPresentedKey(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) { c.APIKey = "key-one" }, "alpha")
	srv := env.proxy.server
	keyCtx := func(key string) context.Context {
		return auth.WithAuthContext(withAuthenticatedAPIKey(context.Background(), key),
			credentialKindContext(auth.AdminContext(), auth.CredentialKindAPIKey))
	}
	bare := newResListener(t, srv, auth.WithAuthContext(context.Background(), credentialKindContext(auth.AdminContext(), auth.CredentialKindAPIKey)), "key-0")
	listedURIs(t, resRPC(t, srv, bare.ctx, "resources/list", `{}`))
	assert.Zero(t, env.proxy.resourceListenerCount(), "no record of the presented key: not registered")

	l := newResListener(t, srv, keyCtx("key-one"), "key-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	require.Equal(t, 1, env.proxy.resourceListenerCount())
	env.proxy.config.APIKey = "key-two"
	addFixtureResource(env, "alpha", "file:///rotated.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged(), "a rotated key is not told")
	assert.Zero(t, env.proxy.resourceListenerCount())
}

// One principal listing through two URL profiles of one session gets one
// frame per rebuild.
func TestResources_OneFramePerSessionPerRebuild(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "p1", Servers: []string{"alpha"}}, {Name: "p2", Servers: []string{"alpha"}}}
	}, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "two-routes")
	resInitialize(t, srv, l.ctx)
	for _, name := range []string{"p1", "p2"} {
		rctx := profile.WithProfileScope(l.ctx, profile.NewProfileScope(name, []string{"alpha"}))
		require.NotEmpty(t, listedURIs(t, resRPC(t, srv, rctx, "resources/list", `{}`)), name)
	}
	require.Equal(t, 2, env.proxy.resourceListenerCount())
	addFixtureResource(env, "alpha", "file:///both.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged(), "both baselines moved")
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

// After the shutdown boundary no rebuild starts.
func TestResources_NoRebuildAfterStop(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	before := env.upstreams["alpha"].lists.Load()
	env.proxy.StopResourceRefreshes(5 * time.Second)
	env.proxy.RequestResourcesRefresh()
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, before, env.upstreams["alpha"].lists.Load(), "nothing is listed after the stop")
}
