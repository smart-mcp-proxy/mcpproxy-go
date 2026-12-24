package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// `policy rule add --arg path=kind:value` used to keep every operand as a
// string. `--arg force=equals:true` then stored equals: "true", and a call
// with boolean force true made the matcher unevaluable, so the rule did not
// match. Boolean, number and null operands have to keep their types, and
// present / max_length have to accept the values the matcher already requires.
func TestPolicyRuleArg_KeepsJSONScalarTypes(t *testing.T) {
	rule, err := (&ruleFlags{
		id:     "no-force",
		effect: "deny",
		tools:  []string{"github:push"},
		args: []string{
			"force=equals:true",
			"n=equals:5",
			"missing=equals:null",
			"name=equals:acme",
			`quoted=equals:"true"`,
			"flag=present:true",
			"body=max_length:10",
			"ids=one_of:1,2,3",
			"path=prefix:1",
		},
	}).rule()
	require.NoError(t, err)

	assert.Equal(t, true, rule.Args["force"].Equals.Value)
	assert.Equal(t, json.Number("5"), rule.Args["n"].Equals.Value)
	require.NotNil(t, rule.Args["missing"].Equals)
	assert.Nil(t, rule.Args["missing"].Equals.Value)
	assert.Equal(t, "acme", rule.Args["name"].Equals.Value)
	assert.Equal(t, "true", rule.Args["quoted"].Equals.Value)

	require.NotNil(t, rule.Args["flag"].Present)
	assert.Equal(t, true, *rule.Args["flag"].Present)
	require.NotNil(t, rule.Args["body"].MaxLength)
	assert.Equal(t, 10, *rule.Args["body"].MaxLength)

	require.Len(t, rule.Args["ids"].OneOf, 3)
	assert.Equal(t, json.Number("1"), rule.Args["ids"].OneOf[0].Value)
	assert.Equal(t, json.Number("2"), rule.Args["ids"].OneOf[1].Value)
	assert.Equal(t, json.Number("3"), rule.Args["ids"].OneOf[2].Value)

	require.NotNil(t, rule.Args["path"].Prefix)
	assert.Equal(t, "1", *rule.Args["path"].Prefix)
}

func TestPolicyRuleArg_BooleanEqualsMatchesCall(t *testing.T) {
	rule, err := (&ruleFlags{
		id:     "no-force",
		effect: "deny",
		tools:  []string{"github:push"},
		args:   []string{"force=equals:true"},
	}).rule()
	require.NoError(t, err)

	rules := []policy.Rule{*rule}
	doc := &policy.Document{
		Version:  "mcpproxy.policy/v1",
		Requires: []string{"args"},
		Profiles: map[string]policy.Profile{
			"work": {
				Servers: []string{"github"},
				Rules:   &rules,
			},
		},
	}
	compiled, err := policy.Compile(doc, 1, "")
	require.NoError(t, err)

	got := policy.DecideCall(compiled, policy.CallInput{
		Profile: "work",
		Server:  "github",
		Tool:    "push",
		Tier:    profile.TierWrite,
		Args:    map[string]any{"force": true},
		Caller:  policy.Identity{Kind: "token", Name: "t"},
	})
	require.NotNil(t, got.Rule)
	assert.False(t, got.Admitted)
	assert.Equal(t, policy.ReasonDeniedByRule, got.Reason,
		"a boolean force argument must match equals:true; a stored string makes the deny rule unevaluable and refuses with rule_unevaluable")
	assert.Equal(t, "no-force", got.Rule.ID)
}

func TestPolicyRuleArg_RejectsMistypedKinds(t *testing.T) {
	_, err := (&ruleFlags{
		id: "bad", effect: "deny", tools: []string{"github:push"},
		args: []string{"flag=present:yes"},
	}).rule()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boolean")

	_, err = (&ruleFlags{
		id: "bad", effect: "deny", tools: []string{"github:push"},
		args: []string{"body=max_length:ten"},
	}).rule()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integer")
}

