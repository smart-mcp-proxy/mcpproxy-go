package server

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-037a / T107: suggestions from a refusal. The refused call is
// read back from its decision row and every candidate is verified with
// EvaluateCall on the candidate document, for the identity that made the
// call. Nothing is written; the candidate's base is the head revision it was
// verified on, so a rule edit in between makes applying it conflict.

var _ runtime.PolicySuggester = (*MCPProxyServer)(nil)

// SuggestFromRefusal implements runtime.PolicySuggester. A decision that is
// not the caller's, not visible to it, or not a refusal by a rule answers
// runtime.ErrSuggestionNotFound, uniformly.
func (p *MCPProxyServer) SuggestFromRefusal(ctx context.Context, decisionID string) (*policydoc.Suggestion, error) {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return nil, runtime.ErrEvaluatorUnavailable
	}
	rt := p.mainServer.runtime
	row, err := rt.StorageManager().GetActivity(decisionID)
	if err != nil || row == nil || row.PolicyRule == nil || row.PolicyRule.RuleID == "" ||
		row.Type != storage.ActivityTypePolicyDecision || !suggestionVisibleTo(auth.AuthContextFromContext(ctx), row) {
		return nil, runtime.ErrSuggestionNotFound
	}
	snap := rt.PolicySnapshot()
	if snap == nil || !snap.Active || snap.Document == nil {
		return nil, runtime.ErrSuggestionNotFound
	}
	ref := row.PolicyRule
	if ac := auth.AuthContextFromContext(ctx); !ac.IsAdmin() && !ruleVisibleToCaller(snap.Document, ref.Profile, ref.RuleID, ac) {
		// A candidate quotes the whole rule: a rule naming servers the
		// caller cannot see is withheld, as GET /policy/rules does.
		return nil, runtime.ErrSuggestionNotFound
	}
	subject := suggestionSubject(row)
	args := row.Arguments
	if args == nil {
		args = map[string]any{}
	}
	verify := func(cand *policydoc.Document) policydoc.Verdict {
		view, err := rt.CandidateViewOf(cand)
		if err != nil {
			return policydoc.Verdict{Gate: "invalid_candidate"}
		}
		ev, err := p.newAccessEvaluatorIn(subject, view.Config, newProfileIndex(view.Config), view.Bind)
		if err != nil {
			return policydoc.Verdict{Gate: string(profile.StepProfile)}
		}
		ev.budgetCaller = suggestionCaller(row)
		ce := ev.EvaluateCall(view.Compiled, row.ServerName, row.ToolName, args)
		switch {
		case ce.Callable && ce.Decision != nil && ce.Decision.Ask != nil:
			// The call would pass, but an ask rule still applies (R16).
			return policydoc.Verdict{Passes: true, Ask: ce.Decision.Ask}
		case ce.Callable:
			return policydoc.Verdict{Passes: true}
		case ce.Gate == CallGatePolicy && ce.Decision != nil && ce.Decision.Rule != nil:
			return policydoc.Verdict{Refusal: ce.Decision.Rule, Reason: ce.Decision.Reason}
		case ce.Gate == CallGatePolicy && ce.Decision != nil:
			return policydoc.Verdict{Gate: "policy:" + ce.Decision.Reason}
		default:
			return policydoc.Verdict{Gate: ce.Gate}
		}
	}
	in := policydoc.SuggestInput{
		Doc:        snap.Document,
		Base:       snap.Revision,
		DecisionID: decisionID,
		Call: policydoc.CallInput{
			Profile: ref.Profile, Server: row.ServerName, Tool: row.ToolName, Args: args,
		},
		Refusal: &policydoc.RuleRef{
			Profile: ref.Profile, ID: ref.RuleID, Effect: ref.Effect,
			ArgPath: ref.ArgPath, MatcherKind: ref.MatcherKind, Conditional: true,
		},
		Reason:       ref.Reason,
		ArgsComplete: ref.ArgsComplete,
	}
	out, err := policydoc.Suggest(in, verify)
	if errors.Is(err, policydoc.ErrNotRuleRefusal) {
		return nil, runtime.ErrSuggestionNotFound
	}
	if err != nil {
		return nil, err
	}
	if ac := auth.AuthContextFromContext(ctx); !ac.IsAdmin() {
		n := len(out.Candidates)
		out.Candidates = visibleCandidates(snap.Document, out.Candidates, ac)
		if len(out.Candidates) < n || noteNamesHiddenRule(snap.Document, ref.Profile, out.Note, ac) {
			// The note may name the rule a withheld candidate changes.
			out.Note = withheldSuggestionNote
		}
	}
	return &out, nil
}

const withheldSuggestionNote = "a change to a rule outside your servers would be needed; ask an administrator"

