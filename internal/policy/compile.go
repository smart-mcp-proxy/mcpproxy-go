package policy

import (
	"fmt"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Compiled is a document ready for decisions, built once per revision
// (data-model §2). It is immutable after Compile.
type Compiled struct {
	Revision  uint64
	Hash      string
	Profiles  map[string]*CompiledProfile
	Bindings  map[SubjectKey]Binding
	Anonymous string
}

// CompiledProfile holds a profile's two Spec 108 projections and every rule
// with its id. In slice 1 a document holds only unconditional allow and deny
// rules, so Call and Listing are compiled from the same projection.
type CompiledProfile struct {
	// Call decides tool calls (conditional allows excluded).
	Call *profile.CompiledPolicy
	// Listing decides what a caller can see (conditional allows admitted).
	Listing *profile.CompiledPolicy
	// Every rule by effect, in rule order, with its id.
	Deny, Require, Allow, Ask, Limit []CompiledRule
	// Config is the projection that feeds the existing profileIndex.
	Config config.ProfileConfig
}

// CompiledRule is one rule with its id and selector.
type CompiledRule struct {
	ID, Effect string
	Tools      []string // globs; empty when selected by tier
	Tier       string   // match.tier; "" when selected by tools
	Limit      Limit
}

// Compile builds the decision form of a valid document. hash may be "" to
// have it computed. A document with validation errors is refused: an
// invalid policy is never put in force.
func Compile(doc *Document, revision uint64, hash string) (*Compiled, error) {
	if errs, _ := Validate(doc, nil); len(errs) > 0 {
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
	c := &Compiled{
		Revision: revision,
		Hash:     hash,
		Profiles: make(map[string]*CompiledProfile, len(doc.Profiles)),
		Bindings: make(map[SubjectKey]Binding, len(doc.Bindings)),
	}
	for name, p := range doc.Profiles {
		pc := ProjectProfile(name, p)
		call := profile.Compile(&pc)
		listing := profile.Compile(&pc)
		cp := &CompiledProfile{Call: call, Listing: listing, Config: pc}
		for _, r := range p.RuleList() {
			cr := CompiledRule{ID: r.ID, Effect: r.Effect, Tools: append([]string(nil), r.Tools...)}
			if r.Match != nil {
				cr.Tier = r.Match.Tier
			}
			if r.Limit != nil {
				cr.Limit = *r.Limit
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
