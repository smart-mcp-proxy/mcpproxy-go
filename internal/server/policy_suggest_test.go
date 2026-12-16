package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// suggestCall makes a call_tool_read call as ctx and returns its text.
func suggestCall(t *testing.T, f *policyRESTFixture, ctx context.Context, tool string, args map[string]any) (string, bool) {
	t.Helper()
	argsJSON, _ := json.Marshal(args)
	wrapper, _ := json.Marshal(map[string]any{"name": tool, "args_json": string(argsJSON)})
	res, err := f.proxy.handleCallToolRead(ctx, callRequest(t, "call_tool_read", wrapper))
	require.NoError(t, err)
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return text, res.IsError
}

// Spec 149 T086 (door half, FR-037a): POST /policy/suggest answers a
// refusal by a rule with verified candidates; applying one lets the call
// through; the base is the revision it was verified on; foreign, unknown
// and non-policy decisions answer the same not-found.
func TestPolicySuggest_FromARefusal(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)
	f.mint("caller", "work-full")
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	ctx := f.tokenDispatchCtx(t, "caller")

	text, isErr := suggestCall(t, f, ctx, "github:list_issues", map[string]any{"repo": "other/x"})
	require.True(t, isErr, text)
	id := decisionIDFromText(text)
	require.NotEmpty(t, id, text)

	suggest := func(key, decision string) (int, map[string]any) {
		return f.req(http.MethodPost, "/api/v1/policy/suggest", key, "", map[string]any{"decision_id": decision}, "")
	}
	code, out := suggest(restV3AdminKey, id)
	require.Equal(t, http.StatusOK, code, out)
	data := dataOf(out)
	assert.EqualValues(t, f.head(), data["base"])
	cands, _ := data["candidates"].([]any)
	require.NotEmpty(t, cands, "%v", data)
	for _, c := range cands {
		assert.Equal(t, "widening", c.(map[string]any)["label"])
	}

	// Uniform not-found: unknown id, a non-policy row, another caller.
	codeUnknown, unknown := suggest(restV3AdminKey, "no-such-decision")
	assert.Equal(t, http.StatusNotFound, codeUnknown)
	other := f.mint("other", "work-full")
	codeForeign, foreign := suggest(other, id)
	assert.Equal(t, http.StatusNotFound, codeForeign)
	assert.Equal(t, unknown["error"], foreign["error"])

	// A rule edit in between: applying the old candidate conflicts.
	first := cands[0].(map[string]any)
	stale := f.head()
	addRequireRule(t, f, "work-full", "unrelated", []string{"github:create_issue"}, "title", `{"present": true}`)
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(stale), map[string]any{"ops": first["ops"]}, "")
	assert.Equal(t, http.StatusConflict, code, out)

	// Suggest again on the new head and apply: the call passes.
	code, out = suggest(restV3AdminKey, id)
	require.Equal(t, http.StatusOK, code, out)
	data = dataOf(out)
	first = data["candidates"].([]any)[0].(map[string]any)
	code, out = f.req(http.MethodPatch, "/api/v1/policy/rules", restV3AdminKey, etag(uint64(data["base"].(float64))), map[string]any{"ops": first["ops"]}, "")
	require.Equal(t, http.StatusOK, code, out)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	text, isErr = suggestCall(t, f, f.tokenDispatchCtx(t, "caller"), "github:list_issues", map[string]any{"repo": "other/x"})
	assert.False(t, isErr, "the applied candidate must let the call through: %s", text)
}

// A gate the policy cannot change (a tool held for approval) yields no
// candidate and names the gate.
func TestPolicySuggest_OtherGateNoCandidate(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)
	f.mint("caller", "work-full")
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	text, isErr := suggestCall(t, f, f.tokenDispatchCtx(t, "caller"), "github:list_issues", map[string]any{"repo": "other/x"})
	require.True(t, isErr, text)
	id := decisionIDFromText(text)
	require.NotEmpty(t, id)

	// The tool is now held for approval: no rule change helps.
	require.NoError(t, f.proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{ServerName: "github", ToolName: "list_issues", Status: storage.ToolApprovalStatusPending}))
	code, out := f.req(http.MethodPost, "/api/v1/policy/suggest", restV3AdminKey, "", map[string]any{"decision_id": id}, "")
	require.Equal(t, http.StatusOK, code, out)
	data := dataOf(out)
	assert.Empty(t, data["candidates"])
	assert.True(t, strings.Contains(data["note"].(string), "tool_approval"), "note must name the gate: %v", data["note"])
}

