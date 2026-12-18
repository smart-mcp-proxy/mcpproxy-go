package profile

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2315: the all-servers scope is scope only — the cap, the
// unannotated handling and the rules still decide.
func TestCompiledPolicy_AllServers(t *testing.T) {
	cp := Compile(&config.ProfileConfig{
		Name: "ro", Servers: []string{"*"}, MaxTier: "read", Unannotated: "deny",
		Tools: &config.ProfileToolRules{Deny: []string{"vault:*"}, Classify: map[string]string{"later:probe": "read"}},
	})
	if !cp.AllServers {
		t.Fatal("AllServers not set")
	}
	if !cp.HasServer("never-named") || cp.HasServer("") {
		t.Fatal("HasServer: every non-empty name")
	}
	cases := []struct {
		server, tool string
		tier         Tier
		admitted     bool
		reason       Reason
	}{
		{"later", "list", TierRead, true, ReasonNone},
		{"later", "push", TierWrite, false, ReasonAboveTierCap},
		{"later", "mystery", TierUnannotated, false, ReasonUnannotatedHidden},
		{"later", "probe", TierUnannotated, true, ReasonNone},
		{"vault", "get", TierRead, false, ReasonDeniedByRule},
		{"", "get", TierRead, false, ReasonServerNotInProfile},
	}
	for _, c := range cases {
		admitted, reason, _ := cp.Decide(c.server, c.tool, c.tier)
		if admitted != c.admitted || reason != c.reason {
			t.Fatalf("%s:%s got (%v,%s) want (%v,%s)", c.server, c.tool, admitted, reason, c.admitted, c.reason)
		}
	}
	// A literal "*" server name in a list is not the all-servers scope.
	named := Compile(&config.ProfileConfig{Name: "x", Servers: []string{"github"}})
	if named.AllServers || named.HasServer("notion") {
		t.Fatal("a named list stays exact")
	}
}
