package runtime

import (
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 146 (reviewed upstream server instructions), plan D1: the one rule that
// decides an instructions record's status after every capture (FR-004/FR-005).

// MaxUpstreamInstructionsBytes caps upstream instructions (8 KiB). A larger
// text is unusable: it cannot be approved and is never served.
const MaxUpstreamInstructionsBytes = 8 * 1024

// Activity actions of an instructions_change row (FR-014).
const (
	InstructionsActionBaselined    = "baselined"
	InstructionsActionAutoApproved = "auto_approved"
	InstructionsActionPending      = "pending"
	InstructionsActionHeldChanged  = "held_changed"
	InstructionsActionRestored     = "restored"
	InstructionsActionApproved     = "approved"
	InstructionsActionBlocked      = "blocked"
	InstructionsActionUnblocked    = "unblocked"
	InstructionsActionUnusable     = "unusable"
	InstructionsActionAbsent       = "absent"
	InstructionsActionWithheld     = "withheld"
)

// instructionsScanState is what the scan of the current text says. known is
// false in phase 1 (the scan has not run yet).
type instructionsScanState struct{ known, clean, complete bool }

// instructionsPolicy is the trust policy read from storage under L1.
type instructionsPolicy struct {
	mode              config.TrustMode
	quarantineOn      bool
	serverQuarantined bool
}

// instructionsDecision is the outcome of decideInstructions.
type instructionsDecision struct {
	status         string // storage.InstructionsStatus*
	approve        bool   // the current text becomes the approved copy
	approvedBy     string // baseline | scan | auto
	action         string // "" or one of the InstructionsAction* values
	setOperatorReq bool   // set operator_review_required
	final          bool   // a final (not checking) decision
}

// instructionsPrevState returns the status and hash a decision compares with:
// for a checking record, the ones it had before the check.
func instructionsPrevState(prev *storage.InstructionsRecord) (status, hash string) {
	if prev == nil {
		return "", ""
	}
	if prev.Status == storage.InstructionsStatusChecking {
		return prev.StatusBeforeCheck, prev.HashBeforeCheck
	}
	return prev.Status, prev.CurrentHash
}

// decideInstructions is the whole status rule (FR-005, first match wins). It
// never reads or writes Blocked. An unknown trust mode is treated as manual.
// text is the captured text; currentHash its InstructionsHash.
func decideInstructions(prev *storage.InstructionsRecord, text, currentHash string, pol instructionsPolicy, scan instructionsScanState) instructionsDecision {
	prevStatus, prevHash := instructionsPrevState(prev)
	novel := func(status string) bool { return prevStatus != status || prevHash != currentHash }
	mode := pol.mode
	if mode != config.TrustModeAuto && mode != config.TrustModeScan {
		mode = config.TrustModeManual
	}
	// 1. Empty text.
	if text == "" {
		d := instructionsDecision{status: storage.InstructionsStatusAbsent, final: true}
		if prev == nil || prevStatus != storage.InstructionsStatusAbsent {
			d.action = InstructionsActionAbsent
		}
		return d
	}
	// 2. Oversized text.
	if len(text) > MaxUpstreamInstructionsBytes {
		d := instructionsDecision{status: storage.InstructionsStatusUnusable, final: true}
		if novel(storage.InstructionsStatusUnusable) {
			d.action = InstructionsActionUnusable
		}
		return d
	}
	hasApproved := prev.HasApproved()
	// 3. Equal to the approved copy.
	if hasApproved && currentHash == prev.ApprovedHash {
		d := instructionsDecision{status: storage.InstructionsStatusApproved, final: true}
		switch prevStatus {
		case storage.InstructionsStatusChanged, storage.InstructionsStatusUnusable, storage.InstructionsStatusAbsent:
			d.action = InstructionsActionRestored
		}
		return d
	}
	pending := func(setReq bool) instructionsDecision {
		d := instructionsDecision{status: storage.InstructionsStatusPending, setOperatorReq: setReq, final: true}
		if novel(storage.InstructionsStatusPending) {
			d.action = InstructionsActionPending
		}
		return d
	}
	// 4. Quarantined server: reviewed with the server, in every mode.
	if pol.serverQuarantined {
		return pending(true)
	}
	// 5. A server review left it pending.
	if prev != nil && prev.OperatorReviewRequired {
		return pending(false)
	}
	checking := instructionsDecision{status: storage.InstructionsStatusChecking}
	// 8 (manual, scan-independent): a changed text is held directly.
	if hasApproved && mode == config.TrustModeManual && pol.quarantineOn {
		d := instructionsDecision{status: storage.InstructionsStatusChanged, final: true}
		if novel(storage.InstructionsStatusChanged) {
			d.action = InstructionsActionHeldChanged
		}
		return d
	}
	if !scan.known {
		return checking
	}
	cleanComplete := scan.clean && scan.complete
	// 6. Trust everything (the served check decides serving).
	if mode == config.TrustModeAuto || !pol.quarantineOn {
		return instructionsDecision{status: storage.InstructionsStatusApproved, approve: true, approvedBy: "auto", action: InstructionsActionAutoApproved, final: true}
	}
	// 7. No approved copy.
	if !hasApproved {
		if (prev == nil || !prev.HadText) && cleanComplete {
			return instructionsDecision{status: storage.InstructionsStatusApproved, approve: true, approvedBy: "baseline", action: InstructionsActionBaselined, final: true}
		}
		if mode == config.TrustModeScan && cleanComplete {
			return instructionsDecision{status: storage.InstructionsStatusApproved, approve: true, approvedBy: "scan", action: InstructionsActionAutoApproved, final: true}
		}
		return pending(false)
	}
	// 8. An approved copy exists and the text differs (scan mode here).
	if cleanComplete {
		return instructionsDecision{status: storage.InstructionsStatusApproved, approve: true, approvedBy: "scan", action: InstructionsActionAutoApproved, final: true}
	}
	d := instructionsDecision{status: storage.InstructionsStatusChanged, final: true}
	if novel(storage.InstructionsStatusChanged) {
		d.action = InstructionsActionHeldChanged
	}
	return d
}

// applyInstructionsDecision writes d onto rec, whose Current/CurrentHash are
// already the captured text. Blocked is untouched.
func applyInstructionsDecision(rec *storage.InstructionsRecord, prev *storage.InstructionsRecord, d instructionsDecision, now time.Time) {
	if d.status == storage.InstructionsStatusChecking {
		if rec.Status != storage.InstructionsStatusChecking {
			s, h := instructionsPrevState(prev)
			rec.StatusBeforeCheck, rec.HashBeforeCheck = s, h
		}
		rec.Status = d.status
		return
	}
	rec.Status = d.status
	rec.StatusBeforeCheck, rec.HashBeforeCheck = "", ""
	if d.setOperatorReq {
		rec.OperatorReviewRequired = true
	}
	if d.approve {
		approveInstructionsCopy(rec, d.approvedBy, now)
	}
	if d.final && (rec.Current != "" || rec.CurrentBytes > 0) {
		rec.HadText = true
	}
}

// approveInstructionsCopy makes the current text the approved copy, keeping
// the replaced one as the before-state and in the bounded history.
func approveInstructionsCopy(rec *storage.InstructionsRecord, by string, now time.Time) {
	if rec.HasApproved() && rec.ApprovedHash != rec.CurrentHash {
		prevText := *rec.Approved
		rec.PreviousApproved = &prevText
		rec.PreviousApprovedHash = rec.ApprovedHash
	}
	text := rec.Current
	rec.Approved = &text
	rec.ApprovedHash = rec.CurrentHash
	rec.ApprovedAt = now
	rec.ApprovedBy = by
	rec.ApprovedHistory = append(rec.ApprovedHistory, storage.ApprovedInstructionsCopy{Text: text, Hash: rec.CurrentHash, ApprovedAt: now, ApprovedBy: by})
	if n := len(rec.ApprovedHistory); n > storage.MaxInstructionsHistory {
		rec.ApprovedHistory = append([]storage.ApprovedInstructionsCopy(nil), rec.ApprovedHistory[n-storage.MaxInstructionsHistory:]...)
	}
}

// enforceInstructionsInvariant demotes a record written as approved whose
// approved copy does not equal its current text (data-model invariant). It
// reports whether it had to demote.
func enforceInstructionsInvariant(rec *storage.InstructionsRecord, logger *zap.Logger) bool {
	if rec.Status != storage.InstructionsStatusApproved {
		return false
	}
	if rec.HasApproved() && rec.CurrentHash != "" && rec.ApprovedHash == rec.CurrentHash {
		return false
	}
	from := rec.Status
	if rec.HasApproved() {
		rec.Status = storage.InstructionsStatusChanged
	} else {
		rec.Status = storage.InstructionsStatusPending
	}
	if logger != nil {
		logger.Error("Refused an illegal instructions promotion to approved",
			zap.String("server", rec.ServerName), zap.String("from", from), zap.String("to", rec.Status),
			zap.String("current_hash", rec.CurrentHash), zap.String("approved_hash", rec.ApprovedHash))
	}
	return true
}
