package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

type listAnswer struct {
	raw   string
	tools string
	meta  map[string]json.RawMessage
}

func (a listAnswer) names(t *testing.T) []string {
	t.Helper()
	raw, ok := a.meta["app.mcpproxy/unavailable_servers"]
	if !ok {
		return nil
	}
	var entries []serverOutcome
	require.NoError(t, json.Unmarshal(raw, &entries))
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Server)
	}
	return names
}

func listOn(t *testing.T, ctx context.Context, srv *mcpserver.MCPServer, params string) listAnswer {
	t.Helper()
	raw, err := json.Marshal(srv.HandleMessage(withDirectRequestKindBox(ctx),
		[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":%s}`, params))))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "UPSTREAM-SAID-THIS")
	var msg struct {
		Result struct {
			Tools json.RawMessage            `json:"tools"`
			Meta  map[string]json.RawMessage `json:"_meta"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &msg), string(raw))
	return listAnswer{raw: string(raw), tools: string(msg.Result.Tools), meta: msg.Result.Meta}
}

func TestListOutcomes_SurfacesThatListUpstreamTools(t *testing.T) {
	proxy, rt := newProfilesV3FixtureWithConfig(t, func(c *config.Config) { c.RoutingMode = config.RoutingModeAuto })
	proxy.RefreshDirectModeTools()
	require.NotNil(t, proxy.autoRouting)
	surfaces := map[string]*mcpserver.MCPServer{
		"direct":        proxy.directServer,
		"auto full":     proxy.autoRouting.surfaces[autoroute.DirectFull],
		"auto deferred": proxy.autoRouting.surfaces[autoroute.DirectDeferred],
		"single":        newSingleServerSurfaceForTest(t, proxy, "notion").server,
		"single other":  newSingleServerSurfaceForTest(t, proxy, "github").server,
		"default":       proxy.server,
		"call tool":     proxy.callToolServer,
		"code":          proxy.codeExecServer,
		"auto compact":  proxy.autoRouting.surfaces[autoroute.RetrieveCompact],
	}
	carries := map[string]bool{"direct": true, "auto full": true, "auto deferred": true, "single": true}

	ready := map[string]listAnswer{}
	for name, srv := range surfaces {
		require.NotNil(t, srv, name)
		ready[name] = listOn(t, adminCtx(), srv, `{}`)
		assert.Nil(t, ready[name].names(t), "%s: every server is ready", name)
	}
	breakServer(rt, "notion", signInError)
	for name, srv := range surfaces {
		got := listOn(t, adminCtx(), srv, `{}`)
		if !carries[name] {
			assert.Equal(t, ready[name].raw, got.raw, name)
			continue
		}
		assert.Equal(t, []string{"notion"}, got.names(t), name)
		assert.JSONEq(t, `[{"server":"notion","status":"sign_in_required","message":"Ask the user to sign in to this server in MCPProxy."}]`,
			string(got.meta["app.mcpproxy/unavailable_servers"]), name)
		assert.NotContains(t, got.meta, "app.mcpproxy/unavailable_servers_more", name)

		off := false
		cfg := *rt.Config()
		on := cfg
		cfg.AgentServerOutcomes = &off
		rt.UpdateConfig(&cfg, "")
		plain := listOn(t, adminCtx(), srv, `{}`)
		rt.UpdateConfig(&on, "")
		assert.Nil(t, plain.names(t), "%s: switched off", name)
		assert.Equal(t, plain.tools, got.tools, "%s: the tools do not change", name)
	}
}

func TestListOutcomes_AdvertiseOff(t *testing.T) {
	off := false
	proxy, rt := newProfilesV3FixtureWithConfig(t, func(c *config.Config) { c.AdvertiseUpstreamServers = &off })
	proxy.RefreshDirectModeTools()
	breakServer(rt, "notion", signInError)
	assert.Nil(t, listOn(t, adminCtx(), proxy.directServer, `{}`).names(t))
}

func TestAttachListOutcomes_FirstPageOnlyAndKeepsMeta(t *testing.T) {
	proxy, rt := newProfilesV3Fixture(t)
	breakServer(rt, "notion", signInError)
	ctx := adminCtx()
	var kept *mcp.Meta
	proxy.hooks.AddAfterListTools(func(ctx context.Context, _ any, _ *mcp.ListToolsRequest, _ *mcp.ListToolsResult) {
		shared := &mcp.Meta{AdditionalFields: map[string]any{"other": "x"}}

		later := &mcp.ListToolsResult{}
		request := &mcp.ListToolsRequest{}
		request.Params.Cursor = "next"
		proxy.attachListOutcomes(ctx, request, later)
		assert.Nil(t, later.Meta, "a later page")

		first := &mcp.ListToolsResult{}
		first.Meta = shared
		proxy.attachListOutcomes(ctx, &mcp.ListToolsRequest{}, first)
		kept = first.Meta
		assert.Equal(t, map[string]any{"other": "x"}, shared.AdditionalFields, "an existing _meta is copied")
	})
	listOn(t, ctx, proxy.directServer, `{}`)
	require.NotNil(t, kept)
	assert.Equal(t, "x", kept.AdditionalFields["other"])
	assert.Contains(t, kept.AdditionalFields, "app.mcpproxy/unavailable_servers")
}

// Spec 128 US2 on tools/list: the answer has the same bytes whether a server
// outside the caller's reach is ready or not.
func TestListOutcomes_StayInReach(t *testing.T) {
	read := []string{auth.PermRead}
	proxy, rt := newProfilesV3Fixture(t)
	proxy.RefreshDirectModeTools()
	all := []string{"filesystem", "github", "notion"}
	atURL := func(ctx context.Context, slug string) context.Context {
		return profile.WithProfileScope(ctx, proxy.profileScopeForSlug(slug))
	}
	bound := auth.WithAuthContext(context.Background(), auth.ClientAuthContext(auth.ClientIdentity{
		ClientID: "cursor", ProfilePin: "work-readonly", ProfileMode: auth.ProfileModeSwitchable,
		AllowedServers: []string{"*"}, Permissions: read,
	}))
	userCtx := func(servers ...string) context.Context {
		user := auth.UserContext("u1", "", "", "")
		user.AllowedServers, user.Permissions = servers, read
		return auth.WithAuthContext(context.Background(), user)
	}
	callers := []struct {
		name  string
		ctx   context.Context
		reach []string
	}{
		{"administrator", adminCtx(), all},
		{"anonymous", context.Background(), all},
		{"agent token", agentCtx([]string{"github"}, read, ""), []string{"github"}},
		{"agent token without servers", agentCtx(nil, read, ""), nil},
		{"pinned token", agentCtx([]string{"*"}, read, "work-readonly"), []string{"github", "notion"}},
		{"pin and grant intersect", agentCtx([]string{"notion", "filesystem"}, read, "work-readonly"), []string{"notion"}},
		{"stale pin", agentCtx([]string{"*"}, read, "deleted-profile"), nil},
		{"profile URL", urlProfileCtx(proxy, "legacy"), []string{"github"}},
		{"server edition user", userCtx("github"), []string{"github"}},
		{"bound client", bound, []string{"github", "notion"}},
		{"bound client on another profile's URL", atURL(bound, "work-full"), all},
		{"set_profile does not narrow a listing", sessionProfileCtx(t, proxy, "sess-list", "legacy"), all},
		{"set_profile does not widen a URL", atURL(sessionProfileCtx(t, proxy, "sess-url", "work-full"), "legacy"), []string{"github"}},
	}
	before := map[string]string{}
	for _, c := range callers {
		before[c.name] = listOn(t, c.ctx, proxy.directServer, `{}`).raw
	}
	for _, broken := range all {
		st, _ := rt.Supervisor().StateView().GetServer(broken)
		saved := *st
		breakServer(rt, broken, signInError)
		for _, c := range callers {
			got := listOn(t, c.ctx, proxy.directServer, `{}`)
			inReach := false
			for _, name := range c.reach {
				inReach = inReach || name == broken
			}
			if inReach {
				assert.Equal(t, []string{broken}, got.names(t), c.name)
			} else {
				assert.Equal(t, before[c.name], got.raw, "%s must not learn that %s is unavailable", c.name, broken)
			}
		}
		rt.Supervisor().StateView().UpdateServer(broken, func(s *stateview.ServerStatus) { *s = saved })
	}
}

// The overflow count is about the caller's servers only.
func TestListOutcomes_OverflowCountsOnlyServersInReach(t *testing.T) {
	var servers []*config.ServerConfig
	var granted []string
	for i := range 30 {
		name := fmt.Sprintf("srv%02d", i)
		servers = append(servers, &config.ServerConfig{Name: name, Enabled: true})
		if i < 22 {
			granted = append(granted, name)
		}
	}
	proxy, rt := createTestProxyWithRuntimeCfg(t, servers, nil)
	for _, s := range servers {
		breakServer(rt, s.Name, signInError)
	}
	got := listOn(t, agentCtx(granted, []string{auth.PermRead}, ""), proxy.directServer, `{}`)
	assert.Equal(t, granted[:20], got.names(t))
	assert.Equal(t, "2", string(got.meta["app.mcpproxy/unavailable_servers_more"]))
	assert.Equal(t, "10", string(listOn(t, adminCtx(), proxy.directServer, `{}`).meta["app.mcpproxy/unavailable_servers_more"]))
}
