package policy

import (
	"strings"
	"testing"
)

// T064: per-rule operations apply together or not at all.

const opsBase = `version: mcpproxy.policy/v1
profiles:
  dev:
    servers: [github]
    rules:
      - {id: a, effect: deny, tools: ["github:a"]}
      - {id: b, effect: allow, tools: ["github:b"]}
  other:
    servers: [github]
`

func opsDoc(t *testing.T) *Document {
	t.Helper()
	d, issues := Parse([]byte(opsBase))
	if d == nil {
		t.Fatalf("parse: %v", issues)
	}
	return d
}

func TestApplyOps_AddReplaceRemove(t *testing.T) {
	d := opsDoc(t)
	out, issues := ApplyOps(d, []RuleOp{
		{Op: RuleOpAdd, Profile: "dev", ID: "c", Rule: &Rule{ID: "c", Effect: EffectDeny, Tools: []string{"github:c"}}},
		{Op: RuleOpReplace, Profile: "dev", ID: "a", Rule: &Rule{Effect: EffectDeny, Tools: []string{"github:aa"}}},
		{Op: RuleOpRemove, Profile: "dev", ID: "b"},
		{Op: RuleOpAdd, Profile: "other", ID: "x", Rule: &Rule{ID: "x", Effect: EffectDeny, Tools: []string{"github:x"}}},
	})
	if len(issues) > 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	rules := out.Profiles["dev"].RuleList()
	if len(rules) != 2 || rules[0].ID != "a" || rules[0].Tools[0] != "github:aa" || rules[1].ID != "c" {
		t.Fatalf("dev rules = %+v", rules)
	}
	if got := out.Profiles["other"].RuleList(); len(got) != 1 || got[0].ID != "x" {
		t.Fatalf("other rules = %+v", got)
	}
	// The input is not modified.
	if len(d.Profiles["dev"].RuleList()) != 2 || d.Profiles["dev"].RuleList()[1].ID != "b" {
		t.Fatal("ApplyOps modified its input")
	}
}

func TestApplyOps_AllOrNothing(t *testing.T) {
	cases := []struct {
		name string
		ops  []RuleOp
		path string
	}{
		{"no ops", nil, "/ops"},
		{"unknown op", []RuleOp{{Op: "move", Profile: "dev", ID: "a"}}, "/ops/0/op"},
		{"unknown profile", []RuleOp{{Op: RuleOpRemove, Profile: "nope", ID: "a"}}, "/ops/0/profile"},
		{"add existing id", []RuleOp{{Op: RuleOpAdd, Profile: "dev", ID: "a", Rule: &Rule{Effect: EffectDeny, Tools: []string{"github:z"}}}}, "/ops/0/id"},
		{"replace missing", []RuleOp{{Op: RuleOpReplace, Profile: "dev", ID: "zz", Rule: &Rule{Effect: EffectDeny, Tools: []string{"github:z"}}}}, "/ops/0/id"},
		{"remove missing", []RuleOp{{Op: RuleOpRemove, Profile: "dev", ID: "zz"}}, "/ops/0/id"},
		{"add without rule", []RuleOp{{Op: RuleOpAdd, Profile: "dev", ID: "n"}}, "/ops/0/rule"},
		{"rule id differs", []RuleOp{{Op: RuleOpAdd, Profile: "dev", ID: "n", Rule: &Rule{ID: "m", Effect: EffectDeny, Tools: []string{"github:z"}}}}, "/ops/0/rule/id"},
		{"remove with rule", []RuleOp{{Op: RuleOpRemove, Profile: "dev", ID: "a", Rule: &Rule{ID: "a"}}}, "/ops/0/rule"},
		{"second op fails", []RuleOp{
			{Op: RuleOpRemove, Profile: "dev", ID: "a"},
			{Op: RuleOpRemove, Profile: "dev", ID: "a"},
		}, "/ops/1/id"},
		{"result invalid", []RuleOp{{Op: RuleOpAdd, Profile: "dev", ID: "bad", Rule: &Rule{Effect: EffectDeny}}}, "/profiles/dev/rules/2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := opsDoc(t)
			out, issues := ApplyOps(d, tc.ops)
			if out != nil {
				t.Fatalf("want no document, got one")
			}
			if len(issues) == 0 {
				t.Fatal("want issues")
			}
			found := false
			for _, is := range issues {
				if strings.HasPrefix(is.Path, tc.path) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want an issue under %s, got %v", tc.path, issues)
			}
		})
	}
}

func TestApplyOps_LegacyProfileGetsRuleList(t *testing.T) {
	d := opsDoc(t)
	out, issues := ApplyOps(d, []RuleOp{{Op: RuleOpAdd, Profile: "other", ID: "x", Rule: &Rule{Effect: EffectDeny, Tools: []string{"github:x"}}}})
	if len(issues) > 0 {
		t.Fatal(issues)
	}
	if out.Profiles["other"].Rules == nil {
		t.Fatal("rule list must exist after an add")
	}
}

func TestOpsProfiles(t *testing.T) {
	got := OpsProfiles([]RuleOp{{Profile: "b"}, {Profile: "a"}, {Profile: "b"}})
	if strings.Join(got, ",") != "a,b" {
		t.Fatalf("got %v", got)
	}
}
