package runtime

import (
	"context"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 3 test helpers.

func adminCaller() PolicyCaller {
	return PolicyCaller{Admin: true, Actor: Actor{Kind: "api_key"}}
}

// proposerCaller is a scoped caller whose effective profile is profile.
func proposerCaller(profile, credentialID string) PolicyCaller {
	return PolicyCaller{Profile: profile, Actor: Actor{Kind: "agent_token", Name: "agent", CredentialID: credentialID}}
}

// grantPropose gives a profile capabilities.policy: propose by a hand edit.
func grantPropose(t *testing.T, g *policyRig, profile string) {
	t.Helper()
	editPolicyFile(t, g.rt, func(doc *policy.Document) {
		p := doc.Profiles[profile]
		c := policy.Capabilities{}
		if p.Capabilities != nil {
			c = *p.Capabilities
		}
		c.Policy = policy.PolicyCapabilityPropose
		p.Capabilities = &c
		doc.Profiles[profile] = p
	})
}

func headRev(g *policyRig) uint64 { return g.rt.PolicySnapshot().Revision }

func denyOp(profile, id, tool string) policy.RuleOp {
	return policy.RuleOp{Op: policy.RuleOpAdd, Profile: profile, ID: id, Rule: &policy.Rule{Effect: policy.EffectDeny, Tools: []string{tool}}}
}

func allowOp(profile, id, tool string) policy.RuleOp {
	return policy.RuleOp{Op: policy.RuleOpAdd, Profile: profile, ID: id, Rule: &policy.Rule{Effect: policy.EffectAllow, Tools: []string{tool}}}
}

func submitOps(g *policyRig, caller PolicyCaller, door string, base uint64, ops ...policy.RuleOp) (*PolicyOutcome, error) {
	return g.rt.SubmitPolicy(context.Background(), PolicySubmission{Caller: caller, Door: door, Base: base, Ops: ops})
}

// policyChangeRows returns the policy_change rows, oldest first.
func policyChangeRows(t *testing.T, g *policyRig) []*storage.ActivityRecord {
	t.Helper()
	rows, _, err := g.rt.StorageManager().ListActivities(storage.ActivityFilter{Types: []string{string(storage.ActivityTypePolicyChange)}, Limit: 1000})
	require.NoError(t, err)
	out := make([]*storage.ActivityRecord, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		out = append(out, rows[i])
	}
	return out
}

// newSlice3Rig is a policy rig whose profiles are not legacy (they have a
// rule list), so a first rule added to them is a plain narrowing.
func newSlice3Rig(t *testing.T) *policyRig {
	return newPolicyRig(t, func(cfg *config.Config) {
		for i := range cfg.Profiles {
			cfg.Profiles[i].Tools = &config.ProfileToolRules{}
		}
	})
}
