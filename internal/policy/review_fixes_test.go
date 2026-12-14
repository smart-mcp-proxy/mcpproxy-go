package policy

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"
)

const rfHead = "version: mcpproxy.policy/v1\nprofiles:\n  p:\n    servers: [fs]\n    max_tier: read\n    rules:\n"

// An empty `when` or `args` would read as a condition while meaning none and
// would pass the feature gate as an unconditional grant.
func TestParse_EmptyConditionIsRefused(t *testing.T) {
	for want, rule := range map[string]string{
		"/profiles/p/rules/0/when": `      - {id: r, effect: allow, tools: ["fs:write"], when: ""}`,
		"/profiles/p/rules/0/args": `      - {id: r, effect: allow, tools: ["fs:write"], args: {}}`,
	} {
		_, issues := Parse([]byte(rfHead + rule + "\n"))
		if !hasIssue(issues, want, CodeInvalidValue) {
			t.Errorf("want invalid_value at %s, got %+v", want, issues)
		}
	}
	empty := map[string]Matcher{}
	doc := &Document{Version: Version, Profiles: map[string]Profile{"p": {Servers: []string{"fs"}, Rules: &[]Rule{{ID: "r", Effect: EffectAllow, Tools: []string{"fs:write"}, Args: empty}}}}}
	errs, _ := Validate(doc, nil)
	if !hasIssue(errs, "/profiles/p/rules/0/args", CodeInvalidValue) {
		t.Errorf("Validate: want invalid_value for empty args, got %+v", errs)
	}
}

