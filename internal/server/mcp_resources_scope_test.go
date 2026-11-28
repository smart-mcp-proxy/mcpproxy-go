package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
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
