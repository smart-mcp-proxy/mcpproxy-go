package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Follow-ups of Spec 146 (#2492): evidence and history of reviewed
// instructions.

// The unbound release publishes between the end of the handshake and the
// hook's read of the published config. The retired client's own config still
// says quarantined, so the handshake is stamped quarantined and the text the
// reconnected client sends is held.
func TestInstructions_ReleaseBeforeHookReadStaysHeld(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeScan); sc.Quarantined = true }, nil)
	old := g.rt.Config().Servers[0]
	require.True(t, old.Quarantined)
	retired, err := managed.NewClient("retired", config.CopyServerConfig(old), zap.NewNop(), nil, g.rt.Config(), nil, nil)
	require.NoError(t, err)
	_, err = g.rt.Commit("test_release", func(tx *CommitTx) error {
		return tx.UpdateServer(instrSrv, func(sc *config.ServerConfig) error { sc.Quarantined = false; return nil })
	})
	require.NoError(t, err)

	g.rt.onUpstreamInstructions(instrSrv, "A", retired)
	g.rt.waitInstructionsCaptures()
	g.capture("A") // the reconnected client

	r := g.rec(t)
	require.NotNil(t, r)
	assert.Equal(t, storage.InstructionsStatusPending, r.Status)
	assert.True(t, r.OperatorReviewRequired)
}

// The scan ran under bundle B although A was active before and after it: its
// result is not evidence for A.
func TestInstructions_ScanUnderAnotherBundleIsNotAccepted(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	movingBundle = func() string { return "bundle-A" }
	t.Cleanup(func() { movingBundle = nil })
	scans := 0
	g.rt.instructions.scanHook = func(string, string, []*config.ToolMetadata, map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string) {
		scans++
		return "clean", nil, true, "bundle-B"
	}
	g.capture("A")
	r := g.rec(t)
	assert.Equal(t, instructionsScanRetries, scans, "scanned again under the active bundle")
	assert.Equal(t, storage.InstructionsStatusPending, r.Status)
	require.NotNil(t, r.Scan)
	assert.False(t, r.Scan.Complete)
	assert.Equal(t, "scan_inputs_moving", r.Scan.HoldReason)

	// One scan that hit the switch is repeated and then accepted.
	g2 := newInstrRig(t, trust(config.TrustModeScan), nil)
	scans = 0
	g2.rt.instructions.scanHook = func(string, string, []*config.ToolMetadata, map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string) {
		scans++
		if scans == 1 {
			return "clean", nil, true, "bundle-B"
		}
		return "clean", nil, true, "bundle-A"
	}
	g2.capture("A")
	assert.Equal(t, storage.InstructionsStatusApproved, g2.rec(t).Status)
}

// The same for the served-copy check: a check that ran under another bundle
// than the active one never serves the copy.
func TestInstructions_ServedCheckUnderAnotherBundleWithholds(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	require.Equal(t, storage.InstructionsStatusApproved, g.rec(t).Status)
	movingBundle = func() string { return "bundle-A" }
	t.Cleanup(func() { movingBundle = nil })
	g.rt.instructions.scanHook = func(string, string, []*config.ToolMetadata, map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string) {
		return "clean", nil, true, "bundle-B"
	}
	_, ok := g.served()
	assert.False(t, ok)
}

// A served-copy check that started before the stored one never replaces it,
// whichever finishes last.
func TestInstructions_OlderServedCheckDoesNotReplaceNewer(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	rec := g.rec(t)
	hash := rec.ApprovedHash

	older, newer := g.rt.instructions.checkSeq.Add(1), g.rt.instructions.checkSeq.Add(1)
	now := time.Now().UTC()
	bad := &storage.InstructionsScan{Hash: hash, BundleDigest: "new", Verdict: "dangerous", Complete: true, ScannedAt: now}
	clean := &storage.InstructionsScan{Hash: hash, BundleDigest: "old", Verdict: "clean", Complete: true, ScannedAt: now.Add(time.Second)}
	g.rt.instructions.stampCheck(bad, newer)
	g.rt.instructions.stampCheck(clean, older)
	g.rt.storeServedCheck(instrSrv, hash, bad)
	g.rt.storeServedCheck(instrSrv, hash, clean)
	assert.Equal(t, "dangerous", g.rec(t).ServedCheck.Verdict)
}

