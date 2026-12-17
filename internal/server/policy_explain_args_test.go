package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// addRequireRule adds a require rule with an argument matcher to a profile.
func addRequireRule(t *testing.T, f *policyRESTFixture, profileName, id string, tools []string, argPath, matcherJSON string) {
	t.Helper()
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			p := doc.Profiles[profileName]
			var m policydoc.Matcher
			if err := json.Unmarshal([]byte(matcherJSON), &m); err != nil {
				return runtime.ChangeHint{}, err
			}
			rules := []policydoc.Rule{}
			if p.Rules != nil {
				rules = append(rules, *p.Rules...)
			}
			rules = append(rules, policydoc.Rule{ID: id, Effect: policydoc.EffectRequire, Tools: tools, Args: map[string]policydoc.Matcher{argPath: m}})
			p.Rules = &rules
			doc.Profiles[profileName] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: profileName}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
}

// Spec 149 T059 remainder (FR-023): explain with sample arguments names the
// deciding rule; omitted arguments differ from {}; nothing is written.
func TestPolicyExplain_SampleArguments(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)

	explain := func(body map[string]any) map[string]any {
		t.Helper()
		code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "", body, "")
		require.Equal(t, http.StatusOK, code, out)
		call, ok := dataOf(out)["call"].(map[string]any)
		require.True(t, ok, "call view missing: %v", out)
		return call
	}
	before, err := f.rt.StorageManager().CountActivities()
	require.NoError(t, err)

	// No arguments: the answer depends on them.
	call := explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_issues"})
	assert.Equal(t, "depends_on_arguments", call["decision"])
	assert.Equal(t, false, call["arguments_given"])
	assert.Equal(t, []any{"acme-only"}, call["other_matching_rules"])

	// {} is a call with no arguments: the requirement fails.
	call = explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{}})
	assert.Equal(t, "refused", call["decision"])
	assert.Equal(t, "policy", call["gate"])
	assert.Equal(t, policydoc.ReasonRequirementFailed, call["reason"])
	assert.Equal(t, "acme-only", call["rule"].(map[string]any)["id"])
	assert.Equal(t, "repo", call["rule"].(map[string]any)["argument"])
	assert.EqualValues(t, f.head(), call["revision"])

	// Matching arguments pass.
	call = explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{"repo": "acme/web"}})
	assert.Equal(t, "allowed", call["decision"])
	assert.Equal(t, true, call["arguments_given"])

	// The values never come back.
	call = explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{"repo": "evil/secret-repo-name"}})
	raw, _ := json.Marshal(call)
	assert.NotContains(t, string(raw), "secret-repo-name")

	// Not an object.
	code, _ := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "", map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": []any{1}}, "")
	assert.Equal(t, http.StatusBadRequest, code)

	// No side effects: no activity row.
	after, err := f.rt.StorageManager().CountActivities()
	require.NoError(t, err)
	assert.Equal(t, before, after, "explain must write nothing")

	// A candidate document decides with its own rules.
	doc, err := policydoc.Clone(f.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	p := doc.Profiles["work-full"]
	p.Rules = &[]policydoc.Rule{}
	doc.Profiles["work-full"] = p
	call = explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{}, "document": doc})
	assert.Equal(t, "allowed", call["decision"])
}

// Gates outside the policy are named (T106): a quarantined server refuses
// whatever the arguments.
func TestEvaluateCall_NamesTheGate(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)
	ev, err := f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: "work-full"})
	require.NoError(t, err)
	compiled := f.rt.PolicySnapshot().Compiled

	ce := ev.EvaluateCall(compiled, "github", "list_issues", map[string]any{"repo": "acme/web"})
	assert.True(t, ce.Callable, "%+v", ce)
	ce = ev.EvaluateCall(compiled, "github", "list_issues", map[string]any{"repo": "other/x"})
	assert.False(t, ce.Callable)
	assert.Equal(t, CallGatePolicy, ce.Gate)

	// Tool approval held: refused by the approval gate even when the
	// arguments pass.
	require.NoError(t, f.proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{ServerName: "github", ToolName: "list_issues", Status: storage.ToolApprovalStatusPending}))
	ev, err = f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: "work-full"})
	require.NoError(t, err)
	ce = ev.EvaluateCall(compiled, "github", "list_issues", map[string]any{"repo": "acme/web"})
	assert.False(t, ce.Callable)
	assert.Equal(t, string(profile.StepToolApproval), ce.Gate)
}

