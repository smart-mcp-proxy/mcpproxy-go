package policy

import (
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Suggestions from a refusal (FR-037a, research R16): the library half. The
// caller (slice 4b) supplies the refused call as the activity row stored it
// and a verify callback that runs the whole access evaluation
// (EvaluateCall: every gate, argument-schema validation, DecideCall) on a
// candidate document. This file never decides on its own whether a
// candidate is offered: only a candidate the callback says passes is.

// Candidate labels. Every candidate lets a call through that the current
// revision refuses, so none is narrowing (spec Definitions: a narrowing
// change never admits a call the previous revision refused).
const (
	LabelWidening  = "widening"
	LabelNarrowing = "narrowing"
)

// OpReplace is the candidate operation that replaces a rule (data-model
// §4 RuleOp); OpAdd and OpRemove are the ones of diff.go.
const OpReplace = "replace"

// maxCandidates bounds the list; maxChain bounds how many rules one
// candidate may change (several rules refusing one call).
const (
	maxCandidates = 6
	maxChain      = 4
)

// ErrNotRuleRefusal: the decision was not a refusal by a rule. Doors answer
// it with the uniform not-found response.
var ErrNotRuleRefusal = errors.New("the decision was not a refusal by a policy rule")

// CandidateOp is one per-rule operation of a candidate. It has the fields
// of data-model §4 RuleOp; slice 4b maps it onto the RuleOp of the write
// funnel (slice 3) when that lands.
type CandidateOp struct {
	Op      string `json:"op"`
	Profile string `json:"profile"`
	ID      string `json:"id"`
	Rule    *Rule  `json:"rule,omitempty"`
}

// Candidate is one ready per-rule patch (data-model §7).
type Candidate struct {
	Ops         []CandidateOp `json:"ops"`
	Label       string        `json:"label"`
	Description string        `json:"description"`
}

// Suggestion is the answer for one refusal (data-model §7). Candidates may
// be empty; Note then says why, and otherwise says which candidates were
// left out.
type Suggestion struct {
	DecisionID string      `json:"decision_id"`
	Base       uint64      `json:"base"`
	Candidates []Candidate `json:"candidates"`
	Note       string      `json:"note,omitempty"`
}

// SuggestInput is the refused call as its activity row stored it.
type SuggestInput struct {
	// Doc is the policy at revision Base; it is not modified.
	Doc        *Document
	Base       uint64
	DecisionID string
	// Call carries the arguments as stored on the row (whole, after
	// args_json unwrapping and masking).
	Call CallInput
	// Refusal and Reason are the row's rule reference and reason.
	Refusal *RuleRef
	Reason  string
	// ArgsComplete is false when the row's arguments were masked or cut.
	ArgsComplete bool
	// MaskedPaths are argument paths whose values sensitive-data detection
	// flagged or masked; such a value is never put in a patch.
	MaskedPaths []string
}

// Verdict is the result of the whole access evaluation of the call on a
// candidate document.
type Verdict struct {
	// Passes: every gate and the policy would dispatch the call.
	Passes bool
	// Refusal, Reason: a policy rule still refuses (the next rule to fix).
	Refusal *RuleRef
	Reason  string
	// Gate: another gate, or the policy without a rule (tier cap), still
	// refuses; no change of rules fixes it.
	Gate string
	// Ask: the call would pass but an ask rule would still apply to it.
	Ask *RuleRef
}

// VerifyFunc evaluates the refused call against a candidate document.
type VerifyFunc func(candidate *Document) Verdict

type step struct {
	doc  *Document
	desc []string
	ids  map[string]bool // rule ids touched, key profile + "\x00" + id
}

type suggester struct {
	in     SuggestInput
	verify VerifyFunc
	out    []Candidate
	seen   map[string]bool
	notes  []string
	noted  map[string]bool
}

func (s *suggester) note(n string) {
	if !s.noted[n] {
		s.noted[n] = true
		s.notes = append(s.notes, n)
	}
}

// Suggest returns the candidate changes that would let a refused call pass
// (FR-037a). It changes nothing.
func Suggest(in SuggestInput, verify VerifyFunc) (Suggestion, error) {
	out := Suggestion{DecisionID: in.DecisionID, Base: in.Base, Candidates: []Candidate{}}
	if in.Refusal == nil || in.Refusal.ID == "" {
		return out, ErrNotRuleRefusal
	}
	if !in.ArgsComplete {
		out.Note = "arguments were not stored in full; test a change with `policy explain`"
		return out, nil
	}
	if in.Doc == nil || verify == nil {
		return out, errors.New("suggest: no document or verifier")
	}
	s := &suggester{in: in, verify: verify, seen: map[string]bool{}, noted: map[string]bool{}}
	// The stored refusal may be older than the policy: decide the call
	// against the base revision first and start from what refuses it now.
	start := step{doc: in.Doc, ids: map[string]bool{}}
	switch now := verify(in.Doc); {
	case now.Passes && now.Ask == nil:
		out.Note = "the call passes under the current policy; nothing to change"
		return out, nil
	case now.Refusal != nil:
		if now.Refusal.Profile != in.Refusal.Profile || now.Refusal.ID != in.Refusal.ID {
			if findRule(in.Doc, in.Refusal.Profile, in.Refusal.ID) == nil {
				s.note(fmt.Sprintf("rule %q is no longer in the policy", in.Refusal.ID))
			}
			s.note(fmt.Sprintf("the call is now refused by rule %q", now.Refusal.ID))
		}
		s.expand(start, now.Refusal, now.Reason, 0)
	default:
		s.follow(start, now, 0, false)
	}
	if len(s.out) > 0 {
		out.Candidates = s.out
	}
	if len(s.out) == 0 && len(s.notes) == 0 {
		s.note("no change of the deciding rule lets this call pass")
	}
	out.Note = strings.Join(s.notes, "; ")
	return out, nil
}

// expand tries every fix of the refusing rule on the current step and
// follows the verdict: a pass becomes a candidate, a refusal by another
// rule is fixed in turn (up to maxChain rules), a gate ends the branch.
func (s *suggester) expand(cur step, refusal *RuleRef, reason string, depth int) {
	if depth >= maxChain || len(s.out) >= maxCandidates {
		return
	}
	for _, fix := range s.fixes(cur.doc, refusal, reason) {
		if len(s.out) >= maxCandidates {
			return
		}
		next := step{doc: fix.doc, desc: append(append([]string(nil), cur.desc...), fix.desc), ids: copyIDs(cur.ids)}
		next.ids[fix.key] = true
		s.follow(next, s.verify(next.doc), depth, false)
	}
}

func (s *suggester) follow(next step, v Verdict, depth int, askRemoved bool) {
	switch {
	case v.Passes && v.Ask == nil:
		s.add(next)
	case v.Ask != nil:
		s.note(fmt.Sprintf("rule %q asks for approval on this call; retry from a client that supports approval, or change that rule", v.Ask.ID))
		if askRemoved || findRule(next.doc, v.Ask.Profile, v.Ask.ID) == nil {
			return
		}
		doc, err := clone(next.doc)
		if err != nil || !removeRule(doc, v.Ask.Profile, v.Ask.ID) {
			return
		}
		withAsk := step{doc: doc, desc: append(append([]string(nil), next.desc...), fmt.Sprintf("remove ask rule `%s`", v.Ask.ID)), ids: copyIDs(next.ids)}
		withAsk.ids[v.Ask.Profile+"\x00"+v.Ask.ID] = true
		s.follow(withAsk, s.verify(doc), depth, true)
	case v.Refusal != nil:
		s.expand(next, v.Refusal, v.Reason, depth+1)
	case v.Gate != "":
		s.note(fmt.Sprintf("the call is still refused by %s", v.Gate))
	}
}

func copyIDs(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// add turns a verified step into a candidate: one op per touched rule,
// from the rule's state in the original document to its state now.
func (s *suggester) add(st step) {
	keys := make([]string, 0, len(st.ids))
	for k := range st.ids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ops []CandidateOp
	for _, k := range keys {
		prof, id, _ := strings.Cut(k, "\x00")
		before := findRule(s.in.Doc, prof, id)
		after := findRule(st.doc, prof, id)
		switch {
		case before == nil && after != nil:
			r := *after
			ops = append(ops, CandidateOp{Op: OpAdd, Profile: prof, ID: id, Rule: &r})
		case before != nil && after == nil:
			ops = append(ops, CandidateOp{Op: OpRemove, Profile: prof, ID: id})
		case before != nil && after != nil:
			r := *after
			ops = append(ops, CandidateOp{Op: OpReplace, Profile: prof, ID: id, Rule: &r})
		}
	}
	if len(ops) == 0 {
		return
	}
	key := jsonOf(ops)
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.out = append(s.out, Candidate{Ops: ops, Label: LabelWidening, Description: capitalize(strings.Join(st.desc, "; "))})
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

type fix struct {
	doc  *Document
	desc string
	key  string
}

// fixes lists the changes of the refusing rule that could let the call
// pass: extend the failing list matcher (one_of, subset_of, path_prefix),
// raise or lower the failing bound (max, max_length, min, min_length),
// raise a spent limit (rate_limited), add
// a conditional allow pinning the call's arguments (for an allow rule), or
// remove the rule (deny, require, ask, limit). Each is verified by the
// caller before it is offered.
func (s *suggester) fixes(doc *Document, refusal *RuleRef, reason string) []fix {
	r := findRule(doc, refusal.Profile, refusal.ID)
	if r == nil {
		return nil
	}
	key := refusal.Profile + "\x00" + refusal.ID
	var out []fix
	if refusal.ArgPath != "" && (reason == ReasonRequirementFailed || reason == ReasonAllowConditionsFailed) && (r.Effect == EffectRequire || r.Effect == EffectAllow) {
		if f, ok := s.extend(doc, refusal, *r); ok {
			f.key = key
			out = append(out, f)
		}
	}
	if reason == ReasonRateLimited && r.Effect == EffectLimit {
		if f, ok := raiseLimit(doc, refusal, *r); ok {
			f.key = key
			out = append(out, f)
		}
	}
	switch r.Effect {
	case EffectAllow:
		if f, ok := s.conditionalAllow(doc, refusal.Profile); ok {
			out = append(out, f)
		}
	default:
		if d, err := clone(doc); err == nil && removeRule(d, refusal.Profile, refusal.ID) {
			out = append(out, fix{doc: d, desc: fmt.Sprintf("remove %s rule `%s`", r.Effect, r.ID), key: key})
		}
	}
	return out
}

// raiseLimit doubles a spent limit rule's N within the same unit, capped at
// MaxLimitPerWindow. The unit is kept: a same-unit change keeps the calls
// already counted (FR-055), so the verifier, which previews the live
// budget, checks the candidate against them; a unit change would start the
// budget spent and could never be a fix. Whether the doubled limit is
// enough depends on the calls counted when the verifier runs, not when the
// call was refused: only a candidate the verifier passes is offered.
func raiseLimit(doc *Document, refusal *RuleRef, r Rule) (fix, bool) {
	if r.Limit == nil {
		return fix{}, false
	}
	_, n, ok := r.Limit.Window()
	if !ok || n >= MaxLimitPerWindow {
		return fix{}, false
	}
	raised := n * 2
	if raised > MaxLimitPerWindow {
		raised = MaxLimitPerWindow
	}
	nl := *r.Limit
	unit := "minute"
	if nl.PerMinute > 0 {
		nl.PerMinute = raised
	} else {
		nl.PerHour = raised
		unit = "hour"
	}
	d, err := clone(doc)
	if err != nil {
		return fix{}, false
	}
	nr := findRule(d, refusal.Profile, refusal.ID)
	if nr == nil {
		return fix{}, false
	}
	nr.Limit = &nl
	return fix{doc: d, desc: fmt.Sprintf("raise the limit of rule `%s` from %d to %d per %s", r.ID, n, raised, unit)}, true
}

func (s *suggester) masked(argPath string) bool {
	for _, m := range s.in.MaskedPaths {
		if m == argPath || strings.HasPrefix(argPath, m+".") || strings.HasPrefix(m, argPath+".") {
			return true
		}
	}
	return false
}

const maskedNote = "a candidate that needs a value the activity log masked was left out"

// lookup resolves an argument path in the stored arguments.
func lookup(args map[string]any, argPath string) (any, bool) {
	var cur any = args
	for _, seg := range strings.Split(argPath, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// scalarOperand converts an argument value into a matcher operand without
// changing it: a number must be exactly representable as float64.
func scalarOperand(v any) (Scalar, bool) {
	switch x := v.(type) {
	case nil, string, bool:
		return Scalar{Value: x}, true
	}
	r, ok := exactNumber(v)
	if !ok {
		return Scalar{}, false
	}
	// The value must be the double its decimal spelling names (0.2 is), so
	// the operand written into a patch compares equal to the call's value.
	f, _ := r.Float64()
	if math.IsInf(f, 0) || !operandNumberExact(f) || ratOfFloat(f).Cmp(r) != 0 {
		return Scalar{}, false
	}
	return Scalar{Value: f}, true
}

// extend widens the failing matcher just enough for the refused value.
func (s *suggester) extend(doc *Document, refusal *RuleRef, r Rule) (fix, bool) {
	m, ok := r.Args[refusal.ArgPath]
	if !ok {
		return fix{}, false
	}
	if s.masked(refusal.ArgPath) {
		s.note(maskedNote)
		return fix{}, false
	}
	v, present := lookup(s.in.Call.Args, refusal.ArgPath)
	if !present {
		return fix{}, false
	}
	nm := m
	var what string
	switch refusal.MatcherKind {
	case "one_of":
		op, ok := scalarOperand(v)
		if !ok || len(m.OneOf) >= MaxListValues {
			return fix{}, false
		}
		nm.OneOf = append(append([]Scalar(nil), m.OneOf...), op)
		what = "add the refused value to `one_of`"
	case "subset_of":
		arr, ok := v.([]any)
		if !ok {
			return fix{}, false
		}
		have := map[string]bool{}
		for _, o := range m.SubsetOf {
			have[scalarKey(o)] = true
		}
		nm.SubsetOf = append([]Scalar(nil), m.SubsetOf...)
		for _, el := range arr {
			op, ok := scalarOperand(el)
			if !ok {
				return fix{}, false
			}
			if !have[scalarKey(op)] {
				have[scalarKey(op)] = true
				nm.SubsetOf = append(nm.SubsetOf, op)
			}
		}
		if len(nm.SubsetOf) > MaxListValues {
			return fix{}, false
		}
		what = "add the refused values to `subset_of`"
	case "path_prefix":
		str, ok := v.(string)
		if !ok || !strings.HasPrefix(str, "/") || !cleanPathValue(str) || len(m.PathPrefix) >= MaxListValues {
			return fix{}, false
		}
		nm.PathPrefix = append(append([]string(nil), m.PathPrefix...), path.Clean(str))
		what = "add the refused path to `path_prefix`"
	case "max", "min":
		op, ok := scalarOperand(v)
		f, isNum := op.Value.(float64)
		if !ok || !isNum {
			return fix{}, false
		}
		if refusal.MatcherKind == "max" {
			nm.Max = &f
			what = "raise `max`"
		} else {
			nm.Min = &f
			what = "lower `min`"
		}
	case "max_length", "min_length":
		var n int
		switch x := v.(type) {
		case string:
			n = utf8.RuneCountInString(x)
		case []any:
			n = len(x)
		default:
			return fix{}, false
		}
		if refusal.MatcherKind == "max_length" {
			nm.MaxLength = &n
			what = "raise `max_length`"
		} else {
			nm.MinLength = &n
			what = "lower `min_length`"
		}
	default:
		return fix{}, false
	}
	d, err := clone(doc)
	if err != nil {
		return fix{}, false
	}
	nr := findRule(d, refusal.Profile, refusal.ID)
	if nr == nil {
		return fix{}, false
	}
	args := make(map[string]Matcher, len(nr.Args))
	for k, mm := range nr.Args {
		args[k] = mm
	}
	args[refusal.ArgPath] = nm
	nr.Args = args
	return fix{doc: d, desc: fmt.Sprintf("%s of argument `%s` in rule `%s`", what, refusal.ArgPath, refusal.ID)}, true
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// conditionalAllow adds an allow rule for exactly this tool whose
// conditions pin every argument of the call with `equals`.
func (s *suggester) conditionalAllow(doc *Document, profileName string) (fix, bool) {
	call := s.in.Call
	identity := call.Server + ":" + call.Tool
	if strings.ContainsRune(identity, '*') || !config.IsValidToolPattern(identity) {
		return fix{}, false
	}
	if len(call.Args) == 0 || len(call.Args) > MaxListValues {
		return fix{}, false // with no argument to pin it would be an unconditional grant
	}
	listed := false
	for _, f := range doc.Requires {
		if f == FeatureArgs {
			listed = true
		}
	}
	if !listed {
		s.note("a conditional allow needs feature `args` in `requires`; it was not offered")
		return fix{}, false
	}
	args := make(map[string]Matcher, len(call.Args))
	for k, v := range call.Args {
		if strings.Contains(k, ".") || k == "" {
			return fix{}, false
		}
		if s.masked(k) {
			s.note(maskedNote)
			return fix{}, false
		}
		op, ok := scalarOperand(v)
		if !ok {
			s.note("a conditional allow can pin only scalar arguments; it was not offered")
			return fix{}, false
		}
		o := op
		args[k] = Matcher{Equals: &o}
	}
	d, err := clone(doc)
	if err != nil {
		return fix{}, false
	}
	p, ok := d.Profiles[profileName]
	if !ok {
		return fix{}, false
	}
	id := uniqueRuleID(p, "allow-"+slugUnsafe.ReplaceAllString(strings.ToLower(call.Server+"-"+call.Tool), "-"))
	rules := append(p.RuleList(), Rule{ID: id, Effect: EffectAllow, Tools: []string{identity}, Args: args,
		Description: "added from a refused call"})
	p.Rules = &rules
	d.Profiles[profileName] = p
	return fix{doc: d, desc: fmt.Sprintf("add allow rule `%s` for %s with this call's arguments", id, identity), key: profileName + "\x00" + id}, true
}

func uniqueRuleID(p Profile, base string) string {
	base = strings.Trim(base, "-_")
	if len(base) > MaxRuleIDLength-4 {
		base = base[:MaxRuleIDLength-4]
	}
	if base == "" || !ruleIDPattern.MatchString(base) {
		base = "allow-fix"
	}
	taken := map[string]bool{}
	for _, r := range p.RuleList() {
		taken[r.ID] = true
	}
	if !taken[base] {
		return base
	}
	for i := 2; ; i++ {
		if id := fmt.Sprintf("%s-%d", base, i); !taken[id] {
			return id
		}
	}
}

func findRule(doc *Document, profileName, id string) *Rule {
	if doc == nil {
		return nil
	}
	p, ok := doc.Profiles[profileName]
	if !ok || p.Rules == nil {
		return nil
	}
	for i := range *p.Rules {
		if (*p.Rules)[i].ID == id {
			return &(*p.Rules)[i]
		}
	}
	return nil
}

func removeRule(doc *Document, profileName, id string) bool {
	p, ok := doc.Profiles[profileName]
	if !ok || p.Rules == nil {
		return false
	}
	rules := make([]Rule, 0, len(*p.Rules))
	removed := false
	for _, r := range *p.Rules {
		if r.ID == id {
			removed = true
			continue
		}
		rules = append(rules, r)
	}
	p.Rules = &rules
	doc.Profiles[profileName] = p
	return removed
}

// ApplyCandidate applies a candidate's operations to doc in place. Slice 4b
// submits candidates through the write funnel instead; this is for tests
// and for explaining a candidate.
func ApplyCandidate(doc *Document, c Candidate) error {
	if len(c.Ops) == 0 {
		return nil
	}
	next, err := clone(doc)
	if err != nil {
		return err
	}
	if err := applyCandidateOps(next, c); err != nil {
		return err
	}
	*doc = *next
	return nil
}

func applyCandidateOps(doc *Document, c Candidate) error {
	for _, op := range c.Ops {
		p, ok := doc.Profiles[op.Profile]
		if !ok {
			return fmt.Errorf("no profile %q", op.Profile)
		}
		switch op.Op {
		case OpRemove:
			if !removeRule(doc, op.Profile, op.ID) {
				return fmt.Errorf("no rule %q in profile %q", op.ID, op.Profile)
			}
		case OpReplace:
			r := findRule(doc, op.Profile, op.ID)
			if r == nil || op.Rule == nil {
				return fmt.Errorf("no rule %q in profile %q", op.ID, op.Profile)
			}
			*r = *op.Rule
		case OpAdd:
			if findRule(doc, op.Profile, op.ID) != nil || op.Rule == nil {
				return fmt.Errorf("rule %q already in profile %q", op.ID, op.Profile)
			}
			rules := append(p.RuleList(), *op.Rule)
			p.Rules = &rules
			doc.Profiles[op.Profile] = p
		default:
			return fmt.Errorf("unknown op %q", op.Op)
		}
	}
	return nil
}
