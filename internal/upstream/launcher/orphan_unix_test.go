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
	require.True(t, rec.OwnerAlive())
	assert.False(t, rec.KillIfOrphaned(), "a child whose launcher still runs is that launcher's to stop")

	reused := rec
	reused.Owner, reused.OwnerStart = -1, 0 // the owner is gone
	reused.Start++                          // and the PID now belongs to another process
	assert.False(t, reused.KillIfOrphaned())

	orphan := rec
	orphan.Owner, orphan.OwnerStart = -1, 0
	require.True(t, orphan.KillIfOrphaned())
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the orphaned group was not killed")
	}
}
