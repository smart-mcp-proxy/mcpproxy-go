package policy

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func mustParse(t *testing.T, src string) *Document {
	t.Helper()
	d, issues := Parse([]byte(src))
	if len(issues) != 0 {
		t.Fatalf("parse: %+v", issues)
	}
	return d
}

func mustHash(t *testing.T, d *Document) string {
	t.Helper()
	h, err := Hash(d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

const canonicalBase = `version: mcpproxy.policy/v1
requires: [cel, args]
profiles:
  a:
    servers: [notion, github, github]
    switchable_to: [c, b]
    rules:
      - {id: r2, effect: deny, tools: ["github:b", "github:a"]}
      - id: r1
        effect: require
        tools: ["github:*"]
        args: {repo: {one_of: [z, a, 3, true, null, a]}, p: {path_prefix: [/b, /a]}, l: {subset_of: [y, x]}}
  b:
    servers: [github]
  c:
    servers: []
bindings:
  - {subject: {token: t2}, profile: a}
  - {subject: {client: c1}, profile: b, mode: locked}
  - {subject: {anonymous: true}, profile: c}
  - {subject: {token: t1}, profile: b}
`

const canonicalReordered = `version: mcpproxy.policy/v1
requires: [args, cel]
bindings:
  - {subject: {token: t1}, profile: b}
  - {subject: {anonymous: true}, profile: c}
  - {subject: {client: c1}, profile: b, mode: locked}
  - {subject: {token: t2}, profile: a}
profiles:
  c:
    servers: []
  b:
    servers: [github]
  a:
    rules:
      - id: r1
        effect: require
        tools: ["github:*"]
        args: {l: {subset_of: [x, y]}, p: {path_prefix: [/a, /b]}, repo: {one_of: [null, true, 3, a, z]}}
      - {id: r2, effect: deny, tools: ["github:a", "github:b"]}
    switchable_to: [b, c]
    servers: [github, notion]
`

func TestHash_StableUnderReordering(t *testing.T) {
	a := mustHash(t, mustParse(t, canonicalBase))
	b := mustHash(t, mustParse(t, canonicalReordered))
	if a != b {
		t.Fatalf("reordering changed the hash: %s vs %s", a, b)
	}
	if !strings.HasPrefix(a, "pr1-") || len(a) != len("pr1-")+64 {
		t.Fatalf("hash form: %s", a)
	}
	ca, _ := CanonicalJSON(mustParse(t, canonicalBase))
	cb, _ := CanonicalJSON(mustParse(t, canonicalReordered))
	if !bytes.Equal(ca, cb) {
		t.Fatalf("canonical JSON differs:\n%s\n%s", ca, cb)
	}
}

func TestHash_ChangesOnEverySemanticEdit(t *testing.T) {
	base := mustHash(t, mustParse(t, canonicalBase))
	edits := map[string][2]string{
		"server added":           {"servers: [notion, github, github]", "servers: [notion, github, fs]"},
		"rule tool changed":      {`tools: ["github:b", "github:a"]`, `tools: ["github:b", "github:c"]`},
		"rule effect changed":    {"{id: r2, effect: deny", "{id: r2, effect: allow"},
		"rule id changed":        {"{id: r2,", "{id: r3,"},
		"matcher value changed":  {"one_of: [z, a, 3, true, null, a]", "one_of: [z, a, 4, true, null, a]"},
		"matcher type changed":   {"one_of: [z, a, 3, true, null, a]", "one_of: [z, a, '3', true, null, a]"},
		"binding mode changed":   {"profile: b, mode: locked", "profile: b, mode: switchable"},
		"binding profile":        {"{subject: {token: t1}, profile: b}", "{subject: {token: t1}, profile: a}"},
		"binding removed":        {"  - {subject: {token: t1}, profile: b}\n", ""},
		"switchable_to unset":    {"    switchable_to: [c, b]\n", ""},
		"switchable_to emptied":  {"switchable_to: [c, b]", "switchable_to: []"},
		"rules [] vs absent":     {"  b:\n    servers: [github]\n", "  b:\n    servers: [github]\n    rules: []\n"},
		"tool_response_limit 0":  {"  c:\n    servers: []\n", "  c:\n    servers: []\n    tool_response_limit: 0\n"},
		"allow_remote false":     {"  c:\n    servers: []\n", "  c:\n    servers: []\n    allow_remote: false\n"},
		"requires changed":       {"requires: [cel, args]", "requires: [args]"},
		"profile title":          {"  b:\n    servers: [github]\n", "  b:\n    title: B\n    servers: [github]\n"},
		"optional flag":          {"p: {path_prefix: [/b, /a]}", "p: {path_prefix: [/b, /a], optional: true}"},
		"capabilities set false": {"  c:\n    servers: []\n", "  c:\n    servers: []\n    capabilities: {code_execution: false}\n"},
	}
	for name, e := range edits {
		if !strings.Contains(canonicalBase, e[0]) {
			t.Fatalf("%s: fixture text %q not found", name, e[0])
		}
		changed := strings.Replace(canonicalBase, e[0], e[1], 1)
		if h := mustHash(t, mustParse(t, changed)); h == base {
			t.Errorf("%s: hash did not change", name)
		}
	}
}

func TestCanonicalYAML_RoundTrips(t *testing.T) {
	for _, src := range []string{canonicalBase, sampleYAML} {
		d := mustParse(t, src)
		out, err := CanonicalYAML(d)
		if err != nil {
			t.Fatal(err)
		}
		back := mustParse(t, string(out))
		if !reflect.DeepEqual(d, back) {
			t.Fatalf("canonical YAML does not round-trip:\n%s\n%#v\n%#v", out, d, back)
		}
		if mustHash(t, d) != mustHash(t, back) {
			t.Fatal("hash changed across canonical YAML")
		}
		if bytes.Contains(out, []byte("\t")) || !bytes.HasPrefix(out, []byte("version: mcpproxy.policy/v1\n")) {
			t.Fatalf("unexpected canonical YAML layout:\n%s", out)
		}
		// Emitting twice gives the same bytes.
		again, _ := CanonicalYAML(back)
		if !bytes.Equal(out, again) {
			t.Fatalf("canonical YAML is not a fixed point:\n%s\n---\n%s", out, again)
		}
	}
}

func TestCanonicalYAML_KeepsRuleOrder(t *testing.T) {
	out, err := CanonicalYAML(mustParse(t, canonicalBase))
	if err != nil {
		t.Fatal(err)
	}
	if i, j := bytes.Index(out, []byte("id: r2")), bytes.Index(out, []byte("id: r1")); i < 0 || j < 0 || i > j {
		t.Fatalf("rules must keep the writer's order:\n%s", out)
	}
}

func TestRuleLines_MatchEmittedYAML(t *testing.T) {
	d := mustParse(t, sampleYAML)
	d2 := mustParse(t, canonicalBase)
	for _, doc := range []*Document{d, d2} {
		out, err := CanonicalYAML(doc)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(out), "\n")
		for name, p := range doc.Profiles {
			if p.Rules == nil {
				continue
			}
			prevEnd := 0
			for _, r := range *p.Rules {
				start, end, ok := RuleLines(out, name, r.ID)
				if !ok {
					t.Fatalf("%s/%s: not found", name, r.ID)
				}
				if start < 1 || end < start || end > len(lines) || start <= prevEnd {
					t.Fatalf("%s/%s: bad range %d-%d (prev end %d)", name, r.ID, start, end, prevEnd)
				}
				prevEnd = end
				// The range alone must decode to the same rule.
				chunk := lines[start-1 : end]
				col := strings.Index(chunk[0], "- ")
				if col < 0 {
					t.Fatalf("%s/%s: first line %q is not a list item", name, r.ID, chunk[0])
				}
				var b strings.Builder
				for i, l := range chunk {
					if i == 0 {
						l = strings.Repeat(" ", col) + "  " + l[col+2:]
					}
					if len(l) >= col+2 {
						l = l[col+2:]
					} else {
						l = strings.TrimLeft(l, " ")
					}
					b.WriteString(l + "\n")
				}
				var got Rule
				if err := yaml.Unmarshal([]byte(b.String()), &got); err != nil {
					t.Fatalf("%s/%s: chunk does not parse: %v\n%s", name, r.ID, err, b.String())
				}
				if !reflect.DeepEqual(got, r) {
					t.Fatalf("%s/%s: chunk decodes to %#v, want %#v\n%s", name, r.ID, got, r, b.String())
				}
			}
		}
	}
	if _, _, ok := RuleLines([]byte(sampleYAML), "work", "nope"); ok {
		t.Fatal("unknown rule id must not be found")
	}
	if _, _, ok := RuleLines([]byte(sampleYAML), "nope", "no-secret-tools"); ok {
		t.Fatal("unknown profile must not be found")
	}
}
