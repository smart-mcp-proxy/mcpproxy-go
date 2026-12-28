package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 149 slice 2 (research R3, R8): policy revisions in BBolt.
//
// A revision is one accepted policy document. Ids only grow per install and
// are never reused: a staged write takes its id from policy_next_id whether it
// commits or rolls back, and pruning never lowers the counter.

// Buckets and meta keys.
const (
	PolicyRevisionsBucket = "policy_revisions"
	PolicyProposalsBucket = "policy_proposals"

	PolicyHeadKey     = "policy_head"
	PolicyNextIDKey   = "policy_next_id"
	PolicyPendingKey  = "policy_pending"
	PolicyMigratedKey = "policy_migrated"

	// policyNoticeKeyPrefix prefixes the meta keys of one-time notices.
	policyNoticeKeyPrefix = "policy_notice:"
	// PolicyNoticeMigration is the notice the first-start migration leaves.
	PolicyNoticeMigration = "policy_migration"

	// PolicyRevisionsKept is how many revisions are kept (newest first).
	PolicyRevisionsKept = 50

	// PolicyPendingPin is the sentinel stored pin of a credential whose
	// binding is being changed by a staged policy write. No profile can have
	// this name (it is not a slug), so every release resolves it to deny-all.
	PolicyPendingPin = "__policy_pending__"
)

// ErrPolicyPendingExists is returned when a write is staged while another
// staged write has not been committed or rolled back.
var ErrPolicyPendingExists = errors.New("a staged policy write is pending")

// ErrNoPolicyPending is returned by commit or rollback with nothing staged.
var ErrNoPolicyPending = errors.New("no staged policy write")

