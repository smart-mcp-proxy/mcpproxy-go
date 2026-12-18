package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 3: submit, update and proposals (FR-030 - FR-034).
//
// Every write on the new doors (REST /policy, the CLI, the MCP `policy`
// tool) runs SubmitPolicy: reconcile the file, check the base revision
// (mandatory, FR-030), authorise the caller (FR-033), build the candidate
// (a whole document or per-rule operations), validate it, classify it
// against the head with the binding-guard value before and after (FR-031,
// research R14), then either apply it through the staged commit or store a
// proposal (FR-032). Every attempt writes one policy_change row (FR-024).

// PolicyConflictError is a write whose base revision is not the head.
type PolicyConflictError struct {
	Base, Current uint64
}

func (e *PolicyConflictError) Error() string {
	return fmt.Sprintf("policy revision conflict: base revision %d, the revision in force is %d", e.Base, e.Current)
}

// Is makes errors.Is(err, ErrPolicyConflict) hold.
func (e *PolicyConflictError) Is(target error) bool { return target == ErrPolicyConflict }

// PolicyInvalidError is a candidate that does not validate (422).
type PolicyInvalidError struct {
	Errors   []policy.Issue
	Warnings []policy.Issue
}

func (e *PolicyInvalidError) Error() string {
	if len(e.Errors) == 0 {
		return "policy document is invalid"
	}
	msg := "policy document is invalid: " + e.Errors[0].String()
	if len(e.Errors) > 1 {
		msg += fmt.Sprintf(" (and %d more)", len(e.Errors)-1)
	}
	return msg
}

// ErrPolicyForbidden refuses a policy operation the caller may not perform
// (FR-033).
var ErrPolicyForbidden = errors.New("policy operation not allowed for this caller")

// PolicyForbiddenError says why a caller was refused.
type PolicyForbiddenError struct{ Reason string }

func (e *PolicyForbiddenError) Error() string { return e.Reason }

// Is makes errors.Is(err, ErrPolicyForbidden) hold.
func (e *PolicyForbiddenError) Is(target error) bool { return target == ErrPolicyForbidden }

// Proposal and revision errors.
var (
	ErrProposalNotFound      = errors.New("policy proposal not found")
	ErrProposalStale         = errors.New("policy proposal is stale: the policy changed after it was made")
	ErrProposalClosed        = errors.New("policy proposal is closed")
	ErrProposalNotRebasable  = errors.New("only a per-rule proposal can be rebased; resubmit a whole-document proposal")
	ErrProposalCapReached    = errors.New("too many pending policy proposals")
	ErrPolicyRevisionNotKept = errors.New("policy revision is not kept")
	ErrPolicyNoCandidate     = errors.New("a policy submission needs a document or rule operations, not both")
)

// Proposal states (FR-034).
const (
	PolicyProposalPending  = "pending"
	PolicyProposalApproved = "approved"
	PolicyProposalRejected = "rejected"
	PolicyProposalStale    = "stale"
)

// Proposal limits (plan: Scale/Scope).
const (
	PolicyProposalsPendingCap = 200
	PolicyProposalRetention   = 90 * 24 * time.Hour
	PolicyProposalReasonMax   = 500
)

// PolicyCaller is who acts on the policy, as a door resolved it.
type PolicyCaller struct {
	Actor Actor
	// Admin is an administrator credential (admin API key, socket, server
	// edition admin).
	Admin bool
	// Profile is a scoped caller's effective profile ("" when it has none).
	Profile string
}

// PolicyCallerFromContext builds the caller of a request: an administrator
// when the request's credential is one, else a scoped caller with the given
// effective profile.
func PolicyCallerFromContext(ctx context.Context, a Actor, effectiveProfile string) PolicyCaller {
	ac := auth.AuthContextFromContext(ctx)
	admin := ac == nil || (ac.IsAdmin() && !ac.Anonymous)
	c := PolicyCaller{Actor: a, Admin: admin}
	if !admin {
		c.Profile = effectiveProfile
	}
	return c
}

