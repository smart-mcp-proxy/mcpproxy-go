package server

import (
	"context"
	"fmt"
	"os"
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
// itself). Without an endpoint that answers subscriptions in front of it
// (stdio), subscribe is not announced.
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

// raceRebuildDuringList starts a rebuild (after adding uri upstream) while
// a list holds its view, checks the rebuild cannot publish until the list
// has answered, and returns a wait for the rebuild.
func raceRebuildDuringList(t *testing.T, env *resourceTestEnv, uri string) (wait func()) {
	t.Helper()
	done := make(chan struct{})
	setResourceHook(t, &testHookResourceListBeforeRegister, func() {
		testHookResourceListBeforeRegister = nil
		addFixtureResource(env, "alpha", uri)
		go func() {
			env.proxy.RefreshResources()
			close(done)
		}()
		select {
		case <-done:
			t.Error("a rebuild published while a list held its view")
		case <-time.After(300 * time.Millisecond):
		}
	})
	return func() {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the rebuild did not finish")
		}
	}
}

// A first list answers the generation its listener is registered with; the
// rebuild that waited for it then tells that listener once.
func TestResources_FirstListRacingARebuild(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "race-1")
	resInitialize(t, srv, l.ctx)
	wait := raceRebuildDuringList(t, env, "file:///raced.md")
	got := listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	wait()
	assert.NotContains(t, got, "mcpproxy://upstream/alpha/file:///raced.md")
	assert.Equal(t, 1, l.resourcesListChanged(), "the rebuild after the answer is announced")
	assert.Contains(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)), "mcpproxy://upstream/alpha/file:///raced.md")
}

// The same for a listener that had listed before.
func TestResources_ExistingListenerListRacingARebuild(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "race-2")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	wait := raceRebuildDuringList(t, env, "file:///raced-2.md")
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	wait()
	assert.Equal(t, 1, l.resourcesListChanged())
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

// After the shutdown boundary no rebuild starts, and a rebuild whose
// listings the stop cancelled publishes nothing.
func TestResources_NoRebuildAfterStop(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "stop-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	seq := env.proxy.resourceAgg.currentSeq()

	gate := make(chan struct{})
	entered := make(chan struct{}, 4)
	env.upstreams["alpha"].listGate = gate
	env.upstreams["alpha"].listEntered = entered
	addFixtureResource(env, "alpha", "file:///never.md")
	env.proxy.RequestResourcesRefresh()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the rebuild did not reach the upstream")
	}
	env.proxy.StopResourceRefreshes(10 * time.Second)
	close(gate)
	assert.Equal(t, seq, env.proxy.resourceAgg.currentSeq(), "a cancelled rebuild publishes nothing")
	assert.Zero(t, l.resourcesListChanged())

	before := env.upstreams["alpha"].lists.Load()
	env.proxy.RequestResourcesRefresh()
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, before, env.upstreams["alpha"].lists.Load(), "nothing is listed after the stop")
}

// FR-013/015: an extra item a rebuild withholds while the read's output is
// processed is not returned: every item is admitted again at the final check.
func TestResources_ItemsRecheckedAtTheFinalGate(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	for _, c := range []struct {
		srv  *mcpserver.MCPServer
		addr string
	}{
		{env.proxy.server, "mcpproxy://upstream/alpha/file:///bundle-clean.md"},
		{env.proxy.SingleServerMCP("alpha"), "file:///bundle-clean.md"},
	} {
		ok := resRPC(t, c.srv, adminCtx(), "resources/read", readParams(c.addr))
		require.Nil(t, ok["error"], "both items are admissible: %v", ok)
		setResourceHook(t, &testHookResourceBeforeFinalGate, func() {
			env.proxy.resourceAgg.mu.Lock()
			env.proxy.resourceAgg.withheld["alpha"] = map[string]struct{}{"file:///same.md": {}}
			env.proxy.resourceAgg.mu.Unlock()
		})
		refused := resRPC(t, c.srv, adminCtx(), "resources/read", readParams(c.addr))
		require.NotNil(t, refused["error"], c.addr)
		testHookResourceBeforeFinalGate = nil
		env.proxy.RefreshResources()
	}
}

