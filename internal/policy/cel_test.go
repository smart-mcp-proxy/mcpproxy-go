package policy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

func celInput(args map[string]any) CallInput {
	yes := true
	return CallInput{
		Profile:     "ops",
		Server:      "github",
		Tool:        "push",
		Tier:        profile.TierWrite,
		Annotations: ToolHints{DestructiveHint: &yes},
		Args:        args,
		Caller:      Identity{Kind: "token", Name: "ci-bot"},
	}
}

func evalCEL(t *testing.T, expr string, in CallInput) Outcome {
	t.Helper()
	p, err := compileCEL(expr)
	if err != nil {
		t.Fatalf("compile %q: %v", expr, err)
	}
	return p.eval(newCallEval(in, profile.TierWrite))
}

// TestCEL_TypeCheckedAtValidation is T077: every expression is type-checked
// and cost-estimated when compiled; non-boolean results, unknown variables
// and functions (no clock) are rejected.
func TestCEL_TypeCheckedAtValidation(t *testing.T) {
	for _, expr := range []string{
		"args.amount > 500",
		"has(args.force) && args.force == true",
		`profile == "ops"`,
		`subject.kind == "token" && subject.name == "ci-bot"`,
		`tool.server == "github" && tool.name == "push" && tool.tier == "write"`,
		"tool.annotations.destructive_hint == true",
		`!(args.currency in ["usd", "eur"])`,
		`args.labels.all(l, l in ["bug", "docs"])`,
		`args.path.startsWith("/tmp/")`,
		`args.name.matches("^[a-z]+$")`,
	} {
		if _, err := compileCEL(expr); err != nil {
			t.Errorf("%q: rejected: %v", expr, err)
		}
	}
	for expr, why := range map[string]string{
		"args.force": "dyn, not boolean",
		"1 + 1":      "int, not boolean",
		`"yes"`:      "string, not boolean",
		"args.x ==":  "syntax",
		"now() > 1":  "no clock",
		`timestamp("2026-01-01T00:00:00Z") < now`: "no clock variable",
		"request.x == 1":    "unknown variable",
		"env.HOME == \"/\"": "unknown variable",
		`profile == 1`:      "profile is a string",
		`subject == "x"`:    "subject is an object",
		`args.x.customFn()`: "no custom functions",
		`[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25].map(a, [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25].map(b, [0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25].map(c, a + b + c))).size() > 0`: "static cost bound",
	} {
		if _, err := compileCEL(expr); err == nil {
			t.Errorf("%q accepted; want rejected (%s)", expr, why)
		}
	}
	if _, err := compileCEL(strings.Repeat(" ", MaxCELLength) + "true"); err == nil {
		t.Error("expression over the length limit accepted")
	}
}

