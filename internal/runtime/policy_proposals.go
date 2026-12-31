package runtime

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-034 and research R17: policy proposals. A proposal holds the
// base revision, the per-rule operations (or, from an administrator
// credential on the MCP door, a whole document), the proposer by credential
// id, a reason and a state. It changes nothing until an administrator
// approves it against the revision it was made on.

func newProposalID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	s := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
	return "pp-" + s[:12]
}

// createProposalLocked stores a proposal for a widening submission. The
// binding-write lock is held.
func (r *Runtime) createProposalLocked(_ context.Context, s PolicySubmission, head *PolicySnapshot, base, cand *policy.Document, cls policy.Classification) (*PolicyProposalView, error) {
	sm := r.policy.sm
	now := time.Now().UTC()
	all, err := sm.ListPolicyProposals()
	if err != nil {
		return nil, err
	}
	for i := range all {
		p := &all[i]
		// A pending proposal made on an older revision is stale and does not
		// use up the cap.
		r.markStale(p, head.Revision)
		if p.State != PolicyProposalPending && !p.Closed.IsZero() && now.Sub(p.Closed) > PolicyProposalRetention {
			if err := sm.DeletePolicyProposal(p.ID); err != nil {
				r.logger.Warn("old policy proposal could not be pruned", zap.String("id", p.ID), zap.Error(err))
			}
		}
	}
	if err := checkProposalCap(all, head.Revision, ""); err != nil {
		return nil, err
	}
	sum := policy.Summarize(policy.Diff(base, cand))
	diff, _ := json.Marshal(sum)
	sp := &storage.PolicyProposal{
		ID: newProposalID(), Base: head.Revision, Diff: diff, Label: cls.Label,
		Proposer: policyActorOf(s.Caller.Actor), Door: s.Door, Reason: s.Reason,
		DecisionID: s.DecisionID, State: PolicyProposalPending, Created: now,
	}
	if s.Document != nil {
		sp.Document, err = policy.CanonicalJSON(cand)
	} else {
		sp.Ops, err = json.Marshal(s.Ops)
	}
	if err != nil {
		return nil, err
	}
	if err := sm.PutPolicyProposal(sp); err != nil {
		return nil, err
	}
	r.recordPolicyChange(sp.Proposer, &storage.PolicyChangeRef{
		Door: s.Door, Outcome: storage.PolicyChangeProposed, Base: sp.Base,
		Label: cls.Label, Summary: diff, ProposalID: sp.ID,
	})
	r.publishEvent(newEvent(EventTypePolicyProposal, map[string]any{"id": sp.ID, "state": sp.State}))
	return r.proposalView(sp, s.Caller), nil
}

// checkProposalCap refuses one more pending proposal on revision head when
// PolicyProposalsPendingCap are pending on it already, not counting the
// proposal exceptID (a rebase returns that one to pending).
func checkProposalCap(all []storage.PolicyProposal, head uint64, exceptID string) error {
	pending := 0
	for i := range all {
		if all[i].State == PolicyProposalPending && all[i].Base == head && all[i].ID != exceptID {
			pending++
		}
	}
	if pending >= PolicyProposalsPendingCap {
		return fmt.Errorf("%w: %d are pending; approve or reject some first", ErrProposalCapReached, pending)
	}
	return nil
}

// proposalOps decodes a stored proposal's operations.
func proposalOps(p *storage.PolicyProposal) []policy.RuleOp {
	if len(p.Ops) == 0 {
		return nil
	}
	var ops []policy.RuleOp
	if err := json.Unmarshal(p.Ops, &ops); err != nil {
		return nil
	}
	return ops
}

// proposalCandidate rebuilds what approving p would put in force on base.
func proposalCandidate(p *storage.PolicyProposal, base *policy.Document) (*policy.Document, error) {
	if len(p.Document) > 0 {
		doc, issues := policy.Parse(p.Document)
		if doc == nil {
			return nil, &PolicyInvalidError{Errors: issues}
		}
		if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
			return nil, &PolicyInvalidError{Errors: errs}
		}
		return doc, nil
	}
	cand, issues := policy.ApplyOps(base, proposalOps(p))
	if cand == nil {
		return nil, &PolicyInvalidError{Errors: issues}
	}
	return cand, nil
}

