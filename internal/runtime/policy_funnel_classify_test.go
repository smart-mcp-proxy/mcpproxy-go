package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// T048 door test (FR-031, FR-032, FR-033, SC-004).

// wideningDocEdits are whole-document widening changes an administrator
// submits through MCP: each must become a proposal.
var wideningDocEdits = map[string]func(doc *policy.Document){
	"add server": func(d *policy.Document) {
		p := d.Profiles["ro"]
		p.Servers = append(p.Servers, "b")
		d.Profiles["ro"] = p
	},
	"add profile":      func(d *policy.Document) { d.Profiles["new"] = policy.Profile{Servers: []string{"a"}} },
	"remove deny rule": func(d *policy.Document) { p := d.Profiles["full"]; p.Rules = &[]policy.Rule{}; d.Profiles["full"] = p },
	"add binding": func(d *policy.Document) {
		d.Bindings = append(d.Bindings, policy.Binding{Subject: policy.Subject{Token: "t9"}, Profile: "ro"})
	},
	"set classify": func(d *policy.Document) {
		p := d.Profiles["ro"]
		p.Classify = map[string]string{"a:x": "read"}
		d.Profiles["ro"] = p
	},
	"set unannotated": func(d *policy.Document) { p := d.Profiles["ro"]; p.Unannotated = "as_read"; d.Profiles["ro"] = p },
	"add allow rule": func(d *policy.Document) {
		p := d.Profiles["full"]
		r := append(p.RuleList(), policy.Rule{ID: "al", Effect: "allow", Tools: []string{"b:*"}})
		p.Rules = &r
		d.Profiles["full"] = p
	},
	"turn on propose": func(d *policy.Document) {
		p := d.Profiles["ro"]
		p.Capabilities = &policy.Capabilities{Policy: "propose"}
		d.Profiles["ro"] = p
	},
	"max_tier no unann": func(d *policy.Document) { p := d.Profiles["full"]; p.MaxTier = "read"; d.Profiles["full"] = p },
}

func policyRigWithRule(t *testing.T) *policyRig {
	g := newSlice3Rig(t)
	_, err := submitOps(g, adminCaller(), PolicySourceREST, headRev(g), denyOp("full", "no-b", "b:danger"))
	require.NoError(t, err)
	return g
}

func TestPolicyDoors_AdminWideningThroughMCPBecomesProposal(t *testing.T) {
	for name, edit := range wideningDocEdits {
		t.Run(name, func(t *testing.T) {
			g := policyRigWithRule(t)
			before := g.rt.PolicySnapshot()
			doc, err := cloneDocument(before.Document)
			require.NoError(t, err)
			edit(doc)
			out, err := g.rt.SubmitPolicy(context.Background(), PolicySubmission{
				Caller: adminCaller(), Door: PolicySourceMCP, Base: before.Revision, Document: doc,
			})
			require.NoError(t, err)
			require.NotNil(t, out.Proposal, "a widening MCP submit is a proposal")
			assert.Nil(t, out.Revision)
			assert.Equal(t, policy.LabelWidening, out.Label)
			assert.Equal(t, before.Hash, g.rt.PolicySnapshot().Hash, "nothing changed in force")
		})
	}
}

func TestPolicyDoors_AdminWideningThroughRESTApplies(t *testing.T) {
	g := policyRigWithRule(t)
	out, err := submitOps(g, adminCaller(), PolicySourceREST, headRev(g), allowOp("full", "al", "b:*"))
	require.NoError(t, err)
	require.NotNil(t, out.Revision)
	assert.Equal(t, policy.LabelWidening, out.Label)
	assert.Equal(t, policy.LabelWidening, out.Revision.Label)
}

func TestPolicyDoors_NarrowingThroughMCPApplies(t *testing.T) {
	g := policyRigWithRule(t)
	out, err := submitOps(g, adminCaller(), PolicySourceMCP, headRev(g), denyOp("ro", "d", "a:x"))
	require.NoError(t, err)
	require.NotNil(t, out.Revision)
	assert.Equal(t, policy.LabelNarrowing, out.Label)
}

