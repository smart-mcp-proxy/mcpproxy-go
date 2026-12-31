package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

// Spec 146 (reviewed upstream server instructions) storage: one record per
// server in the upstream_instructions bucket, keyed by the exact server name.
// The bucket is in the removal purge set and the rename move set.

// InstructionsBucket holds one InstructionsRecord per server.
const InstructionsBucket = "upstream_instructions"

// Instructions record statuses (Spec 146 FR-004).
const (
	InstructionsStatusChecking = "checking"
	InstructionsStatusPending  = "pending"
	InstructionsStatusApproved = "approved"
	InstructionsStatusChanged  = "changed"
	InstructionsStatusUnusable = "unusable"
	InstructionsStatusAbsent   = "absent"
)

// InstructionsUnusableSize is the unusable reason of a text over the cap.
const InstructionsUnusableSize = "size"

// InstructionsHashSchemaVersion is the version of InstructionsHash.
const InstructionsHashSchemaVersion = 1

// MaxInstructionsHistory is how many approved copies a record keeps (FR-014).
const MaxInstructionsHistory = 11

// ErrInstructionsNotFound is returned when a server has no record.
var ErrInstructionsNotFound = errors.New("upstream instructions record not found")

// InstructionsHash is the Spec 146 FR-003 hash: "in1-" + lower-case hex
// SHA-256 of a domain-separated encoding of the exact bytes. "" for "".
func InstructionsHash(text string) string {
	if text == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("mcpproxy/upstream-instructions/v1\x00"))
	h.Write([]byte(text))
	return "in1-" + hex.EncodeToString(h.Sum(nil))
}

// InstructionsFinding is one scanner finding on the instructions text.
type InstructionsFinding struct {
	Rule     string   `json:"rule"`
	Severity string   `json:"severity"`
	Evidence string   `json:"evidence,omitempty"`
	Signals  []string `json:"signals,omitempty"`
}

// InstructionsScan is one scan of an instructions text (FR-011).
type InstructionsScan struct {
	Hash           string                `json:"hash"`
	HoldReason     string                `json:"hold_reason,omitempty"`
	BundleDigest   string                `json:"bundle_digest"`
	OwnToolsDigest string                `json:"own_tools_digest"`
	PeersDigest    string                `json:"peers_digest"`
	CaptureSeq     uint64                `json:"capture_seq"`
	Verdict        string                `json:"verdict"`
	Complete       bool                  `json:"complete"`
	Signals        []string              `json:"signals,omitempty"`
	Findings       []InstructionsFinding `json:"findings,omitempty"`
	ScannedAt      time.Time             `json:"scanned_at"`
	// CheckSeq orders the served-copy checks of one process (CheckBootID) by
	// when they read their inputs.
	CheckSeq    uint64 `json:"check_seq,omitempty"`
	CheckBootID string `json:"check_boot_id,omitempty"`
}

// CleanAndComplete reports whether the scan says clean with full coverage.
func (s *InstructionsScan) CleanAndComplete() bool {
	return s != nil && s.Complete && s.Verdict == "clean" && len(s.Findings) == 0
}

// ApprovedInstructionsCopy is one approved text with its approval facts.
type ApprovedInstructionsCopy struct {
	Text       string    `json:"text"`
	Hash       string    `json:"hash"`
	ApprovedAt time.Time `json:"approved_at"`
	ApprovedBy string    `json:"approved_by"`
}

