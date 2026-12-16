package policy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Compiled is a document ready for decisions, built once per revision
// (data-model §2). It is immutable after Compile and safe for concurrent
// use.
type Compiled struct {
	Revision  uint64
	Hash      string
	Profiles  map[string]*CompiledProfile
	Bindings  map[SubjectKey]Binding
	Anonymous string
}

// CompiledProfile holds a profile's two Spec 108 projections and every rule
// with its id.
type CompiledProfile struct {
	// Name is the profile slug.
	Name string
	// Call is the Spec 108 projection used by the admission step of
	// DecideCall: unconditional allow and deny rules only.
	Call *profile.CompiledPolicy
	// Listing decides what a caller can see (spec "How a call is decided",
	// last paragraph): the Call projection with every conditional allow's
	// globs added as allows. Conditional deny and require rules are ignored,
	// so a tool is hidden only when every call to it is refused.
	Listing *profile.CompiledPolicy
	// Every rule by effect, sorted by rule id, with its id: unconditional
	// glob allow and deny rules are here as well as in the projections, so
	// DecideCall can name them.
	Deny, Require, Allow, Ask, Limit []CompiledRule
	// Config is the Call projection; it feeds the existing profileIndex.
	Config config.ProfileConfig
	// ListingConfig is the Listing projection.
	ListingConfig config.ProfileConfig
}

// CompiledRule is one rule with its id, selector and compiled conditions.
type CompiledRule struct {
	ID, Effect string
	Tools      []string // globs; empty when selected by tier
	Tier       string   // match.tier; "" when selected by tools
	Limit      Limit
	// Conditional: the rule has argument matchers or a CEL condition.
	Conditional bool

	tier     profile.Tier
	globs    []*regexp.Regexp
	matchers []*compiledMatcher // sorted by argument path
	program  *celProgram        // nil without `when`
	// view is the rule as describe_tool and effective-tools list it.
	view ApplicableRule
	// condKey is the rule's effect, conditions and limit in canonical JSON:
	// the structural "same conditions" of the binding guard (FR-018).
	condKey string
}

// ReadsIdentity reports whether the rule's `when` reads `subject` or
// `profile` (FR-018 (iii)).
func (r *CompiledRule) ReadsIdentity() bool { return r.program != nil && r.program.readsIdentity }

// Compile builds the decision form of a valid document. hash may be "" to
// have it computed. A document with validation errors is refused: an
// invalid policy is never put in force. Compile also accepts the features
// DecideCall implements (decidableFeatures: args, cel) before Validate
// accepts them; a document reaches force only through Validate, which
// keeps them out until every door enforces them (implementedFeatures).
func Compile(doc *Document, revision uint64, hash string) (*Compiled, error) {
	if errs, _ := validate(doc, nil, decidableFeatures); len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, e := range errs {
			msgs = append(msgs, e.String())
		}
		return nil, fmt.Errorf("policy document is invalid: %s", strings.Join(msgs, "; "))
	}
	if hash == "" {
		h, err := Hash(doc)
		if err != nil {
			return nil, err
		}
		hash = h
	}
	// The canonical copy: the compiled form never aliases the caller's
	// document, and set-like matcher lists are sorted, so the guard's
	// condition keys do not depend on list order.
	canon, err := Canonicalize(doc)
	if err != nil {
		return nil, err
	}
	c := &Compiled{
		Revision: revision,
		Hash:     hash,
		Profiles: make(map[string]*CompiledProfile, len(doc.Profiles)),
		Bindings: make(map[SubjectKey]Binding, len(doc.Bindings)),
	}
	for name, p := range canon.Profiles {
		cp, err := compileProfile(name, p)
		if err != nil {
			return nil, fmt.Errorf("profile %q: %w", name, err)
		}
		c.Profiles[name] = cp
	}
	for _, b := range doc.Bindings {
		if b.Subject.Anonymous {
			c.Anonymous = b.Profile
		}
		c.Bindings[b.Subject.Key()] = b
	}
	return c, nil
}

func compileProfile(name string, p Profile) (*CompiledProfile, error) {
	pc := ProjectProfile(name, p)
	lc := ListingProjection(name, p)
	cp := &CompiledProfile{
		Name:          name,
		Call:          profile.Compile(&pc),
		Listing:       profile.Compile(&lc),
		Config:        pc,
		ListingConfig: lc,
	}
	for _, r := range p.RuleList() { // canonical: sorted by id
		cr, err := compileRule(r)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", r.ID, err)
		}
		switch r.Effect {
		case EffectDeny:
			cp.Deny = append(cp.Deny, cr)
		case EffectRequire:
			cp.Require = append(cp.Require, cr)
		case EffectAllow:
			cp.Allow = append(cp.Allow, cr)
		case EffectAsk:
			cp.Ask = append(cp.Ask, cr)
		case EffectLimit:
			cp.Limit = append(cp.Limit, cr)
		}
	}
	return cp, nil
}

