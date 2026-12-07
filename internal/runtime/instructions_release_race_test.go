package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// releaseRaceRig: a quarantined scan-mode server whose instructions A were
// reviewed and approved, then released WITHOUT expected_instructions_hash.
// The release's hold check ran while nothing was queued, so it left the
// record alone; a handshake with B completed while the server was still
// quarantined (stamped quarantined) and its client was then retired by the
// release's reconnect. The reconnected client sends B again, after the
// release (stamped trusted).
func releaseRaceRig(t *testing.T) (g *instrRig, retired *managed.Client, seqQuarantined, seqTrusted uint64) {
	t.Helper()
	g = newInstrRig(t, func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeScan); sc.Quarantined = true }, nil)
	g.capture("A")
	_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("A"), "op", 0)
	require.NoError(t, err)

	// The release: hold check first (nothing queued yet → no hold) ...
	require.NoError(t, g.rt.KeepInstructionsReviewHeld(instrSrv))
	require.False(t, g.rec(t).OperatorReviewRequired)
	// ... B's handshake completes while still quarantined ...
	seqQuarantined = g.rt.instructions.seq.Add(1)
	g.rt.instructions.stamp(instrSrv, seqQuarantined, true)
	// ... the release commits (server trusted now) and reconnects: the
	// client that sent B is retired (a source the manager does not hold).
	_, err = g.rt.Commit("test_release", func(tx *CommitTx) error {
		return tx.UpdateServer(instrSrv, func(sc *config.ServerConfig) error { sc.Quarantined = false; return nil })
	})
	require.NoError(t, err)
	pol, _ := g.rt.instructionsPolicyHeld(instrSrv)
	require.False(t, pol.serverQuarantined, "the release committed")
	retired = &managed.Client{}
	// The reconnected client's handshake with the same text B.
	seqTrusted = g.rt.instructions.seq.Add(1)
	g.rt.instructions.stamp(instrSrv, seqTrusted, false)
	return g, retired, seqQuarantined, seqTrusted
}

func assertReleaseRaceHeld(t *testing.T, g *instrRig) {
	t.Helper()
	r := g.rec(t)
	require.NotNil(t, r)
	assert.Equal(t, "B", r.Current, "the text is recorded, not lost")
	assert.Equal(t, storage.InstructionsStatusPending, r.Status, "held for an operator")
	assert.True(t, r.OperatorReviewRequired)
	assert.Equal(t, storage.InstructionsHash("A"), r.ApprovedHash, "B is never approved")
	text, ok := g.served()
	assert.False(t, ok && text == "B", "the unreviewed text is never served")
	if ok {
		assert.Equal(t, "A", text, "only the reviewed copy is served")
	}
}

// Order 1: the reconnected client's capture decides first, then the retired
// client's quarantined capture runs.
func TestInstructions_ReleaseRace_TrustedCaptureFirst(t *testing.T) {
	g, retired, seqQ, seqT := releaseRaceRig(t)
	g.rt.captureInstructions(context.Background(), instrSrv, "B", nil, seqT)
	g.rt.captureInstructions(context.Background(), instrSrv, "B", retired, seqQ)
	assertReleaseRaceHeld(t, g)
}

// Order 2: the retired client's quarantined capture runs first.
func TestInstructions_ReleaseRace_RetiredCaptureFirst(t *testing.T) {
	g, retired, seqQ, seqT := releaseRaceRig(t)
	g.rt.captureInstructions(context.Background(), instrSrv, "B", retired, seqQ)
	g.rt.captureInstructions(context.Background(), instrSrv, "B", nil, seqT)
	assertReleaseRaceHeld(t, g)
}
