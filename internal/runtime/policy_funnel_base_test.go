package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T049 (FR-030): the new doors carry a base revision; a stale base is a
// conflict naming the head; a rollback to equal content still makes a new
// revision and invalidates an older base.

func TestPolicyFunnel_StaleBaseIsConflictNamingHead(t *testing.T) {
	g := newSlice3Rig(t)
	base := headRev(g)
	require.NotZero(t, base)

	out, err := submitOps(g, adminCaller(), PolicySourceREST, base, denyOp("ro", "d1", "a:x"))
	require.NoError(t, err)
	require.NotNil(t, out.Revision)
	head := out.Revision.ID

	_, err = submitOps(g, adminCaller(), PolicySourceREST, base, denyOp("ro", "d2", "a:y"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPolicyConflict))
	var ce *PolicyConflictError
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, head, ce.Current, "the conflict names the head")
	assert.Equal(t, head, headRev(g), "nothing was written")
}

func TestPolicyFunnel_RollbackToEqualContentMakesNewRevision(t *testing.T) {
	g := newSlice3Rig(t)
	r1 := headRev(g)
	hash1 := g.rt.PolicySnapshot().Hash

	out, err := submitOps(g, adminCaller(), PolicySourceREST, r1, denyOp("ro", "d1", "a:x"))
	require.NoError(t, err)
	r2 := out.Revision.ID

	back, err := g.rt.RollbackPolicy(context.Background(), adminCaller(), PolicySourceREST, r2, r1)
	require.NoError(t, err)
	r3 := back.Revision.ID
	assert.Greater(t, r3, r2, "a rollback makes a new revision id")
	assert.Equal(t, hash1, g.rt.PolicySnapshot().Hash, "the content is the rolled-back revision's")
	assert.Equal(t, PolicySourceRollback, back.Revision.Source)

	// Rolling back to the content in force still makes a new id...
	again, err := g.rt.RollbackPolicy(context.Background(), adminCaller(), PolicySourceREST, r3, r1)
	require.NoError(t, err)
	assert.Greater(t, again.Revision.ID, r3)
	// ...and r3 is no longer a valid base.
	_, err = submitOps(g, adminCaller(), PolicySourceREST, r3, denyOp("ro", "d9", "a:z"))
	assert.True(t, errors.Is(err, ErrPolicyConflict))
}

func TestPolicyFunnel_RollbackToRevisionNotKept(t *testing.T) {
	g := newSlice3Rig(t)
	_, err := g.rt.RollbackPolicy(context.Background(), adminCaller(), PolicySourceREST, headRev(g), 999)
	assert.True(t, errors.Is(err, ErrPolicyRevisionNotKept))
}

func TestPolicyFunnel_RollbackIsAdminOnly(t *testing.T) {
	g := newSlice3Rig(t)
	grantPropose(t, g, "ro")
	_, err := g.rt.RollbackPolicy(context.Background(), proposerCaller("ro", "token:x@1"), PolicySourceREST, headRev(g), 1)
	assert.True(t, errors.Is(err, ErrPolicyForbidden))
}
