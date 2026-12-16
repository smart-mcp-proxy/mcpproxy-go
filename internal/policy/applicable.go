package policy

import (
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// ApplicableRule is a rule as describe_tool and the effective-tools view
// list it (Spec 149 FR-022): id, effect, selector, matchers and `when` text.
type ApplicableRule struct {
	ID          string             `json:"id"`
	Effect      string             `json:"effect"`
	Description string             `json:"description,omitempty"`
	Tools       []string           `json:"tools,omitempty"`
	Match       *Match             `json:"match,omitempty"`
	Args        map[string]Matcher `json:"args,omitempty"`
	When        string             `json:"when,omitempty"`
	Limit       *Limit             `json:"limit,omitempty"`
}

// ApplicableRules lists the rules of profileName that select server:tool,
// sorted by id. The tool's profile tier comes from the profile's Spec 108
// projection on its intrinsic tier. nil when the profile is unknown. The
// caller decides whether the tool is visible to whom it answers.
func ApplicableRules(c *Compiled, profileName, server, tool string, intrinsic profile.Tier) []ApplicableRule {
	if c == nil {
		return nil
	}
	cp := c.Profiles[profileName]
	if cp == nil {
		return nil
	}
	tier := intrinsic
	if cp.Call != nil {
		_, _, tier = cp.Call.Decide(server, tool, intrinsic)
	}
	identity := server + ":" + tool
	out := []ApplicableRule{}
	for _, group := range [][]CompiledRule{cp.Deny, cp.Require, cp.Allow, cp.Ask, cp.Limit} {
		for i := range group {
			if r := &group[i]; r.selects(identity, tier) {
				out = append(out, r.view)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