func TestPolicyDoors_ScopedProposer(t *testing.T) {
	g := policyRigWithRule(t)
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")

	// Narrowing rule op on its own profile: applies.
	out, err := submitOps(g, me, PolicySourceREST, headRev(g), denyOp("ro", "mine", "a:x"))
	require.NoError(t, err)
	require.NotNil(t, out.Revision)

	// Widening rule op on its own profile, on any door: proposal.
	for _, door := range []string{PolicySourceREST, PolicySourceCLI, PolicySourceMCP, PolicySourceUI} {
		hash := g.rt.PolicySnapshot().Hash
		out, err = submitOps(g, me, door, headRev(g), allowOp("ro", "w-"+door, "a:*"))
		require.NoError(t, err, door)
		require.NotNil(t, out.Proposal, door)
		assert.Equal(t, hash, g.rt.PolicySnapshot().Hash, door)
	}

	// Everything else is refused: another profile, a whole document.
	_, err = submitOps(g, me, PolicySourceREST, headRev(g), denyOp("full", "x", "a:x"))
	assert.True(t, errors.Is(err, ErrPolicyForbidden), "op on another profile: %v", err)
	_, err = submitOps(g, me, PolicySourceREST, headRev(g), denyOp("ro", "y", "a:y"), denyOp("full", "x", "a:x"))
	assert.True(t, errors.Is(err, ErrPolicyForbidden), "one foreign op refuses the whole patch")
	doc, _ := cloneDocument(g.rt.PolicySnapshot().Document)
	_, err = g.rt.SubmitPolicy(context.Background(), PolicySubmission{Caller: me, Door: PolicySourceREST, Base: headRev(g), Document: doc})
	assert.True(t, errors.Is(err, ErrPolicyForbidden), "whole document from a scoped caller")
}

func TestPolicyDoors_ScopedWithoutCapabilityIsRefused(t *testing.T) {
	g := policyRigWithRule(t)
	_, err := submitOps(g, proposerCaller("ro", "token:agent@1"), PolicySourceREST, headRev(g), denyOp("ro", "x", "a:x"))
	assert.True(t, errors.Is(err, ErrPolicyForbidden))
	_, err = submitOps(g, proposerCaller("", "token:agent@1"), PolicySourceREST, headRev(g), denyOp("ro", "x", "a:x"))
	assert.True(t, errors.Is(err, ErrPolicyForbidden), "no effective profile, no capability")
}

// A scoped proposer's widening never takes effect: SC-004 over the
// classifier's own widening table, as rule operations it is allowed to send.
func TestPolicyDoors_ProposerWideningNeverApplies(t *testing.T) {
	g := policyRigWithRule(t)
	grantPropose(t, g, "full")
	me := proposerCaller("full", "token:agent@1")
	cases := map[string][]policy.RuleOp{
		"add allow":    {allowOp("full", "al", "b:*")},
		"remove deny":  {{Op: policy.RuleOpRemove, Profile: "full", ID: "no-b"}},
		"edit deny":    {{Op: policy.RuleOpReplace, Profile: "full", ID: "no-b", Rule: &policy.Rule{Effect: "deny", Tools: []string{"b:other"}}}},
		"deny->allow":  {{Op: policy.RuleOpReplace, Profile: "full", ID: "no-b", Rule: &policy.Rule{Effect: "allow", Tools: []string{"b:danger"}}}},
		"mixed patch":  {denyOp("full", "n1", "a:z"), allowOp("full", "al2", "b:*")},
		"remove+allow": {{Op: policy.RuleOpRemove, Profile: "full", ID: "no-b"}, allowOp("full", "al3", "a:*")},
	}
	for name, ops := range cases {
		hash := g.rt.PolicySnapshot().Hash
		out, err := submitOps(g, me, PolicySourceREST, headRev(g), ops...)
		require.NoError(t, err, name)
		require.NotNil(t, out.Proposal, name)
		assert.Equal(t, hash, g.rt.PolicySnapshot().Hash, name)
	}
}
