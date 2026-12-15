package policy

import (
	"testing"
)

// T048: the classifier table (FR-031, SC-004).

const classifyBase = `version: mcpproxy.policy/v1
profiles:
  dev:
    title: Dev
    description: Developer profile
    servers: [github, notion, fs]
    max_tier: destructive
    unannotated: as_write
    classify: {"fs:probe": read}
    capabilities: {code_execution: true, management_tools: true, policy: propose}
    switchable_to: [ro]
    tool_response_limit: 100
    allow_remote: true
    rules:
      - {id: allow-gh, effect: allow, tools: ["github:*"]}
      - {id: deny-rm, effect: deny, tools: ["fs:rm"]}
      - {id: lim, effect: limit, tools: ["github:create_*"], limit: {per_minute: 10}}
      - {id: allow-fs-cond, effect: allow, tools: ["fs:read"], when: "true"}
      - {id: allow-fs-cond2, effect: allow, tools: ["fs:read"], when: "false"}
  ro:
    servers: [github]
    max_tier: read
  legacy:
    servers: [github]
  open:
    servers: [github]
    max_tier: write
bindings:
  - {subject: {token: t1}, profile: dev}
  - {subject: {client: claude-code}, profile: ro, mode: locked}
  - {subject: {anonymous: true}, profile: ro}
`

func classifyDoc(t *testing.T) *Document {
	t.Helper()
	doc, issues := Parse([]byte(classifyBase))
	if doc == nil {
		t.Fatalf("base does not parse: %v", issues)
	}
	return doc
}

func editProfile(d *Document, name string, f func(p *Profile)) {
	p := d.Profiles[name]
	f(&p)
	d.Profiles[name] = p
}

func editRules(d *Document, name string, f func(rules []Rule) []Rule) {
	editProfile(d, name, func(p *Profile) {
		rules := append([]Rule(nil), p.RuleList()...)
		rules = f(rules)
		p.Rules = &rules
	})
}

func ruleByID(rules []Rule, id string) int {
	for i, r := range rules {
		if r.ID == id {
			return i
		}
	}
	return -1
}

func bptr(b bool) *bool { return &b }
func iptr(i int) *int   { return &i }

type classifyCase struct {
	name string
	edit func(d *Document)
}

var narrowingCases = []classifyCase{
	{"no change", func(*Document) {}},
	{"add deny rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "d2", Effect: EffectDeny, Tools: []string{"notion:*"}})
		})
	}},
	{"add a conditional deny", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "d3", Effect: EffectDeny, Tools: []string{"fs:*"}, When: "true"})
		})
	}},
	{"add require rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "rq", Effect: EffectRequire, Tools: []string{"fs:*"}, When: "true"})
		})
	}},
	{"add ask rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { return append(r, Rule{ID: "ak", Effect: EffectAsk, Tools: []string{"fs:*"}}) })
	}},
	{"add limit rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "l2", Effect: EffectLimit, Tools: []string{"fs:*"}, Limit: &Limit{PerHour: 5}})
		})
	}},
	{"remove allow rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "allow-gh"); return append(r[:i], r[i+1:]...) })
	}},
	{"remove a server", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Servers = []string{"github", "fs"} }) }},
	{"lower max_tier with unannotated set", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.MaxTier = "write" }) }},
	{"turn code_execution off", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { c := *p.Capabilities; c.CodeExecution = bptr(false); p.Capabilities = &c })
	}},
	{"turn management_tools off", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { c := *p.Capabilities; c.ManagementTools = bptr(false); p.Capabilities = &c })
	}},
	{"turn policy capability off", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { c := *p.Capabilities; c.Policy = ""; p.Capabilities = &c })
	}},
	{"turn allow_remote off", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.AllowRemote = bptr(false) }) }},
	{"unset allow_remote", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.AllowRemote = nil }) }},
	{"remove switchable_to entry", func(d *Document) { editProfile(d, "dev", func(p *Profile) { s := []string{}; p.SwitchableTo = &s }) }},
	{"lower a limit", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "lim"); r[i].Limit = &Limit{PerMinute: 3}; return r })
	}},
	{"reorder rules", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { r[0], r[2] = r[2], r[0]; return r })
	}},
}

