package policy

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 T026: the legacy mirror (FR-063).

var mirrorServers = []string{"github", "slack", "fs", "db"}
var mirrorTools = []string{"read_file", "write_file", "delete_repo", "list", "search", "push"}
var mirrorTiers = []profile.Tier{profile.TierUnannotated, profile.TierRead, profile.TierWrite, profile.TierDestructive}

func randomDocument(r *rand.Rand) *Document {
	doc := &Document{Version: Version, Profiles: map[string]Profile{}}
	n := 1 + r.Intn(4)
	for i := 0; i < n; i++ {
		var p Profile
		for _, s := range mirrorServers {
			if r.Intn(2) == 0 {
				p.Servers = append(p.Servers, s)
			}
		}
		if p.Servers == nil {
			p.Servers = []string{}
		}
		p.MaxTier = []string{"", "read", "write", "destructive"}[r.Intn(4)]
		if r.Intn(3) == 0 {
			p.Unannotated = []string{"allow", "deny"}[r.Intn(2)]
		}
		if r.Intn(4) != 0 {
			rules := []Rule{}
			for j := 0; j < r.Intn(5); j++ {
				eff := EffectAllow
				if r.Intn(2) == 0 {
					eff = EffectDeny
				}
				glob := mirrorServers[r.Intn(len(mirrorServers))] + ":" + mirrorTools[r.Intn(len(mirrorTools))]
				if r.Intn(4) == 0 {
					glob = mirrorServers[r.Intn(len(mirrorServers))] + ":*"
				}
				rules = append(rules, Rule{ID: fmt.Sprintf("%s-%d", eff, j+1), Effect: eff, Tools: []string{glob}})
			}
			p.Rules = &rules
		}
		doc.Profiles[fmt.Sprintf("p%d", i)] = p
	}
	if r.Intn(2) == 0 {
		doc.Bindings = append(doc.Bindings, Binding{Subject: Subject{Anonymous: true}, Profile: "p0"})
	}
	if r.Intn(2) == 0 {
		doc.Bindings = append(doc.Bindings, Binding{Subject: Subject{Token: "ci"}, Profile: fmt.Sprintf("p%d", r.Intn(n))})
	}
	return doc
}

func mirrorByName(res MirrorResult) map[string]*profile.CompiledPolicy {
	out := map[string]*profile.CompiledPolicy{}
	for i := range res.Profiles {
		pc := res.Profiles[i]
		out[pc.Name] = profile.Compile(&pc)
	}
	return out
}

func TestMirror_ExpressibleDocumentsDecideTheSame(t *testing.T) {
	r := rand.New(rand.NewSource(149))
	checked := 0
	defer func() {
		if checked < 100 {
			t.Fatalf("only %d generated documents were valid", checked)
		}
	}()
	for iter := 0; iter < 300; iter++ {
		doc := randomDocument(r)
		compiled, err := Compile(doc, 1, "")
		if err != nil {
			continue // a generated document the validator refuses is not a case
		}
		checked++
		res := Mirror(doc, MirrorOptions{})
		if len(res.Lossy) != 0 || res.Closed != "" {
			t.Fatalf("iter %d: expressible document reported lossy %v closed %q", iter, res.Lossy, res.Closed)
		}
		if !reflect.DeepEqual(res.Profiles, Project(doc).Profiles) {
			t.Fatalf("iter %d: mirror differs from the projection", iter)
		}
		mirror := mirrorByName(res)
		for name, cp := range compiled.Profiles {
			for _, s := range mirrorServers {
				for _, tool := range mirrorTools {
					for _, tier := range mirrorTiers {
						wa, wr, wt := cp.Call.Decide(s, tool, tier)
						ga, gr, gt := mirror[name].Decide(s, tool, tier)
						if wa != ga || wr != gr || wt != gt {
							t.Fatalf("iter %d %s %s:%s %v: mirror (%v,%s,%v) doc (%v,%s,%v)", iter, name, s, tool, tier, ga, gr, gt, wa, wr, wt)
						}
					}
				}
			}
		}
	}
}

func TestMirror_EquivalenceFixturesUnchanged(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, _ := fixtureDocument(t, fx)
		res := Mirror(doc, MirrorOptions{})
		proj := Project(doc)
		if !reflect.DeepEqual(res.Profiles, proj.Profiles) || res.AnonymousProfile != proj.AnonymousProfile {
			t.Errorf("%s: mirror of a migrated document differs from its projection", fx.File)
		}
	}
}

// admitsAny reports whether p admits the tool at any tier.
func admits(p *profile.CompiledPolicy, s, tool string, tier profile.Tier) bool {
	ok, _, _ := p.Decide(s, tool, tier)
	return ok
}

