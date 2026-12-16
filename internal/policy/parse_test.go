package policy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func hasIssue(issues []Issue, path, code string) bool {
	for _, is := range issues {
		if is.Path == path && is.Code == code {
			return true
		}
	}
	return false
}

func TestParse_UnknownFieldIsAnError(t *testing.T) {
	cases := map[string]string{
		"/bogus":                          "version: mcpproxy.policy/v1\nbogus: true\nprofiles: {}\n",
		"/profiles/a/bogus":               "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [x]\n    bogus: 1\n",
		"/profiles/a/capabilities/bogus":  "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [x]\n    capabilities: {bogus: 1}\n",
		"/profiles/a/rules/0/match/bogus": "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [x]\n    rules:\n      - {id: r, effect: deny, match: {tier: read, bogus: 1}}\n",
		"/bindings/0/bogus":               "version: mcpproxy.policy/v1\nprofiles: {}\nbindings:\n  - {subject: {token: t}, profile: a, bogus: 1}\n",
	}
	for want, doc := range cases {
		_, issues := Parse([]byte(doc))
		if !hasIssue(issues, want, CodeUnknownField) {
			t.Errorf("want unknown_field at %s, got %+v", want, issues)
		}
	}
}

func TestParse_SyntaxAndTypeErrors(t *testing.T) {
	for name, doc := range map[string]string{
		"not yaml":      "version: [unclosed\n",
		"duplicate key": "version: mcpproxy.policy/v1\nversion: mcpproxy.policy/v1\nprofiles: {}\n",
		"wrong type":    "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: 5\n",
		"top is a list": "- 1\n- 2\n",
		"empty":         "",
	} {
		d, issues := Parse([]byte(doc))
		if len(issues) == 0 {
			t.Errorf("%s: want an issue, got none (doc %+v)", name, d)
		}
		for _, is := range issues {
			if is.Code == "" || is.Message == "" {
				t.Errorf("%s: issue without code or message: %+v", name, is)
			}
		}
	}
}

func TestParse_TypeErrorHasPath(t *testing.T) {
	_, issues := Parse([]byte("version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: 5\n"))
	if !hasIssue(issues, "/profiles/a/servers", CodeInvalidType) {
		t.Fatalf("got %+v", issues)
	}
}

func TestLoad_VersionAndRequires(t *testing.T) {
	_, errs, _ := Load([]byte("version: mcpproxy.policy/v9\nprofiles: {}\n"), nil)
	if !hasIssue(errs, "/version", CodeUnknownVersion) {
		t.Errorf("unknown version: %+v", errs)
	}
	_, errs, _ = Load([]byte("version: mcpproxy.policy/v1\nrequires: [quantum]\nprofiles: {}\n"), nil)
	if !hasIssue(errs, "/requires/0", CodeUnknownFeature) {
		t.Errorf("unknown requires entry: %+v", errs)
	}
	_, errs, _ = Load([]byte("version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [x]\n    rules:\n      - {id: r, effect: deny, tools: ['x:y'], args: {f: {equals: true}}}\n"), nil)
	if !hasIssue(errs, "/profiles/a/rules/0/args", CodeUnlistedFeature) {
		t.Errorf("unlisted requires entry: %+v", errs)
	}
	_, errs, _ = Load([]byte("version: mcpproxy.policy/v1\nrequires: [ask]\nprofiles:\n  a:\n    servers: [x]\n    rules:\n      - {id: r, effect: ask, tools: ['x:y']}\n"), nil)
	if !hasIssue(errs, "/requires/0", CodeUnsupportedFeature) {
		t.Errorf("listed but unimplemented feature: %+v", errs)
	}
	// Slice 6b: limit is enforced on every door.
	_, errs, _ = Load([]byte("version: mcpproxy.policy/v1\nrequires: [limit]\nprofiles:\n  a:\n    servers: [x]\n    rules:\n      - {id: r, effect: limit, tools: ['x:y'], limit: {per_minute: 1}}\n"), nil)
	if len(errs) != 0 {
		t.Errorf("limit is enforced on every door: %+v", errs)
	}
	// Slice 4b: args is enforced on every door.
	_, errs, _ = Load([]byte("version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  a:\n    servers: [x]\n    rules:\n      - {id: r, effect: deny, tools: ['x:y'], args: {f: {equals: true}}}\n"), nil)
	if len(errs) != 0 {
		t.Errorf("args is implemented: %+v", errs)
	}
}

