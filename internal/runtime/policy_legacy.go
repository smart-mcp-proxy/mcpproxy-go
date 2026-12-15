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
) (*ConfigApplyResult, *ConfigDiff, error) {
	expect, err := r.reconcilePolicyFileLocked()
	if err != nil {
		return nil, nil, err
	}
	head := r.policy.Snapshot()
	if !head.Active || head.Document == nil {
		return nil, nil, ErrPolicyUnavailable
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
	if err := CheckBindingGuard(r.BindingGuard(),
		GuardState{Config: r.Config(), Tokens: current, OAuthBindings: oauthCurrent},
		GuardState{Config: desired, Tokens: candidateTokens, OAuthBindings: oauthCandidate}); err != nil {
		return nil, nil, err
	}

	profilesChanged := tokens.active() ||
		config.MirrorEdited(desired, before.Profiles, before.AnonymousProfile)
	result := &ConfigApplyResult{Success: true, AppliedImmediately: true}
	if profilesChanged {
		doc := patchDocFromConfig(head.Document, desired, tokens)
		if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
			return nil, nil, &ValidationError{Field: "policy" + errs[0].Path, Message: errs[0].Message}
		}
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

	if !sameExceptProfiles(before, desired) {
		res, aerr := r.applyConfigWith(func(base *config.Config) (*config.Config, error) {
			c := cloneCommitConfig(desired)
			c.Profiles, c.AnonymousProfile, c.PolicyMirror = base.Profiles, base.AnonymousProfile, base.PolicyMirror
			return c, nil
		})
		if aerr != nil {
			return res, nil, aerr
		}
		result = res
	}

	diff := &ConfigDiff{Changes: diffProfiles(before, desired, hint)}
	r.writeProfileChanges(ctx, actor, diff.Changes)
	return result, diff, nil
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
// Credential bindings are kept, moved by a rename, and dropped when their
// profile is gone (the credential's stored pin then disagrees with the
// document and resolves to deny-all, as a dangling Spec 108 pin does).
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
			if _, ok := head.Profiles[tokens.From]; ok {
				src = tokens.From
			}
		}
		if hp, ok := head.Profiles[src]; ok && jsonEqual(policy.ProjectProfile(name, hp), byName[name]) {
			out.Profiles[name] = hp
			continue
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
		if b.Profile != "" {
			if _, ok := out.Profiles[b.Profile]; !ok {
				continue
			}
		}
		out.Bindings = append(out.Bindings, b)
	}
	for _, b := range conv.Bindings {
		if b.Subject.Anonymous {
			out.Bindings = append(out.Bindings, b)
		}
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
	if err := r.migratePolicy(cloneCommitConfig(cfg)); err != nil {
		r.logger.Error("policy could not be created from the profile configuration; the configuration stays in force",
			zap.Error(err))
	}
}
