package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// T050 (FR-034, research R17): proposals.

func proposeWidening(t *testing.T, g *policyRig, me PolicyCaller, id string) *PolicyProposalView {
	t.Helper()
	out, err := submitOps(g, me, PolicySourceREST, headRev(g), allowOp(me.Profile, id, "a:*"))
	require.NoError(t, err)
	require.NotNil(t, out.Proposal)
	return out.Proposal
}

func TestPolicyProposals_StoredNothingInForce_ApproveApplies(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")
	hash := g.rt.PolicySnapshot().Hash
	p := proposeWidening(t, g, me, "w1")
	assert.Equal(t, PolicyProposalPending, p.State)
	assert.Equal(t, headRev(g), p.Base)
	assert.Equal(t, hash, g.rt.PolicySnapshot().Hash)

	// Only an administrator approves.
	_, err := g.rt.ApprovePolicyProposal(context.Background(), me, PolicySourceREST, p.ID, headRev(g))
	assert.True(t, errors.Is(err, ErrPolicyForbidden))

	out, err := g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	require.NoError(t, err)
	require.NotNil(t, out.Revision)
	assert.Equal(t, PolicySourceProposal, out.Revision.Source)
	rules := g.rt.PolicySnapshot().Document.Profiles["ro"].RuleList()
	require.Len(t, rules, 1)
	assert.Equal(t, "w1", rules[0].ID)

	got, err := g.rt.GetPolicyProposal(adminCaller(), p.ID)
	require.NoError(t, err)
	assert.Equal(t, PolicyProposalApproved, got.State)
	assert.Equal(t, out.Revision.ID, got.Applied)
	require.NotNil(t, got.ClosedBy)

	// A closed proposal cannot be approved again.
	_, err = g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	assert.True(t, errors.Is(err, ErrProposalClosed))
}

func TestPolicyProposals_StaleAfterAnyRevision_RebasePerRule(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")
	p := proposeWidening(t, g, me, "w1")

	// Any later revision makes it stale.
	_, err := submitOps(g, adminCaller(), PolicySourceREST, headRev(g), denyOp("full", "d", "b:x"))
	require.NoError(t, err)
	_, err = g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrProposalStale))
	got, err := g.rt.GetPolicyProposal(adminCaller(), p.ID)
	require.NoError(t, err)
	assert.Equal(t, PolicyProposalStale, got.State)

	// A per-rule proposal rebases onto the head and can then be approved.
	reb, err := g.rt.RebasePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID)
	require.NoError(t, err)
	assert.Equal(t, PolicyProposalPending, reb.State)
	assert.Equal(t, headRev(g), reb.Base)
	_, err = g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	require.NoError(t, err)
}

func TestPolicyProposals_ApproveWithStaleIfMatch(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	p := proposeWidening(t, g, proposerCaller("ro", "token:agent@1"), "w1")
	_, err := g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g)-1)
	assert.True(t, errors.Is(err, ErrPolicyConflict), "If-Match must be the head")
}

func TestPolicyProposals_WholeDocumentCannotRebase(t *testing.T) {
	g := newSlice3Rig(t)
	doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	p := doc.Profiles["ro"]
	p.Servers = append(p.Servers, "b")
	doc.Profiles["ro"] = p
	out, err := g.rt.SubmitPolicy(context.Background(), PolicySubmission{Caller: adminCaller(), Door: PolicySourceMCP, Base: headRev(g), Document: doc})
	require.NoError(t, err)
	require.NotNil(t, out.Proposal)
	_, err = submitOps(g, adminCaller(), PolicySourceREST, headRev(g), denyOp("full", "d", "b:x"))
	require.NoError(t, err)
	_, err = g.rt.RebasePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, out.Proposal.ID)
	assert.True(t, errors.Is(err, ErrProposalNotRebasable))
}

func TestPolicyProposals_RejectAndOwnership(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")
	other := proposerCaller("ro", "token:agent@2") // same name, re-created credential
	p := proposeWidening(t, g, me, "w1")

	mine, err := g.rt.ListPolicyProposals(me, "")
	require.NoError(t, err)
	require.Len(t, mine, 1)
	theirs, err := g.rt.ListPolicyProposals(other, "")
	require.NoError(t, err)
	assert.Empty(t, theirs, "a re-created credential with the same name does not own the proposal")
	_, err = g.rt.GetPolicyProposal(other, p.ID)
	assert.True(t, errors.Is(err, ErrProposalNotFound))

	_, err = g.rt.RejectPolicyProposal(context.Background(), me, PolicySourceREST, p.ID, "no")
	assert.True(t, errors.Is(err, ErrPolicyForbidden))
	rej, err := g.rt.RejectPolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, "not now")
	require.NoError(t, err)
	assert.Equal(t, PolicyProposalRejected, rej.State)
	_, err = g.rt.ApprovePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, p.ID, headRev(g))
	assert.True(t, errors.Is(err, ErrProposalClosed))
}

