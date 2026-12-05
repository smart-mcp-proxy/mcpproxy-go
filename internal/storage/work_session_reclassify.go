package storage

import (
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

// QA of v0.76.0-rc.2 (defect B): up to v0.76.0-rc.2 a call refused before
// dispatch because its arguments failed validation (error class proxy_policy,
// fault domain client) was counted as a policy block. It is a plain failure
// (spec 124 "Failure", FR-016). The role of a row is fixed in its index entry
// when the row is indexed, so the entries and the summaries written under the
// old rule are corrected once, at start.

// workSessionValidationBlocksFixedKey marks the one-time correction (MetaBucket).
const workSessionValidationBlocksFixedKey = "work_session_validation_blocks_fixed"

type validationBlockFix struct {
	indexKey []byte
	value    []byte
	rec      *ActivityRecord
}

// CorrectValidationRefusalBlocks clears the policy-block mark of every index
// entry whose row is a validation refusal, and lowers the counts of its
// session's summary to match: the block counters of the row's server, and the
// last-failure facts when the row is that server's last failure. It returns
// the number of entries corrected.
//
// Only what is still stored can be corrected. A validation refusal whose row
// retention has already removed stays in the lifetime block count of its
// session; the stored counts, which drive navigation, are exact.
//
// The pass reads at most repairChunk entries per transaction, so it never
// holds the database's single writer for long. A row indexed meanwhile is
// indexed under the new rule and is left as it is. Interrupted, it resumes at
// the next start: an entry already corrected has no mark left to clear.
func (m *Manager) CorrectValidationRefusalBlocks() (int, error) {
	done := false
	_ = m.db.db.View(func(tx *bbolt.Tx) error {
		if b := tx.Bucket([]byte(MetaBucket)); b != nil {
			done = b.Get([]byte(workSessionValidationBlocksFixedKey)) != nil
		}
		return nil
	})
	if done {
		return 0, nil
	}

	fixed := 0
	var next []byte
	for {
		atEnd := false
		err := m.db.db.Update(func(tx *bbolt.Tx) error {
			rows := tx.Bucket([]byte(WorkSessionRowsBucket))
			acts := tx.Bucket([]byte(ActivityRecordsBucket))
			if rows == nil || acts == nil {
				atEnd = true
				return nil
			}
			var fixes []validationBlockFix
			c := rows.Cursor()
			var k, v []byte
			if next == nil {
				k, v = c.First()
			} else {
				k, v = c.Seek(next)
			}
			for n := 0; k != nil && n < repairChunk; k, v = c.Next() {
				n++
				flags, _ := parseIndexValue(v)
				if flags&rowFlagBlock == 0 {
					continue
				}
				_, actKey, ok := splitIndexKey(k)
				if !ok {
					continue
				}
				data := acts.Get(actKey)
				if data == nil {
					continue
				}
				rec := &ActivityRecord{}
				if err := rec.UnmarshalBinary(data); err != nil || !IsValidationRefusal(rec) {
					continue
				}
				fixes = append(fixes, validationBlockFix{
					indexKey: append([]byte(nil), k...),
					value:    append([]byte(nil), v...),
					rec:      rec,
				})
			}
			if k == nil {
				atEnd = true
			} else {
				next = append(next[:0], k...)
			}

			// The writes come after the reading: a cursor is not valid
			// across writes to its bucket.
			sums := tx.Bucket([]byte(WorkSessionsBucket))
			for _, f := range fixes {
				f.value[0] &^= rowFlagBlock
				if err := rows.Put(f.indexKey, f.value); err != nil {
					return fmt.Errorf("failed to correct work session index entry: %w", err)
				}
				fixed++
				if sums == nil {
					continue // a missing summary is rebuilt from the entries
				}
				s, err := loadSummary(sums, f.rec.WorkSessionID)
				if err != nil {
					return err
				}
				if s == nil {
					continue
				}
				s.unblockRow(f.rec)
				if err := storeSummary(sums, s); err != nil {
					return err
				}
			}
			if atEnd {
				meta, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
				if err != nil {
					return err
				}
				return meta.Put([]byte(workSessionValidationBlocksFixedKey), []byte(time.Now().UTC().Format(time.RFC3339)))
			}
			return nil
		})
		if err != nil {
			return fixed, fmt.Errorf("work session validation-refusal correction: %w", err)
		}
		if atEnd {
			return fixed, nil
		}
	}
}

// unblockRow takes back the block that a validation refusal was counted as.
// The row stays a failure.
func (s *WorkSessionSummary) unblockRow(r *ActivityRecord) {
	p := s.Servers[r.ServerName]
	if p == nil {
		return
	}
	if p.Blocks > 0 {
		p.Blocks--
	}
	if p.StoredBlocks > 0 {
		p.StoredBlocks--
	}
	if p.LastFailureBlock && p.LastFailureAt.Equal(r.Timestamp) && p.LastTool == r.ToolName {
		role := AttemptRole{Counted: true, Failed: true}
		p.LastFailureBlock = false
		p.LastReason = failureReason(r, role)
	}
}
