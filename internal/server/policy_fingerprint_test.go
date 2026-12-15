package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 T031 (FR-028a): the cache stamp keeps profile and pin and now
// changes with the policy revision; an entry cached under one profile is
// refused under another at the same revision.
func TestPolicyFingerprint_StampCarriesRevision(t *testing.T) {
	p := &MCPProxyServer{}
	stamp := func(profileName string, servers []string, rev uint64) (string, string) {
		ac := &auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"*"},
			ProfilePin: "full", PolicyRevision: rev}
		ctx := auth.WithAuthContext(context.Background(), ac)
		a := p.cacheAuthorizationWith(ctx, profileName, profile.NewProfileScope(profileName, servers), nil)
		return a.PolicyFingerprint, a.ProfilePin
	}
	fp1, pin := stamp("full", []string{"a", "b"}, 1)
	fp2, _ := stamp("full", []string{"a", "b"}, 2)
	assert.Equal(t, "full", pin, "the pin stays in the stamp")
	assert.NotEqual(t, fp1, fp2, "a new revision changes the stamp")

	same, _ := stamp("full", []string{"a", "b"}, 1)
	assert.Equal(t, fp1, same, "the stamp is stable within a revision")

	full := p.cacheAuthorizationWith(auth.WithAuthContext(context.Background(),
		&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"*"}, PolicyRevision: 1}),
		"full", profile.NewProfileScope("full", []string{"a", "b"}), nil)
	restricted := p.cacheAuthorizationWith(auth.WithAuthContext(context.Background(),
		&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"*"}, PolicyRevision: 1}),
		"restricted", profile.NewProfileScope("restricted", []string{"a"}), nil)
	assert.False(t, full.CouldHaveProduced(restricted), "an entry cached under /mcp/p/full is refused under /mcp/p/restricted")

	rev2 := p.cacheAuthorizationWith(auth.WithAuthContext(context.Background(),
		&auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"*"}, PolicyRevision: 2}),
		"full", profile.NewProfileScope("full", []string{"a", "b"}), nil)
	assert.False(t, full.CouldHaveProduced(rev2), "an entry cached under revision 1 is refused under revision 2")
	assert.True(t, full.CouldHaveProduced(full))
}
