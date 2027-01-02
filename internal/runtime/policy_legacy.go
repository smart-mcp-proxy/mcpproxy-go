package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 T041/T042: the Spec 108 doors (ProfilesService, the profiles
// admin tool, REST config writes) keep their contracts. While a policy
// revision is in force their profile changes become policy revisions: the
// door's mutation runs on the config as before, and the profile part of the
// result is folded into the document (patchDocFromConfig) and written through
// the policy funnel. The rest of the config, if the mutation touched it, is
// applied as before.

// policySourceForActor is the revision source of a legacy door's write.
func policySourceForActor(a Actor) string {
	switch a.Surface {
	case profile.SurfaceMCP:
		return PolicySourceMCP
	case profile.SurfaceCLI:
		return PolicySourceCLI
	case profile.SurfaceWeb, profile.SurfaceMacOS:
		return PolicySourceUI
	default:
		return PolicySourceREST
	}
}

// mutateConfigViaPolicyLocked is MutateConfig while a policy revision is in
// force. The binding-write lock is held.
func (r *Runtime) mutateConfigViaPolicyLocked(
	ctx context.Context,
	actor Actor,
	mutate func(desired *config.Config) (ChangeHint, error),
	tokens TokenRewrite,
	out *adminOutbox,
) (*ConfigApplyResult, *ConfigDiff, error) {
	expect, err := r.reconcilePolicyFileLocked()
	if err != nil {
		return nil, nil, err
	}
	head := r.policy.Snapshot()
	if !head.Active || head.Document == nil {
		return nil, nil, ErrPolicyUnavailable
	}
	// Spec 149 FR-038: a Spec 108 door sent with If-Match writes only on
	// that base, checked under the binding-write lock.
	if base, ok := policyBaseFrom(ctx); ok && base != head.Revision {
		return nil, nil, &PolicyConflictError{Base: base, Current: head.Revision}
	}
	before, err := r.GetDesiredConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrConfigUnavailable, err)
	}
	desired := cloneCommitConfig(before)
	hint, err := mutate(desired)
	if err != nil {
		return nil, nil, err
	}
	if err := refuseUnknownAnonymousProfile(before, desired); err != nil {
		return nil, nil, err
	}
	if errs := desired.ValidateDetailed(); len(errs) > 0 {
		return &ConfigApplyResult{Success: false, ValidationErrors: errs},
			nil, fmt.Errorf("configuration validation failed: %v", errs[0].Error())
	}

	current, err := r.guardedBindingSnapshot()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot inspect client bindings: %w", err)
	}
	oauthCurrent, err := r.oauthBindingSnapshot()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot inspect browser-login bindings: %w", err)
	}
	oauthCandidate, candidateTokens := oauthCurrent, current
	if tokens.active() {
		oauthCandidate = repinOAuthBindings(oauthCurrent, tokens.From, tokens.To)
		candidateTokens = rewriteClientPins(current, tokens.From, tokens.To)
	}
	profilesChanged := tokens.active() ||
		config.ProfilesChanged(desired.Profiles, desired.AnonymousProfile, before.Profiles, before.AnonymousProfile)
	// The document this write commits, built before the guard so the guard
	// compares the candidate's own rules (a rename keeps its conditional
	// rules; Spec 149 FR-018). Validated before anything is committed, so a
	// refused document never leaves the other half of the request applied.
	var doc *policy.Document
	candidateGuard := GuardState{Config: desired, Tokens: candidateTokens, OAuthBindings: oauthCandidate}
	if profilesChanged {
		doc = patchDocFromConfig(head.Document, desired, tokens)
		if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
			return nil, nil, &ValidationError{Field: "policy" + errs[0].Path, Message: errs[0].Message}
		}
		if _, err := buildSnapshot(doc, 0, "", r.policyMirrorOptions()); err != nil {
			return nil, nil, &ValidationError{Field: "policy", Message: err.Error()}
		}
		if compiled, cerr := policy.Compile(doc, 0, ""); cerr == nil {
			candidateGuard.Policy = compiled
		}
	}
	if err := CheckBindingGuard(r.BindingGuard(),
		GuardState{Config: r.Config(), Tokens: current, OAuthBindings: oauthCurrent},
		candidateGuard); err != nil {
		return nil, nil, err
	}
	result := &ConfigApplyResult{Success: true, AppliedImmediately: true, ChangedFields: policyChangedFields(before, desired)}
	otherChanged := !sameExceptProfiles(before, desired)
	// applyOther commits the keys the policy does not own. The mutation is run
	// again on the config read under the commit lock, so a concurrent server
	// write is not reverted by the copy read above (Spec 116).
	applyOther := func() error {
		res, aerr := r.applyConfigWith(out, func(base *config.Config) (*config.Config, error) {
			// The mutation sees the profile keys it saw the first time, so a
			// profile step it repeats (an add) does not trip on its own write.
			c := cloneCommitConfig(base)
			c.Profiles, c.AnonymousProfile = cloneProfileList(before.Profiles), before.AnonymousProfile
			if _, merr := mutate(c); merr != nil {
				return nil, merr
			}
			c.Profiles, c.AnonymousProfile, c.PolicyMirror = base.Profiles, base.AnonymousProfile, base.PolicyMirror
			return c, nil
		})
		if aerr != nil {
			if res != nil {
				result = res
			}
			return aerr
		}
		res.ChangedFields = append(res.ChangedFields, result.ChangedFields...)
		result = res
		return nil
	}
	// A request that turns require_mcp_auth on commits that first: the policy
	// change (say, clearing anonymous_profile) never runs with authentication
	// still off. Every other mix commits the policy first.
	if profilesChanged {
		// Spec 149 FR-032: the `profiles` MCP tool's writes are classified;
		// a widening one becomes a proposal and nothing below runs.
		if policyWriteClassified(ctx) {
			pv, perr := r.proposeIfWideningLocked(ctx, actor, head, doc)
			if perr != nil {
				return nil, nil, perr
			}
			if pv != nil {
				return nil, nil, &PolicyProposedError{Proposal: pv}
			}
		}
	}
	authFirst := otherChanged && desired.RequireMCPAuth && !before.RequireMCPAuth
	if authFirst {
		if err := applyOther(); err != nil {
			return result, nil, err
		}
		otherChanged = false
	}
	if profilesChanged {
		var moved []auth.AgentToken
		if tokens.active() {
			store := r.pinStore()
			if store == nil {
				return nil, nil, fmt.Errorf("token store unavailable")
			}
			// Owned and revoked tokens are outside the document; their pins
			// move as before. The document's bindings move with the revision.
			moved, err = store.RepinProfile(tokens.From, tokens.To)
			if err != nil {
				return nil, nil, fmt.Errorf("cannot move token pins: %w", err)
			}
		}
		r.policy.setOrderHint(desired.Profiles)
		yaml, yerr := policy.CanonicalYAML(doc)
		if yerr == nil {
			_, yerr = r.commitPolicyDocLocked(policyCommitInput{
				doc: doc, source: policySourceForActor(actor), actor: policyActorOf(actor),
				fileBytes: yaml, writeFile: true, expectHash: expect,
			})
		}
		if yerr != nil {
			if len(moved) > 0 {
				if rerr := r.pinStore().RestorePins(moved); rerr != nil {
					// The pins stay on the new name, which the policy in force
					// does not have: those clients are denied everything.
					r.logger.Error("profile write failed and its token pins could not be restored",
						zap.String("from", tokens.From), zap.String("to", tokens.To), zap.Error(rerr))
					return nil, nil, fmt.Errorf("%w (and the token pins could not be restored: %v)", yerr, rerr)
				}
			}
			return nil, nil, yerr
		}
	}

	if otherChanged {
		if err := applyOther(); err != nil {
			return result, nil, err
		}
	}

	diff := &ConfigDiff{Changes: diffProfiles(before, desired, hint)}
	r.writeProfileChanges(ctx, actor, diff.Changes)
	return result, diff, nil
}

