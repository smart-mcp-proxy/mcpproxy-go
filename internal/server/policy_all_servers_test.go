package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Issue #2315: a read-only profile on every server, present and future,
// through the real MCP door: a server added after the policy was loaded is in
// scope at once, the tier cap still refuses writes, and a pinned token's own
// allowlist still narrows the scope.
func TestPolicyAllServers_MCPDoor(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)

	doc, err := policydoc.Clone(f.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	doc.Requires = append(doc.Requires, policydoc.FeatureAllServers)
	doc.Profiles["everything-ro"] = policydoc.Profile{
		Servers: []string{policydoc.AllServers}, MaxTier: config.ProfileTierRead, Unannotated: config.ProfileUnannotatedDeny,
	}
	doc.Profiles["everything-ro"] = withRule(doc.Profiles["everything-ro"], policydoc.Rule{ID: "no-dump", Effect: policydoc.EffectDeny, Tools: []string{"jira:dump_tickets"}})
	code, out := f.req(http.MethodPut, "/api/v1/policy", restV3AdminKey, etag(f.head()), map[string]any{"document": doc}, "")
	require.Equal(t, http.StatusOK, code, out)

	f.mint("all-bot", "everything-ro")
	f.mintWith("gh-bot", "everything-ro", []string{"github"}, []string{auth.PermRead, auth.PermWrite, auth.PermDestructive})

	// A server added after the policy was loaded.
	jira := startCountingUpstream(t, f.proxy, f.rt, "jira", readSpec("list_tickets"), readSpec("dump_tickets"), writeSpec("create_ticket"))
	f.upstreams["jira"] = jira
	data, err := json.Marshal(f.rt.Config())
	require.NoError(t, err)
	var cfg config.Config
	require.NoError(t, json.Unmarshal(data, &cfg))
	cfg.Servers = append(cfg.Servers, &config.ServerConfig{Name: "jira", URL: jira.URL, Protocol: "streamable-http", Enabled: true})
	require.NoError(t, f.rt.CommitConfig(&cfg))
	f.srv.warmProfileIndex()

	call := func(ctx context.Context, id, variant string) (bool, string) {
		t.Helper()
		before := f.totalDispatched()
		res, err := f.proxy.handleCallToolVariant(ctx, auditCallToolRequest(id, nil), variant)
		require.NoError(t, err)
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(interface{ GetText() string }); ok {
				text += tc.GetText()
			}
		}
		if raw, err := json.Marshal(res.Content); err == nil {
			text += string(raw)
		}
		if res.StructuredContent != nil {
			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			text += string(raw)
		}
		dispatched := f.totalDispatched() - before
		ok := !res.IsError && dispatched == 1
		if !ok {
			assert.Zero(t, dispatched, "%s: a refusal must reach no upstream", id)
		}
		return ok, text
	}

	all := f.tokenDispatchCtx(t, "all-bot")
	ok, text := call(all, "jira:list_tickets", contracts.ToolVariantRead)
	assert.True(t, ok, "a read on a server added later is in scope: %s", text)
	ok, text = call(all, "jira:create_ticket", contracts.ToolVariantWrite)
	assert.False(t, ok, "the read cap still refuses a write")
	assert.Contains(t, text, "allows read tools only")
	ok, _ = call(all, "github:list_issues", contracts.ToolVariantRead)
	assert.True(t, ok)
	// A rule refusal on a server reached through the scope says so in its
	// machine-readable body.
	ok, text = call(all, "jira:dump_tickets", contracts.ToolVariantRead)
	assert.False(t, ok, "the deny rule still refuses")
	assert.Contains(t, text, "no-dump")
	assert.Contains(t, text, `"server_scope":"all_servers"`)
	// A server named in a list scope carries no server_scope.
	ok, text = call(f.tokenDispatchCtx(t, "all-bot"), "jira:create_ticket", contracts.ToolVariantWrite)
	assert.False(t, ok)
	assert.NotContains(t, text, "server_scope", "a Spec 108 refusal has no policy body")

	// The pinned token's own allowlist narrows: allowlist ∩ all = allowlist.
	gh := f.tokenDispatchCtx(t, "gh-bot")
	ok, _ = call(gh, "github:list_issues", contracts.ToolVariantRead)
	assert.True(t, ok)
	ok, _ = call(gh, "jira:list_tickets", contracts.ToolVariantRead)
	assert.False(t, ok, "a server outside the token's allowlist stays out of reach")

	// Explain says the server matched through the all-servers scope.
	e, err := f.proxy.Explain(context.Background(), profile.AccessSubject{Kind: profile.AccessSubjectToken, TokenName: "all-bot"}, "jira:list_tickets")
	require.NoError(t, err)
	assert.Equal(t, profile.ExplainVerdictAllowed, e.Verdict)
	found := false
	for _, s := range e.Steps {
		if s.Step == profile.StepServerInScope {
			found = true
			assert.Equal(t, profile.AccessStepPass, s.Status)
			assert.Contains(t, s.Detail, "all-servers scope")
		}
	}
	assert.True(t, found)
	// The profile's effective servers (REST) follow the config.
	view, err := f.rt.ProfilesService().Get(context.Background(), "everything-ro", runtime.ViewerScope{})
	require.NoError(t, err)
	assert.Contains(t, view.EffectiveServers, "jira")
	assert.Equal(t, []string{policydoc.AllServers}, view.Servers)
}

func withRule(p policydoc.Profile, r policydoc.Rule) policydoc.Profile {
	var rules []policydoc.Rule
	if p.Rules != nil {
		rules = append(rules, *p.Rules...)
	}
	rules = append(rules, r)
	p.Rules = &rules
	return p
}