var wideningCases = []classifyCase{
	// Conditional allows on one tool share one evaluation budget (decide.go):
	// removing one can make another evaluable that ran out of budget before.
	{"remove a conditional allow", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "allow-fs-cond"); return append(r[:i], r[i+1:]...) })
	}},
	{"add a conditional ask", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "ak2", Effect: EffectAsk, Tools: []string{"fs:*"}, When: "true"})
		})
	}},
	{"add a conditional limit", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "l3", Effect: EffectLimit, Tools: []string{"fs:*"}, When: "true", Limit: &Limit{PerHour: 5}})
		})
	}},
	{"edit the description of a conditional rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { r[ruleByID(r, "allow-fs-cond2")].Description = "x"; return r })
	}},
	{"change version", func(d *Document) { d.Version = "mcpproxy.policy/v2" }},
	{"add requires", func(d *Document) { d.Requires = []string{"args"} }},
	{"add profile", func(d *Document) { d.Profiles["new"] = Profile{Servers: []string{"github"}} }},
	{"remove profile", func(d *Document) { delete(d.Profiles, "open") }},
	{"add server", func(d *Document) { editProfile(d, "ro", func(p *Profile) { p.Servers = append(p.Servers, "fs") }) }},
	{"replace server", func(d *Document) { editProfile(d, "ro", func(p *Profile) { p.Servers = []string{"fs"} }) }},
	{"raise max_tier", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { p.MaxTier = "write" })
		// base for this case is dev at write, raise to destructive below
	}},
	{"lower max_tier with unannotated unset", func(d *Document) { editProfile(d, "ro", func(p *Profile) { p.MaxTier = "" }) }},
	{"lower max_tier write->read, unannotated unset", func(d *Document) { editProfile(d, "open", func(p *Profile) { p.MaxTier = "read" }) }},
	{"set max_tier on legacy profile", func(d *Document) { editProfile(d, "legacy", func(p *Profile) { p.MaxTier = "read" }) }},
	{"change unannotated to deny", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Unannotated = "deny" }) }},
	{"change unannotated to as_read", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Unannotated = "as_read" }) }},
	{"set unannotated", func(d *Document) { editProfile(d, "ro", func(p *Profile) { p.Unannotated = "deny" }) }},
	{"add classify", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Classify["fs:other"] = "read" }) }},
	{"change classify", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Classify["fs:probe"] = "destructive" }) }},
	{"remove classify", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Classify = nil }) }},
	{"turn code_execution on", func(d *Document) {
		editProfile(d, "ro", func(p *Profile) { p.Capabilities = &Capabilities{CodeExecution: bptr(true)} })
	}},
	{"unset code_execution", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { c := *p.Capabilities; c.CodeExecution = nil; p.Capabilities = &c })
	}},
	{"turn management_tools on", func(d *Document) {
		editProfile(d, "ro", func(p *Profile) { p.Capabilities = &Capabilities{ManagementTools: bptr(true)} })
	}},
	{"turn policy capability on", func(d *Document) {
		editProfile(d, "ro", func(p *Profile) { p.Capabilities = &Capabilities{Policy: PolicyCapabilityPropose} })
	}},
	{"turn allow_remote on", func(d *Document) { editProfile(d, "ro", func(p *Profile) { p.AllowRemote = bptr(true) }) }},
	{"add switchable_to entry", func(d *Document) {
		editProfile(d, "dev", func(p *Profile) { s := []string{"ro", "open"}; p.SwitchableTo = &s })
	}},
	{"unset switchable_to", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.SwitchableTo = nil }) }},
	{"set switchable_to on profile without", func(d *Document) {
		editProfile(d, "open", func(p *Profile) { s := []string{"ro"}; p.SwitchableTo = &s })
	}},
	{"change tool_response_limit", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.ToolResponseLimit = iptr(0) }) }},
	{"change title", func(d *Document) { editProfile(d, "dev", func(p *Profile) { p.Title = "Other" }) }},
	{"add allow rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule {
			return append(r, Rule{ID: "a2", Effect: EffectAllow, Tools: []string{"notion:*"}})
		})
	}},
	{"remove deny rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "deny-rm"); return append(r[:i], r[i+1:]...) })
	}},
	{"remove limit rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "lim"); return append(r[:i], r[i+1:]...) })
	}},
	{"edit deny selector", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "deny-rm"); r[i].Tools = []string{"fs:rmdir"}; return r })
	}},
	{"narrow allow selector (edit of an existing rule)", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "allow-gh"); r[i].Tools = []string{"github:get_*"}; return r })
	}},
	{"change deny to allow", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "deny-rm"); r[i].Effect = EffectAllow; return r })
	}},
	{"raise a limit", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "lim"); r[i].Limit = &Limit{PerMinute: 50}; return r })
	}},
	{"switch limit window", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "lim"); r[i].Limit = &Limit{PerHour: 1}; return r })
	}},
	{"add condition to a deny rule", func(d *Document) {
		editRules(d, "dev", func(r []Rule) []Rule { i := ruleByID(r, "deny-rm"); r[i].When = "false"; return r })
	}},
	{"first rule on a legacy profile", func(d *Document) {
		editRules(d, "legacy", func(r []Rule) []Rule {
			return append(r, Rule{ID: "d", Effect: EffectDeny, Tools: []string{"github:x"}})
		})
	}},
	{"add binding", func(d *Document) {
		d.Bindings = append(d.Bindings, Binding{Subject: Subject{Token: "t2"}, Profile: "ro"})
	}},
	{"remove binding", func(d *Document) { d.Bindings = d.Bindings[1:] }},
	{"rebind to a narrower profile", func(d *Document) { d.Bindings[0].Profile = "ro" }},
	{"change binding mode", func(d *Document) { d.Bindings[1].Mode = ModeSwitchable }},
	{"change anonymous binding", func(d *Document) { d.Bindings[2].Profile = "open" }},
}

