package policy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Change operations.
const (
	OpAdd    = "add"
	OpChange = "change"
	OpRemove = "remove"
)

// Change kinds.
const (
	ChangeVersion      = "version"
	ChangeRequires     = "requires"
	ChangeProfile      = "profile"
	ChangeProfileField = "profile_field"
	ChangeRule         = "rule"
	ChangeBinding      = "binding"
)

// Change is one typed difference between two documents. Path is the JSON
// pointer of the item in the newer document (in the older one for a
// removal).
type Change struct {
	Op      string `json:"op" yaml:"op"`
	Kind    string `json:"kind" yaml:"kind"`
	Profile string `json:"profile,omitempty" yaml:"profile,omitempty"`
	Field   string `json:"field,omitempty" yaml:"field,omitempty"`
	RuleID  string `json:"rule_id,omitempty" yaml:"rule_id,omitempty"`
	Subject string `json:"subject,omitempty" yaml:"subject,omitempty"`
	Path    string `json:"path" yaml:"path"`
}

// profileFields are the compared profile fields other than rules, in
// declaration order, by yaml key.
var profileFields = func() []string {
	var out []string
	rt := reflect.TypeOf(Profile{})
	for i := 0; i < rt.NumField(); i++ {
		k := strings.Split(rt.Field(i).Tag.Get("yaml"), ",")[0]
		out = append(out, k)
	}
	return out
}()

// fieldValue returns the JSON of one canonical profile field, or "" when
// the field is absent.
func fieldValue(p Profile, key string) string {
	rv := reflect.ValueOf(p)
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		if strings.Split(rt.Field(i).Tag.Get("yaml"), ",")[0] != key {
			continue
		}
		f := rv.Field(i)
		switch f.Kind() {
		case reflect.Pointer, reflect.Map:
			if f.IsNil() {
				return ""
			}
		case reflect.String:
			if f.String() == "" {
				return ""
			}
		}
		b, _ := json.Marshal(f.Interface())
		return string(b)
	}
	return ""
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func op(before, after string) string {
	switch {
	case before == "":
		return OpAdd
	case after == "":
		return OpRemove
	}
	return OpChange
}

// Diff returns the typed changes from a to b, compared in canonical form, so
// a reordering is no change. Changes are ordered by kind, then profile, then
// item.
func Diff(a, b *Document) []Change {
	ca, errA := Canonicalize(a)
	cb, errB := Canonicalize(b)
	if errA != nil || errB != nil {
		return []Change{{Op: OpChange, Kind: ChangeVersion, Path: "/version"}}
	}
	var out []Change
	if ca.Version != cb.Version {
		out = append(out, Change{Op: op(ca.Version, cb.Version), Kind: ChangeVersion, Path: "/version"})
	}
	if jsonOf(ca.Requires) != jsonOf(cb.Requires) {
		out = append(out, Change{Op: OpChange, Kind: ChangeRequires, Path: "/requires"})
	}

	names := map[string]bool{}
	for n := range ca.Profiles {
		names[n] = true
	}
	for n := range cb.Profiles {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		pa, inA := ca.Profiles[name]
		pb, inB := cb.Profiles[name]
		base := ptr("/profiles", name)
		switch {
		case !inA:
			out = append(out, Change{Op: OpAdd, Kind: ChangeProfile, Profile: name, Path: base})
			out = append(out, diffRules(name, base, nil, pb.RuleList(), a, b)...)
			continue
		case !inB:
			out = append(out, Change{Op: OpRemove, Kind: ChangeProfile, Profile: name, Path: base})
			out = append(out, diffRules(name, base, pa.RuleList(), nil, a, b)...)
			continue
		}
		for _, f := range profileFields {
			if f == "rules" {
				// Absent vs [] is a field change; rule changes are listed per rule.
				if (pa.Rules == nil) != (pb.Rules == nil) {
					before, after := "", ""
					if pa.Rules != nil {
						before = "[]"
					}
					if pb.Rules != nil {
						after = "[]"
					}
					out = append(out, Change{Op: op(before, after), Kind: ChangeProfileField, Profile: name, Field: f, Path: base + "/rules"})
				}
				continue
			}
			va, vb := fieldValue(pa, f), fieldValue(pb, f)
			if va != vb {
				out = append(out, Change{Op: op(va, vb), Kind: ChangeProfileField, Profile: name, Field: f, Path: base + "/" + f})
			}
		}
		out = append(out, diffRules(name, base, pa.RuleList(), pb.RuleList(), a, b)...)
	}
	out = append(out, diffBindings(ca.Bindings, cb.Bindings, a, b)...)
	return out
}