// PolicySubmission is one write on a new door.
type PolicySubmission struct {
	Caller PolicyCaller
	// Door is the revision source: rest, cli, mcp or ui.
	Door string
	// Base is the revision the caller read (FR-030).
	Base uint64
	// Exactly one of Document and Ops.
	Document   *policy.Document
	Ops        []policy.RuleOp
	Reason     string
	DecisionID string
}

// PolicyOutcome is what a write made: a revision, a proposal, or nothing.
type PolicyOutcome struct {
	Revision *storage.PolicyRevision `json:"revision,omitempty"`
	Label    string                  `json:"label,omitempty"`
	Proposal *PolicyProposalView     `json:"proposal,omitempty"`
	NoChange bool                    `json:"no_change,omitempty"`
	Warnings []policy.Issue          `json:"warnings,omitempty"`
}

// PolicyCandidateView is the result of validate and diff (no write).
type PolicyCandidateView struct {
	BaseRevision uint64          `json:"base_revision"`
	Valid        bool            `json:"valid"`
	Errors       []policy.Issue  `json:"errors"`
	Warnings     []policy.Issue  `json:"warnings"`
	Requires     []string        `json:"requires,omitempty"`
	Label        string          `json:"label,omitempty"`
	GuardChanged bool            `json:"guard_changed,omitempty"`
	Summary      *policy.Summary `json:"summary,omitempty"`
	Changes      []policy.Change `json:"changes,omitempty"`
}

// PolicyProposalView is a proposal as the doors show it.
type PolicyProposalView struct {
	ID              string               `json:"id"`
	State           string               `json:"state"`
	Base            uint64               `json:"base"`
	Label           string               `json:"label,omitempty"`
	Door            string               `json:"door"`
	Reason          string               `json:"reason,omitempty"`
	DecisionID      string               `json:"decision_id,omitempty"`
	ProposerKind    string               `json:"proposer_kind,omitempty"`
	ProposerName    string               `json:"proposer_name,omitempty"`
	ProposerRevoked bool                 `json:"proposer_revoked,omitempty"`
	Ops             []policy.RuleOp      `json:"ops,omitempty"`
	WholeDocument   bool                 `json:"whole_document,omitempty"`
	Summary         policy.Summary       `json:"summary"`
	Changes         []policy.Change      `json:"changes,omitempty"`
	Created         time.Time            `json:"created"`
	Closed          *time.Time           `json:"closed,omitempty"`
	ClosedBy        *storage.PolicyActor `json:"closed_by,omitempty"`
	Applied         uint64               `json:"applied,omitempty"`
}

// ---- authorisation ----------------------------------------------------

// proposerAllowed reports whether a scoped caller may write or propose:
// its effective profile sets capabilities.policy: propose (FR-033).
func proposerAllowed(snap *PolicySnapshot, c PolicyCaller) bool {
	// A proposer must carry a credential id: proposal ownership compares it,
	// so an anonymous session (no id) never proposes, whatever its profile.
	if c.Admin || c.Profile == "" || c.Actor.CredentialID == "" || snap == nil || !snap.Active || snap.Document == nil {
		return false
	}
	p, ok := snap.Document.Profiles[c.Profile]
	return ok && p.Capabilities != nil && p.Capabilities.Policy == policy.PolicyCapabilityPropose
}

// CanProposePolicy reports whether the caller may use the proposer doors.
func (r *Runtime) CanProposePolicy(c PolicyCaller) bool {
	return c.Admin || proposerAllowed(r.PolicySnapshot(), c)
}