// policyChangedFields reports the policy-owned keys a request changed, as
// the config apply reports them (changed_fields).
func policyChangedFields(before, desired *config.Config) []string {
	var out []string
	if len(before.Profiles) != len(desired.Profiles) ||
		(len(before.Profiles) > 0 && !jsonEqual(before.Profiles, desired.Profiles)) {
		out = append(out, "profiles")
	}
	if before.AnonymousProfile != desired.AnonymousProfile {
		out = append(out, "anonymous_profile")
	}
	return out
}

// sameExceptProfiles reports whether two configs differ only in the keys the
// policy owns.
func sameExceptProfiles(a, b *config.Config) bool {
	x, y := cloneCommitConfig(a), cloneCommitConfig(b)
	x.Profiles, x.AnonymousProfile, x.PolicyMirror = nil, "", nil
	y.Profiles, y.AnonymousProfile, y.PolicyMirror = nil, "", nil
	return reflect.DeepEqual(x, y)
}

// patchDocFromConfig folds the Spec 108 keys of desired into head. A profile
// whose config form equals the projection of head's profile (under its old
// name for a rename) keeps head's form, rule ids and document-only rules
// included; a changed or new profile is converted from its config form.
// Credential bindings are kept (also when their profile is gone: a dangling
// binding denies everything, as a dangling Spec 108 pin does) and moved by a
// rename.
func patchDocFromConfig(head *policy.Document, desired *config.Config, tokens TokenRewrite) *policy.Document {
	conv, _ := policy.FromConfig(desired.Profiles, desired.AnonymousProfile, nil)
	out := &policy.Document{
		Version:  head.Version,
		Requires: append([]string(nil), head.Requires...),
		Profiles: make(map[string]policy.Profile, len(conv.Profiles)),
	}

	byName := make(map[string]config.ProfileConfig, len(desired.Profiles))
	for _, p := range desired.Profiles {
		byName[p.Name] = p
	}
	for name, p := range conv.Profiles {
		src := name
		if tokens.active() && name == tokens.To {
			// A rename carries the old profile's document fields; a delete
			// that reassigns to an existing profile keeps that profile's own.
			_, toExisted := head.Profiles[tokens.To]
			if _, ok := head.Profiles[tokens.From]; ok && !toExisted {
				src = tokens.From
			}
		}
		hp, ok := head.Profiles[src]
		if ok && jsonEqual(policy.ProjectProfile(name, hp), byName[name]) {
			out.Profiles[name] = hp
			continue
		}
		if ok {
			p = keepDocumentOnlyFields(hp, p, name)
		}
		out.Profiles[name] = p
	}
	for _, b := range head.Bindings {
		if b.Subject.Anonymous {
			continue
		}
		if tokens.active() && b.Profile == tokens.From {
			b.Profile = tokens.To
		}
		// A binding to a deleted profile is kept: its credential resolves to
		// the missing profile and is denied everything, as a dangling Spec 108
		// pin is. Dropping it would unpin the credential and widen it.
		out.Bindings = append(out.Bindings, b)
	}
	for _, b := range conv.Bindings {
		if b.Subject.Anonymous {
			out.Bindings = append(out.Bindings, b)
		}
	}
	// A Spec 108 door cannot write `requires`: a profile it puts on ["*"]
	// lists the all-servers feature for it (issue #2315; a widening change,
	// so an agent's write becomes a proposal like any other).
	out.Requires = policy.WithAllServersFeature(out.Requires, out)
	return out
}