// ruleIndex returns the position of rule id in profile name of doc as the
// caller wrote it (paths point into the caller's document, not the sorted
// canonical copy), or -1.
func ruleIndex(doc *Document, name, id string) int {
	if doc == nil {
		return -1
	}
	for i, r := range doc.Profiles[name].RuleList() {
		if r.ID == id {
			return i
		}
	}
	return -1
}

func bindingIndex(doc *Document, key SubjectKey) int {
	if doc == nil {
		return -1
	}
	for i, x := range doc.Bindings {
		if x.Subject.Key() == key {
			return i
		}
	}
	return -1
}

// diffRules compares the canonical rule lists a and b; origA and origB are
// the documents as given, for paths.
func diffRules(name, base string, a, b []Rule, origA, origB *Document) []Change {
	type pos struct {
		i int
		r Rule
	}
	ia, ib := map[string]pos{}, map[string]pos{}
	ids := map[string]bool{}
	for i, r := range a {
		ia[r.ID] = pos{i, r}
		ids[r.ID] = true
	}
	for i, r := range b {
		ib[r.ID] = pos{i, r}
		ids[r.ID] = true
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	var out []Change
	for _, id := range sorted {
		ra, inA := ia[id]
		rb, inB := ib[id]
		switch {
		case !inA:
			out = append(out, Change{Op: OpAdd, Kind: ChangeRule, Profile: name, RuleID: id, Path: ptr(base, "rules", ruleIndex(origB, name, id))})
		case !inB:
			out = append(out, Change{Op: OpRemove, Kind: ChangeRule, Profile: name, RuleID: id, Path: ptr(base, "rules", ruleIndex(origA, name, id))})
		case jsonOf(ra.r) != jsonOf(rb.r):
			out = append(out, Change{Op: OpChange, Kind: ChangeRule, Profile: name, RuleID: id, Path: ptr(base, "rules", ruleIndex(origB, name, id))})
		}
	}
	return out
}

func diffBindings(a, b []Binding, origA, origB *Document) []Change {
	type pos struct {
		i int
		b Binding
	}
	ia, ib := map[SubjectKey]pos{}, map[SubjectKey]pos{}
	keys := map[SubjectKey]bool{}
	for i, x := range a {
		ia[x.Subject.Key()] = pos{i, x}
		keys[x.Subject.Key()] = true
	}
	for i, x := range b {
		ib[x.Subject.Key()] = pos{i, x}
		keys[x.Subject.Key()] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, string(k))
	}
	sort.Strings(sorted)
	var out []Change
	for _, k := range sorted {
		ba, inA := ia[SubjectKey(k)]
		bb, inB := ib[SubjectKey(k)]
		switch {
		case !inA:
			out = append(out, Change{Op: OpAdd, Kind: ChangeBinding, Subject: k, Path: ptr("/bindings", bindingIndex(origB, SubjectKey(k)))})
		case !inB:
			out = append(out, Change{Op: OpRemove, Kind: ChangeBinding, Subject: k, Path: ptr("/bindings", bindingIndex(origA, SubjectKey(k)))})
		case jsonOf(ba.b) != jsonOf(bb.b):
			out = append(out, Change{Op: OpChange, Kind: ChangeBinding, Subject: k, Path: ptr("/bindings", bindingIndex(origB, SubjectKey(k)))})
		}
	}
	return out
}

