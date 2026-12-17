//go:build linux || darwin

package launcher

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestOrphanRecord_KillsOnlyAnOrphanedGroup(t *testing.T) {
	h, err := Spawn(context.Background(), &Spec{Cmd: exec.Command("/bin/sh", "-c", "sleep 300 & wait"),
		Name: "orphan", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })

	rec, ok := RecordFor(h.Pid())
	require.True(t, ok)
	killed, spent := rec.Reap()
	assert.False(t, killed, "a child whose launcher still runs is that launcher's to stop")
	assert.False(t, spent, "its record stays")

	reused := rec
	reused.Owner, reused.OwnerStart = -1, 0 // the owner is gone
	reused.Start++                          // and the PID now belongs to another process
	killed, spent = reused.Reap()
	assert.False(t, killed)
	assert.True(t, spent)

	if bootID() != "" {
		otherBoot := rec
		otherBoot.Owner, otherBoot.OwnerStart = -1, 0
		otherBoot.Boot = "another-boot"
		killed, spent = otherBoot.Reap()
		assert.False(t, killed, "start times from another boot can match an unrelated process")
		assert.True(t, spent)
	}

	orphan := rec
	orphan.Owner, orphan.OwnerStart = -1, 0
	killed, spent = orphan.Reap()
	require.True(t, killed)
	assert.True(t, spent)
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the orphaned group was not killed")
	}
}

// A member forked while the kernel walks the group for the first signal
// survives that signal, so one kill is not enough (#2258). Here the first
// signal reaches only the leader, which leaves its child running.
func TestOrphanRecord_KillsAMemberTheFirstSignalMissed(t *testing.T) {
	h, err := Spawn(context.Background(), &Spec{Cmd: exec.Command("/bin/sh", "-c", "sleep 300 & wait"),
		Name: "orphan-late-fork", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })
	require.Eventually(t, func() bool {
		others, err := groupHasOtherMember(h.Pid(), h.Pid())
		return err == nil && others
	}, 10*time.Second, 5*time.Millisecond, "the child never started")

	signals := 0
	orig := signalOrphanGroup
	t.Cleanup(func() { signalOrphanGroup = orig })
	signalOrphanGroup = func(pgid int) error {
		if signals++; signals == 1 {
			return syscall.Kill(pgid, syscall.SIGKILL)
		}
		return orig(pgid)
	}

	rec, ok := RecordFor(h.Pid())
	require.True(t, ok)
	rec.Owner, rec.OwnerStart = -1, 0
	killed, spent := rec.Reap()
	require.True(t, killed)
	assert.True(t, spent)
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the member the first signal missed is still running")
	}
}
