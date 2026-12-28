package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 T054: the `policy` MCP tool.

// policyToolFixture is the profiles-tool fixture (policy in force since the
// first start) with a helper to call the `policy` tool.
type policyToolFixture struct {
	*profilesToolFixture
}

func newPolicyToolFixture(t *testing.T, configure func(*config.Config)) *policyToolFixture {
	t.Helper()
	f := newProfilesToolFixture(t, configure)
	f.proxy.profilesUnclassifiedForTest = false
	return &policyToolFixture{f}
}

func (f *policyToolFixture) callPolicy(ctx context.Context, args map[string]any) (map[string]any, bool, string) {
	f.t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = policyToolName
	req.Params.Arguments = args
	res, err := f.proxy.handlePolicy(ctx, req)
	require.NoError(f.t, err)
	text := resultText(f.t, res)
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		return nil, res.IsError, text
	}
	return out, res.IsError, text
}

func (f *policyToolFixture) head() uint64 { return f.rt.PolicySnapshot().Revision }

// grant gives profile capabilities.policy: propose through the admin REST
// door of the runtime.
func (f *policyToolFixture) grant(profile string) {
	f.t.Helper()
	f.edit(profile, func(p *policydoc.Profile) {
		p.Capabilities = &policydoc.Capabilities{Policy: policydoc.PolicyCapabilityPropose}
	})
}

// edit changes one profile through the same door.
func (f *policyToolFixture) edit(profile string, change func(*policydoc.Profile), requires ...string) {
	f.t.Helper()
	snap := f.rt.PolicySnapshot()
	doc, err := policydoc.Clone(snap.Document)
	require.NoError(f.t, err)
	p := doc.Profiles[profile]
	change(&p)
	doc.Requires = append(doc.Requires, requires...)
	doc.Profiles[profile] = p
	_, err = f.rt.SubmitPolicy(context.Background(), runtime.PolicySubmission{
		Caller: runtime.PolicyCaller{Admin: true, Actor: runtime.Actor{Kind: "api_key"}},
		Door:   runtime.PolicySourceREST, Base: snap.Revision, Document: doc,
	})
	require.NoError(f.t, err)
}

// agentCtx is an MCP request from an agent token pinned to profile.
func policyAgentCtx(profile, name string) context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: name, TokenPrefix: "mcp_agt_" + name,
		ProfilePin: profile, CredentialKind: auth.CredentialKindAgentToken,
		CredentialID: "token:" + name + "@1",
	})
}

func policyToolNames(tools []mcp.Tool) map[string]bool {
	out := map[string]bool{}
	for _, t := range tools {
		out[t.Name] = true
	}
	return out
}

func denyRuleOp(profile, id, tool string) map[string]any {
	return map[string]any{"op": "add", "profile": profile, "id": id, "rule": map[string]any{"effect": "deny", "tools": []any{tool}}}
}

func allowRuleOp(profile, id, tool string) map[string]any {
	return map[string]any{"op": "add", "profile": profile, "id": id, "rule": map[string]any{"effect": "allow", "tools": []any{tool}}}
}

func TestPolicyTool_VisibleToAdminsAndProposersOnly(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	all := []mcp.Tool{buildPolicyTool(), {Name: "retrieve_tools"}}

	assert.True(t, policyToolNames(f.proxy.filterPolicyTool(apiKeyCtx(), all))[policyToolName], "admin sees it")
	assert.False(t, policyToolNames(f.proxy.filterPolicyTool(policyAgentCtx("work-readonly", "a1"), all))[policyToolName], "no capability, no tool")

	f.grant("work-readonly")
	assert.True(t, policyToolNames(f.proxy.filterPolicyTool(policyAgentCtx("work-readonly", "a1"), all))[policyToolName], "proposer sees it")
	assert.False(t, policyToolNames(f.proxy.filterPolicyTool(policyAgentCtx("work-full", "a2"), all))[policyToolName], "another profile's token does not")

	// The handler refuses the same way (the filter is re-run at tools/call).
	_, isErr, text := f.callPolicy(policyAgentCtx("work-full", "a2"), map[string]any{"operation": "read"})
	assert.True(t, isErr)
	assert.Equal(t, policyUnknownToolText, text)

	// An anonymous session never proposes, whatever its profile.
	_, isErr, _ = f.callPolicy(unconfinedAnonymousCtx(), map[string]any{"operation": "read"})
	assert.True(t, isErr)
}

