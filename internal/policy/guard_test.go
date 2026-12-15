package policy

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// guardDoc builds a two-profile document: "bound" and "anon", each with the
// given rule YAML (already indented as list items, or "" for none).
func guardDoc(t *testing.T, boundExtra, boundRules, anonExtra, anonRules string) *Compiled {
	t.Helper()
	rules := func(r string) string {
		if r == "" {
			return ""
		}
		return "    rules:\n" + r
	}
	src := fmt.Sprintf(`version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  bound:
    servers: [github, fs]
%s%s  anon:
    servers: [github, fs]
%s%s`, boundExtra, rules(boundRules), anonExtra, rules(anonRules))
	return mustCompile(t, src)
}

var guardTools = []GuardTool{
	{Server: "github", Tool: "push", Intrinsic: profile.TierWrite},
	{Server: "github", Tool: "list", Intrinsic: profile.TierRead},
	{Server: "github", Tool: "delete_repo", Intrinsic: profile.TierDestructive},
	{Server: "github", Tool: "mystery", Intrinsic: profile.TierUnannotated},
	{Server: "fs", Tool: "write", Intrinsic: profile.TierWrite},
}

func bypassable(c *Compiled) bool {
	return RulesBypassable([]*CompiledProfile{c.Profiles["anon"]}, []*CompiledProfile{c.Profiles["bound"]}, guardTools)
}

const (
	denyForce   = "      - {id: no-force, effect: deny, tools: [\"github:push\"], args: {force: {equals: true}}}\n"
	requireWork = "      - {id: in-work, effect: require, tools: [\"fs:*\"], args: {path: {path_prefix: [\"/work\"]}}}\n"
	allowDelete = "      - {id: sandbox, effect: allow, tools: [\"github:delete_repo\"], args: {repo: {equals: \"acme/sandbox\"}}}\n"
)

