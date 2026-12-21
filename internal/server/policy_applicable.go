package server

import (
	"context"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// applicableRulesFor lists the policy rules of the caller's effective
// profile that select server:tool (Spec 149 FR-022), for describe_tool.
// The caller has already established that the tool is visible. Nothing is
// listed without a policy document in force, without an effective profile,
// or under a profile the caller may not learn (the operator-only anonymous
// profile, profileDisclosedTo). A scoped caller's view keeps only the tool
// selectors that name a server it can see, so a rule never discloses
// another server.
func (p *MCPProxyServer) applicableRulesFor(ctx context.Context, server, tool string, annotations *config.ToolAnnotations) []policydoc.ApplicableRule {
	compiled := p.compiledPolicyFor(ctx)
	if compiled == nil {
		return nil
	}
	idx, ok := profileRequestIndexFromContext(ctx)
	if !ok {
		idx = p.profileIndexCurrent(ctx)
	}
	res := p.resolveProfileV3(ctx, idx)
	if res.Name == "" {
		return nil
	}
	ac := auth.AuthContextFromContext(ctx)
	scoped := auth.IsNonAdmin(ac)
	// The anonymous profile is operator-only whoever the keyless caller is
	// taken for: its rules are never described (fail closed).
	if (scoped || profile.Source(res.Source) == profile.SourceAnonymous) && !profileDisclosedTo(profile.Source(res.Source)) {
		return nil
	}
	_, catalogued := p.EffectiveAnnotations(server, tool)
	rules := policydoc.ApplicableRules(compiled, res.Name, server, tool, profile.IntrinsicTier(annotations, catalogued))
	if len(rules) == 0 {
		return nil
	}
	if scoped {
		visible := func(s string) bool { return s == server || p.serverInScope(ac, res.Scope, s) }
		for i := range rules {
			rules[i].Tools = visibleSelectors(rules[i].Tools, visible)
		}
	}
	return rules
}

// visibleSelectors keeps the "server:tool" selectors whose server part is a
// server the caller can see, or every server with every tool ("*:*").
func visibleSelectors(sels []string, visible func(string) bool) []string {
	out := make([]string, 0, len(sels))
	for _, sel := range sels {
		srv, tl, _ := strings.Cut(sel, ":")
		switch {
		case srv == "*" && (tl == "" || tl == "*"):
			out = append(out, sel)
		case strings.ContainsAny(srv, "*?["):
		case visible(srv):
			out = append(out, sel)
		}
	}
	return out
}
