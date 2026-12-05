package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A handshake that completed but is not recorded yet makes a review of the
// recorded text out of date, on both approval paths (FR-010, FR-009).
func TestInstructions_ApprovalRefusedWhileNewerCaptureQueued(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeManual); sc.Quarantined = true }, nil)
	g.capture("B")
	hashB := storage.InstructionsHash("B")
	queued := g.rt.instructions.seq.Add(1)
	g.rt.instructions.stamp(instrSrv, queued, true) // handshake with C done, capture queued

	var stale *StaleInstructionsReviewError
	_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, hashB, "op", 0)
	require.ErrorAs(t, err, &stale)
	require.ErrorAs(t, g.rt.CheckServerApprovalInstructions(instrSrv, hashB), &stale)

	g.rt.captureInstructions(context.Background(), instrSrv, "C", nil, queued)
	_, err = g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("C"), "op", 0)
	require.NoError(t, err, "once recorded, the newest text can be approved")
}

// A capture of a handshake made while the server was quarantined is
// reviewed with the server even when an unbound release overtook it.
func TestInstructions_QuarantinedAtHandshakeStaysPending(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil) // already released
	seq := g.rt.instructions.seq.Add(1)
	g.rt.instructions.stamp(instrSrv, seq, true)
	g.rt.captureInstructions(context.Background(), instrSrv, "A", nil, seq)
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusPending, r.Status)
	assert.True(t, r.OperatorReviewRequired)
}

// The D7 pre-check refuses an unusable text before anything is written.
func TestInstructions_ServerApprovalBindingRefusesUnusable(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.Quarantined = true }, nil)
	big := make([]byte, MaxUpstreamInstructionsBytes+1)
	for i := range big {
		big[i] = 'x'
	}
	g.capture(string(big))
	require.Equal(t, storage.InstructionsStatusUnusable, g.rec(t).Status)
	err := g.rt.CheckServerApprovalInstructions(instrSrv, storage.InstructionsHash(string(big)))
	require.ErrorIs(t, err, ErrInstructionsUnusable)
}

// A new current text never carries the previous text's scan evidence.
func TestInstructions_NewTextDropsPreviousScan(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	g.capture("A")
	require.NotNil(t, g.rec(t).Scan)
	g.capture("")
	assert.Nil(t, g.rec(t).Scan, "absent text keeps no verdict of A")
}

// Inventory digests are length-prefixed: shifting bytes between fields
// changes the digest.
func TestToolInventoryDigest_Unambiguous(t *testing.T) {
	a := map[string][]*config.ToolMetadata{"s": {{Name: "t", Description: "x\x00y"}}}
	b := map[string][]*config.ToolMetadata{"s": {{Name: "t", Description: "x", ParamsJSON: "y"}}}
	assert.NotEqual(t, toolInventoryDigest(a), toolInventoryDigest(b))
}

// Phase 2 waits for the server's own tools; when discovery does not finish
// the scan is incomplete, so nothing is approved automatically.
func TestInstructions_OwnToolsNotDiscoveredScanIncomplete(t *testing.T) {
	old := instructionsOwnToolsWait
	instructionsOwnToolsWait = 50 * time.Millisecond
	t.Cleanup(func() { instructionsOwnToolsWait = old })
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.rt.instructions.ownToolsReady = func(string) bool { return false }
	g.capture("A")
	r := g.rec(t)
	require.NotNil(t, r.Scan)
	assert.False(t, r.Scan.Complete)
	assert.Equal(t, "own_tools_pending", r.Scan.HoldReason)
	assert.NotEqual(t, storage.InstructionsStatusApproved, r.Status)
}

// The served-copy watchers leave a dormant ("off") record untouched.
func TestInstructions_RecheckSkipsOffRecords(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	before := g.rec(t)
	require.True(t, before.AutomaticallyApproved())
	sc, err := g.rt.storageManager.GetUpstreamServer(instrSrv)
	require.NoError(t, err)
	sc.UpstreamInstructions = config.UpstreamInstructionsOff
	require.NoError(t, g.rt.storageManager.SaveUpstreamServer(sc))
	movingBundle = func() string { return "other-bundle" }
	t.Cleanup(func() { movingBundle = nil })
	g.rt.recheckServedInstructionsOnce(context.Background())
	g.rt.waitInstructionsCaptures()
	after := g.rec(t)
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt, "off record not rewritten")
}