func TestClassify_NarrowingKinds(t *testing.T) {
	for _, tc := range narrowingCases {
		t.Run(tc.name, func(t *testing.T) {
			before := classifyDoc(t)
			after := classifyDoc(t)
			tc.edit(after)
			got := Classify(before, after, GuardValue{}, GuardValue{})
			if got.Label != LabelNarrowing {
				t.Fatalf("want narrowing, got %s", got)
			}
		})
	}
}

func TestClassify_WideningCases(t *testing.T) {
	if len(wideningCases) < 30 {
		t.Fatalf("SC-004 needs at least 30 widening cases, have %d", len(wideningCases))
	}
	for _, tc := range wideningCases {
		t.Run(tc.name, func(t *testing.T) {
			before := classifyDoc(t)
			if tc.name == "raise max_tier" {
				editProfile(before, "dev", func(p *Profile) { p.MaxTier = "write" })
			}
			after := classifyDoc(t)
			tc.edit(after)
			if tc.name == "raise max_tier" {
				editProfile(after, "dev", func(p *Profile) { p.MaxTier = "destructive" })
			}
			got := Classify(before, after, GuardValue{}, GuardValue{})
			if got.Label != LabelWidening || len(got.Widening) == 0 {
				t.Fatalf("want widening with a reason, got %+v", got)
			}
		})
	}
}

// FR-031(b): an otherwise narrowing change that moves the guard state is
// widening, in both directions.
func TestClassify_GuardStateBothDirections(t *testing.T) {
	before := classifyDoc(t)
	after := classifyDoc(t)
	// A rule added to the anonymous profile is narrowing on its own...
	editRules(after, "ro", func(r []Rule) []Rule {
		return append(r, Rule{ID: "d", Effect: EffectDeny, Tools: []string{"github:x"}})
	})
	// ro was legacy-free already (max_tier set), so the rule alone narrows.
	if got := Classify(before, after, GuardValue{}, GuardValue{}); got.Label != LabelNarrowing {
		t.Fatalf("control: want narrowing, got %s", got)
	}
	// ...but when it lifts the deny-all hold on anonymous callers it widens.
	held := GuardValue{Bypassable: []string{"mcp-client-claude-code"}, AnonymousHeld: true}
	if got := Classify(before, after, held, GuardValue{}); got.Label != LabelWidening || !got.GuardChanged {
		t.Fatalf("lifting the anonymous hold: want widening, got %+v", got)
	}
	// An edit that makes a binding bypassable widens too.
	if got := Classify(before, after, GuardValue{}, held); got.Label != LabelWidening || !got.GuardChanged {
		t.Fatalf("binding made bypassable: want widening, got %+v", got)
	}
	// Order of names does not matter.
	a := GuardValue{Bypassable: []string{"x", "y"}, AnonymousHeld: true}
	b := GuardValue{Bypassable: []string{"y", "x"}, AnonymousHeld: true}
	if !a.Equal(b) {
		t.Fatal("guard values with the same names in another order must be equal")
	}
}

func TestProfileVisibleTo_DropsWhatTheCallerCannotSee(t *testing.T) {
	doc := classifyDoc(t)
	p := doc.Profiles["dev"]
	rules := append(p.RuleList(), Rule{ID: "deny-notion", Effect: EffectDeny, Tools: []string{"notion:delete"}},
		Rule{ID: "any", Effect: EffectDeny, Tools: []string{"*:*"}},
		Rule{ID: "any-drop", Effect: EffectDeny, Tools: []string{"*:drop"}},
		Rule{ID: "fin-glob", Effect: EffectDeny, Tools: []string{"fin*:approve"}})
	p.Rules = &rules
	p.Classify = map[string]string{"fs:probe": "read", "notion:x": "write"}
	got := ProfileVisibleTo(p, func(s string) bool { return s == "github" || s == "fs" })
	if len(got.Servers) != 2 {
		t.Fatalf("servers: %v", got.Servers)
	}
	ids := map[string]bool{}
	for _, r := range got.RuleList() {
		ids[r.ID] = true
	}
	if ids["deny-notion"] || ids["fin-glob"] || ids["any-drop"] || !ids["any"] || !ids["allow-gh"] {
		t.Fatalf("rules: %v", ids)
	}
	if _, ok := got.Classify["notion:x"]; ok {
		t.Fatalf("classify: %v", got.Classify)
	}
	if len(p.Servers) != 3 || len(p.RuleList()) != len(rules) {
		t.Fatal("the input profile was changed")
	}
}