// ownsProposal: ownership is by credential id, never by name (R17).
func ownsProposal(c PolicyCaller, p *storage.PolicyProposal) bool {
	return c.Actor.CredentialID != "" && c.Actor.CredentialID == p.Proposer.CredentialID
}

// credentialLive reports whether the credential behind an id still exists
// and may authenticate.
func (r *Runtime) credentialLive(id string) bool {
	if id == "" || r.policy == nil || r.policy.sm == nil {
		return false
	}
	sm := r.policy.sm
	now := time.Now()
	switch {
	case strings.HasPrefix(id, "grant:"):
		g, err := sm.GetOAuthGrant(strings.TrimPrefix(id, "grant:"))
		return err == nil && g != nil && GrantStateOf(g, now) == GrantStateActive
	case strings.HasPrefix(id, "token:"):
		rest := strings.TrimPrefix(id, "token:")
		name, created := rest, ""
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			name, created = rest[:i], rest[i+1:]
		}
		toks, err := sm.ListAgentTokens()
		if err != nil {
			return false
		}
		for i := range toks {
			t := &toks[i]
			if t.Name != name || t.Revoked || t.IsExpired() {
				continue
			}
			if created == "" && t.CreatedAt.IsZero() {
				return true
			}
			if created != "" && created == strconv.FormatInt(t.CreatedAt.UTC().UnixNano(), 10) {
				return true
			}
		}
	}
	return false
}

// proposalView renders a proposal for caller c: a scoped caller sees the
// effect of its own operations only (FR-033).
func (r *Runtime) proposalView(p *storage.PolicyProposal, c PolicyCaller) *PolicyProposalView {
	v := &PolicyProposalView{
		ID: p.ID, State: p.State, Base: p.Base, Label: p.Label, Door: p.Door, Reason: p.Reason,
		DecisionID: p.DecisionID, ProposerKind: p.Proposer.Kind, ProposerName: p.Proposer.Name,
		Ops: proposalOps(p), WholeDocument: len(p.Document) > 0, Created: p.Created, Applied: p.Applied,
	}
	if !p.Closed.IsZero() {
		t := p.Closed
		v.Closed = &t
	}
	if p.ClosedBy != nil {
		cb := *p.ClosedBy
		cb.CredentialID = ""
		v.ClosedBy = &cb
	}
	if p.Proposer.Kind != "" && p.Proposer.Kind != "api_key" && p.Proposer.Kind != "socket" {
		v.ProposerRevoked = !r.credentialLive(p.Proposer.CredentialID)
	}
	_ = json.Unmarshal(p.Diff, &v.Summary)
	// The diff against the proposal's base, when the base is still kept.
	var baseDoc *policy.Document
	if p.Base == 0 {
		baseDoc = orEmpty(nil)
	} else if _, d, err := r.PolicyRevision(p.Base); err == nil {
		baseDoc = d
	}
	if baseDoc != nil {
		if cand, err := proposalCandidate(p, baseDoc); err == nil {
			v.Changes = policy.Diff(baseDoc, cand)
		}
	}
	if !c.Admin {
		v.Changes = changesForOps(v.Changes, v.Ops)
		v.Summary = policy.Summarize(v.Changes)
		v.ProposerRevoked = false
	}
	return v
}

// markStaleLocked turns a pending proposal whose base is not the head into
// a stale one, once, with its policy_change row. The binding-write lock is
// held or the caller tolerates a duplicate check.
func (r *Runtime) markStale(p *storage.PolicyProposal, head uint64) bool {
	if p.State != PolicyProposalPending || p.Base == head {
		return false
	}
	p.State = PolicyProposalStale
	p.Closed = time.Now().UTC()
	if err := r.policy.sm.PutPolicyProposal(p); err != nil {
		r.logger.Warn("stale policy proposal could not be stored", zap.String("id", p.ID), zap.Error(err))
		return true
	}
	r.recordPolicyChange(p.Proposer, &storage.PolicyChangeRef{
		Door: p.Door, Outcome: storage.PolicyChangeStale, Base: p.Base, Label: p.Label,
		Summary: p.Diff, ProposalID: p.ID,
	})
	r.publishEvent(newEvent(EventTypePolicyProposal, map[string]any{"id": p.ID, "state": p.State}))
	return true
}

