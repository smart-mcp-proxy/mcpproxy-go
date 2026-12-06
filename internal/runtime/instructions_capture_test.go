package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

const instrSrv = "weather"

// instrRig is a runtime with one configured (unreachable) server whose
// handshakes are fed to captureInstructions directly and whose scan verdict
// the test sets per text.
type instrRig struct {
	rt      *Runtime
	mu      sync.Mutex
	dirty   map[string]bool
	partial map[string]bool
	ch      chan Event
}

func newInstrRig(t *testing.T, mutate func(*config.ServerConfig), cfgMutate func(*config.Config)) *instrRig {
	t.Helper()
	sc := unreachableHTTP(instrSrv)
	if mutate != nil {
		mutate(sc)
	}
	rt, _ := newSpec116Runtime(t, cfgMutate, sc)
	g := &instrRig{rt: rt, dirty: map[string]bool{}, partial: map[string]bool{}}
	rt.instructions.ownToolsReady = func(string) bool { return true }
	rt.instructions.scanHook = func(server, text string, _ []*config.ToolMetadata, _ map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.dirty[text] {
			return "dangerous", []scanner.ScanFinding{{RuleID: "detect.test", Severity: "high", Location: server + ":" + scanner.InstructionsScanToolName, Signals: []string{"test"}}}, true, ""
		}
		return "clean", nil, !g.partial[text], ""
	}
	g.ch = rt.SubscribeEvents()
	t.Cleanup(func() { rt.UnsubscribeEvents(g.ch) })
	return g
}

func (g *instrRig) setDirty(text string) { g.mu.Lock(); g.dirty[text] = true; g.mu.Unlock() }

// capture runs one handshake to completion (both phases).
func (g *instrRig) capture(text string) {
	g.rt.captureInstructions(context.Background(), instrSrv, text, nil, g.rt.instructions.seq.Add(1))
}

func (g *instrRig) rec(t *testing.T) *storage.InstructionsRecord {
	t.Helper()
	r, err := g.rt.getInstructionsRecord(instrSrv)
	require.NoError(t, err)
	return r
}

func (g *instrRig) served() (string, bool) {
	text, _, ok := g.rt.ApprovedInstructions(instrSrv)
	g.rt.waitInstructionsCaptures()
	return text, ok
}

// actions returns the instructions_change actions published so far.
func (g *instrRig) actions() []map[string]any {
	time.Sleep(30 * time.Millisecond)
	var out []map[string]any
	for {
		select {
		case evt := <-g.ch:
			if evt.Type == EventTypeActivityInstructionsChange {
				out = append(out, evt.Payload)
			}
		default:
			return out
		}
	}
}

func actionNames(rows []map[string]any) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r["action"].(string))
	}
	return out
}

func trust(mode config.TrustMode) func(*config.ServerConfig) {
	return func(sc *config.ServerConfig) { sc.TrustMode = string(mode) }
}

// US1 scenario 1 + 2 + 3 + 4 (manual): a changed text is held, agents keep
// the approved copy, a revert restores, a stale approval is refused, a bound
// approval releases the new text.
func TestInstructions_ManualHoldsChangeAndServesApprovedCopy(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	g.capture("A")
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusApproved, r.Status)
	assert.Equal(t, "baseline", r.ApprovedBy)
	assert.Equal(t, []string{InstructionsActionBaselined}, actionNames(g.actions()))
	text, ok := g.served()
	assert.True(t, ok)
	assert.Equal(t, "A", text)

	g.capture("B")
	r = g.rec(t)
	assert.Equal(t, storage.InstructionsStatusChanged, r.Status)
	assert.Equal(t, "B", r.Current)
	assert.Equal(t, "A", *r.Approved)
	rows := g.actions()
	require.Equal(t, []string{InstructionsActionHeldChanged}, actionNames(rows))
	assert.Equal(t, storage.InstructionsHash("A"), rows[0]["previous_hash"])
	text, ok = g.served()
	assert.True(t, ok)
	assert.Equal(t, "A", text, "agents keep the approved copy")
	assert.Equal(t, "changed", g.rt.instructionsReviewState(instrSrv))

	g.capture("B")
	assert.Empty(t, g.actions(), "the same held text seen again writes nothing")

	g.capture("A")
	assert.Equal(t, storage.InstructionsStatusApproved, g.rec(t).Status)
	assert.Equal(t, []string{InstructionsActionRestored}, actionNames(g.actions()))

	g.capture("B")
	g.capture("C")
	_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("B"), "op", 0)
	var stale *StaleInstructionsReviewError
	require.ErrorAs(t, err, &stale, "the operator reviewed B, the server now sends C")
	assert.Equal(t, "C", g.rec(t).Current)

	changed, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash("C"), "op", 0)
	require.NoError(t, err)
	assert.True(t, changed)
	text, _ = g.served()
	assert.Equal(t, "C", text)
	r = g.rec(t)
	assert.Equal(t, "op", r.ApprovedBy)
	assert.Equal(t, "A", *r.PreviousApproved)
}

