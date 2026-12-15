package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// testEnv is the inventory the warning cases are checked against.
func testEnv() *Env {
	return &Env{
		Servers: map[string]struct{}{"github": {}, "notion": {}, "filesystem": {}},
		Tools: map[string]profile.Tier{
			"github:list_issues":  profile.TierRead,
			"github:create_issue": profile.TierWrite,
			"github:delete_repo":  profile.TierDestructive,
			"notion:update_page":  profile.TierWrite,
		},
		Tokens:  map[string]struct{}{"ci-bot": {}},
		Clients: map[string]struct{}{"cursor": {}},
	}
}

type validateCase struct {
	name string
	doc  string
	// path and code of the issue the case must produce.
	path, code string
	// warning: the issue is a warning, not an error.
	warning bool
	// structural: the JSON Schema alone must also reject the document.
	structural bool
}

func repeatList(n int, f func(i int) string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = f(i)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// validateCases holds one case per error and per warning of data-model §1
// (shared with the schema test, which also expects every structural one to be
// rejected by the schema).
var validateCases = []validateCase{
	// --- errors: format ---
	{name: "unknown field", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    bogus: 1\n", path: "/profiles/a/bogus", code: CodeUnknownField, structural: true},
	{name: "unknown rule field", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x'], color: red}\n", path: "/profiles/a/rules/0/color", code: CodeUnknownField, structural: true},
	{name: "unknown matcher kind", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - id: r\n        effect: require\n        tools: ['github:x']\n        args:\n          repo: {resembles: x}\n", path: "/profiles/a/rules/0/args/repo/resembles", code: CodeUnknownField, structural: true},
	{name: "unknown subject kind", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {robot: r2}, profile: a}\n", path: "/bindings/0/subject/robot", code: CodeUnknownField, structural: true},
	{name: "unknown version", doc: "version: mcpproxy.policy/v2\nprofiles: {}\n", path: "/version", code: CodeUnknownVersion, structural: true},
	{name: "missing version", doc: "profiles: {}\n", path: "/version", code: CodeUnknownVersion, structural: true},
	{name: "unknown feature", doc: "version: mcpproxy.policy/v1\nrequires: [teleport]\nprofiles: {}\n", path: "/requires/0", code: CodeUnknownFeature, structural: true},
	{name: "CEL not boolean", doc: "version: mcpproxy.policy/v1\nrequires: [cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:push'], when: 'args.force'}\n", path: "/profiles/a/rules/0/when", code: CodeInvalidCEL},
	{name: "CEL unknown variable", doc: "version: mcpproxy.policy/v1\nrequires: [cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:push'], when: 'now == 1'}\n", path: "/profiles/a/rules/0/when", code: CodeInvalidCEL},
	{name: "CEL syntax", doc: "version: mcpproxy.policy/v1\nrequires: [cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:push'], when: 'args.x =='}\n", path: "/profiles/a/rules/0/when", code: CodeInvalidCEL},
	{name: "empty one_of", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {one_of: []}}}\n", path: "/profiles/a/rules/0/args/n/one_of", code: CodeInvalidMatcher},
	{name: "empty not_one_of", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, tools: ['github:x'], args: {n: {not_one_of: []}}}\n", path: "/profiles/a/rules/0/args/n/not_one_of", code: CodeInvalidMatcher},
	{name: "path_prefix entry with a backslash", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {p: {path_prefix: ['/a\\\\b']}}}\n", path: "/profiles/a/rules/0/args/p/path_prefix/0", code: CodePathNotAbsolute},
	{name: "path_prefix entry climbing above the root", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {p: {path_prefix: ['/../work']}}}\n", path: "/profiles/a/rules/0/args/p/path_prefix/0", code: CodePathNotAbsolute},
	{name: "regex valid only once wrapped", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, tools: ['github:x'], args: {env: {matches: 'dev)|(?:prod'}}}\n", path: "/profiles/a/rules/0/args/env/matches", code: CodeInvalidRegex},
	{name: "CEL regex pattern from the arguments", doc: "version: mcpproxy.policy/v1\nrequires: [cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x'], when: 'args.s.matches(args.p)'}\n", path: "/profiles/a/rules/0/when", code: CodeInvalidCEL},
	{name: "number operand past 2^53", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, tools: ['github:x'], args: {id: {equals: 9007199254740993}}}\n", path: "/profiles/a/rules/0/args/id/equals", code: CodeInvalidMatcher},
	{name: "feature not implemented by this build", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:*'], limit: {per_minute: 5}}\n", path: "/requires/0", code: CodeUnsupportedFeature},
	{name: "unlisted feature args", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - id: r\n        effect: deny\n        tools: ['github:push']\n        args: {force: {equals: true}}\n", path: "/profiles/a/rules/0/args", code: CodeUnlistedFeature},
	{name: "unlisted feature cel", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:push'], when: 'true'}\n", path: "/profiles/a/rules/0/when", code: CodeUnlistedFeature},
	{name: "unlisted feature ask", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: ask, tools: ['github:push']}\n", path: "/profiles/a/rules/0/effect", code: CodeUnlistedFeature},
	{name: "unlisted feature limit", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:*'], limit: {per_hour: 5}}\n", path: "/profiles/a/rules/0/effect", code: CodeUnlistedFeature},
	{name: "unlisted feature users", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {user: alice}, profile: a}\n", path: "/bindings/0/subject/user", code: CodeUnlistedFeature},
	{name: "listed users still rejected", doc: "version: mcpproxy.policy/v1\nrequires: [users]\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {group: eng}, profile: a}\n", path: "/requires/0", code: CodeUnsupportedFeature},

	// --- errors: rules ---
	{name: "duplicate rule id", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x']}\n      - {id: r, effect: allow, tools: ['github:y']}\n", path: "/profiles/a/rules/1/id", code: CodeDuplicateRuleID},
	{name: "bad profile slug", doc: "version: mcpproxy.policy/v1\nprofiles:\n  Bad_Name: {servers: [github]}\n", path: "/profiles/Bad_Name", code: CodeInvalidSlug, structural: true},
	{name: "reserved profile slug", doc: "version: mcpproxy.policy/v1\nprofiles:\n  all: {servers: [github]}\n", path: "/profiles/all", code: CodeReservedSlug, structural: true},
	{name: "bad rule id", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: 'Not A Slug', effect: deny, tools: ['github:x']}\n", path: "/profiles/a/rules/0/id", code: CodeInvalidSlug, structural: true},
	{name: "rule id too long", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: " + strings.Repeat("r", 65) + ", effect: deny, tools: ['github:x']}\n", path: "/profiles/a/rules/0/id", code: CodeInvalidSlug, structural: true},
	{name: "missing rule id", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {effect: deny, tools: ['github:x']}\n", path: "/profiles/a/rules/0/id", code: CodeInvalidSlug, structural: true},
	{name: "unknown effect", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: maybe, tools: ['github:x']}\n", path: "/profiles/a/rules/0/effect", code: CodeInvalidEnum, structural: true},
	{name: "both tools and match", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], match: {tier: write}, args: {a: {present: true}}}\n", path: "/profiles/a/rules/0", code: CodeInvalidSelector, structural: true},
	{name: "neither tools nor match", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny}\n", path: "/profiles/a/rules/0", code: CodeInvalidSelector, structural: true},
	{name: "match on allow", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, match: {tier: read}}\n", path: "/profiles/a/rules/0/match", code: CodeMatchNotAllowed, structural: true},
	{name: "match on conditional allow", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, match: {tier: read}, args: {a: {present: true}}}\n", path: "/profiles/a/rules/0/match", code: CodeMatchNotAllowed, structural: true},
	{name: "match on unconditional deny", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, match: {tier: destructive}}\n", path: "/profiles/a/rules/0/match", code: CodeMatchNotAllowed},
	{name: "bad match tier", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, match: {tier: huge}, limit: {per_minute: 1}}\n", path: "/profiles/a/rules/0/match/tier", code: CodeInvalidEnum, structural: true},
	{name: "bad glob", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: [nocolon]}\n", path: "/profiles/a/rules/0/tools/0", code: CodeInvalidGlob, structural: true},
	{name: "glob with bad character", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x?']}\n", path: "/profiles/a/rules/0/tools/0", code: CodeInvalidGlob, structural: true},
	{name: "require without conditions", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x']}\n", path: "/profiles/a/rules/0", code: CodeRequireWithoutConditions},
	{name: "limit block on deny", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x'], limit: {per_minute: 1}}\n", path: "/profiles/a/rules/0/limit", code: CodeLimitNotAllowed, structural: true},
	{name: "limit block on allow", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: allow, tools: ['github:x'], limit: {per_minute: 1}}\n", path: "/profiles/a/rules/0/limit", code: CodeLimitNotAllowed, structural: true},
	{name: "limit block on ask", doc: "version: mcpproxy.policy/v1\nrequires: [ask]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: ask, tools: ['github:x'], limit: {per_minute: 1}}\n", path: "/profiles/a/rules/0/limit", code: CodeLimitNotAllowed, structural: true},
	{name: "limit rule without block", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:x']}\n", path: "/profiles/a/rules/0", code: CodeLimitMissing, structural: true},
	{name: "limit both windows", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:x'], limit: {per_minute: 1, per_hour: 2}}\n", path: "/profiles/a/rules/0/limit", code: CodeInvalidLimit, structural: true},
	{name: "limit no window", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:x'], limit: {}}\n", path: "/profiles/a/rules/0/limit", code: CodeInvalidLimit, structural: true},
	{name: "per_minute above 10000", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:x'], limit: {per_minute: 10001}}\n", path: "/profiles/a/rules/0/limit/per_minute", code: CodeInvalidLimit, structural: true},
	{name: "per_hour negative", doc: "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:x'], limit: {per_hour: -1}}\n", path: "/profiles/a/rules/0/limit/per_hour", code: CodeInvalidLimit, structural: true},

	// --- errors: matchers and conditions ---
	{name: "matcher with no kind", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {repo: {}}}\n", path: "/profiles/a/rules/0/args/repo", code: CodeInvalidMatcher, structural: true},
	{name: "matcher with optional only", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {repo: {optional: true}}}\n", path: "/profiles/a/rules/0/args/repo", code: CodeInvalidMatcher, structural: true},
	{name: "matcher with two kinds", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {repo: {equals: a, prefix: b}}}\n", path: "/profiles/a/rules/0/args/repo", code: CodeInvalidMatcher, structural: true},
	{name: "matcher operand of wrong type", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {max: ten}}}\n", path: "/profiles/a/rules/0/args/n/max", code: CodeInvalidMatcher, structural: true},
	{name: "equals with a non-scalar", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {equals: [1, 2]}}}\n", path: "/profiles/a/rules/0/args/n/equals", code: CodeInvalidMatcher, structural: true},
	{name: "present false", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {present: false}}}\n", path: "/profiles/a/rules/0/args/n/present", code: CodeInvalidMatcher, structural: true},
	{name: "negative max_length", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {max_length: -1}}}\n", path: "/profiles/a/rules/0/args/n/max_length", code: CodeInvalidMatcher, structural: true},
	{name: "more than 64 one_of values", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {n: {one_of: " + repeatList(65, func(i int) string { return fmt.Sprint(i) }) + "}}}\n", path: "/profiles/a/rules/0/args/n/one_of", code: CodeTooManyValues, structural: true},
	{name: "more than 64 tools", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: " + repeatList(65, func(i int) string { return fmt.Sprintf("'github:t%d'", i) }) + "}\n", path: "/profiles/a/rules/0/tools", code: CodeTooManyValues, structural: true},
	{name: "more than 64 servers", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: " + repeatList(65, func(i int) string { return fmt.Sprintf("s%d", i) }) + "\n", path: "/profiles/a/servers", code: CodeTooManyValues, structural: true},
	{name: "path longer than 8 segments", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {a.b.c.d.e.f.g.h.i: {present: true}}}\n", path: "/profiles/a/rules/0/args/a.b.c.d.e.f.g.h.i", code: CodeInvalidPath},
	{name: "path with an empty segment", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {a..b: {present: true}}}\n", path: "/profiles/a/rules/0/args/a..b", code: CodeInvalidPath},
	{name: "path_prefix not absolute", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {p: {path_prefix: [/ok, relative/dir]}}}\n", path: "/profiles/a/rules/0/args/p/path_prefix/1", code: CodePathNotAbsolute},
	{name: "regex does not compile", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {p: {matches: '(unclosed'}}}\n", path: "/profiles/a/rules/0/args/p/matches", code: CodeInvalidRegex},
	{name: "regex longer than 512", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: require, tools: ['github:x'], args: {p: {not_matches: '" + strings.Repeat("a", 513) + "'}}}\n", path: "/profiles/a/rules/0/args/p/not_matches", code: CodeInvalidRegex, structural: true},
	{name: "cel longer than 2048", doc: "version: mcpproxy.policy/v1\nrequires: [cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x'], when: '" + strings.Repeat("t", 2049) + "'}\n", path: "/profiles/a/rules/0/when", code: CodeInvalidCEL, structural: true},

	// --- errors: bindings ---
	{name: "two bindings for one subject", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {token: ci-bot}, profile: a}\n  - {subject: {token: ci-bot}, profile: a, mode: locked}\n", path: "/bindings/1/subject", code: CodeDuplicateBinding},
	{name: "two anonymous bindings", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {anonymous: true}, profile: a}\n  - {subject: {anonymous: true}, profile: a}\n", path: "/bindings/1/subject", code: CodeDuplicateBinding},
	{name: "mode on the anonymous binding", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {anonymous: true}, profile: a, mode: locked}\n", path: "/bindings/0/mode", code: CodeModeNotAllowed, structural: true},
	{name: "subject with no kind", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {}, profile: a}\n", path: "/bindings/0/subject", code: CodeInvalidSubject, structural: true},
	{name: "anonymous false", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {anonymous: false}, profile: a}\n", path: "/bindings/0/subject", code: CodeInvalidSubject, structural: true},
	{name: "subject with two kinds", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {token: t, client: c}, profile: a}\n", path: "/bindings/0/subject", code: CodeInvalidSubject, structural: true},
	{name: "bad mode", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {client: cursor}, profile: a, mode: sticky}\n", path: "/bindings/0/mode", code: CodeInvalidEnum, structural: true},
	{name: "binding without profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {client: cursor}, mode: locked}\n", path: "/bindings/0/profile", code: CodeMissingProfile},
	{name: "bad client id", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {client: 'Not Valid'}, profile: a}\n", path: "/bindings/0/subject/client", code: CodeInvalidSubject, structural: true},

	// --- errors: Spec 108 FR-007 ---
	{name: "bad max_tier", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], max_tier: admin}\n", path: "/profiles/a/max_tier", code: CodeInvalidEnum, structural: true},
	{name: "bad unannotated", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], unannotated: allow}\n", path: "/profiles/a/unannotated", code: CodeInvalidEnum, structural: true},
	{name: "bad classify tier", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], classify: {'github:x': huge}}\n", path: "/profiles/a/classify/github:x", code: CodeInvalidEnum, structural: true},
	{name: "classify key with a glob", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], classify: {'github:*': read}}\n", path: "/profiles/a/classify/github:*", code: CodeInvalidGlob, structural: true},
	{name: "title too long", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], title: '" + strings.Repeat("é", 81) + "'}\n", path: "/profiles/a/title", code: CodeTooLong, structural: true},
	{name: "description too long", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], description: '" + strings.Repeat("d", 501) + "'}\n", path: "/profiles/a/description", code: CodeTooLong, structural: true},
	{name: "rule description too long", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:x'], description: '" + strings.Repeat("d", 501) + "'}\n", path: "/profiles/a/rules/0/description", code: CodeTooLong, structural: true},
	{name: "negative tool_response_limit", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], tool_response_limit: -1}\n", path: "/profiles/a/tool_response_limit", code: CodeInvalidValue, structural: true},
	{name: "switchable_to itself", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], switchable_to: [a]}\n", path: "/profiles/a/switchable_to/0", code: CodeSelfReference},
	{name: "bad capabilities.policy", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], capabilities: {policy: write}}\n", path: "/profiles/a/capabilities/policy", code: CodeInvalidEnum, structural: true},

	// --- errors: size limits (spec Edge Cases) ---
	{name: "more than 200 profiles", doc: "version: mcpproxy.policy/v1\nprofiles:\n" + strings.Repeat("x", 0) + func() string {
		var b strings.Builder
		for i := 0; i < 201; i++ {
			fmt.Fprintf(&b, "  p%d: {servers: [github]}\n", i)
		}
		return b.String()
	}(), path: "/profiles", code: CodeTooManyProfiles, structural: true},
	{name: "more than 2000 rules", doc: func() string {
		var b strings.Builder
		b.WriteString("version: mcpproxy.policy/v1\nprofiles:\n")
		for p := 0; p < 2; p++ {
			fmt.Fprintf(&b, "  p%d:\n    servers: [github]\n    rules:\n", p)
			for i := 0; i < 1001; i++ {
				fmt.Fprintf(&b, "      - {id: r%d, effect: deny, tools: ['github:t%d']}\n", i, i)
			}
		}
		return b.String()
	}(), path: "/profiles", code: CodeTooManyRules},

	// --- warnings ---
	{name: "unknown server", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github, ghost]}\n", path: "/profiles/a/servers/1", code: CodeUnknownServer, warning: true},
	{name: "no servers", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: []}\n", path: "/profiles/a/servers", code: CodeNoServers, warning: true},
	{name: "rule names a server outside the profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['notion:update_page']}\n", path: "/profiles/a/rules/0/tools/0", code: CodeServerOutsideProfile, warning: true},
	{name: "classify names a server outside the profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], classify: {'notion:update_page': read}}\n", path: "/profiles/a/classify/notion:update_page", code: CodeServerOutsideProfile, warning: true},
	{name: "rule names an unknown tool", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:no_such_tool']}\n", path: "/profiles/a/rules/0/tools/0", code: CodeUnknownTool, warning: true},
	{name: "switchable_to unknown profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], switchable_to: [ghost]}\n", path: "/profiles/a/switchable_to/0", code: CodeUnknownProfile, warning: true},
	{name: "binding to a missing profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {token: ci-bot}, profile: ghost}\n", path: "/bindings/0/profile", code: CodeUnknownProfile, warning: true},
	{name: "anonymous binding to a missing profile", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {anonymous: true}, profile: ghost}\n", path: "/bindings/0/profile", code: CodeUnknownProfile, warning: true},
	{name: "binding names an unknown token", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {token: nobody}, profile: a}\n", path: "/bindings/0/subject/token", code: CodeUnknownToken, warning: true},
	{name: "binding names an unknown client", doc: "version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github]}\nbindings:\n  - {subject: {client: nobody}, profile: a, mode: locked}\n", path: "/bindings/0/subject/client", code: CodeUnknownClient, warning: true},
	{name: "conditional allow on a tool the cap admits", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    max_tier: write\n    rules:\n      - {id: r, effect: allow, tools: ['github:create_issue'], args: {repo: {equals: acme/web}}}\n", path: "/profiles/a/rules/0", code: CodeAllowRestrictsNothing, warning: true},
	{name: "two requires pin one path to disjoint values", doc: "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r1, effect: require, tools: ['github:*'], args: {repo: {equals: acme/web}}}\n      - {id: r2, effect: require, tools: ['github:create_issue'], args: {repo: {one_of: [acme/api, acme/docs]}}}\n", path: "/profiles/a/rules/1/args/repo", code: CodeDisjointRequires, warning: true},
}

func TestValidate_Table(t *testing.T) {
	for _, tc := range validateCases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs, warns := Load([]byte(tc.doc), testEnv())
			got := errs
			kind := "error"
			if tc.warning {
				got, kind = warns, "warning"
			}
			for _, is := range got {
				if is.Path == tc.path && is.Code == tc.code {
					if is.Message == "" {
						t.Fatalf("%s %s at %s has no message", kind, tc.code, tc.path)
					}
					return
				}
			}
			t.Fatalf("want %s %s at %q\nerrors: %+v\nwarnings: %+v", kind, tc.code, tc.path, errs, warns)
		})
	}
}

// TestValidate_ValidDocumentsAreClean checks documents that use only Spec 108
// constructs produce no error.
func TestValidate_ValidDocumentsAreClean(t *testing.T) {
	docs := []string{
		"version: mcpproxy.policy/v1\nprofiles: {}\n",
		"version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    max_tier: read\n    unannotated: deny\n    classify: {'github:list_issues': read}\n    capabilities: {code_execution: false, management_tools: true, policy: propose}\n    switchable_to: []\n    tool_response_limit: 0\n    allow_remote: true\n    rules:\n      - {id: no-delete, effect: deny, tools: ['github:delete_*']}\n      - {id: issues, effect: allow, tools: ['github:create_issue']}\nbindings:\n  - {subject: {token: ci-bot}, profile: a}\n  - {subject: {client: cursor}, profile: a, mode: switchable}\n  - {subject: {anonymous: true}, profile: a}\n",
		"version: mcpproxy.policy/v1\nprofiles:\n  a: {servers: [github], rules: []}\nbindings:\n  - {subject: {client: cursor}, mode: switchable}\n",
	}
	for i, d := range docs {
		_, errs, _ := Load([]byte(d), testEnv())
		if len(errs) != 0 {
			t.Errorf("doc %d: unexpected errors %+v", i, errs)
		}
	}
}

// TestValidate_SameErrorsFromStructAndBytes pins FR-003: Validate on a
// document built in memory reports the same issues as Load on its bytes.
func TestValidate_SameErrorsFromStructAndBytes(t *testing.T) {
	doc := &Document{Version: Version, Profiles: map[string]Profile{"a": {Servers: []string{"github"}, MaxTier: "admin"}}}
	errs, _ := Validate(doc, nil)
	if len(errs) != 1 || errs[0].Path != "/profiles/a/max_tier" || errs[0].Code != CodeInvalidEnum {
		t.Fatalf("got %+v", errs)
	}
}

func TestRequiredFeatures(t *testing.T) {
	doc, errs := Parse([]byte("version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r1, effect: require, tools: ['github:*'], args: {repo: {equals: x}}, when: 'true'}\n      - {id: r2, effect: ask, tools: ['github:*']}\n      - {id: r3, effect: limit, match: {tier: write}, limit: {per_minute: 1}}\nbindings:\n  - {subject: {user: alice}, profile: a}\n"))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	got := strings.Join(RequiredFeatures(doc), ",")
	if got != "args,ask,cel,limit,users" {
		t.Fatalf("RequiredFeatures = %s", got)
	}
	// FR-004: no door enforces args or cel yet (slice 4b), so Validate
	// still rejects them; DecideCall implements them (slice 4a).
	if len(ImplementedFeatures()) != 0 {
		t.Fatalf("no feature is enforced on every door yet, got %v", ImplementedFeatures())
	}
	if got := strings.Join(DecidableFeatures(), ","); got != "args,cel,limit" {
		t.Fatalf("DecideCall implements args, cel and limit, got %v", got)
	}
}

// TestValidate_DecidableButNotEnforced pins the fail-closed gate between
// slices 4a and 4b: a document with argument or CEL rules compiles (the
// decision library), but Validate, the gate for anything put in force,
// still rejects it, because no door calls DecideCall yet and the Spec 108
// projection would drop the conditional rules (fail open).
func TestValidate_DecidableButNotEnforced(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nrequires: [args, cel]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: deny, tools: ['github:push'], args: {force: {equals: true}}, when: 'args.n > 1'}\n"
	doc, errs, _ := Load([]byte(src), nil)
	if !hasIssue(errs, "/requires/0", CodeUnsupportedFeature) || !hasIssue(errs, "/requires/1", CodeUnsupportedFeature) {
		t.Fatalf("Validate accepted args/cel before the doors enforce them: %+v", errs)
	}
	if _, err := Compile(doc, 1, ""); err != nil {
		t.Fatalf("Compile must accept the decidable features: %v", err)
	}
	// limit (slice 6a) is decidable too: Compile accepts it, Validate does
	// not until the doors charge and release budgets (slice 6b).
	limitSrc := "version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: limit, tools: ['github:push'], limit: {per_minute: 5}}\n"
	limitDoc, limitErrs, _ := Load([]byte(limitSrc), nil)
	if !hasIssue(limitErrs, "/requires/0", CodeUnsupportedFeature) {
		t.Fatalf("Validate accepted limit before the doors enforce it: %+v", limitErrs)
	}
	if _, err := Compile(limitDoc, 1, ""); err != nil {
		t.Fatalf("Compile must accept limit: %v", err)
	}
	// ask stays rejected by Compile too.
	askDoc, _ := Parse([]byte("version: mcpproxy.policy/v1\nrequires: [ask]\nprofiles:\n  a:\n    servers: [github]\n    rules:\n      - {id: r, effect: ask, tools: ['github:push']}\n"))
	if _, err := Compile(askDoc, 1, ""); err == nil {
		t.Fatal("Compile accepted an ask rule")
	}
}
