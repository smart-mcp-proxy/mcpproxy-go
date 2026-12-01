package server

import (
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
)

// Spec 139 US6 / FR-031: /mcp/s/<server> lists the routed server's eligible
// resources and templates under their original URIs and reads them, with
// the gates of the aggregated surfaces; other servers never appear.
func TestResources_SingleServerListAndRead(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.SingleServerMCP("alpha")
	require.NotNil(t, srv)
	ctx := adminCtx()
	init := resInitialize(t, srv, ctx)
	res := init["result"].(map[string]any)["capabilities"].(map[string]any)["resources"].(map[string]any)
	assert.Equal(t, true, res["listChanged"])

	assert.Equal(t, []string{
		"file:///alpha.md",
		"file:///bundle-many.md",
		"file:///bundle.md",
		"file:///error.md",
		"file:///same.md",
	}, listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`)))
	assert.Equal(t, []string{"file:///{+path}"}, listedTemplates(t, resRPC(t, srv, ctx, "resources/templates/list", `{}`)))

	uri, text := readText(t, resRPC(t, srv, ctx, "resources/read", readParams("file:///same.md")))
	assert.Equal(t, "file:///same.md", uri, "the original URI, not a namespaced one")
	assert.Equal(t, "alpha:file:///same.md", text)
	uri, text = readText(t, resRPC(t, srv, ctx, "resources/read", readParams("file:///dir/x.txt")))
	assert.Equal(t, "file:///dir/x.txt", uri, "a template-produced address")
	assert.Equal(t, "alpha:file:///dir/x.txt", text)

	before := env.upstreams["alpha"].reads.Load()
	for _, u := range []string{
		"skill://demo/SKILL.md",
		"file:///poison.md",
		"file:///withheld/clean",
		"mcpproxy://upstream/alpha/file:///same.md",
		"mcpproxy://upstream/beta/file:///beta.md",
		"notes://unknown",
	} {
		refused := resRPC(t, srv, ctx, "resources/read", readParams(u))
		require.NotNil(t, refused["error"], u)
		unknown := resRPC(t, srv, ctx, "resources/read", readParams("zz-nothing://"+u))
		assert.Equal(t, unknown["error"].(map[string]any)["code"], refused["error"].(map[string]any)["code"], u)
	}
	assert.Equal(t, before, env.upstreams["alpha"].reads.Load(), "refused reads send nothing upstream")
	assert.Zero(t, env.upstreams["beta"].reads.Load(), "another server is never read through alpha's endpoint")
}

// A caller that cannot reach the server lists nothing and reads nothing.
func TestResources_SingleServerReach(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.SingleServerMCP("alpha")
	ctx := resAgentCtx("beta")
	resInitialize(t, srv, ctx)
	assert.Empty(t, listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`)))
	refused := resRPC(t, srv, ctx, "resources/read", readParams("file:///alpha.md"))
	require.NotNil(t, refused["error"])
	assert.Zero(t, env.upstreams["alpha"].reads.Load())
}

// A server with skill history stays native-only (FR-017): no plain list, no
// plain read, nothing sent, with native skills on or off.
func TestResources_SingleServerSkillsServerNativeOnly(t *testing.T) {
	for _, skillsOn := range []bool{false, true} {
		env := newResourceTestEnv(t, func(c *config.Config) { c.EnableSkills = skillsOn }, "skills:kb")
		srv := env.proxy.SingleServerMCP("kb")
		require.NotNil(t, srv)
		ctx := adminCtx()
		resInitialize(t, srv, ctx)
		assert.Empty(t, listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`)))
		assert.Empty(t, listedTemplates(t, resRPC(t, srv, ctx, "resources/templates/list", `{}`)))
		for _, u := range []string{"file:///kb.md", "file:///same.md", "skill://demo/SKILL.md"} {
			require.NotNil(t, resRPC(t, srv, ctx, "resources/read", readParams(u))["error"], u)
		}
		assert.Zero(t, env.upstreams["kb"].reads.Load())
	}
}

// Off from start the single-server handshake is unchanged (FR-004): no
// resources capability without the native skills surface, and the native
// surface's own capability, without listChanged, with it.
func TestResources_SingleServerFeatureOffUnchanged(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.AggregateUpstreamResources = false
		c.EnableSkills = false
	}, "alpha")
	srv := env.proxy.SingleServerMCP("alpha")
	init := resInitialize(t, srv, adminCtx())
	assert.NotContains(t, init["result"].(map[string]any)["capabilities"].(map[string]any), "resources")

	native := newResourceTestEnv(t, func(c *config.Config) { c.AggregateUpstreamResources = false }, "beta")
	init = resInitialize(t, native.proxy.SingleServerMCP("beta"), adminCtx())
	assert.Equal(t, map[string]any{}, init["result"].(map[string]any)["capabilities"].(map[string]any)["resources"])
	assert.Empty(t, listedURIs(t, resRPC(t, native.proxy.SingleServerMCP("beta"), adminCtx(), "resources/list", `{}`)))
}

// A single-server listener is told when its server's view changes, and only
// then.
func TestResources_SingleServerListChanged(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	srv := env.proxy.SingleServerMCP("alpha")
	l := newResListener(t, srv, adminCtx(), "single-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	addFixtureResource(env, "beta", "file:///beta-only.md")
	env.proxy.RefreshResources()
	assert.Zero(t, l.resourcesListChanged(), "another server's change is not this endpoint's")
	addFixtureResource(env, "alpha", "file:///alpha-new.md")
	env.proxy.RefreshResources()
	assert.Equal(t, 1, l.resourcesListChanged())
	assert.Contains(t, listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`)), "file:///alpha-new.md")
}

