package policy

import (
	"fmt"
	"sort"
)

// Per-rule operations (FR-030, data-model §4).
const (
	RuleOpAdd     = "add"
	RuleOpReplace = "replace"
	RuleOpRemove  = "remove"
)

// Issue codes of per-rule operations.
const (
	CodeInvalidOp   = "invalid_op"
	CodeRuleExists  = "rule_exists"
	CodeRuleMissing = "rule_missing"
	CodeNoOps       = "no_ops"
)

// MaxOps is the most operations one per-rule patch may hold.
const MaxOps = 64

// RuleOp is one per-rule operation: add, replace or remove the rule with id
// ID in profile Profile.
type RuleOp struct {
	Op      string `json:"op" yaml:"op"`
	Profile string `json:"profile" yaml:"profile"`
	ID      string `json:"id" yaml:"id"`
	Rule    *Rule  `json:"rule,omitempty" yaml:"rule,omitempty"`
}

// ApplyOps applies ops to a copy of doc, in order, and validates the result
// as a whole. All operations apply or none does: on any issue the result is
// nil. Issue paths point into the ops ("/ops/<n>/...") or, for a result that
// does not validate, into the document. doc is not modified.
func ApplyOps(doc *Document, ops []RuleOp) (*Document, []Issue) {
	if len(ops) == 0 {
		return nil, []Issue{{Path: "/ops", Code: CodeNoOps, Message: "a per-rule patch needs at least one operation"}}
	}
	if len(ops) > MaxOps {
		return nil, []Issue{{Path: "/ops", Code: CodeTooManyValues, Message: fmt.Sprintf("a per-rule patch may hold at most %d operations", MaxOps)}}
	}
	out, err := clone(doc)
	if err != nil {
		return nil, []Issue{{Path: "", Code: CodeInvalidValue, Message: err.Error()}}
	}
	if out.Profiles == nil {
		out.Profiles = map[string]Profile{}
	}
	var issues []Issue
	for i, op := range ops {
		base := ptr("/ops", i)
		p, ok := out.Profiles[op.Profile]
		if !ok {
			issues = append(issues, Issue{Path: base + "/profile", Code: CodeUnknownProfile, Message: fmt.Sprintf("profile %q does not exist", op.Profile)})
			continue
		}
		if op.ID == "" {
			issues = append(issues, Issue{Path: base + "/id", Code: CodeInvalidValue, Message: "an operation names a rule id"})
			continue
		}
		rules := append([]Rule(nil), p.RuleList()...)
		idx := -1
		for j, r := range rules {
			if r.ID == op.ID {
				idx = j
				break
			}
		}
		switch op.Op {
		case RuleOpAdd, RuleOpReplace:
			if op.Rule == nil {
				issues = append(issues, Issue{Path: base + "/rule", Code: CodeInvalidValue, Message: op.Op + " needs a rule"})
				continue
			}
			r := *op.Rule
			if r.ID != "" && r.ID != op.ID {
				issues = append(issues, Issue{Path: base + "/rule/id", Code: CodeInvalidValue, Message: fmt.Sprintf("rule id %q differs from the operation's id %q", r.ID, op.ID)})
				continue
			}
			r.ID = op.ID
			if op.Op == RuleOpAdd {
				if idx >= 0 {
					issues = append(issues, Issue{Path: base + "/id", Code: CodeRuleExists, Message: fmt.Sprintf("profile %q already has a rule %q", op.Profile, op.ID)})
					continue
				}
				rules = append(rules, r)
			} else {
				if idx < 0 {
					issues = append(issues, Issue{Path: base + "/id", Code: CodeRuleMissing, Message: fmt.Sprintf("profile %q has no rule %q", op.Profile, op.ID)})
					continue
				}
				rules[idx] = r
			}
		case RuleOpRemove:
			if op.Rule != nil {
				issues = append(issues, Issue{Path: base + "/rule", Code: CodeInvalidValue, Message: "remove takes no rule"})
				continue
			}
			if idx < 0 {
				issues = append(issues, Issue{Path: base + "/id", Code: CodeRuleMissing, Message: fmt.Sprintf("profile %q has no rule %q", op.Profile, op.ID)})
				continue
			}
			rules = append(rules[:idx], rules[idx+1:]...)
		default:
			issues = append(issues, Issue{Path: base + "/op", Code: CodeInvalidOp, Message: fmt.Sprintf("unknown operation %q: must be add, replace or remove", op.Op)})
			continue
		}
		p.Rules = &rules
		out.Profiles[op.Profile] = p
	}
	if len(issues) > 0 {
		return nil, issues
	}
	if errs, _ := Validate(out, nil); len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

// OpsProfiles returns the sorted, distinct profiles the operations name.
func OpsProfiles(ops []RuleOp) []string {
	seen := map[string]bool{}
	var out []string
	for _, op := range ops {
		if !seen[op.Profile] {
			seen[op.Profile] = true
			out = append(out, op.Profile)
		}
	}
	sort.Strings(out)
	return out
}

// OpsRuleRefs returns "profile/id" for every rule the operations name, in op
// order, without repeats: the only rules a proposer's responses may name.
func OpsRuleRefs(ops []RuleOp) []string {
	seen := map[string]bool{}
	var out []string
	for _, op := range ops {
		ref := op.Profile + "/" + op.ID
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

// Clone returns a deep copy of doc.
func Clone(doc *Document) (*Document, error) { return clone(doc) }