// InstructionsRecord is the per-server review record (data-model.md).
type InstructionsRecord struct {
	ServerName             string                     `json:"server_name"`
	Status                 string                     `json:"status"`
	StatusBeforeCheck      string                     `json:"status_before_check,omitempty"`
	HashBeforeCheck        string                     `json:"hash_before_check,omitempty"`
	Blocked                bool                       `json:"blocked,omitempty"`
	OperatorReviewRequired bool                       `json:"operator_review_required,omitempty"`
	HadText                bool                       `json:"had_text"`
	CaptureBootID          string                     `json:"capture_boot_id"`
	CaptureSeq             uint64                     `json:"capture_seq"`
	UnusableReason         string                     `json:"unusable_reason,omitempty"`
	Current                string                     `json:"current"`
	CurrentHash            string                     `json:"current_hash"`
	CurrentBytes           int                        `json:"current_bytes"`
	Approved               *string                    `json:"approved,omitempty"`
	ApprovedHash           string                     `json:"approved_hash,omitempty"`
	ApprovedAt             time.Time                  `json:"approved_at,omitempty"`
	ApprovedBy             string                     `json:"approved_by,omitempty"`
	PreviousApproved       *string                    `json:"previous_approved,omitempty"`
	PreviousApprovedHash   string                     `json:"previous_approved_hash,omitempty"`
	ApprovedHistory        []ApprovedInstructionsCopy `json:"approved_history,omitempty"`
	HashSchemaVersion      int                        `json:"hash_schema_version"`
	Incarnation            int64                      `json:"incarnation"`
	Scan                   *InstructionsScan          `json:"scan,omitempty"`
	ServedCheck            *InstructionsScan          `json:"served_check,omitempty"`
	FirstSeen              time.Time                  `json:"first_seen"`
	UpdatedAt              time.Time                  `json:"updated_at"`
}

// HasApproved reports whether the record carries an approved copy.
func (r *InstructionsRecord) HasApproved() bool {
	return r != nil && r.Approved != nil && r.ApprovedHash != ""
}

// AutomaticallyApproved reports whether the approved copy was approved by a
// rule (baseline, scan, auto) rather than a person.
func (r *InstructionsRecord) AutomaticallyApproved() bool {
	switch r.ApprovedBy {
	case "baseline", "scan", "auto":
		return true
	}
	return false
}

// Clone returns a deep copy.
func (r *InstructionsRecord) Clone() *InstructionsRecord {
	if r == nil {
		return nil
	}
	data, err := json.Marshal(r)
	if err != nil {
		cp := *r
		return &cp
	}
	var out InstructionsRecord
	if json.Unmarshal(data, &out) != nil {
		cp := *r
		return &cp
	}
	return &out
}

// SaveInstructionsRecord upserts a record.
func (b *BoltDB) SaveInstructionsRecord(rec *InstructionsRecord) error {
	if rec == nil || rec.ServerName == "" {
		return errors.New("instructions record without a server name")
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return b.db.Update(func(tx *bbolt.Tx) error {
		bk, err := tx.CreateBucketIfNotExists([]byte(InstructionsBucket))
		if err != nil {
			return err
		}
		return bk.Put([]byte(rec.ServerName), data)
	})
}

// GetInstructionsRecord returns the record of serverName, or
// ErrInstructionsNotFound (wrapped).
func (b *BoltDB) GetInstructionsRecord(serverName string) (*InstructionsRecord, error) {
	var rec *InstructionsRecord
	err := b.db.View(func(tx *bbolt.Tx) error {
		bk := tx.Bucket([]byte(InstructionsBucket))
		var data []byte
		if bk != nil {
			data = bk.Get([]byte(serverName))
		}
		if data == nil {
			return fmt.Errorf("%w: %s", ErrInstructionsNotFound, serverName)
		}
		rec = &InstructionsRecord{}
		return json.Unmarshal(data, rec)
	})
	return rec, err
}

// ListInstructionsRecords returns every record.
func (b *BoltDB) ListInstructionsRecords() ([]*InstructionsRecord, error) {
	var out []*InstructionsRecord
	err := b.db.View(func(tx *bbolt.Tx) error {
		bk := tx.Bucket([]byte(InstructionsBucket))
		if bk == nil {
			return nil
		}
		return bk.ForEach(func(_, v []byte) error {
			var r InstructionsRecord
			if err := json.Unmarshal(v, &r); err != nil {
				return nil //nolint:nilerr // a corrupt row is skipped, never served
			}
			out = append(out, &r)
			return nil
		})
	})
	return out, err
}

// --- Manager mirrors ---

// SaveInstructionsRecord upserts a record.
func (m *Manager) SaveInstructionsRecord(rec *InstructionsRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.SaveInstructionsRecord(rec)
}

// GetInstructionsRecord returns a server's record.
func (m *Manager) GetInstructionsRecord(serverName string) (*InstructionsRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db.GetInstructionsRecord(serverName)
}

// ListInstructionsRecords returns every record.
func (m *Manager) ListInstructionsRecords() ([]*InstructionsRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db.ListInstructionsRecords()
}