func TestParse_SizeLimits(t *testing.T) {
	// 1 MiB.
	big := "version: mcpproxy.policy/v1\nprofiles: {}\n# " + strings.Repeat("x", MaxDocumentBytes) + "\n"
	_, issues := Parse([]byte(big))
	if !hasIssue(issues, "", CodeTooLarge) {
		t.Errorf("1 MiB: %+v", issues[:min(len(issues), 3)])
	}
	exact := "version: mcpproxy.policy/v1\nprofiles: {}\n"
	exact += "#" + strings.Repeat("x", MaxDocumentBytes-len(exact)-2) + "\n"
	if len(exact) != MaxDocumentBytes {
		t.Fatalf("fixture size %d", len(exact))
	}
	if _, issues := Parse([]byte(exact)); len(issues) != 0 {
		t.Errorf("a document of exactly 1 MiB is accepted: %+v", issues)
	}

	// 200 profiles accepted, 201 rejected.
	profiles := func(n int) string {
		var b strings.Builder
		b.WriteString("version: mcpproxy.policy/v1\nprofiles:\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "  p%d: {servers: [x]}\n", i)
		}
		return b.String()
	}
	if _, errs, _ := Load([]byte(profiles(MaxProfiles)), nil); len(errs) != 0 {
		t.Errorf("200 profiles: %+v", errs)
	}
	if _, errs, _ := Load([]byte(profiles(MaxProfiles+1)), nil); !hasIssue(errs, "/profiles", CodeTooManyProfiles) {
		t.Errorf("201 profiles: %+v", errs)
	}

	// 2,000 rules accepted, 2,001 rejected.
	rules := func(n int) string {
		var b strings.Builder
		b.WriteString("version: mcpproxy.policy/v1\nprofiles:\n")
		for i := 0; i < n; i++ {
			if i%1000 == 0 {
				fmt.Fprintf(&b, "  p%d:\n    servers: [x]\n    rules:\n", i/1000)
			}
			fmt.Fprintf(&b, "      - {id: r%d, effect: deny, tools: ['x:t%d']}\n", i, i)
		}
		return b.String()
	}
	if _, errs, _ := Load([]byte(rules(MaxRules)), nil); len(errs) != 0 {
		t.Errorf("2000 rules: %d errors, first %+v", len(errs), errs[0])
	}
	if _, errs, _ := Load([]byte(rules(MaxRules+1)), nil); !hasIssue(errs, "/profiles", CodeTooManyRules) {
		t.Errorf("2001 rules: %d errors", len(errs))
	}

	// 64 list values accepted, 65 rejected.
	list := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf("s%d", i)
		}
		return "version: mcpproxy.policy/v1\nprofiles:\n  a:\n    servers: [" + strings.Join(parts, ", ") + "]\n"
	}
	if _, errs, _ := Load([]byte(list(MaxListValues)), nil); len(errs) != 0 {
		t.Errorf("64 values: %+v", errs)
	}
	if _, errs, _ := Load([]byte(list(MaxListValues+1)), nil); !hasIssue(errs, "/profiles/a/servers", CodeTooManyValues) {
		t.Errorf("65 values: %+v", errs)
	}
}

