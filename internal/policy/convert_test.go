package policy

import (
	"encoding/json"
	"fmt"
	"sort"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// profilesJSON is the comparison form of a profile list: the JSON each
// profile is stored as in mcp_config.json, keyed by name. JSON (with the
// config's own omitempty tags) is what "deep-equal" means for a config
// round trip: an omitted list and an empty one are the same stored config.
func profilesJSON(t *testing.T, in []config.ProfileConfig) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, p := range in {
		p.AllowRemoteBase = nil // write-only, never stored
		if p.Servers == nil {
			// `"servers": null` and `[]` are the same stored config (no
			// servers); the document always carries a list.
			p.Servers = []string{}
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		out[p.Name] = string(b)
	}
	return out
}

func bindingSet(in []CredentialBinding) map[string]CredentialBinding {
	out := map[string]CredentialBinding{}
	for _, b := range in {
		out[b.Kind+":"+b.Name] = b
	}
	return out
}

func assertRoundTrip(t *testing.T, fx equivalenceFixture, doc *Document, creds []CredentialBinding, via string) {
	t.Helper()
	proj := Project(doc)
	want, got := profilesJSON(t, fx.Profiles), profilesJSON(t, proj.Profiles)
	if len(want) != len(got) {
		t.Fatalf("%s (%s): %d profiles back, want %d", fx.File, via, len(got), len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s (%s): profile %s\n got %s\nwant %s", fx.File, via, name, got[name], w)
		}
	}
	// Projected profiles come back sorted by name.
	if !sort.SliceIsSorted(proj.Profiles, func(i, j int) bool { return proj.Profiles[i].Name < proj.Profiles[j].Name }) {
		t.Errorf("%s (%s): projected profiles are not sorted by name", fx.File, via)
	}
	if proj.AnonymousProfile != fx.AnonymousProfile {
		t.Errorf("%s (%s): anonymous_profile %q, want %q", fx.File, via, proj.AnonymousProfile, fx.AnonymousProfile)
	}
	wb, gb := bindingSet(creds), bindingSet(proj.Bindings)
	if len(wb) != len(gb) {
		t.Errorf("%s (%s): %d bindings back, want %d: %+v", fx.File, via, len(gb), len(wb), proj.Bindings)
	}
	for k, w := range wb {
		if gb[k] != w {
			t.Errorf("%s (%s): binding %s = %+v, want %+v", fx.File, via, k, gb[k], w)
		}
	}
}

// TestConvert_RoundTrip: config -> Document -> projection is equal to the
// input for every fixture, directly and through the canonical YAML file form.
func TestConvert_RoundTrip(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, creds := fixtureDocument(t, fx)
		if errs, _ := Validate(doc, nil); len(errs) != 0 {
			t.Fatalf("%s: migrated document is invalid: %+v", fx.File, errs)
		}
		assertRoundTrip(t, fx, doc, creds, "direct")

		y, err := CanonicalYAML(doc)
		if err != nil {
			t.Fatal(err)
		}
		back, issues := Parse(y)
		if len(issues) != 0 {
			t.Fatalf("%s: canonical YAML does not parse: %+v\n%s", fx.File, issues, y)
		}
		assertRoundTrip(t, fx, back, creds, "yaml")
	}
}

func TestConvert_LegacyToolsBlock(t *testing.T) {
	in := []config.ProfileConfig{
		{Name: "absent", Servers: []string{"x"}},
		{Name: "empty", Servers: []string{"x"}, Tools: &config.ProfileToolRules{}},
		{Name: "classify", Servers: []string{"x"}, Tools: &config.ProfileToolRules{Classify: map[string]string{"x:y": "read"}}},
	}
	doc, _ := FromConfig(in, "", nil)
	if doc.Profiles["absent"].Rules != nil {
		t.Error("absent tools must map to absent rules")
	}
	if r := doc.Profiles["empty"].Rules; r == nil || len(*r) != 0 {
		t.Error("tools: {} must map to rules: []")
	}
	if r := doc.Profiles["classify"].Rules; r == nil || len(*r) != 0 {
		t.Error("a tools block with only classify keeps rules: [] so the block stays present")
	}
	proj := Project(doc)
	byName := map[string]config.ProfileConfig{}
	for _, p := range proj.Profiles {
		byName[p.Name] = p
	}
	if byName["absent"].Tools != nil || !byName["absent"].IsLegacy() {
		t.Error("absent rules must project to absent tools (legacy)")
	}
	if byName["empty"].Tools == nil || byName["empty"].IsLegacy() {
		t.Error("rules: [] must project to tools: {}")
	}
}