// authorizeSubmission applies FR-033 to a submission.
func authorizeSubmission(snap *PolicySnapshot, s PolicySubmission) error {
	if s.Caller.Admin {
		return nil
	}
	if !proposerAllowed(snap, s.Caller) {
		return &PolicyForbiddenError{Reason: "this caller may not change the policy: its effective profile does not set capabilities.policy: propose"}
	}
	if s.Document != nil {
		return &PolicyForbiddenError{Reason: "a scoped caller may submit only rule operations on its own profile, not a whole document"}
	}
	for i, op := range s.Ops {
		if op.Profile != s.Caller.Profile {
			return &PolicyForbiddenError{Reason: fmt.Sprintf("operation %d names a profile other than the caller's own", i)}
		}
	}
	return nil
}

func requireAdmin(c PolicyCaller) error {
	if c.Admin {
		return nil
	}
	return &PolicyForbiddenError{Reason: "administrator credentials required"}
}

// ---- candidate ----------------------------------------------------------

// buildCandidate applies a submission to the base document.
func buildCandidate(base *policy.Document, doc *policy.Document, ops []policy.RuleOp) (*policy.Document, []policy.Issue, error) {
	switch {
	case doc != nil && len(ops) > 0, doc == nil && len(ops) == 0:
		return nil, nil, ErrPolicyNoCandidate
	case doc != nil:
		cand, err := cloneDocument(doc)
		if err != nil {
			return nil, nil, &PolicyInvalidError{Errors: []policy.Issue{{Code: policy.CodeInvalidValue, Message: err.Error()}}}
		}
		errs, warns := policy.Validate(cand, nil)
		if len(errs) > 0 {
			return nil, nil, &PolicyInvalidError{Errors: errs, Warnings: warns}
		}
		return cand, warns, nil
	default:
		cand, issues := policy.ApplyOps(base, ops)
		if cand == nil {
			return nil, nil, &PolicyInvalidError{Errors: issues}
		}
		_, warns := policy.Validate(cand, nil)
		return cand, warns, nil
	}
}

// bindingGuardValuer is the optional value form of the binding guard
// (research R14). The server's guard implements it.
type bindingGuardValuer interface {
	BindingGuardValue(state GuardState) policy.GuardValue
}

// policyGuardValues returns the guard value of the two documents.
func (r *Runtime) policyGuardValues(before, after *policy.Document) (policy.GuardValue, policy.GuardValue, error) {
	g := r.BindingGuard()
	if g == nil {
		return policy.GuardValue{}, policy.GuardValue{}, nil
	}
	tokens, err := r.guardedBindingSnapshot()
	if err != nil {
		return policy.GuardValue{}, policy.GuardValue{}, fmt.Errorf("cannot inspect client bindings: %w", err)
	}
	oauth, err := r.oauthBindingSnapshot()
	if err != nil {
		return policy.GuardValue{}, policy.GuardValue{}, fmt.Errorf("cannot inspect browser-login bindings: %w", err)
	}
	sb := guardStateFromDocument(r.Config(), orEmpty(before), tokens, oauth)
	sa := guardStateFromDocument(r.Config(), orEmpty(after), tokens, oauth)
	if v, ok := g.(bindingGuardValuer); ok {
		return v.BindingGuardValue(sb), v.BindingGuardValue(sa), nil
	}
	// Without the value form, compare with the delta in both directions: a
	// binding bypassable on one side only is a changed value.
	var gb, ga policy.GuardValue
	for _, b := range g.BindingGuardDelta(sa, sb) {
		gb.Bypassable = append(gb.Bypassable, b.TokenName)
	}
	for _, b := range g.BindingGuardDelta(sb, sa) {
		ga.Bypassable = append(ga.Bypassable, b.TokenName)
	}
	gb.AnonymousHeld, ga.AnonymousHeld = len(gb.Bypassable) > 0, len(ga.Bypassable) > 0
	return gb, ga, nil
}

// ---- submit -------------------------------------------------------------