// noteNamesHiddenRule reports whether note quotes the id of a rule of the
// refusal's profile (the only profile a suggestion is about; ids are unique
// within it) that names a server the caller cannot see.
func noteNamesHiddenRule(doc *policydoc.Document, profileName, note string, ac *auth.AuthContext) bool {
	if note == "" || doc == nil {
		return false
	}
	p, ok := doc.Profiles[profileName]
	if !ok {
		return false
	}
	for _, r := range p.RuleList() {
		if strings.Contains(note, strconv.Quote(r.ID)) && !policydoc.RuleVisibleTo(r, ac.CanAccessServer) {
			return true
		}
	}
	return false
}

// visibleCandidates keeps the candidates a scoped caller may read: every
// rule a candidate quotes or names (its new text and the rule it replaces
// or removes) selects only servers the caller can see.
func visibleCandidates(doc *policydoc.Document, cands []policydoc.Candidate, ac *auth.AuthContext) []policydoc.Candidate {
	out := make([]policydoc.Candidate, 0, len(cands))
	for _, c := range cands {
		ok := true
		for _, op := range c.Ops {
			if op.Rule != nil && !policydoc.RuleVisibleTo(*op.Rule, ac.CanAccessServer) {
				ok = false
			}
			if op.Op != "add" && !ruleVisibleToCaller(doc, op.Profile, op.ID, ac) {
				ok = false
			}
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

// suggestionVisibleTo: an administrator sees every refusal; anyone else
// only a refusal of its own credential under its own profile (FR-021, the
// activity rule-visibility rule).
func suggestionVisibleTo(ac *auth.AuthContext, row *storage.ActivityRecord) bool {
	if ac == nil || ac.IsAdmin() {
		return ac != nil
	}
	if ac.Type != auth.AuthTypeAgent || ac.TokenPrefix == "" || row.TokenPrefix != ac.TokenPrefix || row.TokenName != ac.AgentName {
		return false
	}
	ruleProfile := row.PolicyRule.Profile
	if ruleProfile == "" || ruleProfile != row.EffectiveProfile() {
		return false
	}
	switch row.ProfileSource {
	case "pin", "binding", "url", "session":
	default:
		return false
	}
	return ac.ProfilePin == "" || ac.ProfilePin == ruleProfile
}

// suggestionCaller is the caller identity the refused call was charged to
// (its limit budgets), from the row; nil for a row that does not record it
// (written before slice 6b), which leaves the subject's own identity.
func suggestionCaller(row *storage.ActivityRecord) *policydoc.Identity {
	if row.PolicyRule == nil {
		return nil
	}
	var id policydoc.Identity
	switch row.PolicyRule.CallerKind {
	case "admin", "anonymous":
		id = policydoc.Identity{Kind: row.PolicyRule.CallerKind}
	case "client":
		if row.ClientID == "" {
			return nil
		}
		id = policydoc.Identity{Kind: "client", Name: row.ClientID}
	case "token":
		if row.TokenName == "" {
			return nil
		}
		id = policydoc.Identity{Kind: "token", Name: row.TokenName}
	case "user":
		if row.UserID == "" {
			return nil
		}
		id = policydoc.Identity{Kind: "user", Name: row.UserID}
	default:
		return nil
	}
	return &id
}

// suggestionSubject is the identity the refused call was made with: the
// client credential, the agent token, or (keyless and administrator calls)
// the profile it ran under.
func suggestionSubject(row *storage.ActivityRecord) profile.AccessSubject {
	selected := row.ProfileSource == "url" || row.ProfileSource == "session"
	switch {
	case selected && row.ClientID != "" && row.TokenName == auth.ClientTokenName(row.ClientID):
		// The call ran under a profile the caller selected, not its binding.
		return profile.AccessSubject{Kind: profile.AccessSubjectClient, ClientID: row.ClientID, Profile: row.EffectiveProfile()}
	case selected && row.TokenName != "" && !strings.Contains(row.TokenName, ":"):
		return profile.AccessSubject{Kind: profile.AccessSubjectToken, TokenName: row.TokenName, Profile: row.EffectiveProfile()}
	case selected:
		return profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: row.EffectiveProfile()}
	case row.ClientID != "" && row.TokenName == auth.ClientTokenName(row.ClientID):
		return profile.AccessSubject{Kind: profile.AccessSubjectClient, ClientID: row.ClientID}
	case row.TokenName != "" && !strings.Contains(row.TokenName, ":"):
		return profile.AccessSubject{Kind: profile.AccessSubjectToken, TokenName: row.TokenName}
	default:
		return profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: row.PolicyRule.Profile}
	}
}

// ruleVisibleToCaller reports whether the rule profile/id of doc names only
// servers ac can see (policy.RuleVisibleTo).
func ruleVisibleToCaller(doc *policydoc.Document, profileName, id string, ac *auth.AuthContext) bool {
	if doc == nil || ac == nil {
		return false
	}
	p, ok := doc.Profiles[profileName]
	if !ok || p.Rules == nil {
		return false
	}
	for _, r := range *p.Rules {
		if r.ID == id {
			return policydoc.RuleVisibleTo(r, ac.CanAccessServer)
		}
	}
	return false
}