// ListingProjection is ProjectProfile with every conditional allow rule's
// globs added to tools.allow: for a listing a conditional allow counts as
// admitting (spec "How a call is decided").
func ListingProjection(name string, p Profile) config.ProfileConfig {
	pc := ProjectProfile(name, p)
	for _, r := range p.RuleList() {
		if r.Effect != EffectAllow || !r.Conditional() || len(r.Tools) == 0 {
			continue
		}
		if pc.Tools == nil {
			pc.Tools = &config.ProfileToolRules{}
		}
		pc.Tools.Allow = append(pc.Tools.Allow, r.Tools...)
	}
	return pc
}

func compileRule(r Rule) (CompiledRule, error) {
	cr := CompiledRule{
		ID:          r.ID,
		Effect:      r.Effect,
		Tools:       append([]string(nil), r.Tools...),
		Conditional: r.Conditional(),
	}
	cr.view = ApplicableRule{ID: r.ID, Effect: r.Effect, Description: r.Description, Tools: cr.Tools, Match: r.Match, Args: r.Args, When: r.When, Limit: r.Limit}
	if r.Match != nil {
		cr.Tier = r.Match.Tier
		t, ok := tierOfName(r.Match.Tier)
		if !ok {
			return cr, fmt.Errorf("invalid tier %q", r.Match.Tier)
		}
		cr.tier = t
	} else if len(r.Tools) == 0 {
		return cr, fmt.Errorf("no tool selector")
	}
	if r.Limit != nil {
		cr.Limit = *r.Limit
	}
	for _, pat := range r.Tools {
		cr.globs = append(cr.globs, regexp.MustCompile("(?s)^"+globRegexp(pat)+"$"))
	}
	paths := make([]string, 0, len(r.Args))
	for k := range r.Args {
		paths = append(paths, k)
	}
	sort.Strings(paths)
	for _, k := range paths {
		cm, err := compileMatcher(k, r.Args[k])
		if err != nil {
			return cr, err
		}
		cr.matchers = append(cr.matchers, cm)
	}
	if r.When != "" {
		prg, err := compileCEL(r.When)
		if err != nil {
			return cr, fmt.Errorf("when: %w", err)
		}
		cr.program = prg
	}
	key, err := json.Marshal(struct {
		Effect string             `json:"effect"`
		Args   map[string]Matcher `json:"args,omitempty"`
		When   string             `json:"when,omitempty"`
		Limit  *Limit             `json:"limit,omitempty"`
	}{r.Effect, r.Args, r.When, r.Limit})
	if err != nil {
		return cr, err
	}
	cr.condKey = string(key)
	return cr, nil
}

func tierOfName(s string) (profile.Tier, bool) {
	switch s {
	case "read":
		return profile.TierRead, true
	case "write":
		return profile.TierWrite, true
	case "destructive":
		return profile.TierDestructive, true
	}
	return profile.TierUnannotated, false
}

// selects reports whether the rule's selector picks the tool. A glob
// selector matches the "server:tool" identity like a Spec 108 rule. A tier
// selector `match: {tier: T}` picks every tool whose profile tier is T or
// higher, and every tool whose profile tier is unresolved (unannotated and
// unclassified): a narrowing rule over a tier must not be escaped by a tool
// the profile cannot place (fail closed; a tier selector is only allowed on
// narrowing rules).
func (r *CompiledRule) selects(identity string, profileTier profile.Tier) bool {
	if r.Tier != "" {
		return profileTier == profile.TierUnannotated || profileTier >= r.tier
	}
	for _, g := range r.globs {
		if g.MatchString(identity) {
			return true
		}
	}
	return false
}

// conditions evaluates every part of the rule's conditions (matchers in
// path order, then `when`) and combines them: all hold -> Holds; any
// unevaluable -> Unevaluable; else Fails. It also returns the part to
// report: the first unevaluable part, else the first failing part, else the
// first part. An unconditional rule Holds with no part.
func (r *CompiledRule) conditions(ce *callEval) (Outcome, string, string) {
	if !r.Conditional {
		return Holds, "", ""
	}
	var firstPath, firstKind string
	var failPath, failKind string
	var unevPath, unevKind string
	failed, unev, first := false, false, true
	note := func(o Outcome, p, k string) {
		if first {
			firstPath, firstKind, first = p, k, false
		}
		switch o {
		case Unevaluable:
			if !unev {
				unevPath, unevKind, unev = p, k, true
			}
		case Fails:
			if !failed {
				failPath, failKind, failed = p, k, true
			}
		}
	}
	for _, m := range r.matchers {
		note(ce.args.eval(m), m.path, m.kind)
	}
	if r.program != nil {
		note(r.program.eval(ce), "", MatcherKindWhen)
	}
	switch {
	case unev:
		return Unevaluable, unevPath, unevKind
	case failed:
		return Fails, failPath, failKind
	}
	return Holds, firstPath, firstKind
}
