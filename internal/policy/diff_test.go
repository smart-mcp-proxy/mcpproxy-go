package policy

import (
	"strings"
	"testing"
)

const diffBase = `version: mcpproxy.policy/v1
profiles:
  a:
    title: A
    servers: [github]
    max_tier: read
    rules:
      - {id: keep, effect: deny, tools: ["github:x"]}
      - {id: edit, effect: deny, tools: ["github:y"]}
      - {id: drop, effect: allow, tools: ["github:z"]}
  gone:
    servers: [github]
bindings:
  - {subject: {token: t1}, profile: a}
  - {subject: {token: t2}, profile: a}
  - {subject: {client: c1}, profile: a, mode: locked}
`

const diffChanged = `version: mcpproxy.policy/v1
profiles:
  a:
    title: A2
    servers: [github, notion]
    max_tier: write
    unannotated: deny
    classify: {"github:q": read}
    capabilities: {code_execution: false}
    switchable_to: [new]
    tool_response_limit: 10
    allow_remote: true
    rules:
      - {id: keep, effect: deny, tools: ["github:x"]}
      - {id: edit, effect: deny, tools: ["github:y", "github:yy"]}
      - {id: added, effect: deny, tools: ["github:w"]}
  new:
    servers: []
bindings:
  - {subject: {token: t1}, profile: new}
  - {subject: {client: c1}, profile: a, mode: locked}
  - {subject: {anonymous: true}, profile: new}
`

func changeKeys(cs []Change) map[string]bool {
	out := map[string]bool{}
	for _, c := range cs {
		k := c.Op + " " + c.Kind
		if c.Profile != "" {
			k += " " + c.Profile
		}
		if c.Field != "" {
			k += "." + c.Field
		}
		if c.RuleID != "" {
			k += "#" + c.RuleID
		}
		if c.Subject != "" {
			k += "@" + c.Subject
		}
		out[k] = true
	}
	return out
}

func TestDiff_TypedChanges(t *testing.T) {
	a, b := mustParse(t, diffBase), mustParse(t, diffChanged)
	got := changeKeys(Diff(a, b))
	want := []string{
		"add profile new",
		"remove profile gone",
		"change profile_field a.title",
		"change profile_field a.servers",
		"change profile_field a.max_tier",
		"add profile_field a.unannotated",
		"add profile_field a.classify",
		"add profile_field a.capabilities",
		"add profile_field a.switchable_to",
		"add profile_field a.tool_response_limit",
		"add profile_field a.allow_remote",
		"add rule a#added",
		"change rule a#edit",
		"remove rule a#drop",
		"change binding@token:t1",
		"remove binding@token:t2",
		"add binding@anonymous",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing change %q", w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d changes, want %d: %v", len(got), len(want), got)
	}
	for k := range got {
		if strings.Contains(k, "#keep") || strings.Contains(k, "@client:c1") {
			t.Errorf("unchanged item reported: %s", k)
		}
	}

	// Removing a field and the rules []/absent toggle.
	back := changeKeys(Diff(b, a))
	for _, w := range []string{"remove profile_field a.unannotated", "remove profile_field a.allow_remote", "add rule a#drop", "remove rule a#added"} {
		if !back[w] {
			t.Errorf("reverse diff missing %q", w)
		}
	}
	r := changeKeys(Diff(mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [x]}\n"), mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [x], rules: []}\n")))
	if !r["add profile_field a.rules"] || len(r) != 1 {
		t.Errorf("rules absent -> [] must be one field change: %v", r)
	}
	req := changeKeys(Diff(mustParse(t, "version: mcpproxy.policy/v1\nprofiles: {}\n"), mustParse(t, "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles: {}\n")))
	if !req["change requires"] {
		t.Errorf("requires change: %v", req)
	}
}

func TestDiff_ReorderingIsNoChange(t *testing.T) {
	if cs := Diff(mustParse(t, canonicalBase), mustParse(t, canonicalReordered)); len(cs) != 0 {
		t.Fatalf("reordering produced changes: %+v", cs)
	}
}

func TestSummarize(t *testing.T) {
	s := Summarize(Diff(mustParse(t, diffBase), mustParse(t, diffChanged)))
	eq := func(name string, got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	eq("ProfilesAdded", s.ProfilesAdded, "new")
	eq("ProfilesRemoved", s.ProfilesRemoved, "gone")
	eq("ProfilesChanged", s.ProfilesChanged, "a")
	eq("RulesAdded", s.RulesAdded, "a/added")
	eq("RulesChanged", s.RulesChanged, "a/edit")
	eq("RulesRemoved", s.RulesRemoved, "a/drop")
	eq("BindingsAdded", s.BindingsAdded, "anonymous")
	eq("BindingsChanged", s.BindingsChanged, "token:t1")
	eq("BindingsRemoved", s.BindingsRemoved, "token:t2")
	text := s.String()
	for _, w := range []string{"new", "gone", "a/added", "a/edit", "a/drop", "token:t1"} {
		if !strings.Contains(text, w) {
			t.Errorf("summary text %q lacks %q", text, w)
		}
	}
	if Summarize(nil).String() != "no changes" {
		t.Errorf("empty summary: %q", Summarize(nil).String())
	}
}