// An unbound release keeps unreviewed instructions held: a text recorded
// (or queued) after it is pending, not baselined as a trusted first text.
func TestInstructions_UnboundReleaseKeepsReviewHeld(t *testing.T) {
	quarantinedScan := func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeScan); sc.Quarantined = true }
	g := newInstrRig(t, quarantinedScan, nil)
	require.NoError(t, g.rt.KeepInstructionsReviewHeld(instrSrv))
	r := g.rec(t)
	require.NotNil(t, r)
	assert.True(t, r.OperatorReviewRequired)
	assert.Equal(t, storage.InstructionsStatusAbsent, r.Status)

	// An approved current text with nothing queued is left alone; with a
	// newer handshake queued it is held.
	g2 := newInstrRig(t, quarantinedScan, nil)
	g2.capture("A")
	require.NoError(t, g2.rt.ApproveServerApprovalInstructionsHeld(instrSrv, storage.InstructionsHash("A"), "op"))
	g2.rt.waitInstructionsCaptures()
	before := g2.rec(t)
	require.NoError(t, g2.rt.KeepInstructionsReviewHeld(instrSrv))
	assert.Equal(t, before.UpdatedAt, g2.rec(t).UpdatedAt)
	g2.rt.instructions.stamp(instrSrv, g2.rt.instructions.seq.Add(1), true)
	require.NoError(t, g2.rt.KeepInstructionsReviewHeld(instrSrv))
	assert.True(t, g2.rec(t).OperatorReviewRequired)
}

// Re-approving a trusted server's integrity scan leaves its instructions to
// its trust mode.
func TestInstructions_KeepReviewIgnoresTrustedServer(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	require.NoError(t, g.rt.KeepInstructionsReviewHeld(instrSrv))
	assert.Nil(t, g.rec(t))
	g.capture("A")
	assert.Equal(t, storage.InstructionsStatusApproved, g.rec(t).Status)
}

// An automatic approval is not served until the live connection's own
// tools are discovered, even with a cached clean check.
func TestInstructions_AutoCopyWithheldUntilDiscovery(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	_, ok := g.served()
	require.True(t, ok)
	g.rt.instructions.ownToolsReady = func(string) bool { return false }
	_, ok = g.served()
	assert.False(t, ok)
	g.rt.instructions.ownToolsReady = func(string) bool { return true }
	_, ok = g.served()
	assert.True(t, ok)
}

// Every quarantined handshake keeps its own marker, released when its
// capture finishes.
func TestInstructions_QuarantineMarkersPerSequence(t *testing.T) {
	var s instructionsState
	s.stamp("a", 1, true)
	s.stamp("a", 2, true)
	assert.True(t, s.wasQuarantinedAt("a", 1))
	assert.True(t, s.wasQuarantinedAt("a", 2))
	s.forget("a", 1)
	s.forget("a", 2)
	s.unstamp("a", 1)
	s.unstamp("a", 2)
	assert.Empty(t, s.quarantinedAt)
	assert.Empty(t, s.inflight)
}

// Inside the commit the bound approval does not refuse on a handshake
// stamped after the pre-check (that would strand the tool writes).
func TestInstructions_HeldApprovalIgnoresLateStamp(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.Quarantined = true }, nil)
	g.capture("A")
	h := storage.InstructionsHash("A")
	require.NoError(t, g.rt.CheckServerApprovalInstructions(instrSrv, h))
	g.rt.instructions.stamp(instrSrv, g.rt.instructions.seq.Add(1), true)
	require.NoError(t, g.rt.ApproveServerApprovalInstructionsHeld(instrSrv, h, "api"))
	g.rt.waitInstructionsCaptures()
	assert.Equal(t, storage.InstructionsStatusApproved, g.rec(t).Status)
}

// After shutdown no worker can register.
func TestInstructions_ShutdownRefusesNewWorkers(t *testing.T) {
	var s instructionsState
	require.True(t, s.begin())
	s.wg.Done()
	s.shutdown()
	assert.False(t, s.begin())
}

// The incarnation a handshake completed under is kept until its capture
// finishes, so a reconnect of the same server never drops its text.
func TestInstructions_StampKeepsIncarnation(t *testing.T) {
	var s instructionsState
	s.stampAt("a", 1, true, 7)
	assert.EqualValues(t, 7, s.incarnationAt("a", 1))
	assert.EqualValues(t, 0, s.incarnationAt("a", 2))
	s.forget("a", 1)
	s.unstamp("a", 1)
	assert.EqualValues(t, 0, s.incarnationAt("a", 1))
	assert.Empty(t, s.stampInc)
}