func TestMirror_InexpressibleRulesNeverWider(t *testing.T) {
	base := func() Profile {
		rules := []Rule{
			{ID: "allow-1", Effect: EffectAllow, Tools: []string{"github:*"}},
			{ID: "deny-1", Effect: EffectDeny, Tools: []string{"slack:push"}},
		}
		return Profile{Servers: []string{"github", "slack"}, Rules: &rules}
	}
	cases := map[string]Rule{
		"conditional deny by tools": {ID: "x", Effect: EffectDeny, Tools: []string{"github:push"}, Args: map[string]Matcher{"branch": {}}},
		"require by tools":          {ID: "x", Effect: EffectRequire, Tools: []string{"slack:*"}, When: "true"},
		"ask by tools":              {ID: "x", Effect: EffectAsk, Tools: []string{"github:delete_repo"}},
		"limit by tools":            {ID: "x", Effect: EffectLimit, Tools: []string{"github:search"}, Limit: &Limit{PerMinute: 5}},
		"conditional allow":         {ID: "x", Effect: EffectAllow, Tools: []string{"slack:push"}, When: "true"},
		"require by tier read":      {ID: "x", Effect: EffectRequire, Match: &Match{Tier: "read"}, When: "true"},
		"deny by tier write":        {ID: "x", Effect: EffectDeny, Match: &Match{Tier: "write"}, When: "true"},
		"limit by tier destructive": {ID: "x", Effect: EffectLimit, Match: &Match{Tier: "destructive"}, Limit: &Limit{PerHour: 1}},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			plain := base()
			withRule := base()
			rules := append(withRule.RuleList(), extra)
			withRule.Rules = &rules
			doc := &Document{Version: Version, Profiles: map[string]Profile{"bound": withRule},
				Bindings: []Binding{{Subject: Subject{Token: "ci"}, Profile: "bound"}}}
			res := Mirror(doc, MirrorOptions{})
			if len(res.Lossy) != 1 || res.Lossy[0] != "bound" {
				t.Fatalf("lossy = %v", res.Lossy)
			}
			if res.AnonymousProfile != ClosedProfileName {
				t.Fatalf("a bound profile lost a rule: anonymous must be the closed profile, got %q", res.AnonymousProfile)
			}
			mirror := mirrorByName(res)["bound"]
			pcPlain := ProjectProfile("bound", plain)
			ref := profile.Compile(&pcPlain)
			for _, s := range mirrorServers {
				for _, tool := range append(mirrorTools, "brand_new_tool") {
					for _, tier := range mirrorTiers {
						if admits(mirror, s, tool, tier) && !admits(ref, s, tool, tier) {
							t.Fatalf("mirror admits %s:%s at %v that the document without the rule refuses", s, tool, tier)
						}
						if extra.Effect != EffectAllow && len(extra.Tools) > 0 && extra.Match == nil {
							if globMatches(extra.Tools[0], s+":"+tool) && admits(mirror, s, tool, tier) {
								t.Fatalf("mirror admits %s:%s narrowed by the rule", s, tool)
							}
						}
						if extra.Match != nil && extra.Match.Tier != "" {
							rank := tierRank(extra.Match.Tier)
							if int(tier) >= rank && admits(mirror, s, tool, tier) {
								t.Fatalf("tier rule %s: mirror admits %s:%s at %v (allow entries must be dropped)", extra.Match.Tier, s, tool, tier)
							}
						}
					}
				}
			}
		})
	}
}

func TestMirror_ClosedAnonymousWhenGuardDenies(t *testing.T) {
	doc := &Document{Version: Version, Profiles: map[string]Profile{"open": {Servers: []string{"github"}}},
		Bindings: []Binding{{Subject: Subject{Anonymous: true}, Profile: "open"}}}
	res := Mirror(doc, MirrorOptions{})
	if res.AnonymousProfile != "open" || res.Closed != "" {
		t.Fatalf("no guard: anonymous %q closed %q", res.AnonymousProfile, res.Closed)
	}
	res = Mirror(doc, MirrorOptions{AnonymousDenied: true})
	if res.AnonymousProfile != ClosedProfileName {
		t.Fatalf("guard denies anonymous: got %q", res.AnonymousProfile)
	}
	var closed *config.ProfileConfig
	for i := range res.Profiles {
		if res.Profiles[i].Name == ClosedProfileName {
			closed = &res.Profiles[i]
		}
	}
	if closed == nil || len(closed.Servers) != 0 || closed.MaxTier != "read" || closed.Unannotated != "deny" ||
		closed.CodeExecution == nil || *closed.CodeExecution || closed.ManagementTools == nil || *closed.ManagementTools ||
		closed.SwitchableTo == nil || len(*closed.SwitchableTo) != 0 {
		t.Fatalf("closed profile not as FR-063 says: %+v", closed)
	}
	// A taken name gets a suffix.
	doc.Profiles[ClosedProfileName] = Profile{Servers: []string{"x"}}
	res = Mirror(doc, MirrorOptions{AnonymousDenied: true})
	if res.AnonymousProfile != ClosedProfileName+"-2" {
		t.Fatalf("suffix: got %q", res.AnonymousProfile)
	}
}

func TestClosedProfiles(t *testing.T) {
	in := []config.ProfileConfig{{Name: "a", Servers: []string{"x"}}, {Name: "b", Servers: []string{"y"}}}
	out := ClosedProfiles(in, map[string]bool{"b": true})
	if len(out[0].Servers) != 1 || len(out[1].Servers) != 0 {
		t.Fatalf("closed mirror: %+v", out)
	}
	cp := profile.Compile(&out[1])
	if admits(cp, "y", "t", profile.TierRead) {
		t.Fatal("closed profile admits a tool")
	}
}

// globMatches uses the Spec 108 matcher through a one-rule profile.
func globMatches(pattern, identity string) bool {
	server, tool := splitTool(identity)
	pc := config.ProfileConfig{Name: "g", Servers: []string{server}, Tools: &config.ProfileToolRules{Deny: []string{pattern}}}
	_, reason, _ := profile.Compile(&pc).Decide(server, tool, profile.TierRead)
	return reason == profile.ReasonDeniedByRule
}