// SubmitPolicy is the write of the new doors (FR-030 - FR-033).
func (r *Runtime) SubmitPolicy(ctx context.Context, s PolicySubmission) (out *PolicyOutcome, err error) {
	defer func() {
		if err != nil {
			r.recordPolicyRejection(s.Caller.Actor, s.Door, s.Base, err)
		}
		if !s.Caller.Admin {
			out, err = scopeOutcome(s.Caller.Profile, out, err)
		}
	}()
	if len(s.Reason) > PolicyProposalReasonMax {
		return nil, &PolicyInvalidError{Errors: []policy.Issue{{Path: "/reason", Code: policy.CodeTooLong, Message: fmt.Sprintf("reason is longer than %d characters", PolicyProposalReasonMax)}}}
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	expect, head, err := r.policyHeadForWrite(s.Base)
	if err != nil {
		return nil, err
	}
	if err := authorizeSubmission(head, s); err != nil {
		return nil, err
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	cand, warns, err := buildCandidate(base, s.Document, s.Ops)
	if err != nil {
		return nil, err
	}
	if err := checkDocumentSize(cand); err != nil {
		return nil, err
	}
	if head.Active && sameDocument(base, cand) {
		r.recordPolicyChange(policyActorOf(s.Caller.Actor), &storage.PolicyChangeRef{
			Door: s.Door, Outcome: storage.PolicyChangeNoChange, Base: head.Revision, Revision: head.Revision,
		})
		return &PolicyOutcome{NoChange: true, Label: policy.LabelNarrowing, Warnings: warns}, nil
	}
	gb, ga, err := r.policyGuardValues(base, cand)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(base, cand, gb, ga)
	if cls.Label == policy.LabelWidening && (!s.Caller.Admin || s.Door == PolicySourceMCP) {
		p, err := r.createProposalLocked(ctx, s, head, base, cand, cls)
		if err != nil {
			return nil, err
		}
		return &PolicyOutcome{Proposal: p, Label: cls.Label, Warnings: warns}, nil
	}
	rev, err := r.applyCandidateLocked(s.Caller.Actor, s.Door, base, cand, expect, cls.Label, "", "")
	if err != nil {
		return nil, err
	}
	return &PolicyOutcome{Revision: rev, Label: cls.Label, Warnings: warns}, nil
}

// policyHeadForWrite reconciles the file and checks the base revision. The
// binding-write lock is held.
func (r *Runtime) policyHeadForWrite(baseRev uint64) (string, *PolicySnapshot, error) {
	ps := r.policy
	if ps == nil || ps.sm == nil {
		return "", nil, ErrPolicyUnavailable
	}
	expect, err := r.reconcilePolicyFileLocked()
	if err != nil {
		return "", nil, err
	}
	head := ps.Snapshot()
	if head.Refuse {
		return "", nil, ErrPolicyFileInvalid
	}
	if baseRev != head.Revision {
		return "", nil, &PolicyConflictError{Base: baseRev, Current: head.Revision}
	}
	return expect, head, nil
}

func sameDocument(a, b *policy.Document) bool {
	ha, errA := policy.Hash(a)
	hb, errB := policy.Hash(b)
	return errA == nil && errB == nil && ha == hb
}

// applyCandidateLocked runs the binding guard and the staged commit for a
// validated candidate. The binding-write lock is held.
func (r *Runtime) applyCandidateLocked(actor Actor, source string, base, cand *policy.Document, expect, label, outcome, proposalID string) (*storage.PolicyRevision, error) {
	if err := r.checkPolicyGuard(base, cand); err != nil {
		return nil, err
	}
	yaml, err := policy.CanonicalYAML(cand)
	if err != nil {
		return nil, err
	}
	if err := checkDocumentSize(cand); err != nil {
		return nil, err
	}
	return r.commitPolicyDocLocked(policyCommitInput{
		doc: cand, source: source, actor: policyActorOf(actor),
		fileBytes: yaml, writeFile: true, expectHash: expect,
		label: label, outcome: outcome, proposalID: proposalID,
	})
}

// ValidatePolicyCandidate is validate and diff (no write): the candidate's
// issues and, when it validates, its label and changes against the head.
// A scoped caller gets the effect of its own operations only (FR-033).
func (r *Runtime) ValidatePolicyCandidate(_ context.Context, c PolicyCaller, doc *policy.Document, ops []policy.RuleOp) (*PolicyCandidateView, error) {
	head := r.PolicySnapshot()
	if err := authorizeSubmission(head, PolicySubmission{Caller: c, Document: doc, Ops: ops}); err != nil {
		return nil, err
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	view := &PolicyCandidateView{BaseRevision: head.Revision, Errors: []policy.Issue{}, Warnings: []policy.Issue{}}
	cand, warns, err := buildCandidate(base, doc, ops)
	var inv *PolicyInvalidError
	switch {
	case errors.As(err, &inv):
		view.Errors = inv.Errors
		if inv.Warnings != nil {
			view.Warnings = inv.Warnings
		}
		if !c.Admin {
			view.Warnings = []policy.Issue{}
			view.Errors = opsOnlyIssues(view.Errors, c.Profile)
		}
		return view, nil
	case err != nil:
		return nil, err
	}
	view.Valid = true
	if warns != nil {
		view.Warnings = warns
	}
	view.Requires = policy.RequiredFeatures(cand)
	gb, ga, err := r.policyGuardValues(base, cand)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(base, cand, gb, ga)
	view.Label, view.GuardChanged = cls.Label, cls.GuardChanged
	changes := policy.Diff(base, cand)
	if !c.Admin {
		changes = changesForOps(changes, ops)
		view.Warnings = opsOnlyIssues(view.Warnings, c.Profile)
		view.Requires = nil
		view.GuardChanged = false
	}
	sum := policy.Summarize(changes)
	view.Summary, view.Changes = &sum, changes
	return view, nil
}

// checkDocumentSize refuses a candidate whose file would be larger than the
// loader accepts: committing it would leave a policy.yaml no start can load.
// checkDocumentSize refuses a document either stored form of which (the
// file's YAML, the revision's canonical JSON) the loader would refuse.
func checkDocumentSize(cand *policy.Document) error {
	for _, form := range []func(*policy.Document) ([]byte, error){policy.CanonicalYAML, policy.CanonicalJSON} {
		b, err := form(cand)
		if err != nil {
			return err
		}
		if int64(len(b)) > policy.MaxDocumentBytes {
			return documentTooLarge(len(b))
		}
	}
	return nil
}

func documentTooLarge(n int) error {
	return &PolicyInvalidError{Errors: []policy.Issue{{Code: policy.CodeTooLarge,
		Message: fmt.Sprintf("the policy document would be %d bytes; the limit is %d", n, policy.MaxDocumentBytes)}}}
}

// scopeOutcome is what a scoped proposer may learn from its own submission
// (FR-033): the revision's id and label, never the document; issues about its
// operations or its own profile only; and no detail of an error outside them.
func scopeOutcome(profile string, out *PolicyOutcome, err error) (*PolicyOutcome, error) {
	if err != nil {
		var inv *PolicyInvalidError
		var conflict *PolicyConflictError
		var forbidden *PolicyForbiddenError
		switch {
		case errors.As(err, &inv):
			errs := opsOnlyIssues(inv.Errors, profile)
			for _, is := range inv.Errors {
				if is.Code == policy.CodeTooLarge && is.Path == "" {
					errs = append(errs, is) // says nothing about any profile
				}
			}
			if len(errs) == 0 {
				errs = []policy.Issue{{Code: "invalid_elsewhere", Message: "the policy in force cannot take this change; ask an administrator"}}
			}
			return nil, &PolicyInvalidError{Errors: errs, Warnings: []policy.Issue{}}
		case errors.Is(err, ErrPolicyFileInvalid):
			return nil, ErrPolicyFileInvalid // its detail may name any profile
		case errors.As(err, &conflict), errors.As(err, &forbidden),
			errors.Is(err, ErrPolicyUnavailable), errors.Is(err, ErrPolicyNoCandidate),
			IsPolicyProposalError(err):
			return nil, err
		}
		return nil, errors.New("the policy change could not be made; ask an administrator")
	}
	if out == nil {
		return nil, nil
	}
	scoped := *out
	scoped.Warnings = opsOnlyIssues(out.Warnings, profile)
	if out.Revision != nil {
		scoped.Revision = &storage.PolicyRevision{ID: out.Revision.ID, Hash: out.Revision.Hash, Time: out.Revision.Time,
			Source: out.Revision.Source, Base: out.Revision.Base, Label: out.Revision.Label,
			Actor: storage.PolicyActor{Kind: out.Revision.Actor.Kind, Name: out.Revision.Actor.Name}}
	}
	return &scoped, nil
}

// changesForOps keeps the rule changes the operations name.
func changesForOps(changes []policy.Change, ops []policy.RuleOp) []policy.Change {
	named := map[string]bool{}
	for _, ref := range policy.OpsRuleRefs(ops) {
		named[ref] = true
	}
	out := []policy.Change{}
	for _, ch := range changes {
		if ch.Kind == policy.ChangeRule && named[ch.Profile+"/"+ch.RuleID] {
			out = append(out, ch)
		}
	}
	return out
}

// opsOnlyIssues keeps the issues about the operations or the caller's own
// profile, so a proposer never learns of another profile's content.
func opsOnlyIssues(issues []policy.Issue, profile string) []policy.Issue {
	out := []policy.Issue{}
	prefix := "/profiles/" + profile
	for _, is := range issues {
		if hasPathPrefix(is.Path, "/ops") || hasPathPrefix(is.Path, prefix) {
			out = append(out, is)
		}
	}
	return out
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || (len(path) > len(prefix) && path[:len(prefix)] == prefix && path[len(prefix)] == '/')
}

// ---- rollback and history ----------------------------------------------

// RollbackPolicy makes a new revision with the content of revision to
// (FR-030): source rollback, also when the content equals the head.
func (r *Runtime) RollbackPolicy(_ context.Context, c PolicyCaller, door string, baseRev, to uint64) (out *PolicyOutcome, err error) {
	defer func() {
		if err != nil {
			r.recordPolicyRejection(c.Actor, PolicySourceRollback, baseRev, err)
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
	rev, err := r.policy.sm.GetPolicyRevision(to)
	if err != nil {
		return nil, err
	}
	if rev == nil {
		return nil, fmt.Errorf("%w: %d", ErrPolicyRevisionNotKept, to)
	}
	target, issues := policy.Parse(rev.Canonical)
	if target == nil {
		return nil, &PolicyInvalidError{Errors: issues}
	}
	if errs, _ := policy.Validate(target, nil); len(errs) > 0 {
		return nil, &PolicyInvalidError{Errors: errs}
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	gb, ga, err := r.policyGuardValues(base, target)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(base, target, gb, ga)
	_ = door
	newRev, err := r.applyCandidateLocked(c.Actor, PolicySourceRollback, base, target, expect, cls.Label, "", "")
	if err != nil {
		return nil, err
	}
	return &PolicyOutcome{Revision: newRev, Label: cls.Label}, nil
}

// PolicyRevisions returns kept revisions newest first, without bodies.
func (r *Runtime) PolicyRevisions(limit int) ([]storage.PolicyRevision, error) {
	if r.policy == nil || r.policy.sm == nil {
		return nil, ErrPolicyUnavailable
	}
	revs, err := r.policy.sm.ListPolicyRevisions(limit)
	if err != nil {
		return nil, err
	}
	for i := range revs {
		revs[i].Canonical, revs[i].YAML = nil, nil
		revs[i].Actor.CredentialID = ""
	}
	return revs, nil
}

// PolicyRevision returns one kept revision with its document, or
// ErrPolicyRevisionNotKept.
func (r *Runtime) PolicyRevision(id uint64) (*storage.PolicyRevision, *policy.Document, error) {
	if r.policy == nil || r.policy.sm == nil {
		return nil, nil, ErrPolicyUnavailable
	}
	rev, err := r.policy.sm.GetPolicyRevision(id)
	if err != nil {
		return nil, nil, err
	}
	if rev == nil {
		return nil, nil, fmt.Errorf("%w: %d", ErrPolicyRevisionNotKept, id)
	}
	doc, issues := policy.Parse(rev.Canonical)
	if doc == nil {
		return nil, nil, fmt.Errorf("stored revision %d does not parse: %v", id, issues)
	}
	rev.Actor.CredentialID = ""
	return rev, doc, nil
}

// PolicyRevisionDiff is a revision's diff against its base.
type PolicyRevisionDiff struct {
	Revision uint64          `json:"revision"`
	Base     uint64          `json:"base"`
	BaseKept bool            `json:"base_kept"`
	Label    string          `json:"label,omitempty"`
	Summary  json.RawMessage `json:"summary,omitempty"`
	Changes  []policy.Change `json:"changes,omitempty"`
}

// PolicyRevisionDiffOf returns the diff of revision id against its base;
// when the base is no longer kept, only the stored summary.
func (r *Runtime) PolicyRevisionDiffOf(id uint64) (*PolicyRevisionDiff, error) {
	rev, doc, err := r.PolicyRevision(id)
	if err != nil {
		return nil, err
	}
	out := &PolicyRevisionDiff{Revision: rev.ID, Base: rev.Base, Label: rev.Label, Summary: rev.Summary}
	if rev.Base == 0 {
		out.BaseKept = true
		out.Changes = policy.Diff(orEmpty(nil), doc)
		return out, nil
	}
	_, baseDoc, err := r.PolicyRevision(rev.Base)
	if errors.Is(err, ErrPolicyRevisionNotKept) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.BaseKept = true
	out.Changes = policy.Diff(baseDoc, doc)
	return out, nil
}

// ---- activity -----------------------------------------------------------

// policyChangeRecord builds a policy_change row.
func policyChangeRecord(at time.Time, source string, actor storage.PolicyActor, ref *storage.PolicyChangeRef, errMsg string) *storage.ActivityRecord {
	ref.ActorKind, ref.ActorName = actor.Kind, actor.Name
	if errMsg != "" {
		ref.Error = errMsg
	}
	status := "success"
	switch ref.Outcome {
	case storage.PolicyChangeRejected, storage.PolicyChangeInvalidFile, storage.PolicyChangeConflictFile:
		status = "error"
	}
	return &storage.ActivityRecord{
		ID:           ulid.Make().String(),
		Type:         storage.ActivityTypePolicyChange,
		Source:       policyActivitySource(source),
		Status:       status,
		ErrorMessage: ref.Error,
		Timestamp:    at,
		PolicyChange: ref,
	}
}

func policyActivitySource(door string) storage.ActivitySource {
	switch door {
	case PolicySourceMCP:
		return storage.ActivitySourceMCP
	case PolicySourceCLI:
		return storage.ActivitySourceCLI
	case PolicySourceREST, PolicySourceUI:
		return storage.ActivitySourceAPI
	}
	return storage.ActivitySourceInternal
}

// RecordPolicyWriteRefusal writes the policy_change row of a write attempt a
// door refused before it reached the runtime (a global gate, a missing
// If-Match, an unreadable body), so every attempt leaves one (FR-024).
func (r *Runtime) RecordPolicyWriteRefusal(a Actor, door string, cause error) {
	r.recordPolicyRejection(a, door, 0, cause)
}

// RecordPolicyNoChange records a write attempt that changed nothing (a
// migrate with nothing to migrate).
func (r *Runtime) RecordPolicyNoChange(a Actor, door string) {
	var head uint64
	if r.policy != nil {
		head = r.policy.Snapshot().Revision
	}
	r.recordPolicyChange(policyActorOf(a), &storage.PolicyChangeRef{
		Door: door, Outcome: storage.PolicyChangeNoChange, Base: head, Revision: head,
	})
}

// recordPolicyChange writes one policy_change row that is not part of a
// commit (a proposal, a rejected write, an invalid file), synchronously.
func (r *Runtime) recordPolicyChange(actor storage.PolicyActor, ref *storage.PolicyChangeRef) {
	if r.policy == nil || r.policy.sm == nil {
		return
	}
	row := policyChangeRecord(time.Now().UTC(), ref.Door, actor, ref, "")
	if err := r.policy.sm.SaveActivity(row); err != nil {
		r.logger.Warn("policy_change activity row could not be written", zap.Error(err))
		return
	}
	r.publishPolicyChangeRow(row)
}

// recordPolicyRejection records a rejected write.
func (r *Runtime) recordPolicyRejection(a Actor, door string, base uint64, cause error) {
	r.recordPolicyChange(policyActorOf(a), &storage.PolicyChangeRef{
		Door: door, Outcome: storage.PolicyChangeRejected, Base: base, Error: cause.Error(),
	})
}

// publishPolicyChangeRow tells SSE subscribers of a persisted row (the
// activity service does not store it again).
func (r *Runtime) publishPolicyChangeRow(row *storage.ActivityRecord) {
	if row == nil || row.PolicyChange == nil {
		return
	}
	pc := row.PolicyChange
	r.publishEvent(newEvent(EventTypeActivityPolicyChange, map[string]any{
		"id": row.ID, "door": pc.Door, "outcome": pc.Outcome, "revision": pc.Revision,
		"base": pc.Base, "label": pc.Label, "proposal_id": pc.ProposalID, "error": pc.Error,
		"actor_kind": pc.ActorKind, "actor_name": pc.ActorName,
	}))
}

// ---- doors helpers ------------------------------------------------------

// PolicyDoorFor is the revision source of a write from a REST request's
// actor: cli, ui or rest (MCP has its own tool).
func PolicyDoorFor(a Actor) string { return policySourceForActor(a) }

// ErrPolicyAlreadyMigrated refuses POST /policy/migrate once a revision
// exists.
var ErrPolicyAlreadyMigrated = errors.New("the policy is already in force; the migration runs once")

// PolicyMigrationPreview is the document the first-start migration would
// write from the current configuration and credential bindings.
func (r *Runtime) PolicyMigrationPreview() (*policy.Document, []policy.Issue, error) {
	if r.policy == nil || r.policy.sm == nil {
		return nil, nil, ErrPolicyUnavailable
	}
	cfg := r.Config()
	if cfg == nil {
		return nil, nil, ErrConfigUnavailable
	}
	creds, warns, err := storeBindings(r.policy.sm)
	if err != nil {
		return nil, nil, err
	}
	// The same input as RunPolicyMigration (a legacy "*" is dropped, #2315).
	// With a policy in force the profiles are its projection, where "*" is
	// the all-servers scope.
	profiles, lw := cfg.Profiles, []policy.Issue(nil)
	if !r.policy.Snapshot().Active {
		profiles, lw = policy.LegacyProfilesBeforeAllServers(cfg.Profiles)
	}
	doc, w2 := policy.FromConfig(profiles, cfg.AnonymousProfile, creds)
	return doc, append(append(warns, lw...), w2...), nil
}

// RunPolicyMigration runs the first-start migration when no revision exists
// yet (an install with nothing to migrate at start).
func (r *Runtime) RunPolicyMigration() (*PolicySnapshot, error) {
	unlock := r.LockBindingWrites()
	defer unlock()
	if r.policy == nil || r.policy.sm == nil {
		return nil, ErrPolicyUnavailable
	}
	if snap := r.policy.Snapshot(); snap.Active {
		return snap, ErrPolicyAlreadyMigrated
	}
	cfg := r.Config()
	if cfg == nil {
		return nil, ErrConfigUnavailable
	}
	if err := r.migratePolicy(cloneCommitConfig(cfg), true); err != nil {
		return nil, err
	}
	return r.policy.Snapshot(), nil
}
