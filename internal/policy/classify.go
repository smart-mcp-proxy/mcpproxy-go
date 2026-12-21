package policy

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// LabelInitial labels the first revision; LabelNarrowing and LabelWidening
// (suggest.go) label every later change (FR-031).
const LabelInitial = "initial"

// GuardValue is the binding-guard state of a policy as a comparable value
// (research R14): the names of the bindings that are bypassable without
// authentication, and whether anonymous callers are held to deny-all. The
// runtime computes it with the Spec 108 guard over the live tool snapshot;
// the classifier only compares two of them.
type GuardValue struct {
	Bypassable    []string `json:"bypassable,omitempty"`
	AnonymousHeld bool     `json:"anonymous_held,omitempty"`
}

// Equal reports whether two guard values are the same (order-insensitive).
func (g GuardValue) Equal(o GuardValue) bool {
	if g.AnonymousHeld != o.AnonymousHeld {
		return false
	}
	a, b := sortedUnique(g.Bypassable), sortedUnique(o.Bypassable)
	return reflect.DeepEqual(a, b)
}

// Classification is the result of Classify: the label and, for a widening
// change, the parts that made it widening (for the diff view and the
// proposal).
type Classification struct {
	Label        string   `json:"label"`
	Widening     []string `json:"widening,omitempty"`
	GuardChanged bool     `json:"guard_changed,omitempty"`
}

// Classify labels the change from before to after (FR-031). It is narrowing
// only when every part is in the narrowing set of FR-031(a) and the guard
// value is equal before and after (FR-031(b)); every other change, and any
// part the classifier does not recognise, is widening. A change with no
// parts at all is narrowing (it admits nothing new).
func Classify(before, after *Document, guardBefore, guardAfter GuardValue) Classification {
	var reasons []string
	add := func(format string, args ...any) { reasons = append(reasons, fmt.Sprintf(format, args...)) }
	b, errB := Canonicalize(orEmptyDoc(before))
	a, errA := Canonicalize(orEmptyDoc(after))
	if errB != nil || errA != nil {
		return Classification{Label: LabelWidening, Widening: []string{"document cannot be compared"}}
	}
	if b.Version != a.Version {
		add("version changed")
	}
	if !reflect.DeepEqual(b.Requires, a.Requires) {
		add("requires changed")
	}
	names := map[string]bool{}
	for n := range b.Profiles {
		names[n] = true
	}
	for n := range a.Profiles {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		pb, inB := b.Profiles[name]
		pa, inA := a.Profiles[name]
		switch {
		case !inB:
			add("profile %s added", name)
		case !inA:
			add("profile %s removed", name)
		default:
			reasons = append(reasons, classifyProfile(name, pb, pa)...)
		}
	}
	if !reflect.DeepEqual(bindingMap(b), bindingMap(a)) {
		add("bindings changed")
	}
	guardChanged := !guardBefore.Equal(guardAfter)
	if guardChanged {
		add("binding guard state changed")
	}
	if len(reasons) > 0 {
		return Classification{Label: LabelWidening, Widening: reasons, GuardChanged: guardChanged}
	}
	return Classification{Label: LabelNarrowing}
}

func orEmptyDoc(d *Document) *Document {
	if d == nil {
		return &Document{Version: Version, Profiles: map[string]Profile{}}
	}
	return d
}

func bindingMap(d *Document) map[SubjectKey]Binding {
	out := map[SubjectKey]Binding{}
	for _, bd := range d.Bindings {
		out[bd.Subject.Key()] = bd
	}
	return out
}

// tierOrder ranks a max_tier value; "" is no cap.
func tierOrder(t string) int {
	switch t {
	case "read":
		return 1
	case "write":
		return 2
	case "destructive":
		return 3
	}
	return 4
}

// subset reports whether every entry of a is in b.
func subset(a, b []string) bool {
	in := map[string]bool{}
	for _, s := range b {
		in[s] = true
	}
	for _, s := range a {
		if !in[s] {
			return false
		}
	}
	return true
}

func boolOff(p *bool) bool { return p != nil && !*p }
func boolOn(p *bool) bool  { return p != nil && *p }

// narrowerBool: a capability switch whose unset value inherits a default.
// The change narrows only when the new value is an explicit off, or nothing
// changed.
func narrowerBool(before, after *bool) bool {
	if reflect.DeepEqual(before, after) {
		return true
	}
	return boolOff(after)
}

