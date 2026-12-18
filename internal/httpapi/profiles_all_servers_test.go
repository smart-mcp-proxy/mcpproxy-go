package httpapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Issue #2315: a scoped reader of an all-servers profile sees the "*" scope
// (it names no server) and only the effective servers it may see.
func TestRedactProfileView_AllServers(t *testing.T) {
	cfg := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "github"}, {Name: "secret"}},
		Profiles: []config.ProfileConfig{{Name: "ro", Servers: []string{"*"}, MaxTier: "read"}},
	}
	v := internalRuntime.ProfileViewFromConfig(cfg, &cfg.Profiles[0])
	require.Equal(t, []string{"github", "secret"}, v.EffectiveServers)

	ctx := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"github"}})
	redactProfileView(ctx, cfg, &v)
	require.Equal(t, []string{"*"}, v.Servers)
	require.Equal(t, []string{"github"}, v.EffectiveServers)
}
