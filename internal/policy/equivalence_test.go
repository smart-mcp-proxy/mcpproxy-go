package policy

import (
	"sort"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// TestEquivalence_MigratedDecisionsUnchanged is FR-061: for every fixture
// and every tool of its inventory (plus tools on servers outside every
// profile), the Spec 108 decision of the original profile equals the
// decision of the compiled document, in admitted, reason and tier, on both
// projections; and the policy fingerprint of every profile is unchanged.
// This test stays in the suite.
func TestEquivalence_MigratedDecisionsUnchanged(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, _ := fixtureDocument(t, fx)
		h, err := Hash(doc)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := Compile(doc, 1, h)
		if err != nil {
			t.Fatalf("%s: compile: %v", fx.File, err)
		}
		if compiled.Revision != 1 || compiled.Hash != h {
			t.Fatalf("%s: revision/hash not carried", fx.File)
		}
		if compiled.Anonymous != fx.AnonymousProfile {
			t.Errorf("%s: anonymous %q, want %q", fx.File, compiled.Anonymous, fx.AnonymousProfile)
		}
		tools := make([]string, 0, len(fx.Tools)+1)
		for id := range fx.Tools {
			tools = append(tools, id)
		}
		sort.Strings(tools)
		decisions := 0
		for i := range fx.Profiles {
			orig := fx.Profiles[i]
			want := profile.Compile(&orig)
			cp, ok := compiled.Profiles[orig.Name]
			if !ok {
				t.Fatalf("%s: profile %s missing from the compiled document", fx.File, orig.Name)
			}
			if cp.Call.Fingerprint != want.Fingerprint || cp.Listing.Fingerprint != want.Fingerprint {
				t.Errorf("%s/%s: fingerprint changed", fx.File, orig.Name)
			}
			for _, id := range tools {
				server, tool := splitTool(id)
				for _, intrinsic := range []profile.Tier{tierOf(t, fx.Tools[id]), profile.TierUnannotated, profile.TierRead, profile.TierWrite, profile.TierDestructive} {
					wa, wr, wt := want.Decide(server, tool, intrinsic)
					for proj, p := range map[string]*profile.CompiledPolicy{"call": cp.Call, "listing": cp.Listing} {
						ga, gr, gt := p.Decide(server, tool, intrinsic)
						decisions++
						if ga != wa || gr != wr || gt != wt {
							t.Errorf("%s/%s %s (tier %v, %s): got (%v,%s,%v), want (%v,%s,%v)", fx.File, orig.Name, id, intrinsic, proj, ga, gr, gt, wa, wr, wt)
						}
					}
				}
			}
			if want.CodeExecution != cp.Call.CodeExecution || want.Unannotated != cp.Call.Unannotated || want.Cap != cp.Call.Cap {
				t.Errorf("%s/%s: compiled capabilities differ", fx.File, orig.Name)
			}
		}
		if decisions == 0 {
			t.Fatalf("%s: no decisions compared", fx.File)
		}
	}
}

func TestCompile_RefusesInvalidDocument(t *testing.T) {
	doc := &Document{Version: Version, Profiles: map[string]Profile{"a": {Servers: []string{"x"}, MaxTier: "nope"}}}
	if _, err := Compile(doc, 1, ""); err == nil {
		t.Fatal("Compile must refuse a document with validation errors")
	}
}

func TestCompile_RulesAndBindings(t *testing.T) {
	doc := mustParse(t, `version: mcpproxy.policy/v1
profiles:
  a:
    servers: [github]
    rules:
      - {id: z-deny, effect: deny, tools: ["github:x"]}
      - {id: a-allow, effect: allow, tools: ["github:y", "github:w"]}
bindings:
  - {subject: {token: t}, profile: a}
  - {subject: {client: c}, profile: a, mode: switchable}
  - {subject: {anonymous: true}, profile: a}
`)
	c, err := Compile(doc, 7, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Hash == "" {
		t.Fatal("Compile computes the hash when none is given")
	}
	cp := c.Profiles["a"]
	if len(cp.Deny) != 1 || cp.Deny[0].ID != "z-deny" || len(cp.Allow) != 1 || cp.Allow[0].ID != "a-allow" {
		t.Fatalf("rules: %+v", cp)
	}
	if b, ok := c.Bindings[SubjectKey("client:c")]; !ok || b.Mode != "switchable" {
		t.Fatalf("bindings: %+v", c.Bindings)
	}
	if _, ok := c.Bindings[SubjectKey("token:t")]; !ok {
		t.Fatalf("bindings: %+v", c.Bindings)
	}
	if c.Anonymous != "a" {
		t.Fatalf("anonymous %q", c.Anonymous)
	}
	if ok, reason, _ := cp.Call.Decide("github", "x", profile.TierRead); ok || reason != profile.ReasonDeniedByRule {
		t.Fatalf("deny rule not in the projection: %v %s", ok, reason)
	}
}