func TestPolicyRuleAdd_SendsTypedArgOperands(t *testing.T) {
	f := newPolicyFakeCore(t)
	_, err := runPolicyREST(t, "rule", "add", "work",
		"--id", "no-force", "--effect", "deny", "--tools", "github:push",
		"--arg", "force=equals:true")
	require.NoError(t, err)

	req := f.last(http.MethodPatch, "/api/v1/policy/rules")
	require.NotNil(t, req)
	var body struct {
		Ops []struct {
			Rule struct {
				Args map[string]map[string]any `json:"args"`
			} `json:"rule"`
		} `json:"ops"`
	}
	require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
	require.Len(t, body.Ops, 1)
	assert.Equal(t, true, body.Ops[0].Rule.Args["force"]["equals"],
		"the patch must send a boolean operand, got %#v", body.Ops[0].Rule.Args["force"]["equals"])
}

func TestPolicyRuleArg_RejectsBadQuotedEscape(t *testing.T) {
	_, err := (&ruleFlags{
		id: "bad", effect: "deny", tools: []string{"github:push"},
		args: []string{`name=equals:"release\q"`},
	}).rule()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quoted")
}

func TestPolicyRuleArg_QuotedCommaStaysOneListItem(t *testing.T) {
	rule, err := (&ruleFlags{
		id: "tags", effect: "deny", tools: []string{"github:push"},
		args: []string{`tag=one_of:"red,blue",green`},
	}).rule()
	require.NoError(t, err)
	require.Len(t, rule.Args["tag"].OneOf, 2)
	assert.Equal(t, "red,blue", rule.Args["tag"].OneOf[0].Value)
	assert.Equal(t, "green", rule.Args["tag"].OneOf[1].Value)
}

func TestPolicyRuleArg_KeepsNumberLiteral(t *testing.T) {
	rule, err := (&ruleFlags{
		id: "nums", effect: "deny", tools: []string{"github:push"},
		args: []string{
			"n=equals:0.10000000000000001",
			"big=equals:1e309",
		},
	}).rule()
	require.NoError(t, err)
	assert.Equal(t, json.Number("0.10000000000000001"), rule.Args["n"].Equals.Value)
	assert.Equal(t, json.Number("1e309"), rule.Args["big"].Equals.Value)

	raw, err := json.Marshal(rule.Args["n"])
	require.NoError(t, err)
	assert.Equal(t, `{"equals":0.10000000000000001}`, string(raw))
	raw, err = json.Marshal(rule.Args["big"])
	require.NoError(t, err)
	assert.Equal(t, `{"equals":1e309}`, string(raw))
}

// Text that only starts like a JSON value is still a plain string: nothing
// after the value may be dropped.
func TestPolicyRuleArg_TrailingTextKeepsTheWholeString(t *testing.T) {
	rule, err := (&ruleFlags{
		id: "trail", effect: "deny", tools: []string{"github:push"},
		args: []string{"a=equals:123]", "b=equals:true}", "c=one_of:1],2"},
	}).rule()
	require.NoError(t, err)
	assert.Equal(t, "123]", rule.Args["a"].Equals.Value)
	assert.Equal(t, "true}", rule.Args["b"].Equals.Value)
	require.Len(t, rule.Args["c"].OneOf, 2)
	assert.Equal(t, "1]", rule.Args["c"].OneOf[0].Value)
}

// A quote in the middle of a list item is an ordinary character; only a
// quote that starts an item opens a quoted item.
func TestPolicyRuleArg_QuoteInsideAnItemDoesNotJoinItems(t *testing.T) {
	rule, err := (&ruleFlags{
		id: "inch", effect: "deny", tools: []string{"github:push"},
		args: []string{`size=one_of:12",16"`},
	}).rule()
	require.NoError(t, err)
	require.Len(t, rule.Args["size"].OneOf, 2)
	assert.Equal(t, `12"`, rule.Args["size"].OneOf[0].Value)
	assert.Equal(t, `16"`, rule.Args["size"].OneOf[1].Value)
}

func TestPolicyRuleArg_RejectsBadQuotedItemAfterASpace(t *testing.T) {
	_, err := (&ruleFlags{
		id: "bad", effect: "deny", tools: []string{"github:push"},
		args: []string{`tag=one_of:green, "release\q"`},
	}).rule()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quoted")
}
