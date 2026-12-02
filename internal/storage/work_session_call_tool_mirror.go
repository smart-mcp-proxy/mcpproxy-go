package storage

import (
	"bytes"
	"fmt"

	"go.etcd.io/bbolt"
)

// A call through call_tool_read / _write / _destructive is stored as two rows:
// the upstream tool_call row and its call_tool_* mirror. The session timeline
// shows the call once: a paired mirror's entry is marked and linked to its
// tool_call row (WorkSessionMirrorLinksBucket), and the mirror is left out
// while that row's entry exists. indexActivityTx pairs a mirror when it is
// indexed; this pass pairs the entries an older version wrote and drops the
// links whose entry is gone.

type mirrorPairing struct {
	indexKey []byte
	value    []byte // the entry as it was read
	linked   []byte // the tool_call row's activity key; nil when unpaired
	mirror   bool   // the row is a call_tool_* row
}

// MarkCallToolMirrorEntries looks at every uncounted index entry without
// rowFlagPairingChecked (written by a version that did not pair call_tool_*
// rows, also one run again after this one), pairs the call_tool_* mirrors
// among them with their tool_call row, marks all of them checked, and returns
// how many mirrors it paired. Only the pairing bits and the link change: the
// role bits, the summaries and the counts stay as they are (a mirror is never
// counted).
//
// It runs at every start and stops between chunks when stop is closed. The
// index is read in bounded read transactions, and
// a row is read only for an unchecked uncounted entry (a counted entry is
// never a mirror), so once the entries of older versions are checked a start
// reads no rows. Changes are written in short write transactions, only when
// there is one to write; an entry changed since it was read is left for the
// next start.
func (m *Manager) MarkCallToolMirrorEntries(stop <-chan struct{}) (int, error) {
	paired := 0
	var next []byte
	for {
		if stopped(stop) {
			return paired, nil
		}
		var found []mirrorPairing
		atEnd := false
		if err := m.db.db.View(func(tx *bbolt.Tx) error {
			rows := tx.Bucket([]byte(WorkSessionRowsBucket))
			acts := tx.Bucket([]byte(ActivityRecordsBucket))
			if rows == nil || acts == nil {
				atEnd = true
				return nil
			}
			c := rows.Cursor()
			var k, v []byte
			if next == nil {
				k, v = c.First()
			} else {
				k, v = c.Seek(next)
				if k != nil && bytes.Equal(k, next) {
					k, v = c.Next()
				}
			}
			for n := 0; k != nil && n < repairChunk; k, v = c.Next() {
				n++
				next = append(next[:0], k...)
				if len(v) == 0 || v[0]&(rowFlagCounted|rowFlagPairingChecked|rowFlagCallToolMirror) != 0 {
					continue
				}
				_, actKey, ok := splitIndexKey(k)
				if !ok {
					continue
				}
				p := mirrorPairing{indexKey: append([]byte(nil), k...), value: append([]byte(nil), v...)}
				if data := acts.Get(actKey); data != nil {
					rec := &ActivityRecord{}
					if err := rec.UnmarshalBinary(data); err == nil && IsCallToolMirror(rec) {
						p.mirror = true
						p.linked = findMirrorPartnerTx(rows, acts, rec, actKey)
					}
				}
				found = append(found, p)
			}
			atEnd = k == nil
			return nil
		}); err != nil {
			return paired, fmt.Errorf("work session call_tool_* pairing: %w", err)
		}

		if len(found) > 0 {
			if err := m.db.db.Update(func(tx *bbolt.Tx) error {
				rows := tx.Bucket([]byte(WorkSessionRowsBucket))
				if rows == nil {
					return nil
				}
				links, err := tx.CreateBucketIfNotExists([]byte(WorkSessionMirrorLinksBucket))
				if err != nil {
					return err
				}
				for _, p := range found {
					// Write only over the entry as it was read: retention
					// may have changed (bodies removed) or deleted it since.
					if cur := rows.Get(p.indexKey); !bytes.Equal(cur, p.value) {
						continue
					}
					nv := append([]byte(nil), p.value...)
					// An unpaired mirror stays unchecked: its tool_call row may
					// be indexed later (backfill order), and the next start
					// looks again. One whose tool_call row is gone for good is
					// read once per start.
					if !p.mirror {
						nv[0] |= rowFlagPairingChecked
					}
					if p.linked != nil {
						if err := links.Put(p.indexKey, p.linked); err != nil {
							return fmt.Errorf("failed to link call_tool_* row: %w", err)
						}
						ws, ak, _ := splitIndexKey(p.indexKey)
						if err := links.Put(workSessionRowKey(ws, p.linked), ak); err != nil {
							return fmt.Errorf("failed to link call_tool_* row: %w", err)
						}
						nv[0] |= rowFlagCallToolMirror | rowFlagPairingChecked
						paired++
					}
					if bytes.Equal(nv, p.value) {
						continue
					}
					if err := rows.Put(p.indexKey, nv); err != nil {
						return fmt.Errorf("failed to update work session index entry: %w", err)
					}
				}
				return nil
			}); err != nil {
				return paired, fmt.Errorf("work session call_tool_* pairing: %w", err)
			}
		}
		if atEnd {
			break
		}
	}
	return paired, m.dropStaleMirrorLinks(stop)
}