func classifyProfile(name string, b, a Profile) []string {
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("profile %s: ", name)+fmt.Sprintf(format, args...))
	}
	// A profile that moves between the legacy and the Spec 108 semantics
	// changes its defaults (switchable_to, management tools, code execution):
	// never narrowing.
	if ProjectProfile(name, b).IsLegacy() != ProjectProfile(name, a).IsLegacy() {
		add("legacy semantics changed")
	}
	if b.Title != a.Title {
		add("title changed")
	}
	if b.Description != a.Description {
		add("description changed")
	}
	switch {
	case b.CoversAllServers():
		// Every scope is inside all servers: never wider.
	case a.CoversAllServers():
		add("servers widened to all servers")
	case !subset(a.Servers, b.Servers):
		add("server added")
	}
	if b.MaxTier != a.MaxTier {
		switch {
		case b.Unannotated == "" || a.Unannotated == "":
			add("max_tier changed while unannotated is unset")
		case tierOrder(a.MaxTier) > tierOrder(b.MaxTier):
			add("max_tier raised")
		}
	}
	if b.Unannotated != a.Unannotated {
		add("unannotated changed")
	}
	if !reflect.DeepEqual(b.Classify, a.Classify) {
		add("classify changed")
	}
	var cb, ca Capabilities
	if b.Capabilities != nil {
		cb = *b.Capabilities
	}
	if a.Capabilities != nil {
		ca = *a.Capabilities
	}
	if !narrowerBool(cb.CodeExecution, ca.CodeExecution) {
		add("code_execution turned on or unset")
	}
	if !narrowerBool(cb.ManagementTools, ca.ManagementTools) {
		add("management_tools turned on or unset")
	}
	if cb.Policy != ca.Policy && ca.Policy != "" {
		add("capabilities.policy turned on")
	}
	switch {
	case reflect.DeepEqual(b.SwitchableTo, a.SwitchableTo):
	case b.SwitchableTo == nil || a.SwitchableTo == nil:
		add("switchable_to set or unset")
	case !subset(*a.SwitchableTo, *b.SwitchableTo):
		add("switchable_to entry added")
	}
	if !reflect.DeepEqual(b.ToolResponseLimit, a.ToolResponseLimit) {
		add("tool_response_limit changed")
	}
	// allow_remote: unset and false are both off.
	if boolOn(a.AllowRemote) && !boolOn(b.AllowRemote) {
		add("allow_remote turned on")
	}
	out = append(out, classifyRules(name, b.RuleList(), a.RuleList())...)
	return out
}

func ruleMap(rules []Rule) map[string]Rule {
	out := make(map[string]Rule, len(rules))
	for _, r := range rules {
		out[r.ID] = r
	}
	return out
}

func classifyRules(name string, before, after []Rule) []string {
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("profile %s: ", name)+fmt.Sprintf(format, args...))
	}
	mb, ma := ruleMap(before), ruleMap(after)
	ids := map[string]bool{}
	for id := range mb {
		ids[id] = true
	}
	for id := range ma {
		ids[id] = true
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	for _, id := range sorted {
		rb, inB := mb[id]
		ra, inA := ma[id]
		switch {
		// Conditional rules (args or when) share one per-call evaluation
		// budget per tool (decide.go): removing or editing one can make
		// another conditional allow evaluable where it ran out of budget
		// before. So any change to a conditional rule is widening, except
		// adding a new deny or require.
		case !inB:
			switch {
			case ra.Effect == EffectDeny || ra.Effect == EffectRequire:
			case ra.Conditional():
				add("conditional rule %s added with effect %s", id, ra.Effect)
			case ra.Effect == EffectAsk || ra.Effect == EffectLimit:
			default:
				add("rule %s added with effect %s", id, ra.Effect)
			}
		case !inA:
			switch {
			case rb.Conditional():
				add("conditional rule %s removed with effect %s", id, rb.Effect)
			case rb.Effect != EffectAllow:
				add("rule %s removed with effect %s", id, rb.Effect)
			}
		default:
			if rb.Conditional() || ra.Conditional() {
				if !reflect.DeepEqual(rb, ra) {
					add("conditional rule %s edited", id)
				}
			} else if !ruleNarrowed(rb, ra) {
				add("rule %s edited", id)
			}
		}
	}
	return out
}

// ruleNarrowed reports whether an edit of one rule is narrowing: only a
// limit rule whose budget was lowered in the same window, everything else
// unchanged ("lowering a limit"). Any edit of a selector or condition is
// widening (FR-031).
func ruleNarrowed(b, a Rule) bool {
	if reflect.DeepEqual(b, a) {
		return true
	}
	if b.Effect != EffectLimit || a.Effect != EffectLimit || b.Limit == nil || a.Limit == nil {
		return false
	}
	bl, al := *b.Limit, *a.Limit
	b.Limit, a.Limit = nil, nil
	b.Description, a.Description = "", ""
	if !reflect.DeepEqual(b, a) {
		return false
	}
	switch {
	case bl.PerMinute > 0 && al.PerMinute > 0 && al.PerHour == 0 && bl.PerHour == 0:
		return al.PerMinute <= bl.PerMinute
	case bl.PerHour > 0 && al.PerHour > 0 && al.PerMinute == 0 && bl.PerMinute == 0:
		return al.PerHour <= bl.PerHour
	}
	return false
}

// String is the one-line form of a classification.
func (c Classification) String() string {
	if c.Label != LabelWidening || len(c.Widening) == 0 {
		return c.Label
	}
	return c.Label + ": " + strings.Join(c.Widening, "; ")
}
