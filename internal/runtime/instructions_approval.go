package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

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
		if rec.CurrentHash != expectedHash {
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