// TestGuard_RuleAware is T079 (library half): the FR-018 additions to the
// binding guard's "wider" comparison.
func TestGuard_RuleAware(t *testing.T) {
	cases := []struct {
		name                   string
		boundExtra, boundRules string
		anonExtra, anonRules   string
		want                   bool
	}{
		{name: "same conditional rules on both sides", boundRules: denyForce + requireWork, anonRules: requireWork + denyForce, want: false},
		{name: "(i) bound's conditional deny missing on the anonymous side", boundRules: denyForce, want: true},
		{name: "(i) bound's require missing on the anonymous side", boundRules: requireWork, want: true},
		{name: "(i) same id, different conditions", boundRules: denyForce,
			anonRules: "      - {id: no-force, effect: deny, tools: [\"github:push\"], args: {force: {equals: false}}}\n", want: true},
		{name: "(i) same conditions under another id still counts as present", boundRules: denyForce,
			anonRules: "      - {id: other-name, effect: deny, tools: [\"github:*\"], args: {force: {equals: true}}}\n", want: false},
		{name: "(i) counterpart that does not select the tool", boundRules: denyForce,
			anonRules: "      - {id: no-force, effect: deny, tools: [\"github:pull\"], args: {force: {equals: true}}}\n", want: true},
		{name: "anonymous side narrower is fine", anonRules: denyForce + requireWork, want: false},
		{name: "(ii) conditional allow only on the anonymous side for a tool neither admits",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n", anonRules: allowDelete, want: true},
		{name: "(ii) conditional allow on both sides",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n", boundRules: allowDelete, anonRules: allowDelete, want: false},
		{name: "(ii) conditional allow only on the bound side",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n", boundRules: allowDelete, want: false},
		{name: "(iii) identical rule reading subject",
			boundRules: "      - {id: s, effect: deny, tools: [\"github:push\"], when: 'subject.kind == \"anonymous\"'}\n",
			anonRules:  "      - {id: s, effect: deny, tools: [\"github:push\"], when: 'subject.kind == \"anonymous\"'}\n", want: true},
		{name: "(iii) identical rule reading profile",
			boundRules: "      - {id: s, effect: require, tools: [\"fs:*\"], when: 'profile == \"bound\"'}\n",
			anonRules:  "      - {id: s, effect: require, tools: [\"fs:*\"], when: 'profile == \"bound\"'}\n", want: true},
		{name: "(iii) identical rule reading only args",
			boundRules: "      - {id: s, effect: deny, tools: [\"github:push\"], when: 'args.n > 1'}\n",
			anonRules:  "      - {id: s, effect: deny, tools: [\"github:push\"], when: 'args.n > 1'}\n", want: false},
		{name: "tier-selected rule, same classification on both sides",
			boundExtra: "    classify: {\"github:mystery\": write}\n", anonExtra: "    classify: {\"github:mystery\": write}\n",
			boundRules: "      - {id: t, effect: require, match: {tier: write}, args: {reason: {present: true}}}\n",
			anonRules:  "      - {id: t, effect: require, match: {tier: write}, args: {reason: {present: true}}}\n", want: false},
		{name: "tier-selected rule with different classifications",
			boundExtra: "    unannotated: as_read\n    classify: {\"github:mystery\": destructive}\n", anonExtra: "    unannotated: as_read\n    classify: {\"github:mystery\": read}\n",
			boundRules: "      - {id: t, effect: require, match: {tier: write}, args: {reason: {present: true}}}\n",
			anonRules:  "      - {id: t, effect: require, match: {tier: write}, args: {reason: {present: true}}}\n", want: true},
		{name: "shared conditional allow, bound denies the tool outright",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n",
			boundRules: allowDelete + "      - {id: no-delete, effect: deny, tools: [\"github:delete_repo\"]}\n",
			anonRules:  allowDelete, want: true},
		{name: "identical when reading tool.tier with different classifications",
			boundExtra: "    unannotated: as_read\n    classify: {\"github:mystery\": write}\n", anonExtra: "    unannotated: as_read\n    classify: {\"github:mystery\": read}\n",
			boundRules: "      - {id: w, effect: deny, tools: [\"github:mystery\"], when: 'tool.tier == \"write\"'}\n",
			anonRules:  "      - {id: w, effect: deny, tools: [\"github:mystery\"], when: 'tool.tier == \"write\"'}\n", want: true},
		{name: "bound's extra allow paths can spend the budget a shared allow needs",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n",
			boundRules: allowDelete + "      - {id: a-items, effect: allow, tools: [\"github:delete_repo\"], args: {items: {max_length: 1}}}\n",
			anonRules:  allowDelete, want: true},
		{name: "same one_of in another order",
			boundRules: "      - {id: r, effect: require, tools: [\"github:push\"], args: {branch: {one_of: [main, release]}}}\n",
			anonRules:  "      - {id: r, effect: require, tools: [\"github:push\"], args: {branch: {one_of: [release, main]}}}\n", want: false},
		{name: "extra bound allow paths do not matter when the cap admits the tool",
			boundExtra: "    max_tier: write\n", anonExtra: "    max_tier: write\n",
			boundRules: "      - {id: p, effect: allow, tools: [\"github:push\"], args: {ok: {equals: true}}}\n      - {id: q, effect: allow, tools: [\"github:push\"], args: {other: {equals: true}}}\n",
			anonRules:  "      - {id: p, effect: allow, tools: [\"github:push\"], args: {ok: {equals: true}}}\n", want: false},
		{name: "extra bound allow paths do not matter when the bound cap admits the tool",
			boundExtra: "    max_tier: destructive\n", anonExtra: "    max_tier: write\n",
			boundRules: allowDelete + "      - {id: q, effect: allow, tools: [\"github:delete_repo\"], args: {other: {equals: true}}}\n",
			anonRules:  allowDelete, want: false},
		{name: "bound repeats a shared rule many times",
			boundRules: denyForce + strings.ReplaceAll(denyForce, "no-force", "no-force-2") + strings.ReplaceAll(denyForce, "no-force", "no-force-3"),
			anonRules:  denyForce, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := guardDoc(t, tc.boundExtra, tc.boundRules, tc.anonExtra, tc.anonRules)
			if got := bypassable(c); got != tc.want {
				t.Fatalf("bypassable = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGuard_SwitchableReach: with several bound-reachable profiles the tool
// must be contained by ONE of them, rules and admission together; a bound
// profile that admits the tool but adds a rule does not count just because
// another bound profile has no rule on a server it does not even admit.
func TestGuard_SwitchableReach(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args]
profiles:
  b1:
    servers: [github]
    rules:
      - {id: no-force, effect: deny, tools: ["github:push"], args: {force: {equals: true}}}
  b2:
    servers: [fs]
  anon:
    servers: [github]
`)
	tools := []GuardTool{{Server: "github", Tool: "push", Intrinsic: profile.TierWrite}}
	if !RulesBypassable([]*CompiledProfile{c.Profiles["anon"]}, []*CompiledProfile{c.Profiles["b1"], c.Profiles["b2"]}, tools) {
		t.Fatal("anonymous reach without the bound rule must be bypassable")
	}
	if RulesBypassable(nil, []*CompiledProfile{c.Profiles["b1"]}, tools) {
		t.Fatal("no anonymous-reachable profile: nothing to bypass")
	}
	if !RulesBypassable([]*CompiledProfile{c.Profiles["anon"]}, nil, tools) {
		t.Fatal("no bound-reachable profile while anonymous admits a tool: bypassable")
	}
}

// TestGuard_MigratedUnconditional: for documents with only unconditional
// rules (every migrated configuration) the rule-aware part adds nothing: it
// equals the Spec 108 per-tool comparison (FR-018).
func TestGuard_MigratedUnconditional(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, _ := fixtureDocument(t, fx)
		compiled, err := Compile(doc, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		var tools []GuardTool
		ids := make([]string, 0, len(fx.Tools))
		for id := range fx.Tools {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			server, tool := splitTool(id)
			tools = append(tools, GuardTool{Server: server, Tool: tool, Intrinsic: tierOf(t, fx.Tools[id])})
		}
		names := make([]string, 0, len(compiled.Profiles))
		for n := range compiled.Profiles {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, a := range names {
			for _, b := range names {
				pa, pb := compiled.Profiles[a], compiled.Profiles[b]
				want := false
				for _, tool := range tools {
					if ok, _, _ := pa.Call.Decide(tool.Server, tool.Tool, tool.Intrinsic); !ok {
						continue
					}
					if ok, _, _ := pb.Call.Decide(tool.Server, tool.Tool, tool.Intrinsic); !ok {
						want = true
					}
				}
				for _, tool := range tools {
					if RulesWider(pa, pb, tool) {
						t.Errorf("%s: %s vs %s: RulesWider true on an unconditional document", fx.File, a, b)
					}
				}
				if got := RulesBypassable([]*CompiledProfile{pa}, []*CompiledProfile{pb}, tools); got != want {
					t.Errorf("%s: anon %s, bound %s: bypassable %v, Spec 108 comparison says %v", fx.File, a, b, got, want)
				}
			}
		}
	}
}