// A list answered while the feature is switched off (before the off rebuild
// ran) records the empty answer on the existing listener, so switching back
// on announces the list again.
func TestResources_ListWhileOffMovesTheBaseline(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "offlist-1")
	resInitialize(t, srv, l.ctx)
	require.NotEmpty(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)))
	env.proxy.config.AggregateUpstreamResources = false
	assert.Empty(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)))
	env.proxy.config.AggregateUpstreamResources = true
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
}

// A client that first lists on an instance that exposed resources before,
// while the feature is off, is told when it comes back on.
func TestResources_FirstListWhileOffIsAListener(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	env.proxy.config.AggregateUpstreamResources = false
	env.proxy.RefreshResources()
	l := newResListener(t, srv, adminCtx(), "offfirst-1")
	resInitialize(t, srv, l.ctx)
	assert.Empty(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)))
	env.proxy.config.AggregateUpstreamResources = true
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
}

// A frame that could not be queued (the session's channel was full) is
// retried without waiting for another rebuild.
func TestResources_FullChannelIsRetried(t *testing.T) {
	old := resourceNotifyRetryDelay
	resourceNotifyRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { resourceNotifyRetryDelay = old })
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	sess := &notifyingSession{id: "full-1", ch: make(chan mcp.JSONRPCNotification, 1)}
	require.NoError(t, srv.RegisterSession(adminCtx(), sess))
	t.Cleanup(func() { srv.UnregisterSession(context.Background(), "full-1") })
	ctx := srv.WithContext(adminCtx(), sess)
	resInitialize(t, srv, ctx)
	listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`))
	sess.ch <- mcp.JSONRPCNotification{Notification: mcp.Notification{Method: "filler"}}
	addFixtureResource(env, "alpha", "file:///retry.md")
	env.proxy.RefreshResources()
	<-sess.ch // drain the filler
	select {
	case n := <-sess.ch:
		assert.Equal(t, mcp.MethodNotificationResourcesListChanged, n.Method)
	case <-time.After(3 * time.Second):
		t.Fatal("the change was not delivered once the channel drained")
	}
}

// Two listeners of one session whose frame could not be queued are retried as
// one: still one frame for the rebuild.
func TestResources_RetryIsOnePerSession(t *testing.T) {
	old := resourceNotifyRetryDelay
	resourceNotifyRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { resourceNotifyRetryDelay = old })
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "p1", Servers: []string{"alpha"}}, {Name: "p2", Servers: []string{"alpha"}}}
	}, "alpha")
	srv := env.proxy.server
	sess := &notifyingSession{id: "full-2", ch: make(chan mcp.JSONRPCNotification, 1)}
	require.NoError(t, srv.RegisterSession(adminCtx(), sess))
	t.Cleanup(func() { srv.UnregisterSession(context.Background(), "full-2") })
	ctx := srv.WithContext(adminCtx(), sess)
	resInitialize(t, srv, ctx)
	for _, name := range []string{"p1", "p2"} {
		rctx := profile.WithProfileScope(ctx, profile.NewProfileScope(name, []string{"alpha"}))
		listedURIs(t, resRPC(t, srv, rctx, "resources/list", `{}`))
	}
	sess.ch <- mcp.JSONRPCNotification{Notification: mcp.Notification{Method: "filler"}}
	addFixtureResource(env, "alpha", "file:///retry-2.md")
	env.proxy.RefreshResources()
	<-sess.ch
	n := 0
	deadline := time.After(1 * time.Second)
loop:
	for {
		select {
		case got := <-sess.ch:
			if got.Method == mcp.MethodNotificationResourcesListChanged {
				n++
			}
		case <-deadline:
			break loop
		}
	}
	assert.Equal(t, 1, n)
}

// An instance that exposed resources keeps announcing listChanged after a
// hot off: it still tells its listeners when the feature comes back.
func TestResources_ListChangedAnnouncedAfterHotOff(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	env.proxy.config.AggregateUpstreamResources = false
	env.proxy.RefreshResources()
	init := resInitialize(t, env.proxy.server, adminCtx())
	res := init["result"].(map[string]any)["capabilities"].(map[string]any)["resources"].(map[string]any)
	assert.Equal(t, true, res["listChanged"])
}

// A revocation noticed during a session's pass ends every listener of the
// session and sends nothing, whichever route noticed it.
func TestResources_RevocationEndsTheSessionPass(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "p1", Servers: []string{"alpha"}}, {Name: "p2", Servers: []string{"alpha"}}}
	}, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, resTokenCtx(t, env, "alpha"), "rev-2")
	resInitialize(t, srv, l.ctx)
	for _, name := range []string{"p1", "p2"} {
		rctx := profile.WithProfileScope(l.ctx, profile.NewProfileScope(name, []string{"alpha"}))
		listedURIs(t, resRPC(t, srv, rctx, "resources/list", `{}`))
	}
	require.Equal(t, 2, env.proxy.resourceListenerCount())
	calls := 0
	setResourceHook(t, &testHookResourceNotifyBeforeSend, func() {
		calls++
		if calls == 2 { // the first route passed; the second notices
			require.NoError(t, env.proxy.storage.RevokeAgentToken("res-token"))
		}
	})
	addFixtureResource(env, "alpha", "file:///rev-2.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged())
	assert.Zero(t, env.proxy.resourceListenerCount())
}

// A candidate whose view went back to its baseline before the write (the
// profile was edited meanwhile) sends nothing.
func TestResources_CandidateBackToBaselineSendsNothing(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "p1", Servers: []string{"alpha"}}}
	}, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "baseline-1")
	resInitialize(t, srv, l.ctx)
	rctx := profile.WithProfileScope(l.ctx, profile.NewProfileScope("p1", []string{"alpha"}))
	listedURIs(t, resRPC(t, srv, rctx, "resources/list", `{}`))
	setResourceHook(t, &testHookResourceSessionBeforeWrite, func() {
		testHookResourceSessionBeforeWrite = nil
		// The resource is removed again before the write.
		env.upstreams["alpha"].srv.DeleteResources("file:///back.md")
		env.proxy.resourceAgg.mu.Lock()
		delete(env.proxy.resourceAgg.exact["alpha"], "file:///back.md")
		env.proxy.resourceAgg.mu.Unlock()
		// A live change outside a publication arrives with a new
		// configuration snapshot (a reload), which a view memo never spans.
		cp := *env.proxy.currentConfig()
		env.proxy.config = &cp
		env.rt.UpdateConfig(&cp, "")
	})
	addFixtureResource(env, "alpha", "file:///back.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged())
}

// A session that ended before its turn in a pass leaves nothing behind.
func TestResources_EndedSessionLeavesNoLock(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	sess := newNotifyingSession("gone-lock")
	env.proxy.notifyResourceSession(sess)
	env.proxy.armResourceNotifyRetry(sess, 1)
	env.proxy.resourceListeners.mu.Lock()
	defer env.proxy.resourceListeners.mu.Unlock()
	assert.NotContains(t, env.proxy.resourceListeners.sessLocks, mcpserver.ClientSession(sess))
	assert.NotContains(t, env.proxy.resourceListeners.retry, mcpserver.ClientSession(sess))
}

// A notification's commit does not overwrite a half a list updated after the
// final comparison.
func TestResources_CommitKeepsANewerListBaseline(t *testing.T) {
	l := &resourceListener{seqR: 1, fpR: "old"}
	c := &resourceChange{l: l, seq: 2, fpR: "B", fpT: "T"}
	c.revR, c.revT = l.revisions()
	l.mu.Lock()
	l.seqR, l.fpR, l.revR = 2, "listed", l.revR+1 // a list answered meanwhile
	l.mu.Unlock()
	c.commit()
	assert.Equal(t, "listed", l.fpR)
	assert.Equal(t, "T", l.fpT)
}

// MCPPROXY_STRICT_PERF=1 enforces SC-007's one-second budget on dedicated runners.
func TestResources_FanOutIsFast(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.server
	const n = 200
	ls := make([]*resListener, 0, n)
	for i := 0; i < n; i++ {
		l := newResListener(t, srv, adminCtx(), fmt.Sprintf("fan-%03d", i))
		resInitialize(t, srv, l.ctx)
		listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
		ls = append(ls, l)
	}
	addFixtureResource(env, "alpha", "file:///fan.md")
	env.proxy.RefreshResources() // publishes and fans out
	start := time.Now()
	addFixtureResource(env, "beta", "file:///fan-2.md")
	env.proxy.RefreshResources()
	elapsed := time.Since(start)
	for _, l := range ls {
		require.Equal(t, 2, l.resourcesListChanged())
	}
	limit := 5 * time.Second
	if os.Getenv("MCPPROXY_STRICT_PERF") == "1" {
		limit = time.Second
	}
	t.Logf("rebuild plus fan-out = %v (limit %v)", elapsed, limit)
	assert.Less(t, elapsed, limit, "rebuild plus fan-out to %d listeners", n)
}

// A later pass reads live admission again: a server disabled in place (no
// new generation, same configuration snapshot) changes the view.
func TestResources_PassReadsLiveAdmissionAgain(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "live-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	env.proxy.notifyResourceListeners() // a pass that finds nothing to tell
	assert.Zero(t, l.resourcesListChanged())
	for _, sc := range env.proxy.config.Servers {
		if sc.Name == "alpha" {
			sc.Enabled = false
		}
	}
	env.proxy.notifyResourceListeners()
	assert.Equal(t, 1, l.resourcesListChanged())
}

// The final comparison reads live admission again within the pass: a view
// that changed at the evaluation and went back to its baseline before the
// write (its server disabled in place) sends nothing.
func TestResources_FinalComparisonReadsLiveAdmission(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.server
	setAlpha := func(enabled bool) {
		for _, sc := range env.proxy.config.Servers {
			if sc.Name == "alpha" {
				sc.Enabled = enabled
			}
		}
	}
	l := newResListener(t, srv, adminCtx(), "final-live")
	resInitialize(t, srv, l.ctx)
	setAlpha(false)
	assert.Empty(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)), "baseline: empty")
	setAlpha(true) // the evaluation sees alpha's resources: changed
	setResourceHook(t, &testHookResourceSessionBeforeWrite, func() {
		testHookResourceSessionBeforeWrite = nil
		setAlpha(false) // back to the baseline before the write
	})
	env.proxy.notifyResourceListeners()
	assert.Zero(t, l.resourcesListChanged())
}

// A /mcp/p/<slug> list re-resolves its profile against the live
// configuration: a profile edited after the request was routed answers (and
// records) the edited view.
func TestResources_ListUsesTheLiveProfile(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "docs", Servers: []string{"alpha"}}}
	}, "alpha")
	srv := env.proxy.server
	l := newResListener(t, srv, adminCtx(), "live-profile")
	resInitialize(t, srv, l.ctx)
	// The request carries the scope the route resolved before the edit.
	rctx := profile.WithProfileScope(l.ctx, profile.NewProfileScope("docs", []string{"alpha"}))
	cp := *env.proxy.currentConfig()
	cp.Profiles = []config.ProfileConfig{{Name: "docs", Servers: []string{}}}
	env.proxy.config = &cp
	env.rt.UpdateConfig(&cp, "")
	assert.Empty(t, listedURIs(t, resRPC(t, srv, rctx, "resources/list", `{}`)))
}
