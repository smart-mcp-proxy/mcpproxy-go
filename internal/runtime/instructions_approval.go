package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Review-bound decisions of a person on upstream instructions (Spec 146
// FR-010), shaped like the skills gate (ApproveSkillsReviewedAt).

// ErrInstructionsUnusable refuses an approval of instructions that cannot be
// approved: no record, unusable, absent, or upstream_instructions "off".
// REST maps it to 422 instructions_unusable.
var ErrInstructionsUnusable = errors.New("instructions_unusable")

// StaleInstructionsReviewError refuses an approval whose expected hash is not
// the current text's hash. REST maps it to 409 review_out_of_date with
// stale.instructions "changed". Nothing was written.
type StaleInstructionsReviewError struct {
	Server      string
	Expected    string
	CurrentHash string
}

func (e *StaleInstructionsReviewError) Error() string {
	return fmt.Sprintf("instructions review of server %s is out of date (reviewed %s, current %s); nothing was approved", e.Server, e.Expected, e.CurrentHash)
}

// ApproveInstructionsReviewedAt approves serverName's current instructions
// text bound to what the reviewer saw: expectedHash (required) is the hash of
// the reviewed text and expectedIncarnation the server identity of the
// review (0 binds to the current one). Checked in this order:
// ErrServerReplaced, ErrInstructionsUnusable, *StaleInstructionsReviewError.
// A text already approved is left as it is (changed = false). The blocked
// mark is untouched; operator_review_required is cleared.
func (r *Runtime) ApproveInstructionsReviewedAt(ctx context.Context, serverName, expectedHash, approvedBy string, expectedIncarnation int64) (bool, error) {
	if expectedHash == "" {
		return false, &StaleInstructionsReviewError{Server: serverName}
	}
	return r.mutateInstructionsAt(ctx, serverName, expectedIncarnation, func(rec *storage.InstructionsRecord, off bool, now time.Time) (*instructionsEmit, error) {
		if off || rec == nil || rec.Status == storage.InstructionsStatusUnusable || rec.Status == storage.InstructionsStatusAbsent || rec.Current == "" {
			return nil, fmt.Errorf("%w: upstream instructions of server %s cannot be approved", ErrInstructionsUnusable, serverName)
		}
		if rec.CurrentHash != expectedHash || r.instructionsCaptureQueued(serverName, rec) {
			return nil, &StaleInstructionsReviewError{Server: serverName, Expected: expectedHash, CurrentHash: rec.CurrentHash}
		}
		if rec.Status == storage.InstructionsStatusApproved && rec.ApprovedHash == rec.CurrentHash && !rec.OperatorReviewRequired &&
			!rec.AutomaticallyApproved() {
			return nil, nil
		}
		previous := rec.ApprovedHash
		if rec.ApprovedHash != rec.CurrentHash {
			approveInstructionsCopy(rec, approvedBy, now)
		} else {
			rec.ApprovedBy, rec.ApprovedAt = approvedBy, now
		}
		rec.Status = storage.InstructionsStatusApproved
		rec.StatusBeforeCheck, rec.HashBeforeCheck = "", ""
		rec.OperatorReviewRequired = false
		rec.HadText = true
		rec.ServedCheck = nil // an operator-approved copy is served as approved
		if enforceInstructionsInvariant(rec, r.logger) {
			return nil, fmt.Errorf("instructions of server %s could not be approved", serverName)
		}
		return &instructionsEmit{action: InstructionsActionApproved, previousHash: previous, currentHash: rec.CurrentHash, approvedBy: approvedBy}, nil
	})
}

// SetInstructionsBlockedAt sets or clears the blocked mark of serverName's
// instructions. While blocked nothing is served, whatever the server sends
// and whatever the trust mode. A server with no record yet gets one holding
// only the mark. Refused with ErrServerReplaced on an incarnation mismatch.
func (r *Runtime) SetInstructionsBlockedAt(ctx context.Context, serverName string, blocked bool, by string, expectedIncarnation int64) (bool, error) {
	action := InstructionsActionUnblocked
	if blocked {
		action = InstructionsActionBlocked
	}
	return r.mutateInstructionsAt(ctx, serverName, expectedIncarnation, func(rec *storage.InstructionsRecord, _ bool, now time.Time) (*instructionsEmit, error) {
		if rec.Blocked == blocked {
			return nil, nil
		}
		rec.Blocked = blocked
		return &instructionsEmit{action: action, previousHash: rec.ApprovedHash, currentHash: rec.CurrentHash, reason: by}, nil
	})
}

// mutateInstructionsAt is the shared shape of a person's decision: capture
// the incarnation, take L1 (which re-checks it), read the record and the
// switch, let build decide, write, and emit after the lock is released. build
// receives a record (a fresh one when none exists; it is written only when
// build returns an emit) and may refuse.
func (r *Runtime) mutateInstructionsAt(ctx context.Context, serverName string, expectedIncarnation int64,
	build func(rec *storage.InstructionsRecord, off bool, now time.Time) (*instructionsEmit, error)) (bool, error) {
	if r.storageManager == nil {
		return false, errors.New("storage not initialised")
	}
	inc, err := r.CaptureApprovalIncarnation(serverName, expectedIncarnation)
	if err != nil {
		return false, err
	}
	var emit *instructionsEmit
	err = r.WithServerApprovalLockAt(serverName, inc, func() error {
		_, entry := r.instructionsPolicyHeld(serverName)
		if entry == nil {
			return fmt.Errorf("%w: %s", ErrServerNotFound, serverName)
		}
		prev, err := r.getInstructionsRecord(serverName)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		rec := prev.Clone()
		fresh := rec == nil
		if fresh {
			rec = &storage.InstructionsRecord{ServerName: serverName, FirstSeen: now, HashSchemaVersion: storage.InstructionsHashSchemaVersion}
		}
		e, err := build(rec, entry.UpstreamInstructionsOff(), now)
		if err != nil || e == nil {
			return err
		}
		if fresh && rec.Status == "" {
			rec.Status = storage.InstructionsStatusAbsent
		}
		if inc > 0 {
			rec.Incarnation = inc
		}
		rec.UpdatedAt = now
		if err := r.storageManager.SaveInstructionsRecord(rec); err != nil {
			return err
		}
		e.server = serverName
		e.status = InstructionsDisplayStatus(rec, entry.UpstreamInstructionsOff())
		e.changed = true
		emit = e
		return nil
	})
	if err != nil {
		return false, err
	}
	if emit == nil {
		return false, nil
	}
	r.flushInstructionsEmits(ctx, []instructionsEmit{*emit})
	return true, nil
}

// --- Server approval binding (Spec 146 FR-009, plan D7) ---

// checkServerApprovalInstructions returns a *StaleInstructionsReviewError
// when expectedHash is not the current hash of serverName's instructions
// record, nil when it is or when upstream_instructions is "off" (the binding
// is ignored then). Caller may or may not hold L1: it only reads.
func (r *Runtime) checkServerApprovalInstructions(serverName, expectedHash string, checkQueued bool) error {
	if r.storageManager == nil {
		return nil
	}
	_, entry := r.instructionsPolicyHeld(serverName)
	if entry != nil && entry.UpstreamInstructionsOff() {
		return nil
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil {
		return err
	}
	current := ""
	if rec != nil {
		current = rec.CurrentHash
	}
	if current != expectedHash || current == "" || (checkQueued && r.instructionsCaptureQueued(serverName, rec)) {
		return &StaleInstructionsReviewError{Server: serverName, Expected: expectedHash, CurrentHash: current}
	}
	// A hash of instructions that cannot be approved refuses the whole
	// server approval before anything is written.
	if rec.Status == storage.InstructionsStatusUnusable || rec.Status == storage.InstructionsStatusAbsent || rec.Current == "" {
		return fmt.Errorf("%w: upstream instructions of server %s cannot be approved", ErrInstructionsUnusable, serverName)
	}
	return nil
}

// CheckServerApprovalInstructions is the unlocked pre-check a server
// approval that carries expected_instructions_hash runs before its commit,
// so an ordinary mismatch writes nothing at all.
func (r *Runtime) CheckServerApprovalInstructions(serverName, expectedHash string) error {
	return r.checkServerApprovalInstructions(serverName, expectedHash, true)
}

// ApproveServerApprovalInstructionsHeld runs inside the server approval's
// critical section (the caller holds serverName's approval lock): it
// re-checks the binding and approves the current text as the server
// approval's approver, clearing operator_review_required. While
// upstream_instructions is "off" it does nothing. Activity rows are
// published after the caller's lock is released.
//
// The queued-capture test is not repeated here: the record cannot change
// while the caller holds L1, the pre-check before the tool writes already
// refused a queued handshake, and refusing now would leave those writes
// committed. A handshake stamped in between is decided after this approval.
func (r *Runtime) ApproveServerApprovalInstructionsHeld(serverName, expectedHash, by string) error {
	if err := r.checkServerApprovalInstructions(serverName, expectedHash, false); err != nil {
		return err
	}
	_, entry := r.instructionsPolicyHeld(serverName)
	if entry != nil && entry.UpstreamInstructionsOff() {
		return nil
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil || rec == nil {
		return err
	}
	if rec.Status == storage.InstructionsStatusUnusable || rec.Status == storage.InstructionsStatusAbsent || rec.Current == "" {
		return fmt.Errorf("%w: upstream instructions of server %s cannot be approved", ErrInstructionsUnusable, serverName)
	}
	now := time.Now().UTC()
	previous := rec.ApprovedHash
	if rec.ApprovedHash != rec.CurrentHash {
		approveInstructionsCopy(rec, by, now)
	} else if rec.AutomaticallyApproved() || rec.OperatorReviewRequired {
		rec.ApprovedBy, rec.ApprovedAt = by, now
	}
	rec.Status = storage.InstructionsStatusApproved
	rec.StatusBeforeCheck, rec.HashBeforeCheck = "", ""
	rec.OperatorReviewRequired = false
	rec.HadText = true
	rec.ServedCheck = nil
	rec.UpdatedAt = now
	if enforceInstructionsInvariant(rec, r.logger) {
		return fmt.Errorf("instructions of server %s could not be approved", serverName)
	}
	if err := r.storageManager.SaveInstructionsRecord(rec); err != nil {
		return err
	}
	emit := instructionsEmit{server: serverName, action: InstructionsActionApproved, previousHash: previous, currentHash: rec.CurrentHash,
		approvedBy: by, reason: "server_approval", changed: true, status: rec.Status}
	if r.instructions.begin() {
		go func() {
			defer r.instructions.wg.Done()
			r.flushInstructionsEmits(context.Background(), []instructionsEmit{emit})
		}()
	} else {
		r.flushInstructionsEmits(context.Background(), []instructionsEmit{emit})
	}
	return nil
}

// KeepInstructionsReviewHeld runs inside a server approval that carries no
// expected_instructions_hash (the caller holds serverName's approval lock):
// unless the current text is already the approved copy, the record is marked
// operator_review_required, so the text that was never shown to the
// approver (recorded, or from a handshake still queued) stays pending
// instead of being baselined once the server is trusted. A server with no
// record gets one holding only the mark. Nothing happens while
// upstream_instructions is "off".
func (r *Runtime) KeepInstructionsReviewHeld(serverName string) error {
	if r.storageManager == nil {
		return nil
	}
	_, entry := r.instructionsPolicyHeld(serverName)
	// Only the release of a quarantined server: re-approving a trusted
	// server's integrity scan leaves its instructions to its trust mode.
	if entry == nil || entry.UpstreamInstructionsOff() || !entry.Quarantined {
		return nil
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	queued := r.instructionsCaptureQueued(serverName, rec)
	if rec == nil {
		rec = &storage.InstructionsRecord{ServerName: serverName, FirstSeen: now, Status: storage.InstructionsStatusAbsent,
			HashSchemaVersion: storage.InstructionsHashSchemaVersion}
	} else if rec.OperatorReviewRequired ||
		(!queued && rec.HasApproved() && rec.ApprovedHash == rec.CurrentHash && rec.Status == storage.InstructionsStatusApproved) {
		return nil
	}
	rec.OperatorReviewRequired = true
	rec.UpdatedAt = now
	return r.storageManager.SaveInstructionsRecord(rec)
}

// InstructionsView is what the administrator REST door shows (FR-013).
type InstructionsView struct {
	Server      string
	Incarnation int64
	Off         bool
	Record      *storage.InstructionsRecord
	Served      bool
}

// InstructionsView returns serverName's instructions review data, or
// ErrServerNotFound when the server is not configured.
func (r *Runtime) InstructionsView(serverName string) (InstructionsView, error) {
	v := InstructionsView{Server: serverName}
	if r.storageManager == nil {
		return v, errors.New("storage not initialised")
	}
	_, entry := r.instructionsPolicyHeld(serverName)
	if entry == nil {
		return v, fmt.Errorf("%w: %s", ErrServerNotFound, serverName)
	}
	if inc, ok := r.ServerIncarnation(serverName); ok {
		v.Incarnation = inc
	}
	v.Off = entry.UpstreamInstructionsOff()
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil {
		return v, err
	}
	v.Record = rec
	_, _, v.Served = r.ApprovedInstructions(serverName)
	return v, nil
}

// InstructionsStatusFor is the instructions_status of serverName for server
// payloads (FR-013): none|checking|pending|approved|changed|unusable|absent|blocked|off.
func (r *Runtime) InstructionsStatusFor(sc *config.ServerConfig) string {
	if sc == nil || r.storageManager == nil {
		return ""
	}
	rec, err := r.getInstructionsRecord(sc.Name)
	if err != nil {
		return ""
	}
	return InstructionsDisplayStatus(rec, sc.UpstreamInstructionsOff())
}

// InstructionsStatusOf is InstructionsStatusFor by server name, from the
// committed configuration; "" when the server is not configured.
func (r *Runtime) InstructionsStatusOf(serverName string) string {
	if r == nil || r.storageManager == nil {
		return ""
	}
	sc, err := r.storageManager.GetUpstreamServer(serverName)
	if err != nil || sc == nil {
		return ""
	}
	return r.InstructionsStatusFor(sc)
}