func TestPolicyProposals_ProposerRevoked(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	// A credential id that names no live record.
	p := proposeWidening(t, g, proposerCaller("ro", "token:gone@42"), "w1")
	got, err := g.rt.GetPolicyProposal(adminCaller(), p.ID)
	require.NoError(t, err)
	assert.True(t, got.ProposerRevoked, "the proposal shows that its proposer is revoked")

	// A grant id that names no grant: the same.
	p2 := proposeWidening(t, g, proposerCaller("ro", "grant:G-missing"), "w2")
	got, err = g.rt.GetPolicyProposal(adminCaller(), p2.ID)
	require.NoError(t, err)
	assert.True(t, got.ProposerRevoked)
}

func TestPolicyProposals_CapAndPrune(t *testing.T) {
	g := newSlice3Rig(t)
	sm := g.rt.StorageManager()
	now := time.Now().UTC()
	grantPropose(t, g, "ro")
	for i := 0; i < PolicyProposalsPendingCap; i++ {
		require.NoError(t, sm.PutPolicyProposal(&storage.PolicyProposal{
			ID: fmt.Sprintf("pp-fill%04d", i), Base: headRev(g), State: PolicyProposalPending, Created: now,
		}))
	}
	// A closed proposal older than 90 days is pruned on the next create.
	require.NoError(t, sm.PutPolicyProposal(&storage.PolicyProposal{
		ID: "pp-old", State: PolicyProposalRejected, Created: now.AddDate(0, 0, -200), Closed: now.AddDate(0, 0, -91),
	}))
	require.NoError(t, sm.PutPolicyProposal(&storage.PolicyProposal{
		ID: "pp-recent", State: PolicyProposalRejected, Created: now.AddDate(0, 0, -10), Closed: now.AddDate(0, 0, -5),
	}))
	_, err := submitOps(g, proposerCaller("ro", "token:agent@1"), PolicySourceREST, headRev(g), allowOp("ro", "w", "a:*"))
	assert.True(t, errors.Is(err, ErrProposalCapReached), "%v", err)

	old, err := sm.GetPolicyProposal("pp-old")
	require.NoError(t, err)
	assert.Nil(t, old, "closed 91 days ago: pruned")
	recent, err := sm.GetPolicyProposal("pp-recent")
	require.NoError(t, err)
	assert.NotNil(t, recent)
}

func TestPolicyProposals_ProposerSeesOnlyItsOps(t *testing.T) {
	g := newSlice3Rig(t)
	_, err := submitOps(g, adminCaller(), PolicySourceREST, headRev(g), denyOp("full", "secret-rule", "b:x"))
	require.NoError(t, err)
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")
	p := proposeWidening(t, g, me, "w1")
	got, err := g.rt.GetPolicyProposal(me, p.ID)
	require.NoError(t, err)
	for _, c := range got.Changes {
		assert.Equal(t, "ro", c.Profile)
		assert.Equal(t, policy.ChangeRule, c.Kind)
	}
	assert.NotContains(t, fmt.Sprint(got), "secret-rule")
}

// Issue #2271: pending proposals made on an older revision are stale. They do
// not use up the cap, and a rebase, which makes one pending again, obeys it.
func TestPolicyProposals_StaleOnesDoNotUseUpTheCap(t *testing.T) {
	g := newSlice3Rig(t)
	sm := g.rt.StorageManager()
	grantPropose(t, g, "ro")
	me := proposerCaller("ro", "token:agent@1")
	first := proposeWidening(t, g, me, "w0")
	now := time.Now().UTC()
	fill := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			require.NoError(t, sm.PutPolicyProposal(&storage.PolicyProposal{
				ID: fmt.Sprintf("pp-%s%04d", prefix, i), Base: headRev(g), State: PolicyProposalPending, Created: now,
			}))
		}
	}
	fill("old", PolicyProposalsPendingCap-1)
	_, err := submitOps(g, adminCaller(), PolicySourceREST, headRev(g), allowOp("ro", "admin-rule", "a:*"))
	require.NoError(t, err)

	proposeWidening(t, g, me, "w1") // the head moved: nothing else is pending
	old, err := sm.GetPolicyProposal("pp-old0000")
	require.NoError(t, err)
	assert.Equal(t, PolicyProposalStale, old.State)

	fill("new", PolicyProposalsPendingCap-1)
	_, err = g.rt.RebasePolicyProposal(context.Background(), adminCaller(), PolicySourceREST, first.ID)
	assert.True(t, errors.Is(err, ErrProposalCapReached), "%v", err)
}
