package runtime

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// T056 (FR-024, SC-012): one policy_change row per attempt.

func lastRow(t *testing.T, g *policyRig) *storage.ActivityRecord {
	t.Helper()
	rows := policyChangeRows(t, g)
	require.NotEmpty(t, rows)
	return rows[len(rows)-1]
}

func TestPolicyChangeActivity_EveryAttempt(t *testing.T) {
	g := newSlice3Rig(t)

	// The migration.
	rows := policyChangeRows(t, g)
	require.Len(t, rows, 1, "the migration has one row")
	assert.Equal(t, PolicySourceMigration, rows[0].PolicyChange.Door)
	assert.Equal(t, storage.PolicyChangeApplied, rows[0].PolicyChange.Outcome)
	assert.Equal(t, headRev(g), rows[0].PolicyChange.Revision)
	assert.True(t, storage.IsAdminOnlyActivityType(rows[0].Type))

	count := func() int { return len(policyChangeRows(t, g)) }
	n := count()

	// An applied write.
	base := headRev(g)
	out, err := submitOps(g, adminCaller(), PolicySourceREST, base, denyOp("ro", "d1", "a:x"))
	require.NoError(t, err)
	require.Equal(t, n+1, count())
	r := lastRow(t, g).PolicyChange
	assert.Equal(t, storage.PolicyChangeApplied, r.Outcome)
	assert.Equal(t, PolicySourceREST, r.Door)
	assert.Equal(t, base, r.Base)
	assert.Equal(t, out.Revision.ID, r.Revision)
	assert.Equal(t, policy.LabelNarrowing, r.Label)
	assert.Contains(t, string(r.Summary), "ro/d1")
	assert.Equal(t, "api_key", r.ActorKind)
	n++

	// A rejected write (stale base).
	_, err = submitOps(g, adminCaller(), PolicySourceREST, base, denyOp("ro", "d2", "a:y"))
	require.Error(t, err)
	require.Equal(t, n+1, count())
	r = lastRow(t, g).PolicyChange
	assert.Equal(t, storage.PolicyChangeRejected, r.Outcome)
	assert.NotEmpty(t, r.Error)
	n++

	// A rejected write (invalid).
	_, err = submitOps(g, adminCaller(), PolicySourceREST, headRev(g), policy.RuleOp{Op: "add", Profile: "ro", ID: "bad", Rule: &policy.Rule{Effect: "deny"}})
	require.Error(t, err)
	require.Equal(t, n+1, count())
	assert.Equal(t, storage.PolicyChangeRejected, lastRow(t, g).PolicyChange.Outcome)
	n++

	// A rollback.
	_, err = g.rt.RollbackPolicy(context.Background(), adminCaller(), PolicySourceREST, headRev(g), base)
	require.NoError(t, err)
	require.Equal(t, n+1, count())
	assert.Equal(t, PolicySourceRollback, lastRow(t, g).PolicyChange.Door)
	n++

	// A proposal created, then approved.
	grantPropose(t, g, "ro")
	n++ // the hand edit has its own row
	require.Equal(t, n, count())
	assert.Equal(t, PolicySourceFile, lastRow(t, g).PolicyChange.Door, "a hand edit")
	assert.Equal(t, "file", lastRow(t, g).PolicyChange.ActorKind)
	me := proposerCaller("ro", "token:agent@1")
	p := proposeWidening(t, g, me, "w1")
	require.Equal(t, n+1, count())
	r = lastRow(t, g).PolicyChange
	assert.Equal(t, storage.PolicyChangeProposed, r.Outcome)
	assert.Equal(t, p.ID, r.ProposalID)
	assert.Zero(t, r.Revision)
	n++
	out, err = g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	require.NoError(t, err)
	require.Equal(t, n+1, count(), "an approval is one row: the revision it made")
	r = lastRow(t, g).PolicyChange
	assert.Equal(t, storage.PolicyChangeApproved, r.Outcome)
	assert.Equal(t, p.ID, r.ProposalID)
	assert.Equal(t, out.Revision.ID, r.Revision)
	n++

	// A proposal rejected.
	p2 := proposeWidening(t, g, me, "w2")
	n++
	_, err = g.rt.RejectPolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p2.ID, "")
	require.NoError(t, err)
	require.Equal(t, n+1, count())
	assert.Equal(t, storage.PolicyChangeRejectedProposal, lastRow(t, g).PolicyChange.Outcome)
	n++

	// A proposal gone stale: one row when it is found stale, not one per read.
	p3 := proposeWidening(t, g, me, "w3")
	n++
	_, err = submitOps(g, adminCaller(), PolicySourceREST, headRev(g), denyOp("full", "dd", "b:x"))
	require.NoError(t, err)
	n++
	_, _ = g.rt.GetPolicyProposal(adminCaller(), p3.ID)
	_, _ = g.rt.GetPolicyProposal(adminCaller(), p3.ID)
	require.Equal(t, n+1, count())
	assert.Equal(t, storage.PolicyChangeStale, lastRow(t, g).PolicyChange.Outcome)
	n++

	// A write through an existing door.
	_, _, err = g.rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
		d.Profiles = append(d.Profiles, config.ProfileConfig{Name: "extra", Servers: []string{"a"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	require.Equal(t, n+1, count())
	assert.Equal(t, storage.PolicyChangeApplied, lastRow(t, g).PolicyChange.Outcome)
	n++

	// An invalid file: one row, however often it is looked at.
	require.NoError(t, os.WriteFile(g.policyPath(), []byte("version: nope\n"), 0o600))
	_ = g.rt.ReloadPolicyFile()
	_ = g.rt.ReloadPolicyFile()
	require.Equal(t, n+1, count())
	r = lastRow(t, g).PolicyChange
	assert.Equal(t, storage.PolicyChangeInvalidFile, r.Outcome)
	assert.NotEmpty(t, r.Error)
}