// Summary is the short form of a diff kept with a revision and put on a
// policy_change activity row (FR-024): profiles and rule ids added, changed
// and removed, and bindings changed. Rule entries are "profile/id"; binding
// entries are subject keys.
type Summary struct {
	VersionChanged  bool     `json:"version_changed,omitempty" yaml:"version_changed,omitempty"`
	RequiresChanged bool     `json:"requires_changed,omitempty" yaml:"requires_changed,omitempty"`
	ProfilesAdded   []string `json:"profiles_added,omitempty" yaml:"profiles_added,omitempty"`
	ProfilesChanged []string `json:"profiles_changed,omitempty" yaml:"profiles_changed,omitempty"`
	ProfilesRemoved []string `json:"profiles_removed,omitempty" yaml:"profiles_removed,omitempty"`
	RulesAdded      []string `json:"rules_added,omitempty" yaml:"rules_added,omitempty"`
	RulesChanged    []string `json:"rules_changed,omitempty" yaml:"rules_changed,omitempty"`
	RulesRemoved    []string `json:"rules_removed,omitempty" yaml:"rules_removed,omitempty"`
	BindingsAdded   []string `json:"bindings_added,omitempty" yaml:"bindings_added,omitempty"`
	BindingsChanged []string `json:"bindings_changed,omitempty" yaml:"bindings_changed,omitempty"`
	BindingsRemoved []string `json:"bindings_removed,omitempty" yaml:"bindings_removed,omitempty"`
}

// Summarize condenses a list of changes. A profile counts as changed when a
// field or one of its rules changed and it was neither added nor removed.
func Summarize(changes []Change) Summary {
	var s Summary
	changed := map[string]bool{}
	whole := map[string]bool{}
	for _, c := range changes {
		switch c.Kind {
		case ChangeVersion:
			s.VersionChanged = true
		case ChangeRequires:
			s.RequiresChanged = true
		case ChangeProfile:
			whole[c.Profile] = true
			if c.Op == OpAdd {
				s.ProfilesAdded = append(s.ProfilesAdded, c.Profile)
			} else {
				s.ProfilesRemoved = append(s.ProfilesRemoved, c.Profile)
			}
		case ChangeProfileField:
			changed[c.Profile] = true
		case ChangeRule:
			changed[c.Profile] = true
			ref := c.Profile + "/" + c.RuleID
			switch c.Op {
			case OpAdd:
				s.RulesAdded = append(s.RulesAdded, ref)
			case OpRemove:
				s.RulesRemoved = append(s.RulesRemoved, ref)
			default:
				s.RulesChanged = append(s.RulesChanged, ref)
			}
		case ChangeBinding:
			switch c.Op {
			case OpAdd:
				s.BindingsAdded = append(s.BindingsAdded, c.Subject)
			case OpRemove:
				s.BindingsRemoved = append(s.BindingsRemoved, c.Subject)
			default:
				s.BindingsChanged = append(s.BindingsChanged, c.Subject)
			}
		}
	}
	for p := range changed {
		if !whole[p] {
			s.ProfilesChanged = append(s.ProfilesChanged, p)
		}
	}
	for _, l := range []*[]string{&s.ProfilesAdded, &s.ProfilesChanged, &s.ProfilesRemoved, &s.RulesAdded, &s.RulesChanged, &s.RulesRemoved, &s.BindingsAdded, &s.BindingsChanged, &s.BindingsRemoved} {
		sort.Strings(*l)
	}
	return s
}

// Empty reports whether the summary records no change.
func (s Summary) Empty() bool { return s.String() == "no changes" }

// String is the one-line form of the summary.
func (s Summary) String() string {
	var parts []string
	if s.VersionChanged {
		parts = append(parts, "version changed")
	}
	if s.RequiresChanged {
		parts = append(parts, "requires changed")
	}
	add := func(label string, items []string) {
		if len(items) > 0 {
			parts = append(parts, fmt.Sprintf("%s: %s", label, strings.Join(items, ", ")))
		}
	}
	add("profiles added", s.ProfilesAdded)
	add("profiles changed", s.ProfilesChanged)
	add("profiles removed", s.ProfilesRemoved)
	add("rules added", s.RulesAdded)
	add("rules changed", s.RulesChanged)
	add("rules removed", s.RulesRemoved)
	add("bindings added", s.BindingsAdded)
	add("bindings changed", s.BindingsChanged)
	add("bindings removed", s.BindingsRemoved)
	if len(parts) == 0 {
		return "no changes"
	}
	return strings.Join(parts, "; ")
}
