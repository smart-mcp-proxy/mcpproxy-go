package runtime

import (
	"context"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// Spec 149 FR-032 on the Spec 108 `profiles` MCP tool: its mutating
// operations are classified like a `policy` submit. A narrowing write applies
// as before; a widening one is stored as a whole-document proposal and
// changes nothing. The marker rides on the context so only the `profiles`
// tool is classified: other MCP doors that touch profiles as a side effect
// (an upstream server rename rewriting server lists) keep their Spec 108
// behaviour.

type classifyPolicyWriteKey struct{}

// WithPolicyWriteClassified marks ctx as a legacy door write that must be
// classified (the `profiles` MCP tool).
func WithPolicyWriteClassified(ctx context.Context) context.Context {
	return context.WithValue(ctx, classifyPolicyWriteKey{}, true)
}

func policyWriteClassified(ctx context.Context) bool {
	v, _ := ctx.Value(classifyPolicyWriteKey{}).(bool)
	return v
}

// PolicyProposedError is returned by a classified legacy door when the write
// widened access: nothing changed and the proposal holds the change.
type PolicyProposedError struct {
	Proposal *PolicyProposalView
}

func (e *PolicyProposedError) Error() string {
	return fmt.Sprintf("the change widens access; it was stored as proposal %s and needs an administrator's approval (Web UI or `mcpproxy policy proposals approve %s`)", e.Proposal.ID, e.Proposal.ID)
}

// proposeIfWideningLocked classifies head → cand and, when the change widens,
// stores it as a proposal. It returns nil when the change narrows. The
// binding-write lock is held.
func (r *Runtime) proposeIfWideningLocked(ctx context.Context, actor Actor, head *PolicySnapshot, cand *policy.Document) (*PolicyProposalView, error) {
	gb, ga, err := r.policyGuardValues(head.Document, cand)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(head.Document, cand, gb, ga)
	if cls.Label != policy.LabelWidening {
		return nil, nil
	}
	return r.createProposalLocked(ctx, PolicySubmission{
		Caller:   PolicyCaller{Actor: actor, Admin: true},
		Door:     PolicySourceMCP,
		Base:     head.Revision,
		Document: cand,
	}, head, head.Document, cand, cls)
}

// ClientBindingTarget is one client an `assign` names, with the mode its
// credential record holds now (used when the document has no binding for it).
type ClientBindingTarget struct {
	ClientID    string
	CurrentMode string
}

// ProposeClientBinding is the `profiles` tool's `assign` while a policy is in
// force: a binding change always widens (FR-031), so it is stored as one
// proposal of the document with every target's binding set, and nothing
// changes. The caller resolves the targets (one known client, or every
// client on the bulk form's from profile). A nil view means nothing would
// change.
func (r *Runtime) ProposeClientBinding(ctx context.Context, actor Actor, targets []ClientBindingTarget, profileName string, modeArg *string) (*PolicyProposalView, error) {
	for _, t := range targets {
		if !auth.ValidClientID(t.ClientID) {
			return nil, &ValidationError{Field: "id", Message: fmt.Sprintf("invalid client id %q", t.ClientID)}
		}
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	if _, err := r.reconcilePolicyFileLocked(); err != nil {
		return nil, err
	}
	head := r.policy.Snapshot()
	if !head.Active || head.Document == nil {
		return nil, ErrPolicyUnavailable
	}
	if profileName != "" {
		if _, ok := head.Document.Profiles[profileName]; !ok {
			return nil, &ValidationError{Field: "profile", Message: fmt.Sprintf("unknown profile %q", profileName)}
		}
	}
	cand, err := policy.Clone(head.Document)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, t := range targets {
		found := false
		for i := range cand.Bindings {
			b := &cand.Bindings[i]
			if b.Subject.Client != t.ClientID {
				continue
			}
			found = true
			mode, merr := resolveMode(profileName, modeArg, b.Mode)
			if merr != nil {
				return nil, merr
			}
			if b.Profile != profileName || b.Mode != mode {
				b.Profile, b.Mode = profileName, mode
				changed = true
			}
		}
		if !found && profileName != "" {
			mode, merr := resolveMode(profileName, modeArg, t.CurrentMode)
			if merr != nil {
				return nil, merr
			}
			cand.Bindings = append(cand.Bindings, policy.Binding{
				Subject: policy.Subject{Client: t.ClientID}, Profile: profileName, Mode: mode,
			})
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	cand.Bindings = dropEmptyClientBindings(cand.Bindings)
	if errs, _ := policy.Validate(cand, nil); len(errs) > 0 {
		return nil, &ValidationError{Field: "policy" + errs[0].Path, Message: errs[0].Message}
	}
	if err := checkDocumentSize(cand); err != nil {
		return nil, err
	}
	gb, ga, err := r.policyGuardValues(head.Document, cand)
	if err != nil {
		return nil, err
	}
	cls := policy.Classify(head.Document, cand, gb, ga)
	return r.createProposalLocked(ctx, PolicySubmission{
		Caller:   PolicyCaller{Actor: actor, Admin: true},
		Door:     PolicySourceMCP,
		Base:     head.Revision,
		Document: cand,
	}, head, head.Document, cand, cls)
}

// dropEmptyClientBindings removes client bindings left with no profile and
// no mode (an unbind): the document says nothing about the client.
func dropEmptyClientBindings(in []policy.Binding) []policy.Binding {
	out := in[:0]
	for _, b := range in {
		if b.Subject.Client != "" && b.Profile == "" && b.Mode == "" {
			continue
		}
		out = append(out, b)
	}
	return out
}

type policyBaseKey struct{}

// WithPolicyBase carries the optional base revision a Spec 108 door was
// sent in If-Match (Spec 149 FR-038). The config funnel refuses the write
// with *PolicyConflictError when the head moved.
func WithPolicyBase(ctx context.Context, base uint64) context.Context {
	return context.WithValue(ctx, policyBaseKey{}, base)
}

func policyBaseFrom(ctx context.Context) (uint64, bool) {
	v, ok := ctx.Value(policyBaseKey{}).(uint64)
	return v, ok
}