// ListPolicyProposals lists proposals (an administrator: all; a proposer:
// its own), newest first, optionally of one state. Pending proposals whose
// base is no longer the head are marked stale on the way.
func (r *Runtime) ListPolicyProposals(c PolicyCaller, state string) ([]PolicyProposalView, error) {
	if r.policy == nil || r.policy.sm == nil {
		return nil, ErrPolicyUnavailable
	}
	if !r.CanProposePolicy(c) {
		return nil, &PolicyForbiddenError{Reason: "this caller may not read policy proposals"}
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	all, err := r.policy.sm.ListPolicyProposals()
	if err != nil {
		return nil, err
	}
	head := r.PolicySnapshot().Revision
	out := []PolicyProposalView{}
	for i := range all {
		p := &all[i]
		if !c.Admin && !ownsProposal(c, p) {
			continue
		}
		r.markStale(p, head)
		if state != "" && p.State != state {
			continue
		}
		out = append(out, *r.proposalView(p, c))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// getProposalLocked loads a proposal the caller may see.
func (r *Runtime) getProposalLocked(c PolicyCaller, id string) (*storage.PolicyProposal, error) {
	if r.policy == nil || r.policy.sm == nil {
		return nil, ErrPolicyUnavailable
	}
	p, err := r.policy.sm.GetPolicyProposal(id)
	if err != nil {
		return nil, err
	}
	if p == nil || (!c.Admin && !ownsProposal(c, p)) {
		return nil, ErrProposalNotFound
	}
	r.markStale(p, r.PolicySnapshot().Revision)
	return p, nil
}

// GetPolicyProposal returns one proposal the caller may see.
func (r *Runtime) GetPolicyProposal(c PolicyCaller, id string) (*PolicyProposalView, error) {
	if !r.CanProposePolicy(c) {
		return nil, ErrProposalNotFound
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	p, err := r.getProposalLocked(c, id)
	if err != nil {
		return nil, err
	}
	return r.proposalView(p, c), nil
}

// ApprovePolicyProposal applies a pending proposal (administrator only).
// baseRev is the caller's If-Match: it must be the head and equal the
// proposal's base, else the proposal is stale (FR-034).
func (r *Runtime) ApprovePolicyProposal(_ context.Context, c PolicyCaller, door, id string, baseRev uint64) (out *PolicyOutcome, err error) {
	defer func() {
		if err != nil {
			r.recordPolicyRejection(c.Actor, door, baseRev, err)
		}
	}()
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	expect, head, err := r.policyHeadForWrite(baseRev)
	if err != nil {
		return nil, err
	}
	p, err := r.getProposalLocked(c, id)
	if err != nil {
		return nil, err
	}
	switch p.State {
	case PolicyProposalPending:
	case PolicyProposalStale:
		return nil, fmt.Errorf("%w (proposal base %d, revision in force %d)", ErrProposalStale, p.Base, head.Revision)
	default:
		return nil, fmt.Errorf("%w: it is %s", ErrProposalClosed, p.State)
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	cand, err := proposalCandidate(p, base)
	if err != nil {
		return nil, err
	}
	gb, ga, err := r.policyGuardValues(base, cand)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(base, cand, gb, ga)
	rev, err := r.applyCandidateLocked(c.Actor, PolicySourceProposal, base, cand, expect, cls.Label,
		storage.PolicyChangeApproved, p.ID)
	if err != nil {
		return nil, err
	}
	closer := policyActorOf(c.Actor)
	p.State, p.Closed, p.ClosedBy, p.Applied = PolicyProposalApproved, time.Now().UTC(), &closer, rev.ID
	if err := r.policy.sm.PutPolicyProposal(p); err != nil {
		r.logger.Error("policy proposal applied but its state could not be stored", zap.String("id", p.ID), zap.Error(err))
	}
	r.publishEvent(newEvent(EventTypePolicyProposal, map[string]any{"id": p.ID, "state": p.State}))
	return &PolicyOutcome{Revision: rev, Label: cls.Label, Proposal: r.proposalView(p, c)}, nil
}

// RejectPolicyProposal closes a pending (or stale) proposal unapplied.
func (r *Runtime) RejectPolicyProposal(_ context.Context, c PolicyCaller, door, id, reason string) (_ *PolicyProposalView, err error) {
	defer func() {
		if err != nil {
			r.recordPolicyRejection(c.Actor, door, 0, err)
		}
	}()
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	if len(reason) > PolicyProposalReasonMax {
		return nil, &PolicyInvalidError{Errors: []policy.Issue{{Path: "/reason", Code: policy.CodeTooLong, Message: "reason is too long"}}}
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	p, err := r.getProposalLocked(c, id)
	if err != nil {
		return nil, err
	}
	if p.State == PolicyProposalApproved || p.State == PolicyProposalRejected {
		return nil, fmt.Errorf("%w: it is %s", ErrProposalClosed, p.State)
	}
	closer := policyActorOf(c.Actor)
	p.State, p.Closed, p.ClosedBy = PolicyProposalRejected, time.Now().UTC(), &closer
	if err := r.policy.sm.PutPolicyProposal(p); err != nil {
		return nil, err
	}
	r.recordPolicyChange(closer, &storage.PolicyChangeRef{
		Door: door, Outcome: storage.PolicyChangeRejectedProposal, Base: p.Base, Label: p.Label,
		Summary: p.Diff, ProposalID: p.ID, Error: reason,
	})
	r.publishEvent(newEvent(EventTypePolicyProposal, map[string]any{"id": p.ID, "state": p.State}))
	return r.proposalView(p, c), nil
}

// RebasePolicyProposal re-applies a per-rule proposal's operations to the
// head and re-validates it; it is pending again on the new base.
func (r *Runtime) RebasePolicyProposal(_ context.Context, c PolicyCaller, door string, id string) (_ *PolicyProposalView, err error) {
	defer func() {
		if err != nil {
			r.recordPolicyRejection(c.Actor, door, 0, err)
		}
	}()
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	if _, err := r.reconcilePolicyFileLocked(); err != nil {
		return nil, err
	}
	head := r.PolicySnapshot()
	p, err := r.getProposalLocked(c, id)
	if err != nil {
		return nil, err
	}
	if p.State == PolicyProposalApproved || p.State == PolicyProposalRejected {
		return nil, fmt.Errorf("%w: it is %s", ErrProposalClosed, p.State)
	}
	if len(p.Document) > 0 {
		return nil, ErrProposalNotRebasable
	}
	all, err := r.policy.sm.ListPolicyProposals()
	if err != nil {
		return nil, err
	}
	if err := checkProposalCap(all, head.Revision, p.ID); err != nil {
		return nil, err
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	cand, err := proposalCandidate(p, base)
	if err != nil {
		return nil, err
	}
	gb, ga, err := r.policyGuardValues(base, cand)
	if err != nil {
		return nil, err
	}
	if err := checkDocumentSize(cand); err != nil {
		return nil, err
	}
	cls := policy.Classify(base, cand, gb, ga)
	diff, _ := json.Marshal(policy.Summarize(policy.Diff(base, cand)))
	p.Base, p.State, p.Closed, p.Label, p.Diff = head.Revision, PolicyProposalPending, time.Time{}, cls.Label, diff
	if err := r.policy.sm.PutPolicyProposal(p); err != nil {
		return nil, err
	}
	r.recordPolicyChange(policyActorOf(c.Actor), &storage.PolicyChangeRef{
		Door: door, Outcome: storage.PolicyChangeProposed, Base: p.Base, Label: p.Label,
		Summary: p.Diff, ProposalID: p.ID,
	})
	r.publishEvent(newEvent(EventTypePolicyProposal, map[string]any{"id": p.ID, "state": p.State}))
	return r.proposalView(p, c), nil
}

// IsPolicyProposalError reports whether err is one of the proposal errors.
func IsPolicyProposalError(err error) bool {
	return errors.Is(err, ErrProposalNotFound) || errors.Is(err, ErrProposalStale) ||
		errors.Is(err, ErrProposalClosed) || errors.Is(err, ErrProposalNotRebasable) ||
		errors.Is(err, ErrProposalCapReached)
}