func TestConvert_GeneratedRuleIDsAreStable(t *testing.T) {
	in := []config.ProfileConfig{{Name: "p", Servers: []string{"g"}, Tools: &config.ProfileToolRules{
		Deny:  []string{"g:d1", "g:d2"},
		Allow: []string{"g:a1", "g:a2", "g:a1"},
	}}}
	var first []string
	for run := 0; run < 5; run++ {
		doc, _ := FromConfig(in, "", nil)
		var ids []string
		for _, r := range *doc.Profiles["p"].Rules {
			ids = append(ids, fmt.Sprintf("%s=%s:%v", r.ID, r.Effect, r.Tools))
		}
		if run == 0 {
			first = ids
			continue
		}
		if fmt.Sprint(ids) != fmt.Sprint(first) {
			t.Fatalf("run %d: %v != %v", run, ids, first)
		}
	}
	want := "[allow-1=allow:[g:a1] allow-2=allow:[g:a2] allow-3=allow:[g:a1] deny-1=deny:[g:d1] deny-2=deny:[g:d2]]"
	if fmt.Sprint(first) != want {
		t.Fatalf("ids %v, want %s", first, want)
	}
}

func TestBindingsFromRecords(t *testing.T) {
	tokens := []auth.AgentToken{
		{Name: "ci-bot", ProfilePin: "ci"},
		{Name: "unpinned"},
		{Name: "revoked-bot", ProfilePin: "ci", Revoked: true},
		{Name: "owned", ProfilePin: "ci", UserID: "u1"},
		{Name: "client-cursor", Kind: auth.KindClient, ClientID: "cursor", ProfilePin: "ops", ProfileMode: auth.ProfileModeSwitchable},
		{Name: "client-clash", Kind: auth.KindClient, ClientID: "clash", ProfilePin: "ops", ProfileMode: auth.ProfileModeLocked},
		{Name: "client-gone", Kind: auth.KindClient, ClientID: "gone", ProfilePin: "ops", ProfileMode: auth.ProfileModeLocked, Revoked: true},
	}
	oauth := []OAuthBindingRecord{
		{ClientID: "browser", ProfilePin: "ci", ProfileMode: auth.ProfileModeLocked},
		{ClientID: "clash", ProfilePin: "ci", ProfileMode: auth.ProfileModeSwitchable},
		{ClientID: "gone", ProfilePin: "ci", ProfileMode: auth.ProfileModeLocked},
		{ClientID: "empty"},
	}
	got, warns := BindingsFromRecords(tokens, oauth)
	want := map[string]CredentialBinding{
		"token:ci-bot":   {Kind: SubjectKindToken, Name: "ci-bot", Profile: "ci"},
		"client:cursor":  {Kind: SubjectKindClient, Name: "cursor", Profile: "ops", Mode: auth.ProfileModeSwitchable},
		"client:clash":   {Kind: SubjectKindClient, Name: "clash", Profile: "ops", Mode: auth.ProfileModeLocked},
		"client:browser": {Kind: SubjectKindClient, Name: "browser", Profile: "ci", Mode: auth.ProfileModeLocked},
		"client:gone":    {Kind: SubjectKindClient, Name: "gone", Profile: "ci", Mode: auth.ProfileModeLocked},
	}
	gs := bindingSet(got)
	if len(gs) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for k, w := range want {
		if gs[k] != w {
			t.Errorf("%s = %+v, want %+v", k, gs[k], w)
		}
	}
	if !hasIssue(warns, "/bindings", CodeBindingConflict) {
		t.Errorf("a client whose API-key record and browser-login binding disagree must be reported: %+v", warns)
	}
	if !hasIssue(warns, "/bindings", CodeOwnedTokenSkipped) {
		t.Errorf("an owned (server-edition) token pin must be reported as not migrated: %+v", warns)
	}
	// Order is deterministic.
	again, _ := BindingsFromRecords(tokens, oauth)
	if fmt.Sprint(again) != fmt.Sprint(got) {
		t.Fatal("BindingsFromRecords is not deterministic")
	}
}

func TestConvert_FixtureIncludesBrowserLoginBindings(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		if fx.File != "bindings.json" {
			continue
		}
		doc, _ := fixtureDocument(t, fx)
		found := false
		for _, b := range doc.Bindings {
			if b.Subject.Client == "browser-only" && b.Profile == "ops" && b.Mode == "locked" {
				found = true
			}
		}
		if !found {
			t.Fatalf("browser-login binding not migrated: %+v", doc.Bindings)
		}
		return
	}
	t.Fatal("bindings.json fixture missing")
}
