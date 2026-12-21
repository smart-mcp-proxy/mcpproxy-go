package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 FR-018 (review round 3): a Spec 108 write checks the binding
// guard against the document it commits, so a renamed profile keeps its
// conditional rules in the comparison.
func TestLegacyWrite_GuardSeesCandidateRules(t *testing.T) {
	g := newPolicyRig(t, nil)
	_, err := g.rt.MutatePolicy(context.Background(), Actor{Kind: "api_key"}, PolicySourceREST, g.rt.PolicySnapshot().Revision,
		func(doc *policy.Document) (ChangeHint, error) {
			doc.Requires = append(doc.Requires, policy.FeatureArgs)
			p := doc.Profiles["ro"]
			rules := []policy.Rule{}
			if p.Rules != nil {
				rules = append(rules, *p.Rules...)
			}
			rules = append(rules, policy.Rule{ID: "only-acme", Effect: policy.EffectRequire, Tools: []string{"a:*"},
				Args: map[string]policy.Matcher{"repo": {Glob: strPtr("acme/*")}}})
			p.Rules = &rules
			doc.Profiles["ro"] = p
			return ChangeHint{Kind: profile.ChangeUpdate, Profile: "ro"}, nil
		})
	require.NoError(t, err)

	rec := &recordingGuard{}
	g.rt.SetBindingGuard(rec)
	_, _, err = g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		for i := range d.Profiles {
			if d.Profiles[i].Name == "ro" {
				d.Profiles[i].Name = "ro2"
			}
		}
		return ChangeHint{Kind: profile.ChangeRename, Profile: "ro2", PreviousProfile: "ro"}, nil
	}, TokenRewrite{From: "ro", To: "ro2"})
	require.NoError(t, err)
	require.NotNil(t, rec.candidate.Policy, "the guard compares the candidate document's rules")
	rules := policy.ApplicableRules(rec.candidate.Policy, "ro2", "a", "push", profile.TierRead)
	require.Len(t, rules, 1)
	require.Equal(t, "only-acme", rules[0].ID)
}

func strPtr(s string) *string { return &s }
