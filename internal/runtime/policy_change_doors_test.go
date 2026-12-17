package runtime

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T154 (SC-012), door by door: on every door that can change the
// policy in force, an applied write leaves exactly one policy_change row
// (outcome applied, the door's own label) and a rejected attempt exactly one
// row with outcome rejected. The write-with-ops doors are the four surfaces of
// the submit funnel; the legacy Spec 108 doors are the same four surfaces
// through MutateConfig.
func TestPolicyChangeActivity_EveryDoorOneRow(t *testing.T) {
	g := newSlice3Rig(t)
	count := func() int { return len(policyChangeRows(t, g)) }

	for _, door := range []string{PolicySourceREST, PolicySourceCLI, PolicySourceMCP, PolicySourceUI} {
		t.Run("submit/"+door, func(t *testing.T) {
			before, base := count(), headRev(g)
			_, err := submitOps(g, adminCaller(), door, base, denyOp("ro", "d-"+door, "a:"+door))
			require.NoError(t, err)
			require.Equal(t, before+1, count(), "applied: one row")
			r := lastRow(t, g)
			assert.Equal(t, storage.PolicyChangeApplied, r.PolicyChange.Outcome)
			assert.Equal(t, door, r.PolicyChange.Door)

			// The same base again is stale.
			_, err = submitOps(g, adminCaller(), door, base, denyOp("ro", "e-"+door, "a:"+door))
			require.Error(t, err)
			require.Equal(t, before+2, count(), "rejected: one row")
			r = lastRow(t, g)
			assert.Equal(t, storage.PolicyChangeRejected, r.PolicyChange.Outcome)
			assert.Equal(t, door, r.PolicyChange.Door)
		})
	}

	surfaces := map[string]profile.Surface{
		PolicySourceREST: profile.SurfaceAPI, PolicySourceCLI: profile.SurfaceCLI,
		PolicySourceMCP: profile.SurfaceMCP, PolicySourceUI: profile.SurfaceWeb,
	}
	for door, surface := range surfaces {
		t.Run("legacy/"+door, func(t *testing.T) {
			before := count()
			name := fmt.Sprintf("legacy-%s", door)
			_, _, err := g.rt.MutateConfig(context.Background(), Actor{Kind: "api_key", Surface: surface},
				func(d *config.Config) (ChangeHint, error) {
					d.Profiles = append(d.Profiles, config.ProfileConfig{Name: name, Servers: []string{"a"}})
					return ChangeHint{}, nil
				}, TokenRewrite{})
			require.NoError(t, err)
			require.Equal(t, before+1, count(), "applied: one row")
			r := lastRow(t, g)
			assert.Equal(t, storage.PolicyChangeApplied, r.PolicyChange.Outcome)
			assert.Equal(t, door, r.PolicyChange.Door)
		})
	}
}
