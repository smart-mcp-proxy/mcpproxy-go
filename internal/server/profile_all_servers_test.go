package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2315: the profile index reads ["*"] as every configured server, and
// a token's own allowlist still narrows it (allowlist ∩ all = allowlist).
func TestProfileIndex_AllServers(t *testing.T) {
	cfg := &config.Config{
		Servers: []*config.ServerConfig{{Name: "a-srv"}, {Name: "b-srv"}, nil, {Name: "c-srv"}},
		Profiles: []config.ProfileConfig{
			{Name: "all", Servers: []string{"*"}},
			{Name: "lit", Servers: []string{"b-srv"}},
		},
	}
	idx := newProfileIndex(cfg)

	// Unrestricted reader: every configured server, config order.
	require.Equal(t, []string{"a-srv", "b-srv", "c-srv"}, idx.EffectiveServersFor("all", []string{"*"}))
	// Restricted reader: its own grant, config order, nothing it was not granted.
	require.Equal(t, []string{"a-srv", "c-srv"}, idx.EffectiveServersFor("all", []string{"c-srv", "a-srv", "ghost"}))
	require.Equal(t, []string{"b-srv"}, idx.EffectiveServersFor("all", []string{"b-srv", "b-srv"}))
	require.Nil(t, idx.EffectiveServersFor("all", nil))

	// Reach: an all-servers profile reaches any reader granted a server.
	require.True(t, idx.reach(context.Background(), idx.position("all")))
	scoped := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"c-srv"}})
	require.True(t, idx.reach(scoped, idx.position("all")))
	none := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"ghost"}})
	require.False(t, idx.reach(none, idx.position("all")))

	// The compiled policy carries the scope.
	require.True(t, idx.PolicyAt(idx.position("all")).AllServers)
	require.False(t, idx.PolicyAt(idx.position("lit")).AllServers)

	// No servers configured: the all-servers profile reaches nothing.
	empty := newProfileIndex(&config.Config{Profiles: []config.ProfileConfig{{Name: "all", Servers: []string{"*"}}}})
	require.False(t, empty.reach(context.Background(), empty.position("all")))
	require.Empty(t, empty.EffectiveServersFor("all", []string{"*"}))

	// A server added later is covered by the next snapshot's index.
	cfg2 := *cfg
	cfg2.Servers = append(append([]*config.ServerConfig{}, cfg.Servers...), &config.ServerConfig{Name: "later"})
	idx2 := newProfileIndex(&cfg2)
	require.Equal(t, []string{"later"}, idx2.EffectiveServersFor("all", []string{"later"}))
}
