package server

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func resAgentCtx(servers ...string) context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type:           auth.AuthTypeAgent,
		AgentName:      "scoped",
		AllowedServers: servers,
		Permissions:    []string{auth.PermRead},
	})
}

// modernRead is a 2026-07-28 era resources/read: no initialize, identity in
// _meta.
func modernRead(uri string) string {
	b, _ := json.Marshal(map[string]any{
		"uri": uri,
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "t", "version": "0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	})
	return string(b)
}

// Spec 139 US2 / FR-014: a scoped agent token lists and reads only the
// servers it may reach.
func TestResources_AgentTokenScope(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	ctx := resAgentCtx("alpha")
	for _, srv := range env.proxy.routingModeServers() {
		resInitialize(t, srv, ctx)
		for _, u := range listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`)) {
			assert.True(t, strings.HasPrefix(u, "mcpproxy://upstream/alpha/"), u)
		}
		for _, u := range listedTemplates(t, resRPC(t, srv, ctx, "resources/templates/list", `{}`)) {
			assert.True(t, strings.HasPrefix(u, "mcpproxy://upstream/alpha/"), u)
		}
		_, text := readText(t, resRPC(t, srv, ctx, "resources/read", readParams("mcpproxy://upstream/alpha/file:///alpha.md")))
		assert.Equal(t, "alpha:file:///alpha.md", text)
		refused := resRPC(t, srv, ctx, "resources/read", readParams("mcpproxy://upstream/beta/file:///beta.md"))
		require.NotNil(t, refused["error"])
	}
	assert.Zero(t, env.upstreams["beta"].reads.Load(), "a refused read sends nothing upstream")

	// An agent token with no servers in reach sees nothing.
	none := resAgentCtx()
	resInitialize(t, env.proxy.server, none)
	assert.Empty(t, listedURIs(t, resRPC(t, env.proxy.server, none, "resources/list", `{}`)))
}

// Spec 139 FR-015: a refusal is indistinguishable from an address nothing
// matches, in both protocol eras.
func TestResources_RefusalEqualsUnknownAddress(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha", "beta")
	ctx := resAgentCtx("alpha")
	srv := env.proxy.server
	resInitialize(t, srv, ctx)

	hidden := "mcpproxy://upstream/beta/file:///beta.md"   // matches beta's resource, refused by scope
	unknown := "mcpproxy://upstream/gamma/file:///beta.md" // matches nothing registered
	errOf := func(params string) map[string]any {
		env := resRPC(t, srv, ctx, "resources/read", params)
		require.NotNil(t, env["error"], "%v", env)
		return env["error"].(map[string]any)
	}
	wantCode := map[string]float64{"2025-11-25": -32002, "2026-07-28": -32602}
	for name, mk := range map[string]func(string) string{"2025-11-25": readParams, "2026-07-28": modernRead} {
		t.Run(name, func(t *testing.T) {
			h, u := errOf(mk(hidden)), errOf(mk(unknown))
			assert.Equal(t, wantCode[name], u["code"], "the era must be what the request says")
			assert.Equal(t, u["code"], h["code"])
			assert.Equal(t, strings.ReplaceAll(u["message"].(string), unknown, hidden), h["message"])
			assert.Equal(t, u["data"], h["data"])
		})
	}
	assert.Zero(t, env.upstreams["beta"].reads.Load())
}

// Spec 139 US2-5: the gate runs at read time; a server quarantined after the
// list was built is refused, and nothing is sent upstream.
func TestResources_QuarantineAtReadTime(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	ctx := adminCtx()
	resInitialize(t, env.proxy.server, ctx)
	addr := "mcpproxy://upstream/alpha/file:///alpha.md"
	readText(t, resRPC(t, env.proxy.server, ctx, "resources/read", readParams(addr)))
	before := env.upstreams["alpha"].reads.Load()

	// Only the upstream manager's copy changes here, so the manager's own
	// guard is what refuses the read.
	c, ok := env.um.GetClient("alpha")
	require.True(t, ok)
	cfg := *c.GetConfig()
	cfg.Quarantined = true
	c.SetConfig(&cfg)

	refused := resRPC(t, env.proxy.server, ctx, "resources/read", readParams(addr))
	require.NotNil(t, refused["error"])
	assert.Contains(t, refused["error"].(map[string]any)["message"], "resource not found")
	assert.Equal(t, before, env.upstreams["alpha"].reads.Load())

	env.proxy.RefreshResources()
	assert.Empty(t, listedURIs(t, resRPC(t, env.proxy.server, ctx, "resources/list", `{}`)),
		"a quarantined server contributes nothing after the rebuild")
}

// Spec 139 FR-014 (review finding 1): the Spec 108 tiers apply as on the tool
// path. An anonymous caller confined to anonymous_profile lists and reads only
// that profile's servers.
func TestResources_AnonymousProfileConfines(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.AnonymousProfile = "work-readonly" // servers: github, notion
		c.Profiles = enforcementMatrixProfiles()
	}, "github", "filesystem")
	ctx := context.Background() // no credential: anonymous
	resInitialize(t, env.proxy.server, ctx)
	listed := listedURIs(t, resRPC(t, env.proxy.server, ctx, "resources/list", `{}`))
	require.NotEmpty(t, listed)
	for _, u := range listed {
		assert.True(t, strings.HasPrefix(u, "mcpproxy://upstream/github/"), u)
	}
	_, text := readText(t, resRPC(t, env.proxy.server, ctx, "resources/read", readParams("mcpproxy://upstream/github/file:///github.md")))
	assert.Equal(t, "github:file:///github.md", text)
	require.NotNil(t, resRPC(t, env.proxy.server, ctx, "resources/read", readParams("mcpproxy://upstream/filesystem/file:///filesystem.md"))["error"])
	assert.Zero(t, env.upstreams["filesystem"].reads.Load())
}

// Spec 139 SC-003: an agent token pinned to a profile lists and reads only the
// servers both its grant and the pinned profile reach, on every endpoint. A
// pin to a profile that no longer exists reaches nothing.
func TestResources_PinnedTokenConfines(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.Profiles = enforcementMatrixProfiles()
		c.RoutingMode = config.RoutingModeAuto // so auto's surfaces exist too
	}, "github", "filesystem", "notion")
	require.NotEmpty(t, env.proxy.autoSurfaces())
	pinned := func(pin string, grant ...string) context.Context {
		ctx := resAgentCtx(grant...)
		auth.AuthContextFromContext(ctx).ProfilePin = pin
		return ctx
	}
	all := []string{"github", "filesystem", "notion"}
	for _, tc := range []struct {
		name    string
		pin     string // work-readonly reaches github and notion
		grant   []string
		visible map[string]bool
	}{
		{"pin narrows the grant", "work-readonly", all, map[string]bool{"github": true, "notion": true}},
		{"grant narrows the pin", "work-readonly", []string{"github", "filesystem"}, map[string]bool{"github": true}},
		{"no overlap", "work-readonly", []string{"filesystem"}, nil},
		{"pinned profile is gone", "deleted", all, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := pinned(tc.pin, tc.grant...)
			before := map[string]int32{}
			for _, s := range all {
				before[s] = env.upstreams[s].reads.Load()
			}
			for _, srv := range env.proxy.routingModeServers() {
				resInitialize(t, srv, ctx)
				uris := listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`))
				templates := listedTemplates(t, resRPC(t, srv, ctx, "resources/templates/list", `{}`))
				for _, s := range all {
					addr := "mcpproxy://upstream/" + s + "/file:///" + s + ".md"
					tmpl := "mcpproxy://upstream/" + s + "/file:///{+path}"
					read := resRPC(t, srv, ctx, "resources/read", readParams(addr))
					if tc.visible[s] {
						assert.Contains(t, uris, addr)
						assert.Contains(t, templates, tmpl)
						_, text := readText(t, read)
						assert.Equal(t, s+":file:///"+s+".md", text)
						continue
					}
					assert.NotContains(t, strings.Join(append(uris, templates...), " "), "/upstream/"+s+"/")
					require.NotNil(t, read["error"], s)
				}
			}
			for _, s := range all {
				srv := env.proxy.SingleServerMCP(s)
				resInitialize(t, srv, ctx)
				uris := listedURIs(t, resRPC(t, srv, ctx, "resources/list", `{}`))
				templates := listedTemplates(t, resRPC(t, srv, ctx, "resources/templates/list", `{}`))
				read := resRPC(t, srv, ctx, "resources/read", readParams("file:///"+s+".md"))
				if tc.visible[s] {
					assert.Contains(t, uris, "file:///"+s+".md")
					assert.Equal(t, []string{"file:///{+path}"}, templates, s)
					assert.Nil(t, read["error"], s)
					continue
				}
				assert.Empty(t, uris, s)
				assert.Empty(t, templates, s)
				require.NotNil(t, read["error"], s)
				assert.Equal(t, before[s], env.upstreams[s].reads.Load(), "a refused read sends nothing upstream: %s", s)
			}
		})
	}
}