// A retired single-server instance keeps no listeners and no resource mark.
func TestResources_SingleServerRetiredInstanceForgotten(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.SingleServerMCP("alpha")
	l := newResListener(t, srv, adminCtx(), "retire-1")
	resInitialize(t, srv, l.ctx)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	require.Equal(t, 1, env.proxy.resourceListenerCount())
	env.proxy.singleServersMu.Lock()
	stale := env.proxy.retireSingleServerLocked("alpha")
	env.proxy.singleServersMu.Unlock()
	shutdownSingleServerTransport(stale)
	assert.Zero(t, env.proxy.resourceListenerCount())
	_, marked := env.proxy.resourceSingleInstances.Load(srv)
	assert.False(t, marked)
	listedURIs(t, resRPC(t, srv, l.ctx, "resources/list", `{}`))
	assert.Zero(t, env.proxy.resourceListenerCount(), "a late list on the retired instance registers nothing")
}

// FR-012 on /mcp/s: a read that finds the generation listed from an older
// session asks for a rebuild itself.
func TestResources_SingleServerStaleGenerationRebuilds(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.SingleServerMCP("alpha")
	env.proxy.resourceAgg.mu.Lock()
	env.proxy.resourceAgg.stamp["alpha"] = upstream.ResourceStamp{}
	env.proxy.resourceAgg.mu.Unlock()
	require.NotNil(t, resRPC(t, srv, adminCtx(), "resources/read", readParams("file:///alpha.md"))["error"])
	require.Eventually(t, func() bool {
		return resRPC(t, srv, adminCtx(), "resources/read", readParams("file:///alpha.md"))["error"] == nil
	}, 10*time.Second, 20*time.Millisecond)
}

// A read dispatched by a retired /mcp/s instance is refused without sending;
// one that is retired while the read is out records a body-free row.
func TestResources_SingleServerRetiredInstanceReadsNothing(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	srv := env.proxy.SingleServerMCP("alpha")
	resInitialize(t, srv, adminCtx())
	retire := func() {
		env.proxy.singleServersMu.Lock()
		stale := env.proxy.retireSingleServerLocked("alpha")
		env.proxy.singleServersMu.Unlock()
		shutdownSingleServerTransport(stale)
	}
	setResourceHook(t, &testHookResourceAnswered, retire)
	require.NotNil(t, resRPC(t, srv, adminCtx(), "resources/read", readParams("file:///alpha.md"))["error"],
		"retired while the read was out: no content")
	testHookResourceAnswered = nil
	sent := env.upstreams["alpha"].reads.Load()
	require.NotNil(t, resRPC(t, srv, adminCtx(), "resources/read", readParams("file:///alpha.md"))["error"])
	assert.Equal(t, sent, env.upstreams["alpha"].reads.Load(), "nothing is sent through a retired instance")
}

// On /mcp/s the client's address is the upstream's own URI: it is scrubbed
// as an upstream URI even when it looks like a namespaced address.
func TestResources_SingleServerAuditScrubsOriginalURIs(t *testing.T) {
	for uri, secret := range map[string]string{
		"mcpproxy://upstream/docs/1:report?api_key=zq9Xv2LmN7pR4tY8wK3sB6dF": "zq9Xv2LmN7pR4tY8wK3sB6dF",
		"mcpproxy://upstream/docs/a://u:hunter2pw@h/p":                       "hunter2pw",
		"https://u:hunter3pw@example.com/doc?token=abcdefgh":                 "hunter3pw",
		"mcpproxy://upstream/AKIAIOSFODNN7EXAMPLE/a://u:hunter4pw@h/p":       "hunter4pw",
	} {
		v := resourceActivityView(resourceResult(mcp.TextResourceContents{URI: uri, Text: "t"}), 1024, auditPlainResourceURI).(map[string]any)
		got := v["contents"].([]any)[0].(map[string]any)["uri"].(string)
		assert.NotContains(t, got, secret, uri)
	}
}
