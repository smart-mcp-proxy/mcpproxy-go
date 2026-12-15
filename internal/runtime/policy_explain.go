package runtime

import (
	"context"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 FR-023 / T068: explain a decision against a candidate document,
// as if it were in force. Nothing is written and no budget is spent: the
// candidate is validated, projected into a copy of the running config, and
// the evaluator walks the same access chain over that copy.

// CandidateView is a candidate policy as the access chain reads it.
type CandidateView struct {
	// Config is a copy of the running config with the candidate's profiles
	// and anonymous_profile.
	Config *config.Config
	// Bind gives a credential the binding the candidate holds for it, as the
	// binding sync would write it once the candidate is in force: the bound
	// profile and mode, or none when the candidate does not bind it.
	Bind func(*auth.AuthContext) *auth.AuthContext
}

// CandidateExplainer is implemented by an evaluator that can explain against
// a candidate.
type CandidateExplainer interface {
	ExplainCandidate(ctx context.Context, subject profile.AccessSubject, tool string, view *CandidateView) (*AccessExplanation, error)
}

// ExplainCandidate explains subject's decision for tool under cand. An
// invalid candidate is a *PolicyInvalidError.
func (r *Runtime) ExplainCandidate(ctx context.Context, subject profile.AccessSubject, tool string, cand *policy.Document) (*AccessExplanation, error) {
	if cand == nil {
		return nil, ErrPolicyNoCandidate
	}
	ev := r.ProfilesService().evaluator()
	if ev == nil {
		return nil, ErrEvaluatorUnavailable
	}
	ce, ok := ev.(CandidateExplainer)
	if !ok {
		return nil, ErrEvaluatorUnavailable
	}
	view, err := r.candidateView(cand)
	if err != nil {
		return nil, err
	}
	return ce.ExplainCandidate(ctx, subject, tool, view)
}

func (r *Runtime) candidateView(cand *policy.Document) (*CandidateView, error) {
	if errs, warns := policy.Validate(cand, nil); len(errs) > 0 {
		return nil, &PolicyInvalidError{Errors: errs, Warnings: warns}
	}
	snap, err := buildSnapshot(cand, 0, "", r.policyMirrorOptions())
	if err != nil {
		return nil, fmt.Errorf("compile candidate: %w", err)
	}
	cfg := cloneCommitConfig(r.Config())
	if cfg == nil {
		cfg = &config.Config{}
	}
	proj := policy.Project(cand)
	cfg.Profiles = proj.Profiles
	cfg.AnonymousProfile = proj.AnonymousProfile
	compiled := snap.Compiled
	bind := func(ac *auth.AuthContext) *auth.AuthContext {
		if ac == nil || ac.Type != auth.AuthTypeAgent || ac.UserID != "" || ac.IsRemote() {
			return ac
		}
		var key policy.SubjectKey
		switch {
		case ac.ClientID != "":
			key = policy.SubjectKey("client:" + ac.ClientID)
		case ac.AgentName != "":
			key = policy.SubjectKey("token:" + ac.AgentName)
		default:
			return ac
		}
		out := *ac
		b := compiled.Bindings[key]
		out.ProfilePin, out.ProfileMode = b.Profile, b.Mode
		return &out
	}
	return &CandidateView{Config: cfg, Bind: bind}, nil
}
