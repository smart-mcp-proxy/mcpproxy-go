package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

// Spec 149 (data-model §4): policy proposals. The bucket is created in slice
// 2; the submit and approve doors that use it arrive in slice 3.

// PolicyProposal is one stored proposal. Ops and Document are kept as opaque
// JSON so storage does not depend on the policy package.
type PolicyProposal struct {
	ID         string          `json:"id"`
	Base       uint64          `json:"base"`
	Ops        json.RawMessage `json:"ops,omitempty"`
	Document   []byte          `json:"document,omitempty"`
	Diff       json.RawMessage `json:"diff,omitempty"`
	Label      string          `json:"label,omitempty"`
	Proposer   PolicyActor     `json:"proposer"`
	Door       string          `json:"door"`
	Reason     string          `json:"reason,omitempty"`
	DecisionID string          `json:"decision_id,omitempty"`
	State      string          `json:"state"`
	Created    time.Time       `json:"created"`
	Closed     time.Time       `json:"closed,omitempty"`
	ClosedBy   *PolicyActor    `json:"closed_by,omitempty"`
	Applied    uint64          `json:"applied,omitempty"`
}

// PutPolicyProposal stores (creates or replaces) a proposal.
func (m *Manager) PutPolicyProposal(p *PolicyProposal) error {
	if p == nil || p.ID == "" {
		return fmt.Errorf("policy proposal needs an id")
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(PolicyProposalsBucket))
		if err != nil {
			return err
		}
		return b.Put([]byte(p.ID), data)
	})
}

// GetPolicyProposal returns a proposal, or nil.
func (m *Manager) GetPolicyProposal(id string) (*PolicyProposal, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var p *PolicyProposal
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(PolicyProposalsBucket))
		if b == nil {
			return nil
		}
		v := b.Get([]byte(id))
		if v == nil {
			return nil
		}
		p = &PolicyProposal{}
		return json.Unmarshal(v, p)
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// ListPolicyProposals returns every stored proposal in key order.
func (m *Manager) ListPolicyProposals() ([]PolicyProposal, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []PolicyProposal
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(PolicyProposalsBucket))
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var p PolicyProposal
			if err := json.Unmarshal(v, &p); err != nil {
				return nil
			}
			out = append(out, p)
			return nil
		})
	})
	return out, err
}

// DeletePolicyProposal removes a proposal (pruning of closed proposals).
func (m *Manager) DeletePolicyProposal(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(PolicyProposalsBucket))
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}