// Spec 139 T015: no client-facing endpoint pages its lists. The after-list
// hook answers with the caller's whole view, so with a page limit the SDK would
// add a cursor to a list that is already complete, and name in it an entry the
// caller may not see.
func TestResources_ListsAreNotPaged(t *testing.T) {
	// Together just under the caps on the whole set (2,000 and 500).
	names := []string{"s1", "s2", "s3", "s4", "s5"}
	const resources, templates = 390, 97 // added to the few each server has
	env := newResourceTestEnv(t, func(c *config.Config) { c.RoutingMode = config.RoutingModeAuto }, names...)
	require.NotEmpty(t, env.proxy.autoSurfaces())
	for name, f := range env.upstreams {
		for i := 0; i < resources; i++ {
			addFixtureResource(env, name, fmt.Sprintf("file:///page/%03d", i))
		}
		for i := 0; i < templates; i++ {
			f.srv.AddResourceTemplate(mcp.NewResourceTemplate(fmt.Sprintf("page%03d:///{name}", i), "t"),
				func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) { return nil, nil })
		}
	}
	env.proxy.RefreshResources()
	check := func(srv *mcpserver.MCPServer, servers int) {
		// The SDK has no getter; this also catches a limit too high to show in
		// the lists below.
		limit := reflect.ValueOf(srv).Elem().FieldByName("paginationLimit")
		require.True(t, limit.IsValid(), "mcp-go renamed its page limit field: look it up again")
		assert.True(t, limit.IsNil(), "a page limit is set")
		ctx := adminCtx()
		resInitialize(t, srv, ctx)
		list := resRPC(t, srv, ctx, "resources/list", `{}`)
		assert.GreaterOrEqual(t, len(listedURIs(t, list)), servers*resources)
		assert.NotContains(t, list["result"], "nextCursor")
		tmpl := resRPC(t, srv, ctx, "resources/templates/list", `{}`)
		assert.GreaterOrEqual(t, len(listedTemplates(t, tmpl)), servers*templates)
		assert.NotContains(t, tmpl["result"], "nextCursor")
	}
	for _, srv := range env.proxy.routingModeServers() {
		check(srv, len(names))
	}
	check(env.proxy.SingleServerMCP("s1"), 1)
}