// US1 scenario 1a/1b: scan mode auto-approves a clean change with the
// before-state and holds a flagged one.
func TestInstructions_ScanModeApprovesCleanChangeHoldsFlagged(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	g.actions()
	g.capture("B")
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusApproved, r.Status)
	assert.Equal(t, "scan", r.ApprovedBy)
	assert.Equal(t, "A", *r.PreviousApproved)
	rows := g.actions()
	require.Equal(t, []string{InstructionsActionAutoApproved}, actionNames(rows))
	assert.Equal(t, storage.InstructionsHash("A"), rows[0]["previous_hash"])
	assert.Equal(t, storage.InstructionsHash("B"), rows[0]["current_hash"])
	text, _ := g.served()
	assert.Equal(t, "B", text)

	g.setDirty("C")
	g.capture("C")
	r = g.rec(t)
	assert.Equal(t, storage.InstructionsStatusChanged, r.Status)
	require.NotNil(t, r.Scan)
	assert.Equal(t, "dangerous", r.Scan.Verdict)
	assert.Equal(t, []string{InstructionsActionHeldChanged}, actionNames(g.actions()))
	text, _ = g.served()
	assert.Equal(t, "B", text)
}

// US2: first text is baselined after a clean scan; a flagged one is pending
// and nothing is served; in auto a flagged first text is approved but
// withheld by its served check.
func TestInstructions_FirstCaptureBaselineAndPending(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.setDirty("X")
	g.capture("X")
	assert.Equal(t, storage.InstructionsStatusPending, g.rec(t).Status)
	_, ok := g.served()
	assert.False(t, ok)
	assert.Equal(t, "pending", g.rt.instructionsReviewState(instrSrv))

	a := newInstrRig(t, trust(config.TrustModeAuto), nil)
	a.setDirty("X")
	a.capture("X")
	r := a.rec(t)
	assert.Equal(t, storage.InstructionsStatusApproved, r.Status)
	assert.Equal(t, "auto", r.ApprovedBy)
	_, ok = a.served()
	assert.False(t, ok, "a flagged auto approval is withheld")
	assert.Equal(t, "withheld", a.rt.instructionsReviewState(instrSrv))
	assert.Contains(t, actionNames(a.actions()), InstructionsActionWithheld)
}

// A capture whose sequence is lower than the recorded one is dropped.
func TestInstructions_OlderCaptureNeverOverwritesNewer(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	old := g.rt.instructions.seq.Add(1)
	newer := g.rt.instructions.seq.Add(1)
	g.rt.captureInstructions(context.Background(), instrSrv, "new", nil, newer)
	g.rt.captureInstructions(context.Background(), instrSrv, "old", nil, old)
	assert.Equal(t, "new", g.rec(t).Current)
}

// A quarantined server's text is pending for the server review in every
// mode, and stays pending after an unbound release.
func TestInstructions_QuarantinedServerPendingWithOperatorReview(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeAuto); sc.Quarantined = true }, nil)
	g.capture("A")
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusPending, r.Status)
	assert.True(t, r.OperatorReviewRequired)
	_, ok := g.served()
	assert.False(t, ok)
}

// FR-016: off stops capture.
func TestInstructions_OffCapturesNothing(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.UpstreamInstructions = config.UpstreamInstructionsOff }, nil)
	g.capture("A")
	assert.Nil(t, g.rec(t))
	assert.Empty(t, g.actions())
}

// Block survives captures and trust modes until unblocked.
func TestInstructions_BlockWithholdsEverything(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeAuto), nil)
	g.capture("A")
	changed, err := g.rt.SetInstructionsBlockedAt(adminCtx(), instrSrv, true, "op", 0)
	require.NoError(t, err)
	assert.True(t, changed)
	g.capture("B")
	assert.True(t, g.rec(t).Blocked)
	_, ok := g.served()
	assert.False(t, ok)
	_, err = g.rt.SetInstructionsBlockedAt(adminCtx(), instrSrv, false, "op", 0)
	require.NoError(t, err)
	text, ok := g.served()
	assert.True(t, ok)
	assert.Equal(t, "B", text)
}