// contracts/rest-api.md: POST /policy/explain answers {decision, step,
// reason, rule, other_matching_rules, revision} at the top level, beside the
// Spec 108 fields the Web UI reads (steps, verdict, first_failure, fixes).
func TestPolicyExplain_ContractFieldsBesideAccessExplanation(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)
	code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "",
		map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{}}, "")
	require.Equal(t, http.StatusOK, code, out)
	d := dataOf(out)
	for _, k := range []string{"steps", "verdict", "first_failure", "fixes", "call"} {
		assert.Contains(t, d, k)
	}
	assert.Equal(t, "refused", d["decision"])
	assert.Equal(t, policydoc.ReasonRequirementFailed, d["reason"])
	assert.NotEmpty(t, d["step"])
	assert.Equal(t, "acme-only", d["rule"].(map[string]any)["id"])
	assert.Contains(t, d, "other_matching_rules")
	assert.EqualValues(t, f.head(), d["revision"])
}

// Review round 1: an unconditional deny decides without arguments; an
// unknown tool is refused, never allowed; a gate other than the policy is
// the step and names no rule.
func TestPolicyExplain_UnconditionalDenyUnknownToolAndGates(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			p := doc.Profiles["work-full"]
			rules := []policydoc.Rule{}
			if p.Rules != nil {
				rules = append(rules, *p.Rules...)
			}
			rules = append(rules, policydoc.Rule{ID: "no-issues", Effect: policydoc.EffectDeny, Tools: []string{"github:create_issue"}})
			p.Rules = &rules
			doc.Profiles["work-full"] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "work-full"}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())

	explain := func(body map[string]any) map[string]any {
		t.Helper()
		code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "", body, "")
		require.Equal(t, http.StatusOK, code, out)
		return dataOf(out)
	}
	d := explain(map[string]any{"subject": "profile:work-full", "tool": "github:create_issue"})
	assert.Equal(t, "refused", d["decision"])
	assert.Equal(t, "no-issues", d["rule"].(map[string]any)["id"])
	assert.Equal(t, policydoc.ReasonDeniedByRule, d["reason"])

	d = explain(map[string]any{"subject": "profile:work-full", "tool": "github:list_isssues", "arguments": map[string]any{}})
	assert.Equal(t, "refused", d["decision"], "an unknown tool is never allowed")
	assert.Equal(t, string(profile.StepToolApproval), d["step"])
	assert.Nil(t, d["rule"])
}

// Spec 149 slice 7b: explain names the ask rule of a call that is callable
// once a person approves it.
func TestPolicyExplain_AskRule(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureAsk}
			p := doc.Profiles["work-full"]
			p.Rules = &[]policydoc.Rule{{ID: "a-human-looks", Effect: policydoc.EffectAsk, Tools: []string{"github:list_issues"}}}
			doc.Profiles["work-full"] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "work-full"}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "",
		map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": map[string]any{}}, "")
	require.Equal(t, http.StatusOK, code, out)
	call := dataOf(out)["call"].(map[string]any)
	assert.Equal(t, "allowed", call["decision"])
	assert.Equal(t, policydoc.StepAsk, call["step"])
	assert.Equal(t, "a-human-looks", call["rule"].(map[string]any)["id"])
	assert.Equal(t, policydoc.EffectAsk, call["rule"].(map[string]any)["effect"])
}