// Taking over an automatic approval is an approval of its own: it is in the
// history, so the previous copy later names the person who approved it.
func TestInstructions_ReapprovalIsRecordedInHistory(t *testing.T) {
	for name, approve := range map[string]func(g *instrRig) error{
		"instructions approve": func(g *instrRig) error {
			_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("A"), "op", 0)
			return err
		},
		"server approval": func(g *instrRig) error {
			err := g.rt.ApproveServerApprovalInstructionsHeld(instrSrv, storage.InstructionsHash("A"), "op")
			g.rt.waitInstructionsCaptures()
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newInstrRig(t, trust(config.TrustModeScan), nil)
			g.capture("A")
			before := g.rec(t)
			require.True(t, before.AutomaticallyApproved())
			require.NoError(t, approve(g))
			r := g.rec(t)
			require.Len(t, r.ApprovedHistory, len(before.ApprovedHistory)+1)
			last := r.ApprovedHistory[len(r.ApprovedHistory)-1]
			assert.Equal(t, "op", last.ApprovedBy)
			assert.Equal(t, r.ApprovedHash, last.Hash)
			assert.Equal(t, r.ApprovedAt, last.ApprovedAt)
			assert.Equal(t, before.PreviousApprovedHash, r.PreviousApprovedHash, "the replaced copy is unchanged")
		})
	}
}

// Switching the review off or on changes what agents receive, so it is
// announced even when no check has to run.
func TestInstructions_SwitchAnnouncesInstructionsChanged(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	set := func(v string) {
		_, err := g.rt.Commit("test_switch", func(tx *CommitTx) error {
			return tx.UpdateServer(instrSrv, func(sc *config.ServerConfig) error { sc.UpstreamInstructions = v; return nil })
		})
		require.NoError(t, err)
	}
	announced := func() []string {
		time.Sleep(30 * time.Millisecond)
		var out []string
		for {
			select {
			case evt := <-g.ch:
				if evt.Type == EventTypeInstructionsChanged {
					out = append(out, evt.Payload["status"].(string))
				}
			default:
				return out
			}
		}
	}
	announced()
	set(config.UpstreamInstructionsOff)
	assert.Equal(t, []string{InstructionsDisplayOff}, announced())
	set(config.UpstreamInstructionsReview)
	assert.Contains(t, announced(), storage.InstructionsStatusApproved)
}

// A server without a record still moves between "off" and "none": an open
// view must hear about it.
func TestInstructions_SwitchWithoutRecordIsAnnounced(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.UpstreamInstructions = config.UpstreamInstructionsOff }, nil)
	require.Nil(t, g.rec(t))
	_, err := g.rt.Commit("test_switch", func(tx *CommitTx) error {
		return tx.UpdateServer(instrSrv, func(sc *config.ServerConfig) error {
			sc.UpstreamInstructions = config.UpstreamInstructionsReview
			return nil
		})
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case evt := <-g.ch:
			return evt.Type == EventTypeInstructionsChanged && evt.Payload["status"] == InstructionsDisplayNone
		default:
			return false
		}
	}, 2*time.Second, 5*time.Millisecond)
}

// A server approval bound to a text another operator approved earlier is an
// approval of that text by the second operator.
func TestInstructions_ServerApprovalOfApprovedCopyIsInHistory(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	g.capture("A")
	_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("A"), "alice", 0)
	require.NoError(t, err)
	require.NoError(t, g.rt.ApproveServerApprovalInstructionsHeld(instrSrv, storage.InstructionsHash("A"), "bob"))
	g.rt.waitInstructionsCaptures()
	r := g.rec(t)
	assert.Equal(t, "bob", r.ApprovedBy)
	n := len(r.ApprovedHistory)
	require.GreaterOrEqual(t, n, 2)
	assert.Equal(t, "alice", r.ApprovedHistory[n-2].ApprovedBy)
	assert.Equal(t, "bob", r.ApprovedHistory[n-1].ApprovedBy)
}
