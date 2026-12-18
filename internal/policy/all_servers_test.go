package policy

import (
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Issue #2315: a profile whose `servers` is the single entry "*" covers every
// server, present and future. It is a language feature (`all_servers` in
// `requires`), scope only: tier cap, unannotated handling and rules apply
// unchanged.

const allServersDoc = `version: mcpproxy.policy/v1
requires: [all_servers]
profiles:
  read-only:
    servers: ["*"]
    max_tier: read
    unannotated: deny
    rules:
      - {id: no-secrets, effect: deny, tools: ["vault:*"]}
`

func TestAllServers_FeatureName(t *testing.T) {
	if FeatureAllServers != "all_servers" {
		t.Fatalf("feature name = %q", FeatureAllServers)
	}
	if AllServers != "*" {
		t.Fatalf("all-servers entry = %q", AllServers)
	}
	impl := strings.Join(ImplementedFeatures(), ",")
	if !strings.Contains(impl, FeatureAllServers) {
		t.Fatalf("all_servers must be enforced on every door: %s", impl)
	}
	if !strings.Contains(strings.Join(DecidableFeatures(), ","), FeatureAllServers) {
		t.Fatal("DecideCall must decide all_servers")
	}
}

func TestAllServers_ValidDocument(t *testing.T) {
	env := &Env{Servers: map[string]struct{}{"github": {}}}
	doc, errs, warns := Load([]byte(allServersDoc), env)
	if len(errs) != 0 {
		t.Fatalf("errors: %+v", errs)
	}
	for _, w := range warns {
		if w.Code == CodeUnknownServer {
			t.Fatalf(`"*" must not warn as an unknown server: %+v`, w)
		}
	}
	// A rule naming a server that is not configured yet is in scope.
	for _, w := range warns {
		if w.Code == CodeServerOutsideProfile {
			t.Fatalf("a rule cannot name a server outside an all-servers profile: %+v", w)
		}
	}
	if got := strings.Join(RequiredFeatures(doc), ","); got != FeatureAllServers {
		t.Fatalf("RequiredFeatures = %q", got)
	}
	if !doc.Profiles["read-only"].CoversAllServers() {
		t.Fatal("CoversAllServers false")
	}
}

func TestAllServers_ValidationErrors(t *testing.T) {
	cases := []struct {
		name, src, path, code, contains string
	}{
		{
			name:     "feature not listed",
			src:      "version: mcpproxy.policy/v1\nprofiles:\n  ro:\n    servers: ['*']\n",
			path:     "/profiles/ro/servers/0",
			code:     CodeUnlistedFeature,
			contains: `list "all_servers" in ` + "`requires`",
		},
		{
			name:     "mixed with a name",
			src:      "version: mcpproxy.policy/v1\nrequires: [all_servers]\nprofiles:\n  ro:\n    servers: ['*', github]\n",
			path:     "/profiles/ro/servers",
			code:     CodeAllServersMixed,
			contains: "alone",
		},
		{
			name:     "mixed without the feature",
			src:      "version: mcpproxy.policy/v1\nprofiles:\n  ro:\n    servers: [github, '*']\n",
			path:     "/profiles/ro/servers",
			code:     CodeAllServersMixed,
			contains: "alone",
		},
		{
			name:     "twice",
			src:      "version: mcpproxy.policy/v1\nrequires: [all_servers]\nprofiles:\n  ro:\n    servers: ['*', '*']\n",
			path:     "/profiles/ro/servers",
			code:     CodeAllServersMixed,
			contains: "alone",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs, _ := Load([]byte(tc.src), nil)
			found := false
			for _, e := range errs {
				if e.Path == tc.path && e.Code == tc.code && strings.Contains(e.Message, tc.contains) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want %s at %s containing %q, got %+v", tc.code, tc.path, tc.contains, errs)
			}
		})
	}
}

// A server entry with a pattern character is not a pattern: it warns, so a
// hand-written "git*" is not silently read as a glob.
func TestAllServers_PatternEntryWarns(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nprofiles:\n  ro:\n    servers: ['git*']\n"
	_, errs, warns := Load([]byte(src), nil)
	if len(errs) != 0 {
		t.Fatalf("a pattern-like name stays valid (it was before): %+v", errs)
	}
	found := false
	for _, w := range warns {
		if w.Code == CodeServerPattern && w.Path == "/profiles/ro/servers/0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a %s warning, got %+v", CodeServerPattern, warns)
	}
}