const sampleYAML = `version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  work:
    title: "Work · Read-only"
    servers: [github, notion]
    max_tier: read
    unannotated: deny
    classify: {"github:search_code": read}
    capabilities: {code_execution: false, management_tools: false, policy: propose}
    switchable_to: []
    tool_response_limit: 0
    allow_remote: false
    rules:
      - {id: no-secret-tools, effect: deny, tools: ["github:*secret*"]}
      - id: issues-in-one-repo
        effect: allow
        tools: ["github:create_issue"]
        args:
          repo: {equals: "acme/web"}
          labels: {subset_of: [bug, docs, 3, true, null]}
          body: {max_length: 8000, optional: true}
          n: {min: 1.5}
          missing: {equals: null}
          p: {path_prefix: [/work/]}
        when: 'args.repo != ""'
  ops:
    servers: [fs]
    rules: []
bindings:
  - {subject: {token: ci-bot}, profile: work, mode: locked}
  - {subject: {client: cursor}, profile: ops, mode: switchable}
  - {subject: {anonymous: true}, profile: work}
`

const sampleJSON = `{
  "version": "mcpproxy.policy/v1",
  "requires": ["args", "cel"],
  "profiles": {
    "work": {
      "title": "Work · Read-only",
      "servers": ["github", "notion"],
      "max_tier": "read",
      "unannotated": "deny",
      "classify": {"github:search_code": "read"},
      "capabilities": {"code_execution": false, "management_tools": false, "policy": "propose"},
      "switchable_to": [],
      "tool_response_limit": 0,
      "allow_remote": false,
      "rules": [
        {"id": "no-secret-tools", "effect": "deny", "tools": ["github:*secret*"]},
        {"id": "issues-in-one-repo", "effect": "allow", "tools": ["github:create_issue"],
         "args": {
           "repo": {"equals": "acme/web"},
           "labels": {"subset_of": ["bug", "docs", 3, true, null]},
           "body": {"max_length": 8000, "optional": true},
           "n": {"min": 1.5},
           "missing": {"equals": null},
           "p": {"path_prefix": ["/work/"]}
         },
         "when": "args.repo != \"\""}
      ]
    },
    "ops": {"servers": ["fs"], "rules": []}
  },
  "bindings": [
    {"subject": {"token": "ci-bot"}, "profile": "work", "mode": "locked"},
    {"subject": {"client": "cursor"}, "profile": "ops", "mode": "switchable"},
    {"subject": {"anonymous": true}, "profile": "work"}
  ]
}`

func TestParse_YAMLAndJSONGiveTheSameStruct(t *testing.T) {
	y, yi := Parse([]byte(sampleYAML))
	j, ji := Parse([]byte(sampleJSON))
	if len(yi) != 0 || len(ji) != 0 {
		t.Fatalf("issues: yaml %+v json %+v", yi, ji)
	}
	if !reflect.DeepEqual(y, j) {
		t.Fatalf("YAML and JSON differ:\nyaml %#v\njson %#v", y, j)
	}
	// Spot checks of the fields that need care.
	w := y.Profiles["work"]
	if w.SwitchableTo == nil || len(*w.SwitchableTo) != 0 {
		t.Errorf("switchable_to: [] must be a non-nil empty list")
	}
	if w.ToolResponseLimit == nil || *w.ToolResponseLimit != 0 {
		t.Errorf("tool_response_limit: 0 must survive")
	}
	if w.AllowRemote == nil || *w.AllowRemote {
		t.Errorf("allow_remote: false must survive")
	}
	if ops := y.Profiles["ops"]; ops.Rules == nil || len(*ops.Rules) != 0 {
		t.Errorf("rules: [] must be a non-nil empty list")
	}
	args := (*w.Rules)[1].Args
	if m := args["missing"]; m.Equals == nil || m.Equals.Value != nil {
		t.Errorf("equals: null must be a present null operand, got %#v", m.Equals)
	}
	if m := args["n"]; m.Min == nil || *m.Min != 1.5 {
		t.Errorf("min: %#v", m.Min)
	}
	if m := args["labels"]; len(m.SubsetOf) != 5 || m.SubsetOf[2].Value != float64(3) {
		t.Errorf("subset_of: %#v", m.SubsetOf)
	}
}
