//go:build linux || darwin

package launcher

import (
	"context"
	"os/exec"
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
