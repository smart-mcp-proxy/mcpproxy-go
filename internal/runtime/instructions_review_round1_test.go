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