func TestCEL_Evaluation(t *testing.T) {
	cases := []struct {
		name string
		expr string
		args string
		want Outcome
	}{
		{"holds", "args.amount > 500", `{"amount": 501}`, Holds},
		{"fails", "args.amount > 500", `{"amount": 10}`, Fails},
		{"int against double", "args.amount > 500", `{"amount": 500.5}`, Holds},
		{"double equals int", "args.n == 1", `{"n": 1.0}`, Holds},
		{"missing field is unevaluable", "args.amount > 500", `{}`, Unevaluable},
		{"no arguments at all", "args.amount > 500", `null`, Unevaluable},
		{"has() on a missing field", "has(args.force)", `{}`, Fails},
		{"has() on a present field", "has(args.force)", `{"force": false}`, Holds},
		{"type mismatch is unevaluable", "args.amount > 500", `{"amount": "lots"}`, Unevaluable},
		{"nested field", "args.options.force == true", `{"options": {"force": true}}`, Holds},
		{"list membership", `!(args.currency in ["usd", "eur"])`, `{"currency": "gbp"}`, Holds},
		{"comprehension", `args.labels.all(l, l in ["bug", "docs"])`, `{"labels": ["bug", "x"]}`, Fails},
		{"profile variable", `profile == "ops"`, `{}`, Holds},
		{"subject variable", `subject.kind == "token" && subject.name == "ci-bot"`, `{}`, Holds},
		{"tool variable", `tool.server == "github" && tool.name == "push" && tool.tier == "write"`, `{}`, Holds},
		{"reviewed hint", "tool.annotations.destructive_hint == true", `{}`, Holds},
		{"unset hint is unevaluable", "tool.annotations.read_only_hint == false", `{}`, Unevaluable},
		{"has() on an unset hint", "has(tool.annotations.read_only_hint)", `{}`, Fails},
		{"division by zero is unevaluable", "args.n / 0 == 1", `{"n": 1}`, Unevaluable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
				t.Fatal(err)
			}
			if got := evalCEL(t, tc.expr, celInput(args)); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestCEL_JSONNumbers: a door that decodes arguments with UseNumber (to
// keep them lossless for matchers) gives CEL the same values.
func TestCEL_JSONNumbers(t *testing.T) {
	in := celInput(map[string]any{"amount": json.Number("501"), "rate": json.Number("0.5")})
	if got := evalCEL(t, "args.amount > 500 && args.rate < 1.0", in); got != Holds {
		t.Fatalf("got %s, want holds", got)
	}
	// An unreadable number anywhere makes every condition unevaluable (an
	// error value inside a list could be swallowed by list equality).
	in = celInput(map[string]any{"amount": json.Number("501"), "ids": []any{json.Number("1e999999")}})
	for _, expr := range []string{"args.amount > 500", "args.ids == [42]"} {
		if got := evalCEL(t, expr, in); got != Unevaluable {
			t.Fatalf("%q with an unreadable number: got %s, want unevaluable", expr, got)
		}
	}
	in = celInput(map[string]any{"ids": []any{json.Number("9007199254740993")}})
	if got := evalCEL(t, "args.ids == [42]", in); got != Unevaluable {
		t.Fatalf("list holding an integer past 2^53: got %s, want unevaluable", got)
	}
}

// TestCEL_CostLimit: an expression that would run past the run-time cost
// limit is unevaluable, never true or false.
func TestCEL_CostLimit(t *testing.T) {
	items := make([]any, 400)
	for i := range items {
		items[i] = float64(i)
	}
	in := celInput(map[string]any{"items": items})
	if got := evalCEL(t, "args.items.all(a, args.items.all(b, a + b >= 0.0))", in); got != Unevaluable {
		t.Fatalf("got %s, want unevaluable (cost limit)", got)
	}
	// The same expression over a small list completes.
	in = celInput(map[string]any{"items": []any{1.0, 2.0}})
	if got := evalCEL(t, "args.items.all(a, args.items.all(b, a + b >= 0.0))", in); got != Holds {
		t.Fatalf("small list: got %s, want holds", got)
	}
}

// TestCEL_ReadsIdentity: FR-018 (iii) needs to know whether a condition
// reads `subject` or `profile`.
func TestCEL_ReadsIdentity(t *testing.T) {
	for expr, want := range map[string]bool{
		"args.amount > 500":                false,
		`args.profile == "x"`:              false,
		`tool.name == "push"`:              false,
		`profile == "ops"`:                 true,
		`subject.kind == "anonymous"`:      true,
		`args.x == 1 || has(subject.name)`: true,
		// Conservative: a comprehension variable named like an identity
		// variable counts as reading it (fail closed for the guard).
		`[1].exists(profile, profile == 1)`: true,
	} {
		p, err := compileCEL(expr)
		if err != nil {
			t.Fatalf("%q: %v", expr, err)
		}
		if p.readsIdentity != want {
			t.Errorf("%q: readsIdentity = %v, want %v", expr, p.readsIdentity, want)
		}
	}
}

// TestCEL_NumbersFollowTheValue: a whole number reaches CEL as an int and
// any other number as a double, whichever decoder the door used; a number
// that is not exactly what its spelling names is unevaluable, never rounded.
func TestCEL_NumbersFollowTheValue(t *testing.T) {
	for name, v := range map[string]any{"float64": float64(499), "json.Number": json.Number("499"), "int": 499} {
		in := celInput(map[string]any{"amount": v})
		if got := evalCEL(t, "args.amount + 1 <= 500", in); got != Holds {
			t.Errorf("%s: arithmetic got %s, want holds", name, got)
		}
		if got := evalCEL(t, "args.amount == 499.0", in); got != Holds {
			t.Errorf("%s: equality with a double literal got %s, want holds", name, got)
		}
	}
	for name, v := range map[string]any{"float64": float64(0), "json.Number": json.Number("0")} {
		in := celInput(map[string]any{"total": json.Number("1"), "count": v})
		if got := evalCEL(t, "args.total / args.count > 0", in); got != Unevaluable {
			t.Errorf("%s: division by zero got %s, want unevaluable", name, got)
		}
	}
	for name, v := range map[string]any{"rounded decimal": json.Number("500.00000000000001"), "float64 past 2^53": float64(1 << 54)} {
		in := celInput(map[string]any{"amount": v})
		if got := evalCEL(t, "args.amount > 500.0", in); got != Unevaluable {
			t.Errorf("%s: got %s, want unevaluable", name, got)
		}
	}
	in := celInput(map[string]any{"id": json.Number("9007199254740993")})
	for _, expr := range []string{"args.id == 9007199254740991", "args.id == (4503599627370496.0 * 2.0)", "args.id == double(9007199254740991)"} {
		if got := evalCEL(t, expr, in); got != Unevaluable {
			t.Errorf("%q with an integer past 2^53: got %s, want unevaluable", expr, got)
		}
	}
	in = celInput(map[string]any{"id": json.Number("9007199254740991"), "base": json.Number("9007199254740991")})
	if got := evalCEL(t, "args.id == 9007199254740991", in); got != Holds {
		t.Errorf("largest exact integer: got %s, want holds", got)
	}
	if got := evalCEL(t, "args.base + 2 >= (4503599627370496.0 * 2.0)", in); got != Unevaluable {
		t.Errorf("computed integer past 2^53: got %s, want unevaluable", got)
	}
	if _, err := compileCEL("args.id == 9007199254740993"); err == nil {
		t.Error("integer literal past 2^53 accepted")
	}
	if got := evalCEL(t, "uint(args.base) + 2u >= (4503599627370496.0 * 2.0)", in); got != Unevaluable {
		t.Errorf("computed unsigned past 2^53: got %s, want unevaluable", got)
	}
	if _, err := compileCEL("uint(args.id) == 9007199254740993u"); err == nil {
		t.Error("unsigned literal past 2^53 accepted")
	}
	in = celInput(map[string]any{"rate": json.Number("0.1")})
	if got := evalCEL(t, "args.rate == 0.1", in); got != Holds {
		t.Errorf("0.1: got %s, want holds", got)
	}
}

// TestCEL_RegexPatternMustBeLiteral: a pattern from the arguments would be
// compiled per call outside the cost limit.
func TestCEL_RegexPatternMustBeLiteral(t *testing.T) {
	for _, expr := range []string{`args.s.matches(args.p)`, `matches(args.s, args.p)`, `args.s.matches("^" + args.p)`, `args.s.matches("(")`} {
		if _, err := compileCEL(expr); err == nil {
			t.Errorf("%q accepted; want rejected", expr)
		}
	}
	for _, expr := range []string{`args.s.matches("^a+$")`, `matches(args.s, "^a")`} {
		if _, err := compileCEL(expr); err != nil {
			t.Errorf("%q rejected: %v", expr, err)
		}
	}
}

// TestCEL_NonFiniteArithmeticIsUnevaluable: double division by zero and
// overflow are errors, never an infinity that satisfies a comparison; a
// double literal at or past 2^53 is refused when compiled.
func TestCEL_NonFiniteArithmeticIsUnevaluable(t *testing.T) {
	in := celInput(map[string]any{"total": 0.5, "count": float64(0), "amount": 0.5, "big": 4503599627370495.5})
	for _, expr := range []string{
		"args.total / double(args.count) > 0.0",
		"args.amount / 0.0 > 100.0",
		"args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big * args.big > 0.0",
		"!(args.amount / 0.0 < 1.0)",
	} {
		if got := evalCEL(t, expr, in); got != Unevaluable {
			t.Errorf("%q: got %s, want unevaluable", expr, got)
		}
	}
	if got := evalCEL(t, "args.total / 0.25 == 2.0", in); got != Holds {
		t.Errorf("ordinary division: got %s, want holds", got)
	}
	if _, err := compileCEL("args.id == 9007199254740992.0"); err == nil {
		t.Error("double literal at 2^53 accepted")
	}
}