func TestParse_AliasesAreRefused(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nprofiles:\n  a: &x\n    servers: [fs]\n  b: *x\n"
	_, issues := Parse([]byte(src))
	if !hasIssue(issues, "", CodeInvalidSyntax) {
		t.Fatalf("want invalid_syntax for an alias, got %+v", issues)
	}
	// A billion-laughs shape stays cheap: refused before any expansion.
	var b strings.Builder
	b.WriteString("version: mcpproxy.policy/v1\nx0: &a0 [y, y, y, y, y, y, y, y, y, y]\n")
	for i := 1; i < 9; i++ {
		fmt.Fprintf(&b, "x%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	if _, issues := Parse([]byte(b.String())); len(issues) == 0 {
		t.Fatal("alias bomb parsed")
	}
}

func TestParse_NullServersIsEmpty(t *testing.T) {
	for _, src := range []string{
		"version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: null\n",
		`{"version": "mcpproxy.policy/v1", "profiles": {"a": {"servers": null}}}`,
	} {
		doc, issues := Parse([]byte(src))
		if len(issues) > 0 {
			t.Fatalf("%s: %+v", src, issues)
		}
		if s := doc.Profiles["a"].Servers; s == nil || len(s) != 0 {
			t.Errorf("servers = %#v, want []", s)
		}
	}
}

func TestParse_JSONEscapedSlash(t *testing.T) {
	src := `{"version": "mcpproxy.policy/v1", "profiles": {"a": {"title": "a\/b \ud83d\ude80", "servers": ["fs"]}}}`
	doc, issues := Parse([]byte(src))
	if len(issues) > 0 {
		t.Fatalf("%+v", issues)
	}
	if got := doc.Profiles["a"].Title; got != "a/b 🚀" {
		t.Errorf("title = %q", got)
	}
}

func TestValidate_ClientBindingNeedsMode(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nprofiles:\n  ro:\n    servers: [fs]\nbindings:\n  - {subject: {client: cursor}, profile: ro}\n"
	_, errs, _ := Load([]byte(src), nil)
	if !hasIssue(errs, "/bindings/0/mode", CodeInvalidEnum) {
		t.Errorf("want invalid_enum at /bindings/0/mode, got %+v", errs)
	}
}

func TestValidate_WarningsAreCapped(t *testing.T) {
	var b strings.Builder
	b.WriteString("version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  p:\n    servers: [fs]\n    rules:\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "      - {id: r%d, effect: require, tools: [\"fs:x\"], args: {a: {equals: v%d}}}\n", i, i)
	}
	doc, issues := Parse([]byte(b.String()))
	if len(issues) > 0 {
		t.Fatalf("%+v", issues)
	}
	_, warns := Validate(doc, nil)
	if len(warns) != MaxWarnings {
		t.Errorf("got %d warnings, want the cap %d", len(warns), MaxWarnings)
	}
}

func TestHash_PointerToNilRulesIsEmptyRules(t *testing.T) {
	var none []Rule
	mk := func(r *[]Rule) *Document {
		return &Document{Version: Version, Profiles: map[string]Profile{"p": {Servers: []string{"fs"}, Rules: r}}}
	}
	hNilPtr := mustHash(t, mk(&none))
	if hNilPtr != mustHash(t, mk(&[]Rule{})) {
		t.Error("&nil rules and &[] rules hash differently")
	}
	if hNilPtr == mustHash(t, mk(nil)) {
		t.Error("&nil rules hashes like an absent rules key")
	}
}

func TestDiff_PathsPointIntoTheGivenDocument(t *testing.T) {
	a := mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  w:\n    servers: [fs]\n    rules:\n      - {id: z, effect: deny, tools: [\"fs:a\"]}\n      - {id: a, effect: deny, tools: [\"fs:b\"]}\nbindings:\n  - {subject: {token: z}, profile: w}\n  - {subject: {token: a}, profile: w}\n")
	b := mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  w:\n    servers: [fs]\n    rules:\n      - {id: z, effect: deny, tools: [\"fs:c\"]}\n      - {id: a, effect: deny, tools: [\"fs:b\"]}\nbindings:\n  - {subject: {token: z}, profile: w, mode: locked}\n  - {subject: {token: a}, profile: w}\n")
	for _, c := range Diff(a, b) {
		switch c.Kind {
		case ChangeRule:
			if c.RuleID != "z" || c.Path != "/profiles/w/rules/0" {
				t.Errorf("rule change %+v", c)
			}
		case ChangeBinding:
			if c.Subject != "token:z" || c.Path != "/bindings/0" {
				t.Errorf("binding change %+v", c)
			}
		}
	}
}

func TestSummarize_AddedProfileListsItsRules(t *testing.T) {
	a := mustParse(t, "version: mcpproxy.policy/v1\nprofiles: {}\n")
	b := mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  work:\n    servers: [fs]\n    rules:\n      - {id: deny-delete, effect: deny, tools: [\"fs:delete\"]}\n")
	if s := Summarize(Diff(a, b)); len(s.RulesAdded) != 1 || s.RulesAdded[0] != "work/deny-delete" {
		t.Errorf("added: %+v", s)
	}
	if s := Summarize(Diff(b, a)); len(s.RulesRemoved) != 1 || s.RulesRemoved[0] != "work/deny-delete" {
		t.Errorf("removed: %+v", s)
	}
}

func TestSchema_RejectsEmptyConditionsAndModelessClients(t *testing.T) {
	sch := compiledSchema(t)
	for name, src := range map[string]string{
		"empty when":           rfHead + `      - {id: r, effect: allow, tools: ["fs:write"], when: ""}` + "\n",
		"empty args":           rfHead + `      - {id: r, effect: allow, tools: ["fs:write"], args: {}}` + "\n",
		"client no mode":       "version: mcpproxy.policy/v1\nprofiles: {}\nbindings:\n  - {subject: {client: cursor}, profile: ro}\n",
		"locked no profile":    "version: mcpproxy.policy/v1\nprofiles: {}\nbindings:\n  - {subject: {token: t}, mode: locked}\n",
		"anonymous no profile": "version: mcpproxy.policy/v1\nprofiles: {}\nbindings:\n  - {subject: {anonymous: true}}\n",
	} {
		if err := sch.Validate(yamlToJSONValue(t, []byte(src))); err == nil {
			t.Errorf("%s: schema accepted it", name)
		}
	}
	ok := "version: mcpproxy.policy/v1\nprofiles: {}\nbindings:\n  - {subject: {client: cursor}, mode: switchable}\n"
	if err := sch.Validate(yamlToJSONValue(t, []byte(ok))); err != nil {
		t.Errorf("switchable client with no profile: %v", err)
	}
}

func TestParse_NullConditionIsRefused(t *testing.T) {
	for want, rule := range map[string]string{
		"/profiles/p/rules/0/when": `      - {id: r, effect: allow, tools: ["fs:write"], when: null}`,
		"/profiles/p/rules/0/args": `      - {id: r, effect: allow, tools: ["fs:write"], args: null}`,
	} {
		_, issues := Parse([]byte(rfHead + rule + "\n"))
		if !hasIssue(issues, want, CodeInvalidValue) {
			t.Errorf("want invalid_value at %s, got %+v", want, issues)
		}
	}
}

// YAML folds U+0085, U+2028 and U+2029 inside a string into a space; a JSON
// document must keep them, escaped or raw.
func TestParse_JSONLineSeparatorsKept(t *testing.T) {
	for _, title := range []string{"A\u0085B", "A\u2028B", "A\u2029B", "A\u00e9\U0001F680B"} {
		for _, lit := range []string{fmt.Sprintf("%q", title), `"` + title + `"`} {
			src := `{"version": "mcpproxy.policy/v1", "profiles": {"a": {"title": ` + lit + `, "servers": ["fs"]}}}`
			doc, issues := Parse([]byte(src))
			if len(issues) > 0 {
				t.Fatalf("%s: %+v", lit, issues)
			}
			if got := doc.Profiles["a"].Title; got != title {
				t.Errorf("%s: title = %q, want %q", lit, got, title)
			}
		}
	}
}

func TestDiff_NilBaseline(t *testing.T) {
	b := mustParse(t, "version: mcpproxy.policy/v1\nprofiles:\n  w:\n    servers: [fs]\n    rules:\n      - {id: d, effect: deny, tools: [\"fs:x\"]}\n")
	if s := Summarize(Diff(nil, b)); len(s.ProfilesAdded) != 1 || len(s.RulesAdded) != 1 {
		t.Errorf("summary from nil: %+v", s)
	}
}

func TestParse_InvalidUTF8IsRefused(t *testing.T) {
	for _, src := range []string{
		"{\"version\": \"mcpproxy.policy/v1\", \"profiles\": {\"a\": {\"title\": \"Caf\xe9\", \"servers\": []}}}",
		"version: mcpproxy.policy/v1\nprofiles:\n  a:\n    title: \"Caf\xe9\"\n    servers: []\n",
	} {
		if _, issues := Parse([]byte(src)); !hasIssue(issues, "", CodeInvalidSyntax) {
			t.Errorf("want invalid_syntax, got %+v", issues)
		}
	}
}

func TestParse_UTF16WithBOM(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    title: \"Café 🚀 \ufffd\"\n    servers: [fs]\n"
	units := utf16.Encode([]rune(src))
	le := []byte{0xFF, 0xFE}
	be := []byte{0xFE, 0xFF}
	for _, u := range units {
		le = append(le, byte(u), byte(u>>8))
		be = append(be, byte(u>>8), byte(u))
	}
	for name, data := range map[string][]byte{"le": le, "be": be} {
		doc, issues := Parse(data)
		if len(issues) > 0 {
			t.Fatalf("%s: %+v", name, issues)
		}
		if doc.Profiles["a"].Title != "Café 🚀 \ufffd" {
			t.Errorf("%s: title %q", name, doc.Profiles["a"].Title)
		}
	}
	if _, issues := Parse(le[:len(le)-1]); !hasIssue(issues, "", CodeInvalidSyntax) {
		t.Errorf("odd-length UTF-16: %+v", issues)
	}
	lone := append(append([]byte{}, le[:len(le)-2]...), 0x00, 0xD8, 0x0A, 0x00)
	if _, issues := Parse(lone); !hasIssue(issues, "", CodeInvalidSyntax) {
		t.Errorf("unpaired surrogate: %+v", issues)
	}
}
