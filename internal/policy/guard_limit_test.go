package policy

import (
	"fmt"
	"testing"
)

// T133 (library half): the binding guard compares limit rules (FR-018 (i)):
// every limit rule of the bound profile that can match a tool must be in
// the anonymous-side profile with the same conditions and limit. The
// comparison is structural: a lower limit on the anonymous side is not
// "the same limit", so it counts as wider (fail closed).
func TestGuard_Limits(t *testing.T) {
	doc := func(boundRules, anonRules string) *Compiled {
		rules := func(r string) string {
			if r == "" {
				return ""
			}
			return "    rules:\n" + r
		}
		return mustCompile(t, fmt.Sprintf(`version: mcpproxy.policy/v1
requires: [args, cel, limit]
profiles:
  bound:
    servers: [github, fs]
%s  anon:
    servers: [github, fs]
%s`, rules(boundRules), rules(anonRules)))
	}
	const (
		push5     = "      - {id: push-rate, effect: limit, tools: [\"github:push\"], limit: {per_minute: 5}}\n"
		push5b    = "      - {id: other-id, effect: limit, tools: [\"github:push\"], limit: {per_minute: 5}}\n"
		push2     = "      - {id: push-rate, effect: limit, tools: [\"github:push\"], limit: {per_minute: 2}}\n"
		push5h    = "      - {id: push-rate, effect: limit, tools: [\"github:push\"], limit: {per_hour: 5}}\n"
		tierRate  = "      - {id: hot, effect: limit, match: {tier: write}, limit: {per_minute: 3}}\n"
		condRate  = "      - {id: forced, effect: limit, tools: [\"github:push\"], args: {force: {equals: true}}, limit: {per_minute: 1}}\n"
		condRate2 = "      - {id: forced, effect: limit, tools: [\"github:push\"], args: {force: {equals: false}}, limit: {per_minute: 1}}\n"
		subjRate  = "      - {id: mine, effect: limit, tools: [\"github:push\"], when: 'subject.kind == \"token\"', limit: {per_minute: 1}}\n"
	)
	cases := []struct {
		name        string
		bound, anon string
		want        bool
	}{
		{name: "same limit on both sides", bound: push5, anon: push5, want: false},
		{name: "same content under another id", bound: push5, anon: push5b, want: false},
		{name: "bound limit missing on the anonymous side", bound: push5, anon: "", want: true},
		{name: "a lower anonymous limit is not the same limit", bound: push5, anon: push2, want: true},
		{name: "a higher anonymous limit", bound: push2, anon: push5, want: true},
		{name: "another unit", bound: push5, anon: push5h, want: true},
		{name: "extra anonymous limit only narrows", bound: "", anon: push5, want: false},
		{name: "same tier-selected limit", bound: tierRate, anon: tierRate, want: false},
		{name: "tier-selected limit missing", bound: tierRate, anon: "", want: true},
		{name: "same conditions", bound: condRate, anon: condRate, want: false},
		{name: "other conditions", bound: condRate, anon: condRate2, want: true},
		{name: "a limit reading subject counts as wider", bound: subjRate, anon: subjRate, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := bypassable(doc(tc.bound, tc.anon)); got != tc.want {
				t.Fatalf("bypassable = %v, want %v", got, tc.want)
			}
		})
	}
}
