package scanner

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 146 FR-009 (plan D7): a server approval carrying
// expected_instructions_hash approves the instructions inside the same
// critical section, and is refused whole when they changed.

var errStaleInstr = errors.New("instructions changed")

type instrBindingUnquarantiner struct {
	committingUnquarantiner
	current  string
	approved []string
}

func (u *instrBindingUnquarantiner) CheckServerApprovalInstructions(_ string, expected string) error {
	*u.steps = append(*u.steps, "check")
	if expected != u.current {
		return errStaleInstr
	}
	return nil
}

func (u *instrBindingUnquarantiner) ApproveServerApprovalInstructionsHeld(_ string, expected, by string) error {
	*u.steps = append(*u.steps, "approve-instructions")
	u.approved = append(u.approved, expected+"/"+by)
	return nil
}

var _ InstructionsApprovalBinder = (*instrBindingUnquarantiner)(nil)

func TestServiceApproveServer_InstructionsBindingApprovesInsideCommit(t *testing.T) {
	svc, store, _ := newTestService(t)
	steps := []string{}
	svc.storage = &stepStorage{Storage: store, steps: &steps}
	unq := &instrBindingUnquarantiner{committingUnquarantiner: committingUnquarantiner{steps: &steps}, current: "in1-a"}
	svc.SetServerUnquarantiner(unq)

	ctx := WithExpectedInstructionsHash(context.Background(), "in1-a")
	require.NoError(t, svc.ApproveServer(ctx, "qs-server", true, "api"))
	assert.Equal(t, []string{"check", "lock:qs-server", "mark", "check", "baseline", "approve-instructions", "unlock:qs-server", "unquarantine"}, steps)
	assert.Equal(t, []string{"in1-a/api"}, unq.approved)
}

func TestServiceApproveServer_StaleInstructionsWriteNothing(t *testing.T) {
	svc, store, _ := newTestService(t)
	steps := []string{}
	svc.storage = &stepStorage{Storage: store, steps: &steps}
	unq := &instrBindingUnquarantiner{committingUnquarantiner: committingUnquarantiner{steps: &steps}, current: "in1-b"}
	svc.SetServerUnquarantiner(unq)

	ctx := WithExpectedInstructionsHash(context.Background(), "in1-a")
	err := svc.ApproveServer(ctx, "qs-server", true, "api")
	require.ErrorIs(t, err, errStaleInstr)
	assert.Equal(t, []string{"check"}, steps, "refused before the commit: no lock, no baseline, no unquarantine")
	_, getErr := store.GetIntegrityBaseline("qs-server")
	assert.Error(t, getErr)
	assert.Empty(t, unq.approved)
}

func TestServiceApproveServer_InstructionsBindingNeedsTheCapability(t *testing.T) {
	svc, store, _ := newTestService(t)
	steps := []string{}
	svc.storage = &stepStorage{Storage: store, steps: &steps}
	svc.SetServerUnquarantiner(&committingUnquarantiner{steps: &steps})

	ctx := WithExpectedInstructionsHash(context.Background(), "in1-a")
	require.Error(t, svc.ApproveServer(ctx, "qs-server", true, "api"))
	assert.Empty(t, steps, "a binding is never dropped silently")
}