// A refusal under a URL or session profile is verified under that profile,
// not the credential's binding.
func TestSuggestionSubject_SelectedProfile(t *testing.T) {
	row := &storage.ActivityRecord{TokenName: "ci", Profile: "restricted", ProfileSource: "url",
		PolicyRule: &storage.PolicyRuleRef{Profile: "restricted", RuleID: "r"}}
	sub := suggestionSubject(row)
	require.Equal(t, profile.AccessSubjectToken, sub.Kind, "the token's permissions still apply")
	require.Equal(t, "ci", sub.TokenName)
	require.Equal(t, "restricted", sub.Profile)

	row = &storage.ActivityRecord{TokenName: "", Profile: "restricted", ProfileSource: "url",
		PolicyRule: &storage.PolicyRuleRef{Profile: "restricted", RuleID: "r"}}
	sub = suggestionSubject(row)
	require.Equal(t, profile.AccessSubjectProfile, sub.Kind)
	require.Equal(t, "restricted", sub.Profile)

	row = &storage.ActivityRecord{ClientID: "cursor", TokenName: auth.ClientTokenName("cursor"), Profile: "restricted", ProfileSource: "session",
		PolicyRule: &storage.PolicyRuleRef{Profile: "restricted", RuleID: "r"}}
	sub = suggestionSubject(row)
	require.Equal(t, profile.AccessSubjectClient, sub.Kind)
	require.Equal(t, "restricted", sub.Profile)

	row.ProfileSource = "pin"
	require.Equal(t, profile.AccessSubjectClient, suggestionSubject(row).Kind)
	require.Empty(t, suggestionSubject(row).Profile)
}

// A candidate quotes the whole rule: a scoped caller that cannot see every
// server the rule names gets no suggestion.
func TestRuleVisibleToCaller(t *testing.T) {
	rules := []policydoc.Rule{{ID: "both", Effect: policydoc.EffectDeny, Tools: []string{"public:list", "private:list"}}}
	doc := &policydoc.Document{Profiles: map[string]policydoc.Profile{"p": {Rules: &rules}}}
	pub := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"public"}}
	require.False(t, ruleVisibleToCaller(doc, "p", "both", pub))
	all := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"public", "private"}}
	require.True(t, ruleVisibleToCaller(doc, "p", "both", all))
}

// Review round 2: a candidate touching a second rule that names a server
// the caller cannot see is withheld.
func TestVisibleCandidates_WithholdsHiddenRule(t *testing.T) {
	rules := []policydoc.Rule{
		{ID: "pub", Effect: policydoc.EffectDeny, Tools: []string{"public:list"}},
		{ID: "both", Effect: policydoc.EffectDeny, Tools: []string{"public:list", "private:list"}},
	}
	doc := &policydoc.Document{Profiles: map[string]policydoc.Profile{"p": {Rules: &rules}}}
	pub := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"public"}}
	cands := []policydoc.Candidate{
		{Label: "a", Ops: []policydoc.CandidateOp{{Op: "remove", Profile: "p", ID: "pub"}}},
		{Label: "b", Ops: []policydoc.CandidateOp{{Op: "remove", Profile: "p", ID: "pub"}, {Op: "remove", Profile: "p", ID: "both"}}},
		{Label: "c", Ops: []policydoc.CandidateOp{{Op: "add", Profile: "p", ID: "new", Rule: &rules[1]}}},
	}
	got := visibleCandidates(doc, cands, pub)
	require.Len(t, got, 1)
	require.Equal(t, "a", got[0].Label)
}

func TestNoteNamesHiddenRule(t *testing.T) {
	rules := []policydoc.Rule{
		{ID: "pub", Effect: policydoc.EffectDeny, Tools: []string{"public:list"}},
		{ID: "both", Effect: policydoc.EffectDeny, Tools: []string{"public:list", "private:list"}},
	}
	doc := &policydoc.Document{Profiles: map[string]policydoc.Profile{"p": {Rules: &rules}}}
	pub := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"public"}}
	require.True(t, noteNamesHiddenRule(doc, "p", `the call is now refused by rule "both"`, pub))
	require.False(t, noteNamesHiddenRule(doc, "p", `the call is now refused by rule "pub"`, pub))
	// Another profile's rule with the same id plays no part.
	other := []policydoc.Rule{{ID: "pub", Effect: policydoc.EffectDeny, Tools: []string{"private:list"}}}
	doc.Profiles["q"] = policydoc.Profile{Rules: &other}
	require.False(t, noteNamesHiddenRule(doc, "p", `the call is now refused by rule "pub"`, pub))
}