// An older build that does not know the feature refuses the document (fail
// closed): simulate it by validating with a feature set without it.
func TestAllServers_OlderBuildFailsClosed(t *testing.T) {
	doc, issues := Parse([]byte(allServersDoc))
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	older := map[string]struct{}{FeatureArgs: {}, FeatureCEL: {}, FeatureLimit: {}, FeatureAsk: {}}
	errs, _ := validate(doc, nil, older)
	found := false
	for _, e := range errs {
		if e.Code == CodeUnsupportedFeature && e.Path == "/requires/0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("an older build must refuse all_servers: %+v", errs)
	}
}

func TestAllServers_DecideCall(t *testing.T) {
	doc, issues := Parse([]byte(allServersDoc))
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	c, err := Compile(doc, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	in := func(server, tool string, tier profile.Tier) CallInput {
		return CallInput{Profile: "read-only", Server: server, Tool: tool, Tier: tier, Caller: Identity{Kind: "token", Name: "t"}}
	}
	// Any server, including one no document names, is in scope.
	if d := DecideCall(c, in("brand-new", "list", profile.TierRead)); !d.Admitted {
		t.Fatalf("read on a server added later: %+v", d)
	}
	// The tier cap still applies.
	if d := DecideCall(c, in("brand-new", "push", profile.TierWrite)); d.Admitted || d.Reason != string(profile.ReasonAboveTierCap) {
		t.Fatalf("write must be refused by the cap: %+v", d)
	}
	// Unannotated handling still applies.
	if d := DecideCall(c, in("github", "mystery", profile.TierUnannotated)); d.Admitted || d.Reason != string(profile.ReasonUnannotatedHidden) {
		t.Fatalf("unannotated must stay hidden: %+v", d)
	}
	// Rules still apply.
	if d := DecideCall(c, in("vault", "get", profile.TierRead)); d.Admitted || d.Rule == nil || d.Rule.ID != "no-secrets" {
		t.Fatalf("deny rule must refuse: %+v", d)
	} else if d.ServerScope != ServerScopeAll {
		t.Fatalf("a refusal past the scope must name the all-servers scope: %+v", d)
	}
	if d := DecideCall(c, in("brand-new", "list", profile.TierRead)); d.ServerScope != ServerScopeAll {
		t.Fatalf("an admission must name the all-servers scope: %+v", d)
	}
	if !c.Profiles["read-only"].Call.AllServers {
		t.Fatal("compiled policy must carry AllServers")
	}
}

func TestAllServers_CanonicalAndHash(t *testing.T) {
	a, _ := Parse([]byte(allServersDoc))
	b, _ := Parse([]byte(strings.Replace(allServersDoc, `servers: ["*"]`, "servers:\n      - '*'", 1)))
	ha, err := Hash(a)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatal("the two spellings of [\"*\"] must hash the same")
	}
	c, err := Canonicalize(a)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Profiles["read-only"].Servers; len(got) != 1 || got[0] != AllServers {
		t.Fatalf("canonical servers = %v", got)
	}
}

func TestAllServers_Diff(t *testing.T) {
	before := classifyDoc(t)
	after := classifyDoc(t)
	after.Requires = []string{FeatureAllServers}
	editProfile(after, "ro", func(p *Profile) { p.Servers = []string{AllServers} })
	changes := Diff(before, after)
	found := false
	for _, c := range changes {
		if c.Kind == ChangeProfileField && c.Profile == "ro" && c.Field == "servers" && c.Path == "/profiles/ro/servers" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the diff must show the server change: %+v", changes)
	}
}

func TestAllServers_Classify(t *testing.T) {
	// List -> "*" widens, with a reason naming the all-servers scope.
	before := classifyDoc(t)
	before.Requires = []string{FeatureAllServers}
	after := classifyDoc(t)
	after.Requires = []string{FeatureAllServers}
	editProfile(after, "ro", func(p *Profile) { p.Servers = []string{AllServers} })
	got := Classify(before, after, GuardValue{}, GuardValue{})
	if got.Label != LabelWidening || !strings.Contains(strings.Join(got.Widening, ";"), "all servers") {
		t.Fatalf("list -> all servers: want widening naming all servers, got %+v", got)
	}
	// "*" -> list narrows.
	got = Classify(after, before, GuardValue{}, GuardValue{})
	if got.Label != LabelNarrowing {
		t.Fatalf("all servers -> list: want narrowing, got %+v", got)
	}
	// "*" -> [] narrows too.
	empty := classifyDoc(t)
	empty.Requires = []string{FeatureAllServers}
	editProfile(empty, "ro", func(p *Profile) { p.Servers = []string{} })
	if got := Classify(after, empty, GuardValue{}, GuardValue{}); got.Label != LabelNarrowing {
		t.Fatalf("all servers -> none: want narrowing, got %+v", got)
	}
	// A new profile on "*" widens (it is a new profile anyway).
	added := classifyDoc(t)
	added.Requires = []string{FeatureAllServers}
	added.Profiles["all"] = Profile{Servers: []string{AllServers}, MaxTier: "read", Unannotated: "deny"}
	if got := Classify(before, added, GuardValue{}, GuardValue{}); got.Label != LabelWidening {
		t.Fatalf("new all-servers profile: want widening, got %+v", got)
	}
}