func TestPolicyTool_ReadSchemaValidateDiff(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	out, isErr, text := f.callPolicy(apiKeyCtx(), map[string]any{"operation": "read"})
	require.False(t, isErr, text)
	assert.EqualValues(t, f.head(), out["revision"])
	assert.NotNil(t, out["document"])

	_, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "schema"})
	require.False(t, isErr, text)
	assert.Contains(t, text, "mcpproxy.policy/v1")

	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "validate", "ops": []any{denyRuleOp("work-full", "d1", "x:y")}})
	require.False(t, isErr, text)
	assert.Equal(t, true, out["valid"])

	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "validate", "ops": []any{map[string]any{"op": "remove", "profile": "work-full", "id": "nope"}}})
	require.False(t, isErr, text)
	assert.Equal(t, false, out["valid"])

	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "diff", "ops": []any{denyRuleOp("work-full", "d1", "x:y")}})
	require.False(t, isErr, text)
	assert.Equal(t, policydoc.LabelNarrowing, out["label"])

	// A proposer reads only its own profile and may not read the full view.
	f.grant("work-readonly")
	ctx := policyAgentCtx("work-readonly", "a1")
	out, isErr, text = f.callPolicy(ctx, map[string]any{"operation": "read"})
	require.False(t, isErr, text)
	assert.Equal(t, "work-readonly", out["profile"])
	assert.Nil(t, out["document"])
	assert.NotContains(t, text, `"bindings"`)
	assert.NotContains(t, text, "work-full\":{")
	_, isErr, _ = f.callPolicy(ctx, map[string]any{"operation": "read", "view": "full"})
	assert.True(t, isErr)
	// Nor send a whole document.
	_, isErr, _ = f.callPolicy(ctx, map[string]any{"operation": "validate", "document": map[string]any{"version": "mcpproxy.policy/v1"}})
	assert.True(t, isErr)
}

func TestPolicyTool_SubmitFromAdminWideningBecomesProposal(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	base := f.head()

	out, isErr, text := f.callPolicy(apiKeyCtx(), map[string]any{
		"operation": "submit", "base_revision": float64(base), "ops": []any{allowRuleOp("work-readonly", "a1", "x:y")},
	})
	require.False(t, isErr, text)
	require.NotEmpty(t, out["proposal"], text)
	assert.Equal(t, base, f.head(), "a proposal changes nothing")

	// Narrowing applies.
	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{
		"operation": "submit", "base_revision": float64(base), "ops": []any{denyRuleOp("work-readonly", "d1", "x:y")},
	})
	require.False(t, isErr, text)
	assert.EqualValues(t, base+1, out["applied"], text)

	// A stale base is a conflict naming the current revision.
	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{
		"operation": "submit", "base_revision": float64(base), "ops": []any{denyRuleOp("work-readonly", "d2", "x:z")},
	})
	require.True(t, isErr, text)
	assert.Equal(t, "revision_conflict", out["code"])
	assert.EqualValues(t, base+1, out["current_revision"])

	// proposal_status lists it.
	out, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "proposal_status"})
	require.False(t, isErr, text)
	assert.Len(t, out["proposals"], 1)
}

func TestPolicyTool_ScopedProposerOwnProfileOnly(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	f.grant("work-readonly")
	ctx := policyAgentCtx("work-readonly", "a1")
	base := f.head()

	out, isErr, text := f.callPolicy(ctx, map[string]any{
		"operation": "submit", "base_revision": float64(base), "ops": []any{denyRuleOp("work-full", "d1", "x:y")},
	})
	require.True(t, isErr, text)
	assert.Equal(t, "policy_forbidden", out["code"])

	out, isErr, text = f.callPolicy(ctx, map[string]any{
		"operation": "submit", "base_revision": float64(base), "ops": []any{allowRuleOp("work-readonly", "a1", "x:y")},
	})
	require.False(t, isErr, text)
	id, _ := out["proposal"].(string)
	require.NotEmpty(t, id)

	// It sees its own proposal, another token does not.
	_, isErr, text = f.callPolicy(ctx, map[string]any{"operation": "proposal_status", "id": id})
	require.False(t, isErr, text)
	_, isErr, _ = f.callPolicy(policyAgentCtx("work-readonly", "a2"), map[string]any{"operation": "proposal_status", "id": id})
	assert.True(t, isErr)
}

func TestPolicyTool_GlobalGatesBlockSubmit(t *testing.T) {
	for _, gate := range []struct {
		name string
		set  func(*config.Config)
		msg  string
	}{
		{"read_only_mode", func(c *config.Config) { c.ReadOnlyMode = true }, "Operation not allowed in read-only mode"},
		{"disable_management", func(c *config.Config) { c.DisableManagement = true }, "Server management is disabled for security"},
	} {
		t.Run(gate.name, func(t *testing.T) {
			f := newPolicyToolFixture(t, gate.set)
			base := f.head()
			out, isErr, text := f.callPolicy(apiKeyCtx(), map[string]any{
				"operation": "submit", "base_revision": float64(base), "ops": []any{denyRuleOp("work-full", "d1", "x:y")},
			})
			require.True(t, isErr, text)
			assert.Equal(t, gate.msg, out["error"])
			assert.Equal(t, base, f.head())
			// Reads still work.
			_, isErr, text = f.callPolicy(apiKeyCtx(), map[string]any{"operation": "read"})
			assert.False(t, isErr, text)
		})
	}
}

func TestPolicyTool_DescriptionExplainsProposals(t *testing.T) {
	d := buildPolicyTool().Description
	assert.Contains(t, d, "proposal")
	assert.Contains(t, d, "mcpproxy policy proposals approve")
}

func TestResolveProfileV3_CarriesPolicyCapability(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	ctx := policyAgentCtx("work-readonly", "a1")
	assert.Equal(t, "", f.proxy.ResolveProfileV3(ctx, nil).PolicyCapability, "off by default")
	f.grant("work-readonly")
	assert.Equal(t, policydoc.PolicyCapabilityPropose, f.proxy.ResolveProfileV3(ctx, nil).PolicyCapability)
}
