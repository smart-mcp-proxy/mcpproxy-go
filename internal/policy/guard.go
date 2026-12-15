package policy

import (
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// GuardTool is one known tool the binding guard compares profiles on.
type GuardTool struct {
	Server, Tool string
	Intrinsic    profile.Tier
}

// RulesWider is the rule part of the FR-018 "wider" comparison for one tool:
// it reports whether profile a (reachable without a credential) counts as
// wider than profile b (reachable with it) because of their rules. It is
// structural (equal rule content), never an attempt to prove that one
// condition implies another. For a tool on a's servers, a is NOT wider only
// when all three hold:
//
//	(i)   every conditional deny, every require, ask and limit rule of b
//	      that selects the tool in b is present in a with the same effect,
//	      conditions and limit, and selects the tool in a;
//	(ii)  every conditional allow rule of a that selects the tool in a is
//	      present in b with the same conditions, and selects the tool in b;
//	(iii) no rule counted under (i) or (ii) has a `when` that reads
//	      `subject` or `profile`.
//
// "Selects" uses each profile's own tier for the tool, so a tier-selected
// rule that selects the tool in only one of the two is not present. A tool
// outside a's servers is never reachable through a: false. Unconditional
// allow and deny rules are left to the Spec 108 comparison (they are in the
// projections), so for a document without conditional rules RulesWider is
// always false and the guard state of a migrated configuration is
// unchanged.
func RulesWider(a, b *CompiledProfile, t GuardTool) bool {
	if a == nil || a.Call == nil {
		return false
	}
	if _, ok := a.Call.Servers[t.Server]; !ok {
		return false
	}
	if b == nil || b.Call == nil {
		return true
	}
	identity := t.Server + ":" + t.Tool
	_, _, tierA := a.Call.Decide(t.Server, t.Tool, t.Intrinsic)
	_, _, tierB := b.Call.Decide(t.Server, t.Tool, t.Intrinsic)

	// presentIn reports whether rules (of the other profile) hold a rule
	// with r's content that selects the tool under tier.
	presentIn := func(r *CompiledRule, rules []CompiledRule, tier profile.Tier) bool {
		for i := range rules {
			o := &rules[i]
			if o.condKey == r.condKey && o.selects(identity, tier) {
				return true
			}
		}
		return false
	}

	// The tool's tier differs between the profiles: a rule's selector or a
	// `when` reading tool.tier can decide differently for the same call, so
	// any `when` on a counted rule makes a wider (checked below).
	tierDiffers := tierA != tierB

	// Budget (Spec 127 FR-014, FR-018): b's charged work must not exceed
	// a's where an outcome that counts depends on it. Narrowing rules are
	// charged first (phase 1) and (i) puts every one of b's in a, so b's
	// phase-1 paths are inside a's. Allows are charged after (phase 2):
	// when a relies on a conditional allow ((ii) puts it in b), b's
	// cumulative paths (or whole tree) must be inside a's, or b could run
	// out of budget on that allow where a does not.
	pathsA, wholeA := selectedArgUse(a, identity, tierA, allRules)
	pathsB, wholeB := selectedArgUse(b, identity, tierB, allRules)
	// Only when a's admission rests on a conditional allow: if a's cap
	// admits the tool, so does b's (ToolContained checks that), whatever the
	// budget does to the allows.
	// Likewise when b's cap admits the tool: b then admits every call
	// whatever its allows do.
	capAdmitsA, _, _ := a.Call.Decide(t.Server, t.Tool, t.Intrinsic)
	capAdmitsB, _, _ := b.Call.Decide(t.Server, t.Tool, t.Intrinsic)
	if !wholeA && !capAdmitsA && !capAdmitsB && aHasConditionalAllow(a, identity, tierA) {
		if wholeB {
			return true
		}
		inA := make(map[string]bool, len(pathsA))
		for _, p := range pathsA {
			inA[p] = true
		}
		for _, p := range pathsB {
			if !inA[p] {
				return true
			}
		}
	}

	// (i) b's narrowing rules must be in a.
	for _, group := range []struct {
		fromB, inA  []CompiledRule
		conditional bool // only conditional rules of the group count
	}{
		{b.Deny, a.Deny, true},
		{b.Require, a.Require, false},
		{b.Ask, a.Ask, false},
		{b.Limit, a.Limit, false},
	} {
		for i := range group.fromB {
			r := &group.fromB[i]
			if group.conditional && !r.Conditional {
				continue
			}
			if !r.selects(identity, tierB) {
				continue
			}
			if r.ReadsIdentity() || (tierDiffers && r.program != nil) || !presentIn(r, group.inA, tierA) {
				return true
			}
		}
	}
	// (ii) a's conditional allows must be in b.
	for i := range a.Allow {
		r := &a.Allow[i]
		if !r.Conditional || !r.selects(identity, tierA) {
			continue
		}
		if r.ReadsIdentity() || (tierDiffers && r.program != nil) || !presentIn(r, b.Allow, tierB) {
			return true
		}
	}
	return false
}

// ToolContained reports whether bound profile b contains anonymous-side
// profile a for tool t: b admits the tool unconditionally whenever a does
// (the Spec 108 per-tool comparison on the Call projections), b can admit
// it whenever a can (the same comparison on the Listing projections, which
// count conditional allows and keep unconditional denies: a shared
// conditional allow is no grant in b when b denies the tool outright), and
// a is not wider by its rules.
func ToolContained(a, b *CompiledProfile, t GuardTool) bool {
	if b == nil || b.Call == nil || b.Listing == nil {
		return a == nil || a.Call == nil
	}
	if a != nil && a.Call != nil {
		if ok, _, _ := a.Call.Decide(t.Server, t.Tool, t.Intrinsic); ok {
			if okB, _, _ := b.Call.Decide(t.Server, t.Tool, t.Intrinsic); !okB {
				return false
			}
		}
		if a.Listing != nil {
			if ok, _, _ := a.Listing.Decide(t.Server, t.Tool, t.Intrinsic); ok {
				if okB, _, _ := b.Listing.Decide(t.Server, t.Tool, t.Intrinsic); !okB {
					return false
				}
			}
		}
	}
	return !RulesWider(a, b, t)
}

// RulesBypassable is the per-tool part of the binding guard (FR-018) over
// the profiles reachable without the credential (anonymous) and with it
// (bound, including permitted switchable_to targets): it is true when some
// tool on an anonymous-reachable profile's servers is contained by no
// bound-reachable profile, the admission and the rules compared against the
// SAME bound profile. The server keeps its other Spec 108 checks (servers,
// tier cap, unannotated handling, capabilities) and ORs this in; for a
// document without conditional rules this equals the Spec 108 per-tool
// comparison, so the guard state of a migrated configuration is unchanged.
func RulesBypassable(anonymous, bound []*CompiledProfile, tools []GuardTool) bool {
	for _, a := range anonymous {
		if a == nil || a.Call == nil {
			continue // a dangling anonymous-reachable profile is deny-all
		}
		for _, t := range tools {
			if _, ok := a.Call.Servers[t.Server]; !ok {
				continue
			}
			contained := false
			for _, b := range bound {
				if b != nil && b.Call != nil && ToolContained(a, b, t) {
					contained = true
					break
				}
			}
			if !contained {
				return true
			}
		}
	}
	return false
}

// aHasConditionalAllow reports whether a has a conditional allow rule that
// selects the tool.
func aHasConditionalAllow(a *CompiledProfile, identity string, tierA profile.Tier) bool {
	for i := range a.Allow {
		if r := &a.Allow[i]; r.Conditional && r.selects(identity, tierA) {
			return true
		}
	}
	return false
}
