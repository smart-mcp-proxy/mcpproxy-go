package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 T085 (FR-022): describe_tool lists the rules that apply to a tool
// the caller can see: id, effect, matchers and `when` text. A scoped caller
// never learns of another server through a rule's selectors.
func TestDescribeTool_ListsApplicableRules(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			p := doc.Profiles["work-readonly"]
			var m policydoc.Matcher
			if err := json.Unmarshal([]byte(`{"glob": "acme/*"}`), &m); err != nil {
				return runtime.ChangeHint{}, err
			}
			rules := []policydoc.Rule{}
			if p.Rules != nil {
				rules = append(rules, *p.Rules...)
			}
			rules = append(rules, policydoc.Rule{
				ID: "only-acme", Effect: policydoc.EffectRequire,
				Tools: []string{"github:list_issues", "filesystem:read_text_file"},
				Args:  map[string]policydoc.Matcher{"repo": m},
			})
			p.Rules = &rules
			doc.Profiles["work-readonly"] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "work-readonly"}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())

	describe := func(ctx context.Context, id string) map[string]any {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = "describe_tool"
		req.Params.Arguments = map[string]any{"tool_ids": []any{id}}
		res, err := f.proxy.handleDescribeTool(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%v", res.Content)
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &body))
		defs, _ := body["definitions"].([]any)
		require.Len(t, defs, 1, "%v", body)
		return defs[0].(map[string]any)
	}

	f.mintWith("gh-only", "work-readonly", []string{"github"}, []string{"read"})
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	ctx := f.tokenDispatchCtx(t, "gh-only")
	def := describe(ctx, "github:list_issues")
	rules, ok := def["policy_rules"].([]any)
	require.True(t, ok, "policy_rules missing: %v", def)
	require.Len(t, rules, 1)
	r := rules[0].(map[string]any)
	assert.Equal(t, "only-acme", r["id"])
	assert.Equal(t, "require", r["effect"])
	assert.Equal(t, map[string]any{"repo": map[string]any{"glob": "acme/*"}}, r["args"])
	// The token cannot see filesystem: the selector naming it is withheld.
	raw, _ := json.Marshal(r)
	assert.NotContains(t, string(raw), "filesystem")

	// Under a profile with no rule on the tool, none is listed.
	def = describe(urlProfileCtx(f.proxy, "work-full"), "github:list_issues")
	_, has := def["policy_rules"]
	assert.False(t, has, "%v", def)

	// Under the rule's profile, a URL-selected caller sees both selectors
	// of the servers in the profile's scope.
	def = describe(urlProfileCtx(f.proxy, "work-readonly"), "github:list_issues")
	raw, _ = json.Marshal(def["policy_rules"])
	assert.Contains(t, string(raw), "only-acme")
}

// T085: the effective-tools view lists the same rules on visible rows; a
// scoped caller's copy names only servers it can see.
func TestEffectiveTools_ListsApplicableRules(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureCEL}
			p := doc.Profiles["work-readonly"]
			rules := []policydoc.Rule{}
			if p.Rules != nil {
				rules = append(rules, *p.Rules...)
			}
			rules = append(rules, policydoc.Rule{
				ID: "weekdays", Effect: policydoc.EffectRequire,
				Tools: []string{"github:list_issues", "filesystem:read_text_file"},
				When:  "args.repo != 'x'",
			})
			p.Rules = &rules
			doc.Profiles["work-readonly"] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "work-readonly"}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())

	rulesOf := func(key string) map[string]any {
		t.Helper()
		code, out := f.req("GET", "/api/v1/profiles/work-readonly/effective-tools", key, "", nil, "")
		require.Equal(t, 200, code, out)
		found := map[string]any{}
		for _, row := range dataOf(out)["tools"].([]any) {
			r := row.(map[string]any)
			found[r["server"].(string)+":"+r["tool"].(string)] = r["rules"]
		}
		return found
	}
	admin := rulesOf(restV3AdminKey)
	raw, _ := json.Marshal(admin["github:list_issues"])
	assert.Contains(t, string(raw), `"when":"args.repo != 'x'"`)
	assert.Contains(t, string(raw), "filesystem:read_text_file")
	raw, _ = json.Marshal(admin["notion:update_page"])
	assert.NotContains(t, string(raw), "weekdays", "the rule does not select notion:update_page")

	key := f.mintWith("gh-only", "work-readonly", []string{"github"}, []string{"read"})
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	scoped := rulesOf(key)
	raw, _ = json.Marshal(scoped["github:list_issues"])
	assert.Contains(t, string(raw), "weekdays")
	assert.NotContains(t, string(raw), "filesystem")
}

// Spec 149 FR-023: explain's sample arguments never reach the policy tool's
// activity row.
func TestPolicyToolActivityArgs_WithholdsSampleArguments(t *testing.T) {
	in := map[string]any{"operation": "explain", "tool": "github:push", "arguments": map[string]any{"repo": "secret-acquisition"}}
	out := policyToolActivityArgs(in)
	require.Equal(t, "[withheld]", out["arguments"])
	require.Equal(t, "github:push", out["tool"])
	require.IsType(t, map[string]any{}, in["arguments"], "the caller's map is not changed")
}