// A regular agent token can never be asked (FR-052): explain says the call
// is refused with approval_unavailable at step ask, not allowed.
func TestPolicyExplain_AskRuleTokenUnavailable(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, f.rt.StorageManager().CreateAgentToken(auth.AgentToken{
		Name: "ask-bot", ProfilePin: "work-full", AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, raw, []byte("0123456789abcdef0123456789abcdef")))
	_, err = f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, f.head(),
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureAsk}
			p := doc.Profiles["work-full"]
			p.Rules = &[]policydoc.Rule{{ID: "a-human-looks", Effect: policydoc.EffectAsk, Tools: []string{"github:list_issues"}}}
			doc.Profiles["work-full"] = p
			doc.Bindings = append(doc.Bindings, policydoc.Binding{Subject: policydoc.Subject{Token: "ask-bot"}, Profile: "work-full"})
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "work-full"}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "",
		map[string]any{"subject": "token:ask-bot", "tool": "github:list_issues", "arguments": map[string]any{}}, "")
	require.Equal(t, http.StatusOK, code, out)
	call := dataOf(out)["call"].(map[string]any)
	assert.Equal(t, "refused", call["decision"], out)
	assert.Equal(t, policydoc.StepAsk, call["step"])
	assert.Equal(t, policydoc.ReasonApprovalUnavailable, call["reason"])
	assert.Equal(t, "a-human-looks", call["rule"].(map[string]any)["id"])
}

// A listed client with no live stored credential connects keyless or with
// the admin key and is never asked (codex review round 2).
func TestExplainSubjectAskable(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	p := f.proxy
	client := func(id string, st profile.CredentialState) profile.AccessSubject {
		return profile.AccessSubject{Kind: profile.AccessSubjectClient, ClientID: id, CredentialState: st}
	}
	assert.False(t, p.explainSubjectAskable(client("codex", "")), "no credential record")
	assert.True(t, p.explainSubjectAskable(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: "work-full"}))
	assert.False(t, p.explainSubjectAskable(profile.AccessSubject{Kind: profile.AccessSubjectToken, TokenName: "x"}))
	assert.False(t, p.explainSubjectAskable(profile.AccessSubject{Kind: profile.AccessSubjectAnonymous}))
	assert.False(t, p.explainSubjectAskable(client("codex", profile.CredentialStateAdminKey)))
	assert.False(t, p.explainSubjectAskable(client("cursor", profile.CredentialStateClient)), "not on the list")
	assert.True(t, p.explainSubjectAskable(client("codex", profile.CredentialStateClient)))

	raw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, f.rt.StorageManager().CreateAgentToken(auth.AgentToken{
		Name: auth.ClientTokenName("codex"), Kind: auth.KindClient, ClientID: "codex", ProfileMode: auth.ProfileModeLocked, AllowedServers: []string{"*"},
		Permissions: []string{auth.PermRead}, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, raw, []byte("0123456789abcdef0123456789abcdef")))
	assert.True(t, p.explainSubjectAskable(client("codex", "")), "live credential record")
}

// Spec 149 T154 (SC-008): the refusal a caller gets names the rule and the
// revision, and POST /policy/explain with the same arguments names the same
// rule and revision. Real call through a token, real explain route.
func TestPolicyExplain_NamesTheRuleOfTheRealRefusal(t *testing.T) {
	f := newPolicyRESTFixture(t, nil)
	indexEnforcementMatrixFixtureTools(t, f.proxy)
	addRequireRule(t, f, "work-full", "acme-only", []string{"github:list_issues"}, "repo", `{"glob": "acme/*"}`)
	f.mint("caller", "work-full")
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	ctx := f.tokenDispatchCtx(t, "caller")
	args := map[string]any{"repo": "other/x"}

	text, isErr := suggestCall(t, f, ctx, "github:list_issues", args)
	require.True(t, isErr, text)
	assert.Contains(t, text, `"acme-only"`)
	assert.Contains(t, text, fmt.Sprintf("policy revision %d,", f.head()))

	code, out := f.req(http.MethodPost, "/api/v1/policy/explain", restV3AdminKey, "",
		map[string]any{"subject": "profile:work-full", "tool": "github:list_issues", "arguments": args}, "")
	require.Equal(t, http.StatusOK, code, out)
	call, ok := dataOf(out)["call"].(map[string]any)
	require.True(t, ok, out)
	assert.Equal(t, "refused", call["decision"])
	assert.Equal(t, "acme-only", call["rule"].(map[string]any)["id"])
	assert.EqualValues(t, f.head(), call["revision"])
}
