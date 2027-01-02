package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 139 FR-004 / SC-002: with the feature off from start, the handshake and
// the answer to every resources/* request are the recorded ones on every
// endpoint. Only the two parts of the handshake that change for other reasons
// are left out: the instructions text and the version.
//
// Recapture after a deliberate change with UPDATE_GOLDEN=1.
func TestResources_FeatureOffGolden(t *testing.T) {
	env := newResourceTestEnv(t, func(c *config.Config) {
		c.AggregateUpstreamResources = false
		c.EnableSkills = false
		c.RoutingMode = config.RoutingModeAuto // so auto's surfaces exist too
	}, "alpha")
	p := env.proxy
	require.NotEmpty(t, p.autoSurfaces())
	type endpoint struct {
		name string
		srv  *mcpserver.MCPServer
	}
	endpoints := []endpoint{
		{"default", p.server}, {"direct", p.directServer}, {"code_execution", p.codeExecServer},
		{"call_tool", p.callToolServer}, {"single_server", p.SingleServerMCP("alpha")},
	}
	for i, srv := range p.autoSurfaces() {
		endpoints = append(endpoints, endpoint{fmt.Sprintf("auto_%d", i), srv})
	}

	const plain, namespaced = "file:///alpha.md", "mcpproxy://upstream/alpha/file:///alpha.md"
	got := map[string]map[string]any{}
	for _, e := range endpoints {
		require.NotNil(t, e.srv, e.name)
		ctx := adminCtx()
		init := resInitialize(t, e.srv, ctx)
		result := init["result"].(map[string]any)
		delete(result, "instructions")
		delete(result["serverInfo"].(map[string]any), "version")
		got[e.name] = map[string]any{
			"initialize":                init,
			"resources/list":            resRPC(t, e.srv, ctx, "resources/list", `{}`),
			"resources/templates/list":  resRPC(t, e.srv, ctx, "resources/templates/list", `{}`),
			"resources/read":            resRPC(t, e.srv, ctx, "resources/read", readParams(plain)),
			"resources/read namespaced": resRPC(t, e.srv, ctx, "resources/read", readParams(namespaced)),
			"resources/subscribe":       resRPC(t, e.srv, ctx, "resources/subscribe", readParams(namespaced)),
			"resources/unsubscribe":     resRPC(t, e.srv, ctx, "resources/unsubscribe", readParams(namespaced)),
		}
	}
	assert.Zero(t, env.upstreams["alpha"].lists.Load(), "nothing is listed upstream while the feature is off")
	assert.Zero(t, env.upstreams["alpha"].reads.Load(), "nothing is read upstream while the feature is off")

	raw, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	raw = append(raw, '\n')
	path := filepath.Join("testdata", "resources_feature_off.golden.json")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.WriteFile(path, raw, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "golden file missing — run with UPDATE_GOLDEN=1 to capture")
	assert.JSONEq(t, string(want), string(raw))
}