// stopped reports whether stop is closed. The passes check it between
// chunks: what they wrote stays, and the next start goes on from there.
func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// dropStaleMirrorLinks removes the links an older version left behind when it
// removed an index entry, on either side of a pair (every retention path of
// this version removes both links with an entry).
func (m *Manager) dropStaleMirrorLinks(stop <-chan struct{}) error {
	var next []byte
	for {
		if stopped(stop) {
			return nil
		}
		var stale [][]byte
		atEnd := false
		if err := m.db.db.View(func(tx *bbolt.Tx) error {
			links := tx.Bucket([]byte(WorkSessionMirrorLinksBucket))
			rows := tx.Bucket([]byte(WorkSessionRowsBucket))
			acts := tx.Bucket([]byte(ActivityRecordsBucket))
			if links == nil {
				atEnd = true
				return nil
			}
			c := links.Cursor()
			var k, lv []byte
			if next == nil {
				k, lv = c.First()
			} else {
				k, lv = c.Seek(next)
				if k != nil && bytes.Equal(k, next) {
					k, lv = c.Next()
				}
			}
			for n := 0; k != nil && n < repairChunk; k, lv = c.Next() {
				n++
				next = append(next[:0], k...)
				var v []byte
				if rows != nil {
					v = rows.Get(k)
				}
				if staleMirrorLink(rows, acts, k, lv, v) {
					stale = append(stale, append([]byte(nil), k...))
				}
			}
			atEnd = k == nil
			return nil
		}); err != nil {
			return fmt.Errorf("work session call_tool_* links: %w", err)
		}
		if len(stale) > 0 {
			if err := m.db.db.Update(func(tx *bbolt.Tx) error {
				links := tx.Bucket([]byte(WorkSessionMirrorLinksBucket))
				rows := tx.Bucket([]byte(WorkSessionRowsBucket))
				acts := tx.Bucket([]byte(ActivityRecordsBucket))
				if links == nil {
					return nil
				}
				for _, k := range stale {
					// Still stale under the writer: a live row may have been
					// indexed and linked under this key meanwhile.
					if rows != nil && !staleMirrorLink(rows, acts, k, links.Get(k), rows.Get(k)) {
						continue
					}
					if err := links.Delete(k); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return fmt.Errorf("work session call_tool_* links: %w", err)
			}
		}
		if atEnd {
			return nil
		}
	}
}

// staleMirrorLink reports whether the link stored under index key k (value
// lv) is no longer needed: its own entry (v) or row is gone, or the row it
// points to has no entry or record any more, or, on the tool_call side, that
// row is no longer a marked mirror.
func staleMirrorLink(rows, acts *bbolt.Bucket, k, lv, v []byte) bool {
	if len(v) == 0 || len(lv) == 0 {
		return true
	}
	ws, ak, ok := splitIndexKey(k)
	if !ok {
		return true
	}
	// An older version can delete a row and keep its index entry.
	if acts == nil || acts.Get(ak) == nil || acts.Get(lv) == nil {
		return true
	}
	ov := rows.Get(workSessionRowKey(ws, lv))
	if len(ov) == 0 {
		return true
	}
	if v[0]&rowFlagCallToolMirror != 0 {
		return false
	}
	return ov[0]&rowFlagCallToolMirror == 0
}