// FR-010 precedence: incarnation, then unusable, then hash.
func TestInstructions_ApprovePrecedence(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, "in1-x", "op", 0)
	assert.ErrorIs(t, err, ErrInstructionsUnusable, "no record")
	g.capture("")
	_, err = g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, "in1-x", "op", 0)
	assert.ErrorIs(t, err, ErrInstructionsUnusable, "absent")
	_, err = g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, "in1-x", "op", 987654)
	assert.True(t, errors.Is(err, commitview.ErrServerReplaced), "incarnation first: %v", err)
}

// FR-012: inputs that keep moving end as an incomplete scan; scan mode holds.
func TestInstructions_ScanInputsMovingHolds(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeScan), nil)
	g.capture("A")
	calls := 0
	orig := g.rt.instructions.scanHook
	g.rt.instructions.scanHook = func(server, text string, own []*config.ToolMetadata, peers map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string) {
		calls++
		v, f, ok, _ := orig(server, text, own, peers)
		return v, f, ok, ""
	}
	// A counter, not the clock: Windows timer resolution can return the same
	// time twice, which would make the inputs look unchanged.
	var moves atomic.Int64
	movingBundle = func() string { return fmt.Sprint(moves.Add(1)) }
	t.Cleanup(func() { movingBundle = nil })
	g.capture("B")
	assert.Equal(t, instructionsScanRetries, calls)
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusChanged, r.Status)
	require.NotNil(t, r.Scan)
	assert.Equal(t, "scan_inputs_moving", r.Scan.HoldReason)
	assert.False(t, r.Scan.Complete)
}

// D7: the server approval's held step approves the reviewed text, clears the
// operator-review flag, and a changed text is refused by the pre-check.
func TestInstructions_ServerApprovalBinding(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeScan); sc.Quarantined = true }, nil)
	g.capture("A")
	require.True(t, g.rec(t).OperatorReviewRequired)
	assert.Equal(t, []string{InstructionsActionPending}, actionNames(g.actions()))

	var stale *StaleInstructionsReviewError
	require.ErrorAs(t, g.rt.CheckServerApprovalInstructions(instrSrv, storage.InstructionsHash("B")), &stale)
	require.NoError(t, g.rt.CheckServerApprovalInstructions(instrSrv, storage.InstructionsHash("A")))

	require.NoError(t, g.rt.ApproveServerApprovalInstructionsHeld(instrSrv, storage.InstructionsHash("A"), "api"))
	g.rt.waitInstructionsCaptures()
	r := g.rec(t)
	assert.Equal(t, storage.InstructionsStatusApproved, r.Status)
	assert.False(t, r.OperatorReviewRequired)
	assert.Equal(t, "api", r.ApprovedBy)
	assert.Equal(t, "A", *r.Approved)
	rows := g.actions()
	require.Equal(t, []string{InstructionsActionApproved}, actionNames(rows))
	assert.Equal(t, "server_approval", rows[0]["reason"])
}

// D7 while off: the binding is ignored and the dormant record never written.
func TestInstructions_ServerApprovalBindingIgnoredWhenOff(t *testing.T) {
	g := newInstrRig(t, func(sc *config.ServerConfig) { sc.UpstreamInstructions = config.UpstreamInstructionsOff }, nil)
	require.NoError(t, g.rt.CheckServerApprovalInstructions(instrSrv, "in1-anything"))
	require.NoError(t, g.rt.ApproveServerApprovalInstructionsHeld(instrSrv, "in1-anything", "api"))
	assert.Nil(t, g.rec(t))
}

// Two handshakes racing: whatever the interleaving, the record ends on the
// text of the higher sequence number.
func TestInstructions_ConcurrentCapturesNewestWins(t *testing.T) {
	g := newInstrRig(t, trust(config.TrustModeManual), nil)
	g.capture("base")
	for i := 0; i < 20; i++ {
		s1 := g.rt.instructions.seq.Add(1)
		s2 := g.rt.instructions.seq.Add(1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			g.rt.captureInstructions(context.Background(), instrSrv, "late-"+fmt.Sprint(i), nil, s2)
		}()
		go func() {
			defer wg.Done()
			g.rt.captureInstructions(context.Background(), instrSrv, "early-"+fmt.Sprint(i), nil, s1)
		}()
		wg.Wait()
		r := g.rec(t)
		require.Equal(t, "late-"+fmt.Sprint(i), r.Current, "iteration %d", i)
		require.Equal(t, s2, r.CaptureSeq)
	}
	text, _ := g.served()
	assert.Equal(t, "base", text, "manual keeps serving the approved copy")
}