// keepDocumentOnlyFields carries over from the document's form of a profile
// what its config form cannot hold, when the config form did not change it:
// the rules (ids, descriptions, conditional rules) and classify map when the
// tool rules project the same, and the capabilities.policy setting.
func keepDocumentOnlyFields(head, converted policy.Profile, name string) policy.Profile {
	out := converted
	cfgHead := policy.ProjectProfile(name, head)
	cfgNew := policy.ProjectProfile(name, converted)
	if jsonEqual(cfgHead.Tools, cfgNew.Tools) {
		out.Rules, out.Classify = head.Rules, head.Classify
	} else if converted.Rules != nil && head.Rules != nil {
		// The tool rules changed: an unchanged rule keeps its id and
		// description, and the document's conditional rules (which the config
		// form cannot hold) are kept.
		rules := make([]policy.Rule, 0, len(*converted.Rules))
		kept := make([]bool, 0, len(*converted.Rules))
		owned := map[string]bool{}
		used := map[int]bool{}
		for _, c := range *converted.Rules {
			match := false
			for i, h := range *head.Rules {
				if !used[i] && !h.Conditional() && h.Effect == c.Effect && jsonEqual(h.Tools, c.Tools) && h.Match == nil && h.Limit == nil {
					c.ID, c.Description = h.ID, h.Description
					used[i], match, owned[h.ID] = true, true, true
					break
				}
			}
			rules = append(rules, c)
			kept = append(kept, match)
		}
		for _, h := range *head.Rules {
			if h.Conditional() {
				rules = append(rules, h)
				kept = append(kept, true)
				owned[h.ID] = true
			}
		}
		// A generated id that a kept rule already holds gets the next free
		// one, so ids stay unique.
		seen := map[string]bool{}
		for i := range rules {
			if kept[i] || rules[i].ID == "" {
				continue
			}
			if owned[rules[i].ID] || seen[rules[i].ID] {
				for n := 1; ; n++ {
					id := fmt.Sprintf("%s-%d", rules[i].Effect, n)
					if !owned[id] && !seen[id] {
						rules[i].ID = id
						break
					}
				}
			}
			seen[rules[i].ID] = true
		}
		out.Rules = &rules
	} else if head.Rules != nil {
		// The tool rules were cleared: the conditional rules, which the config
		// form cannot show or edit, are kept (dropping a conditional deny would
		// widen the profile).
		var rules []policy.Rule
		for _, h := range *head.Rules {
			if h.Conditional() {
				rules = append(rules, h)
			}
		}
		if len(rules) > 0 {
			out.Rules = &rules
		}
	}
	if head.Capabilities != nil && head.Capabilities.Policy != "" {
		caps := policy.Capabilities{Policy: head.Capabilities.Policy}
		if converted.Capabilities != nil {
			caps.CodeExecution = converted.Capabilities.CodeExecution
			caps.ManagementTools = converted.Capabilities.ManagementTools
		}
		out.Capabilities = &caps
	}
	return out
}

// adoptPolicyIfNeededLocked creates the first revision when an install that
// had nothing to migrate gains a profile, an anonymous profile or a bound
// credential through a Spec 108 door (the policy file becomes the source of
// truth from then on). The binding-write lock is held.
func (r *Runtime) adoptPolicyIfNeededLocked() {
	ps := r.policy
	if ps == nil || ps.sm == nil || ps.Snapshot().Active || ps.Snapshot().Refuse || ps.blocked() != nil {
		return
	}
	cfg := r.Config()
	if cfg == nil {
		return
	}
	if _, exists, _ := ps.readPolicyFile(); exists {
		// A file appeared: load it as an edit instead of converting the config.
		if _, err := r.reconcilePolicyFileLocked(); err != nil && !errors.Is(err, ErrPolicyFileInvalid) {
			r.logger.Warn("policy file could not be loaded", zap.Error(err))
		}
		return
	}
	// The profiles were just written through a Spec 108 door of this build:
	// ["*"] is the all-servers scope (not legacy).
	if err := r.migratePolicy(cloneCommitConfig(cfg), false); err != nil {
		r.logger.Error("policy could not be created from the profile configuration; the configuration stays in force",
			zap.Error(err))
	}
}
