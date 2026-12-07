package runtime

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func instrRec(status, current, approved string) *storage.InstructionsRecord {
	r := &storage.InstructionsRecord{ServerName: "s", Status: status, Current: current, CurrentHash: storage.InstructionsHash(current), HadText: current != "" || approved != ""}
	if approved != "" {
		a := approved
		r.Approved = &a
		r.ApprovedHash = storage.InstructionsHash(approved)
	}
	return r
}

// Spec 146 FR-005: every rule × trust mode × quarantine flag.
func TestDecideInstructions_Table(t *testing.T) {
	unknown := instructionsScanState{}
	clean := instructionsScanState{known: true, clean: true, complete: true}
	dirty := instructionsScanState{known: true, clean: false, complete: true}
	partial := instructionsScanState{known: true, clean: true, complete: false}
	manual := instructionsPolicy{mode: config.TrustModeManual, quarantineOn: true}
	scan := instructionsPolicy{mode: config.TrustModeScan, quarantineOn: true}
	auto := instructionsPolicy{mode: config.TrustModeAuto, quarantineOn: true}
	off := instructionsPolicy{mode: config.TrustModeManual, quarantineOn: false}
	quar := instructionsPolicy{mode: config.TrustModeAuto, quarantineOn: true, serverQuarantined: true}
	big := strings.Repeat("x", MaxUpstreamInstructionsBytes+1)

	cases := []struct {
		name       string
		prev       *storage.InstructionsRecord
		text       string
		pol        instructionsPolicy
		scan       instructionsScanState
		status     string
		approvedBy string
		action     string
		opReq      bool
	}{
		{"empty first", nil, "", scan, unknown, storage.InstructionsStatusAbsent, "", InstructionsActionAbsent, false},
		{"empty again", instrRec(storage.InstructionsStatusAbsent, "", ""), "", scan, unknown, storage.InstructionsStatusAbsent, "", "", false},
		{"oversize", instrRec(storage.InstructionsStatusApproved, "A", "A"), big, auto, clean, storage.InstructionsStatusUnusable, "", InstructionsActionUnusable, false},
		{"restore from changed", instrRec(storage.InstructionsStatusChanged, "B", "A"), "A", manual, unknown, storage.InstructionsStatusApproved, "", InstructionsActionRestored, false},
		{"restore from absent", instrRec(storage.InstructionsStatusAbsent, "", "A"), "A", manual, unknown, storage.InstructionsStatusApproved, "", InstructionsActionRestored, false},
		{"same approved no row", instrRec(storage.InstructionsStatusApproved, "A", "A"), "A", scan, unknown, storage.InstructionsStatusApproved, "", "", false},
		{"quarantined auto pending", nil, "A", quar, clean, storage.InstructionsStatusPending, "", InstructionsActionPending, true},
		{"quarantined phase1", nil, "A", quar, unknown, storage.InstructionsStatusPending, "", InstructionsActionPending, true},
		{"operator req stays pending in auto", func() *storage.InstructionsRecord {
			r := instrRec(storage.InstructionsStatusPending, "A", "")
			r.OperatorReviewRequired = true
			return r
		}(), "A", auto, clean, storage.InstructionsStatusPending, "", "", false},
		{"manual changed held phase1", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", manual, unknown, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
		{"manual changed held clean", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", manual, clean, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
		{"manual same held again no row", instrRec(storage.InstructionsStatusChanged, "B", "A"), "B", manual, clean, storage.InstructionsStatusChanged, "", "", false},
		{"manual new held text row", instrRec(storage.InstructionsStatusChanged, "B", "A"), "C", manual, clean, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
		{"scan changed phase1 checking", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", scan, unknown, storage.InstructionsStatusChecking, "", "", false},
		{"scan changed clean approves", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", scan, clean, storage.InstructionsStatusApproved, "scan", InstructionsActionAutoApproved, false},
		{"scan changed dirty held", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", scan, dirty, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
		{"scan changed incomplete held", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", scan, partial, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
		{"auto changed approves", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", auto, dirty, storage.InstructionsStatusApproved, "auto", InstructionsActionAutoApproved, false},
		{"auto phase1 checking", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", auto, unknown, storage.InstructionsStatusChecking, "", "", false},
		{"quarantine off manual approves", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", off, dirty, storage.InstructionsStatusApproved, "auto", InstructionsActionAutoApproved, false},
		{"quarantine off phase1 checking", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", off, unknown, storage.InstructionsStatusChecking, "", "", false},
		{"first text manual baseline", nil, "A", manual, clean, storage.InstructionsStatusApproved, "baseline", InstructionsActionBaselined, false},
		{"first text after absent baseline", instrRec(storage.InstructionsStatusAbsent, "", ""), "A", scan, clean, storage.InstructionsStatusApproved, "baseline", InstructionsActionBaselined, false},
		{"first text phase1 checking", nil, "A", manual, unknown, storage.InstructionsStatusChecking, "", "", false},
		{"first text dirty pending", nil, "A", manual, dirty, storage.InstructionsStatusPending, "", InstructionsActionPending, false},
		{"first text auto dirty approves", nil, "A", auto, dirty, storage.InstructionsStatusApproved, "auto", InstructionsActionAutoApproved, false},
		{"pending manual clean stays pending", instrRec(storage.InstructionsStatusPending, "A", ""), "B", manual, clean, storage.InstructionsStatusPending, "", InstructionsActionPending, false},
		{"pending scan clean approves", instrRec(storage.InstructionsStatusPending, "A", ""), "A", scan, clean, storage.InstructionsStatusApproved, "scan", InstructionsActionAutoApproved, false},
		{"checking then held compares before-state", func() *storage.InstructionsRecord {
			r := instrRec(storage.InstructionsStatusChecking, "B", "A")
			r.StatusBeforeCheck, r.HashBeforeCheck = storage.InstructionsStatusChanged, storage.InstructionsHash("B")
			return r
		}(), "B", scan, dirty, storage.InstructionsStatusChanged, "", "", false},
		{"unknown mode is manual", instrRec(storage.InstructionsStatusApproved, "A", "A"), "B", instructionsPolicy{mode: "weird", quarantineOn: true}, clean, storage.InstructionsStatusChanged, "", InstructionsActionHeldChanged, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := decideInstructions(tc.prev, tc.text, storage.InstructionsHash(tc.text), tc.pol, tc.scan)
			assert.Equal(t, tc.status, d.status)
			assert.Equal(t, tc.approvedBy, d.approvedBy)
			assert.Equal(t, tc.approvedBy != "", d.approve)
			assert.Equal(t, tc.action, d.action)
			assert.Equal(t, tc.opReq, d.setOperatorReq)
		})
	}
}

func TestApplyInstructionsDecision_BeforeStateAndHistory(t *testing.T) {
	now := time.Now()
	prev := instrRec(storage.InstructionsStatusApproved, "A", "A")
	rec := prev.Clone()
	rec.Current, rec.CurrentHash = "B", storage.InstructionsHash("B")
	applyInstructionsDecision(rec, prev, instructionsDecision{status: storage.InstructionsStatusChecking}, now)
	assert.Equal(t, storage.InstructionsStatusApproved, rec.StatusBeforeCheck)
	assert.Equal(t, storage.InstructionsHash("A"), rec.HashBeforeCheck)
	assert.Equal(t, "A", *rec.Approved, "checking keeps the approved copy")

	applyInstructionsDecision(rec, rec.Clone(), instructionsDecision{status: storage.InstructionsStatusApproved, approve: true, approvedBy: "scan", final: true}, now)
	assert.Equal(t, "B", *rec.Approved)
	assert.Equal(t, "A", *rec.PreviousApproved)
	assert.Equal(t, storage.InstructionsHash("A"), rec.PreviousApprovedHash)
	assert.Empty(t, rec.StatusBeforeCheck)
	assert.True(t, rec.HadText)

	for i := 0; i < 20; i++ {
		rec.Current = strings.Repeat("y", i+1)
		rec.CurrentHash = storage.InstructionsHash(rec.Current)
		approveInstructionsCopy(rec, "op", now)
	}
	assert.Len(t, rec.ApprovedHistory, storage.MaxInstructionsHistory)
}

func TestEnforceInstructionsInvariant(t *testing.T) {
	r := instrRec(storage.InstructionsStatusApproved, "B", "A")
	assert.True(t, enforceInstructionsInvariant(r, nil))
	assert.Equal(t, storage.InstructionsStatusChanged, r.Status)
	r = instrRec(storage.InstructionsStatusApproved, "B", "")
	assert.True(t, enforceInstructionsInvariant(r, nil))
	assert.Equal(t, storage.InstructionsStatusPending, r.Status)
	r = instrRec(storage.InstructionsStatusApproved, "A", "A")
	assert.False(t, enforceInstructionsInvariant(r, nil))
}