// PolicyActor is who made a revision.
type PolicyActor struct {
	Kind         string `json:"kind"`
	Name         string `json:"name,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
}

// PolicyRevision is one accepted document (data-model §4).
type PolicyRevision struct {
	ID        uint64          `json:"id"`
	Hash      string          `json:"hash"`
	Time      time.Time       `json:"time"`
	Source    string          `json:"source"`
	Actor     PolicyActor     `json:"actor"`
	Base      uint64          `json:"base"`
	Label     string          `json:"label,omitempty"`
	Summary   json.RawMessage `json:"summary,omitempty"`
	Canonical []byte          `json:"canonical,omitempty"`
	YAML      []byte          `json:"yaml,omitempty"`
	FileHash  string          `json:"file_hash"`
}

// Kinds of a PolicyPinWrite.
const (
	PolicyPinToken  = "token"
	PolicyPinClient = "client"
)

// PolicyPinWrite is the stored pin of one credential: an agent token (by
// name, ownerless only) or a client (API-key record and browser-login entry).
type PolicyPinWrite struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Pin  string `json:"pin"`
	Mode string `json:"mode,omitempty"`
	// Absent is set on a prior pin when the credential had no stored record;
	// rollback then leaves it alone.
	Absent bool `json:"absent,omitempty"`
}

// PolicyPending is a staged policy write (research R8 step 3).
type PolicyPending struct {
	Revision  PolicyRevision   `json:"revision"`
	PriorHead uint64           `json:"prior_head"`
	Pins      []PolicyPinWrite `json:"pins,omitempty"`       // final pins, written at commit
	PriorPins []PolicyPinWrite `json:"prior_pins,omitempty"` // restored on rollback
	// ConfigBackup is the config file bytes before the closed mirror was
	// written (nil when unchanged), so a rollback can put them back.
	ConfigBackup []byte `json:"config_backup,omitempty"`
	// Activity is an opaque row written in the commit transaction (slice 3).
	Activity json.RawMessage `json:"activity,omitempty"`
}

func policyKey(id uint64) []byte {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], id)
	return k[:]
}

func metaUint(meta *bbolt.Bucket, key string) uint64 {
	if meta == nil {
		return 0
	}
	v := meta.Get([]byte(key))
	if len(v) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

func putMetaUint(meta *bbolt.Bucket, key string, v uint64) error {
	return meta.Put([]byte(key), policyKey(v))
}

func policyBuckets(tx *bbolt.Tx) (meta, revs *bbolt.Bucket, err error) {
	if meta, err = tx.CreateBucketIfNotExists([]byte(MetaBucket)); err != nil {
		return nil, nil, err
	}
	if revs, err = tx.CreateBucketIfNotExists([]byte(PolicyRevisionsBucket)); err != nil {
		return nil, nil, err
	}
	if _, err = tx.CreateBucketIfNotExists([]byte(PolicyProposalsBucket)); err != nil {
		return nil, nil, err
	}
	return meta, revs, nil
}

// EnsurePolicyBuckets creates the policy buckets.
func (m *Manager) EnsurePolicyBuckets() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		_, _, err := policyBuckets(tx)
		return err
	})
}

// PolicyHead returns the id of the revision in force (0 = none).
func (m *Manager) PolicyHead() (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var head uint64
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		head = metaUint(tx.Bucket([]byte(MetaBucket)), PolicyHeadKey)
		return nil
	})
	return head, err
}

// GetPolicyRevision returns revision id, or nil when it does not exist (never
// made, or pruned).
func (m *Manager) GetPolicyRevision(id uint64) (*PolicyRevision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rev *PolicyRevision
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(PolicyRevisionsBucket))
		if b == nil {
			return nil
		}
		v := b.Get(policyKey(id))
		if v == nil {
			return nil
		}
		rev = &PolicyRevision{}
		return json.Unmarshal(v, rev)
	})
	if err != nil {
		return nil, err
	}
	return rev, nil
}

// ListPolicyRevisions returns revisions newest first; limit <= 0 = all kept.
func (m *Manager) ListPolicyRevisions(limit int) ([]PolicyRevision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []PolicyRevision
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(PolicyRevisionsBucket))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var r PolicyRevision
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("policy revision %x: %w", k, err)
			}
			out = append(out, r)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// GetPolicyPending returns the staged write, or nil.
func (m *Manager) GetPolicyPending() (*PolicyPending, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var p *PolicyPending
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		v := meta.Get([]byte(PolicyPendingKey))
		if v == nil {
			return nil
		}
		p = &PolicyPending{}
		return json.Unmarshal(v, p)
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// readPolicyPinTx returns the stored pin of a credential (Absent when there is
// no stored record).
func readPolicyPinTx(tx *bbolt.Tx, w PolicyPinWrite) (PolicyPinWrite, error) {
	out := PolicyPinWrite{Kind: w.Kind, Name: w.Name, Absent: true}
	switch w.Kind {
	case PolicyPinToken:
		_, tok, err := findOwnerlessTokenByNameTx(tx, w.Name)
		if err != nil {
			return out, err
		}
		if tok != nil {
			out.Pin, out.Mode, out.Absent = tok.ProfilePin, tok.ProfileMode, false
		}
	case PolicyPinClient:
		_, tok, err := findClientTokenRecordLocked(tx, w.Name)
		if err != nil {
			return out, err
		}
		if tok != nil && tok.Kind == auth.KindClient {
			out.Pin, out.Mode, out.Absent = tok.ProfilePin, tok.ProfileMode, false
			return out, nil
		}
		b, err := getOAuthBindingTx(tx, w.Name)
		if err != nil {
			return out, err
		}
		if b != nil {
			out.Pin, out.Mode, out.Absent = b.ProfilePin, b.ProfileMode, false
		}
	}
	return out, nil
}

// findOwnerlessTokenByNameTx finds a regular (non-client), ownerless agent
// token by name.
func findOwnerlessTokenByNameTx(tx *bbolt.Tx, name string) ([]byte, *auth.AgentToken, error) {
	b := tx.Bucket([]byte(AgentTokensBucket))
	if b == nil {
		return nil, nil, nil
	}
	var (
		hash []byte
		tok  *auth.AgentToken
	)
	err := b.ForEach(func(k, v []byte) error {
		var t auth.AgentToken
		if json.Unmarshal(v, &t) != nil {
			return nil
		}
		if t.Name == name && t.UserID == "" && t.Kind != auth.KindClient {
			hash = append([]byte(nil), k...)
			tt := t
			tok = &tt
		}
		return nil
	})
	return hash, tok, err
}

// writePolicyPinTx sets a credential's stored pin. A credential with no stored
// record is skipped (a binding may name a subject that does not exist yet).
func writePolicyPinTx(tx *bbolt.Tx, w PolicyPinWrite) error {
	if w.Absent {
		return nil
	}
	switch w.Kind {
	case PolicyPinToken:
		hash, tok, err := findOwnerlessTokenByNameTx(tx, w.Name)
		if err != nil || tok == nil {
			return err
		}
		tok.ProfilePin = w.Pin
		data, err := json.Marshal(tok)
		if err != nil {
			return err
		}
		return tx.Bucket([]byte(AgentTokensBucket)).Put(hash, data)
	case PolicyPinClient:
		mode := w.Mode
		if mode == "" {
			mode = auth.ProfileModeLocked
		}
		err := writeClientBindingTx(tx, w.Name, w.Pin, mode)
		if errors.Is(err, ErrClientCredentialNotFound) {
			return nil
		}
		return err
	}
	return fmt.Errorf("unknown pin kind %q", w.Kind)
}

// StagePolicyRevision stages a policy write (research R8 step 3): it takes the
// next revision id, records the pending write with the current head as its
// base, captures the current stored pins of every credential in p.Pins and
// sets each of them to PolicyPendingPin, all in one transaction. It refuses
// when a write is already staged. It returns the revision id.
func (m *Manager) StagePolicyRevision(p *PolicyPending) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var id uint64
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, _, err := policyBuckets(tx)
		if err != nil {
			return err
		}
		if meta.Get([]byte(PolicyPendingKey)) != nil {
			return ErrPolicyPendingExists
		}
		head := metaUint(meta, PolicyHeadKey)
		next := metaUint(meta, PolicyNextIDKey)
		if next <= head {
			next = head + 1
		}
		if next == 0 {
			next = 1
		}
		id = next
		if err := putMetaUint(meta, PolicyNextIDKey, next+1); err != nil {
			return err
		}
		p.Revision.ID = id
		p.Revision.Base = head
		p.PriorHead = head
		p.PriorPins = nil
		for _, w := range p.Pins {
			prior, err := readPolicyPinTx(tx, w)
			if err != nil {
				return err
			}
			p.PriorPins = append(p.PriorPins, prior)
			if prior.Absent {
				continue
			}
			mode := prior.Mode
			if w.Kind == PolicyPinClient {
				mode = auth.ProfileModeLocked
			}
			if err := writePolicyPinTx(tx, PolicyPinWrite{Kind: w.Kind, Name: w.Name, Pin: PolicyPendingPin, Mode: mode}); err != nil {
				return fmt.Errorf("stage pin of %s %q: %w", w.Kind, w.Name, err)
			}
		}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		return meta.Put([]byte(PolicyPendingKey), data)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// SetPolicyPendingConfigBackup records the config bytes a staged write must
// restore on rollback.
func (m *Manager) SetPolicyPendingConfigBackup(data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		var p PolicyPending
		v := meta.Get([]byte(PolicyPendingKey))
		if v == nil {
			return ErrNoPolicyPending
		}
		if err := json.Unmarshal(v, &p); err != nil {
			return err
		}
		p.ConfigBackup = data
		out, err := json.Marshal(p)
		if err != nil {
			return err
		}
		return meta.Put([]byte(PolicyPendingKey), out)
	})
}

// CommitPolicyPending commits the staged write (research R8 step 6): the
// revision is stored, becomes the head, the final pins are written, the
// pending record is removed and old revisions are pruned, in one transaction.
// commitHook, when set, runs inside the same transaction (the activity row).
func (m *Manager) CommitPolicyPending() (*PolicyRevision, error) {
	return m.CommitPolicyPendingWith(nil)
}

// CommitPolicyPendingWith is CommitPolicyPending with a hook that runs inside
// the commit transaction.
func (m *Manager) CommitPolicyPendingWith(hook func(tx *bbolt.Tx, p *PolicyPending) error) (*PolicyRevision, error) {
	rev, _, err := m.commitPolicyPending(hook)
	return rev, err
}

// CommitPolicyPendingRow is CommitPolicyPending that also returns the
// policy_change row written in the commit (nil when none was staged).
func (m *Manager) CommitPolicyPendingRow() (*PolicyRevision, *ActivityRecord, error) {
	return m.commitPolicyPending(nil)
}

func (m *Manager) commitPolicyPending(hook func(tx *bbolt.Tx, p *PolicyPending) error) (*PolicyRevision, *ActivityRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rev *PolicyRevision
	var committedRow *ActivityRecord
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, revs, err := policyBuckets(tx)
		if err != nil {
			return err
		}
		v := meta.Get([]byte(PolicyPendingKey))
		if v == nil {
			return ErrNoPolicyPending
		}
		var p PolicyPending
		if err := json.Unmarshal(v, &p); err != nil {
			return err
		}
		for i, w := range p.Pins {
			if i < len(p.PriorPins) && p.PriorPins[i].Absent {
				continue
			}
			if err := writePolicyPinTx(tx, w); err != nil {
				return fmt.Errorf("commit pin of %s %q: %w", w.Kind, w.Name, err)
			}
		}
		data, err := json.Marshal(p.Revision)
		if err != nil {
			return err
		}
		if err := revs.Put(policyKey(p.Revision.ID), data); err != nil {
			return err
		}
		if err := putMetaUint(meta, PolicyHeadKey, p.Revision.ID); err != nil {
			return err
		}
		if next := metaUint(meta, PolicyNextIDKey); next <= p.Revision.ID {
			if err := putMetaUint(meta, PolicyNextIDKey, p.Revision.ID+1); err != nil {
				return err
			}
		}
		// Spec 149 research R8: the policy_change row of the write is part
		// of the commit, so a crash right after the commit still has it.
		if len(p.Activity) > 0 {
			var row ActivityRecord
			if err := json.Unmarshal(p.Activity, &row); err != nil {
				return fmt.Errorf("staged policy activity row: %w", err)
			}
			if row.PolicyChange == nil {
				row.PolicyChange = &PolicyChangeRef{}
			}
			row.PolicyChange.Revision = p.Revision.ID
			row.PolicyChange.Base = p.Revision.Base
			if row.Timestamp.IsZero() {
				row.Timestamp = p.Revision.Time
			}
			prepareActivity(&row)
			if err := saveActivityTx(tx, &row); err != nil {
				return err
			}
			committedRow = &row
		}
		if hook != nil {
			if err := hook(tx, &p); err != nil {
				return err
			}
		}
		if err := meta.Delete([]byte(PolicyPendingKey)); err != nil {
			return err
		}
		if err := prunePolicyRevisionsTx(revs, PolicyRevisionsKept); err != nil {
			return err
		}
		r := p.Revision
		rev = &r
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return rev, committedRow, nil
}

func prunePolicyRevisionsTx(revs *bbolt.Bucket, keep int) error {
	n := 0
	cc := revs.Cursor()
	for k, _ := cc.First(); k != nil; k, _ = cc.Next() {
		n++
	}
	if n <= keep {
		return nil
	}
	var drop [][]byte
	c := revs.Cursor()
	for k, _ := c.First(); k != nil && n-len(drop) > keep; k, _ = c.Next() {
		drop = append(drop, append([]byte(nil), k...))
	}
	for _, k := range drop {
		if err := revs.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// RollbackPolicyPending drops the staged write and restores the prior stored
// pins in one transaction. The revision id stays consumed.
func (m *Manager) RollbackPolicyPending() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, _, err := policyBuckets(tx)
		if err != nil {
			return err
		}
		v := meta.Get([]byte(PolicyPendingKey))
		if v == nil {
			return ErrNoPolicyPending
		}
		var p PolicyPending
		if err := json.Unmarshal(v, &p); err != nil {
			return err
		}
		for _, w := range p.PriorPins {
			if err := writePolicyPinTx(tx, w); err != nil {
				return fmt.Errorf("restore pin of %s %q: %w", w.Kind, w.Name, err)
			}
		}
		return meta.Delete([]byte(PolicyPendingKey))
	})
}

// WritePolicyPins sets stored pins outside a staged write (the mirror
// reconciler). Credentials with no stored record are skipped.
func (m *Manager) WritePolicyPins(pins []PolicyPinWrite) error {
	if len(pins) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		for _, w := range pins {
			prior, err := readPolicyPinTx(tx, w)
			if err != nil {
				return err
			}
			if prior.Absent {
				continue
			}
			if err := writePolicyPinTx(tx, w); err != nil {
				return err
			}
		}
		return nil
	})
}

// PolicyMigrated reports whether the first-start migration ran, and when.
func (m *Manager) PolicyMigrated() (bool, time.Time, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		ok bool
		at time.Time
	)
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		v := meta.Get([]byte(PolicyMigratedKey))
		if v == nil {
			return nil
		}
		ok = true
		t, err := time.Parse(time.RFC3339Nano, string(v))
		if err == nil {
			at = t
		}
		return nil
	})
	return ok, at, err
}

// SetPolicyMigrated records that the first-start migration ran.
func (m *Manager) SetPolicyMigrated(at time.Time) error {
	return m.RecordPolicyMigration(at, nil)
}

// PolicyNotice is a one-time notice for the administrator, kept in the meta
// bucket until dismissed.
type PolicyNotice struct {
	ID        string    `json:"id"`
	Revision  uint64    `json:"revision"`
	Backup    string    `json:"backup,omitempty"`
	At        time.Time `json:"at"`
	Dismissed bool      `json:"dismissed"`
}

// RecordPolicyMigration records that the first-start migration ran and, in
// the same transaction, the notice that says so (nil: none).
func (m *Manager) RecordPolicyMigration(at time.Time, n *PolicyNotice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, _, err := policyBuckets(tx)
		if err != nil {
			return err
		}
		if err := meta.Put([]byte(PolicyMigratedKey), []byte(at.UTC().Format(time.RFC3339Nano))); err != nil {
			return err
		}
		if n == nil {
			return nil
		}
		rec := *n
		rec.Dismissed = false
		if rec.At.IsZero() {
			rec.At = at
		}
		rec.At = rec.At.UTC()
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return meta.Put([]byte(policyNoticeKeyPrefix+rec.ID), data)
	})
}

// PolicyNotices returns every stored notice, dismissed or not, by id.
func (m *Manager) PolicyNotices() ([]PolicyNotice, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []PolicyNotice
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		c := meta.Cursor()
		prefix := []byte(policyNoticeKeyPrefix)
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			var n PolicyNotice
			if json.Unmarshal(v, &n) == nil {
				out = append(out, n)
			}
		}
		return nil
	})
	return out, err
}

// DismissPolicyNotice marks a notice dismissed. It reports false for an id
// that was never recorded; dismissing twice is not an error.
func (m *Manager) DismissPolicyNotice(id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		raw := meta.Get([]byte(policyNoticeKeyPrefix + id))
		if raw == nil {
			return nil
		}
		found = true
		var n PolicyNotice
		if err := json.Unmarshal(raw, &n); err != nil {
			return err
		}
		if n.Dismissed {
			return nil
		}
		n.Dismissed = true
		data, err := json.Marshal(n)
		if err != nil {
			return err
		}
		return meta.Put([]byte(policyNoticeKeyPrefix+id), data)
	})
	return found, err
}