func TestAllServers_VisibleToScopedReader(t *testing.T) {
	p := Profile{Servers: []string{AllServers}}
	got := ProfileVisibleTo(p, func(s string) bool { return s == "github" })
	if len(got.Servers) != 1 || got.Servers[0] != AllServers {
		t.Fatalf(`a scoped reader sees the "*" scope (it names no server): %v`, got.Servers)
	}
}

func TestAllServers_ProjectRoundTrip(t *testing.T) {
	doc, _ := Parse([]byte(allServersDoc))
	pc := ProjectProfile("read-only", doc.Profiles["read-only"])
	if !pc.AllServers() {
		t.Fatalf("projection must keep the all-servers scope: %+v", pc.Servers)
	}
	back, _ := FromConfig(Project(doc).Profiles, "", nil)
	if !back.Profiles["read-only"].CoversAllServers() {
		t.Fatal("FromConfig must keep the all-servers scope")
	}
	if got := strings.Join(RequiredFeatures(back), ","); got != FeatureAllServers {
		t.Fatalf("a migrated all-servers profile needs the feature: %q", got)
	}
}

// A config written before #2315 matched no server with "*": its first-start
// migration keeps that meaning (deny-all) and warns, never widening.
func TestAllServers_LegacyMigrationNeverWidens(t *testing.T) {
	in := []config.ProfileConfig{
		{Name: "star", Servers: []string{"*"}},
		{Name: "mixed", Servers: []string{"github", "*"}},
		{Name: "plain", Servers: []string{"github"}},
	}
	out, warns := LegacyProfilesBeforeAllServers(in)
	if len(out[0].Servers) != 0 || strings.Join(out[1].Servers, ",") != "github" || strings.Join(out[2].Servers, ",") != "github" {
		t.Fatalf("got %+v", out)
	}
	if in[0].Servers[0] != "*" {
		t.Fatal("the input must not be modified")
	}
	if len(warns) != 2 || warns[0].Code != CodeAllServersNotMigrated || !strings.Contains(warns[0].Message, FeatureAllServers) {
		t.Fatalf("warnings: %+v", warns)
	}
	doc, _ := FromConfig(out, "", nil)
	if errs, _ := Validate(doc, nil); len(errs) != 0 {
		t.Fatalf("the migrated document must be valid: %+v", errs)
	}
	if len(doc.Requires) != 0 {
		t.Fatalf("nothing uses the feature: %v", doc.Requires)
	}
}

// A revision an older build stored keeps its meaning: "*" without the
// feature matched no server.
func TestAllServers_LegacyDocument(t *testing.T) {
	doc := &Document{Version: Version, Profiles: map[string]Profile{
		"star":  {Servers: []string{AllServers}},
		"mixed": {Servers: []string{AllServers, "github"}},
		"plain": {Servers: []string{"github"}},
	}}
	out := LegacyDocumentBeforeAllServers(doc)
	if out == doc {
		t.Fatal("a legacy document must be rewritten into a copy")
	}
	if got := out.Profiles["star"].Servers; len(got) != 0 {
		t.Fatalf("star: %v", got)
	}
	if got := out.Profiles["mixed"].Servers; len(got) != 1 || got[0] != "github" {
		t.Fatalf("mixed: %v", got)
	}
	if doc.Profiles["star"].Servers[0] != AllServers {
		t.Fatal("the input must not be modified")
	}
	if errs, _ := Validate(out, nil); len(errs) != 0 {
		t.Fatalf("the rewritten document must validate: %v", errs)
	}
	withFeature := &Document{Version: Version, Requires: []string{FeatureAllServers}, Profiles: map[string]Profile{"star": {Servers: []string{AllServers}}}}
	if LegacyDocumentBeforeAllServers(withFeature) != withFeature {
		t.Fatal("a document that lists the feature is kept")
	}
}
