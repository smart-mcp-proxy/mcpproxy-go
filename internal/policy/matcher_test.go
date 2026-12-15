package policy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// matcherCase is one row of testdata/argument_matcher_cases.json, the table
// every dispatching door is tested against (T076, FR-014).
type matcherCase struct {
	Name    string          `json:"name"`
	Path    string          `json:"path"`
	Matcher json.RawMessage `json:"matcher"`
	// Args are decoded twice, as float64 numbers and with UseNumber, and
	// both must give Want.
	Args json.RawMessage `json:"args"`
	// RawArgs are decoded only with UseNumber: spellings a float64 decode
	// cannot keep (2^53 + 1, 1e999999).
	RawArgs string `json:"raw_args"`
	// LongPath builds {"path": "/" + "a" * (LongPath-1)}.
	LongPath int    `json:"long_path"`
	Want     string `json:"want"`
}

func loadMatcherCases(t testing.TB) []matcherCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "argument_matcher_cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []matcherCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) < 100 {
		t.Fatalf("matcher case table has %d cases; it should cover every kind", len(file.Cases))
	}
	return file.Cases
}

func decodeArgs(t *testing.T, raw []byte, useNumber bool) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if useNumber {
		dec.UseNumber()
	}
	var args map[string]any
	if err := dec.Decode(&args); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return args
}

func TestMatcherCaseTable(t *testing.T) {
	kindsSeen := map[string]map[Outcome]bool{}
	for _, tc := range loadMatcherCases(t) {
		t.Run(tc.Name, func(t *testing.T) {
			var m Matcher
			if err := json.Unmarshal(tc.Matcher, &m); err != nil {
				t.Fatalf("matcher: %v", err)
			}
			if len(m.Kinds()) != 1 {
				t.Fatalf("case must hold exactly one kind, got %v", m.Kinds())
			}
			cm, err := compileMatcher(tc.Path, m)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			want, ok := parseOutcome(tc.Want)
			if !ok {
				t.Fatalf("bad want %q", tc.Want)
			}
			var variants []map[string]any
			switch {
			case tc.LongPath > 0:
				variants = append(variants, map[string]any{"path": "/" + strings.Repeat("a", tc.LongPath-1)})
			case tc.RawArgs != "":
				variants = append(variants, decodeArgs(t, []byte(tc.RawArgs), true))
			default:
				variants = append(variants, decodeArgs(t, tc.Args, false), decodeArgs(t, tc.Args, true))
			}
			for i, args := range variants {
				got := newArgEval(args).eval(cm)
				if got != want {
					t.Errorf("variant %d: got %s, want %s", i, got, want)
				}
			}
			kind := m.Kinds()[0]
			if kindsSeen[kind] == nil {
				kindsSeen[kind] = map[Outcome]bool{}
			}
			kindsSeen[kind][want] = true
		})
	}
	// Every kind is covered for every result it can give.
	for _, kind := range MatcherKinds() {
		want := []Outcome{Holds, Fails, Unevaluable}
		if kind == "present" {
			want = []Outcome{Holds, Fails}
		}
		for _, o := range want {
			if !kindsSeen[kind][o] && kind != "forbid" {
				t.Errorf("case table has no %s case for kind %s", o, kind)
			}
		}
	}
	if !kindsSeen["forbid"][Holds] || !kindsSeen["forbid"][Fails] || !kindsSeen["forbid"][Unevaluable] {
		t.Errorf("case table must cover forbid holds, fails and unevaluable (through an array)")
	}
}

// TestMatcherBudget pins the Spec 127 per-call evaluation budget: at most
// 10,000 visited nodes and 1 MiB of examined string bytes, refusing
// (unevaluable) when it runs out.
func TestMatcherBudget(t *testing.T) {
	big := strings.Repeat("a", maxBudgetBytes)
	t.Run("string at the byte budget", func(t *testing.T) {
		cm := mustMatcher(t, "s", Matcher{Prefix: strPtr("a")})
		if got := newArgEval(map[string]any{"s": big}).eval(cm); got != Holds {
			t.Fatalf("got %s, want holds", got)
		}
	})
	t.Run("string over the byte budget", func(t *testing.T) {
		cm := mustMatcher(t, "s", Matcher{Prefix: strPtr("a")})
		if got := newArgEval(map[string]any{"s": big + "a"}).eval(cm); got != Unevaluable {
			t.Fatalf("got %s, want unevaluable", got)
		}
	})
	t.Run("wide array", func(t *testing.T) {
		wide := make([]any, maxBudgetNodes+1)
		for i := range wide {
			wide[i] = "bug"
		}
		cm := mustMatcher(t, "labels", Matcher{SubsetOf: []Scalar{{Value: "bug"}}})
		if got := newArgEval(map[string]any{"labels": wide}).eval(cm); got != Unevaluable {
			t.Fatalf("got %s, want unevaluable", got)
		}
	})
	t.Run("strings inside a wide array share the byte budget", func(t *testing.T) {
		half := strings.Repeat("b", maxBudgetBytes/2+1)
		cm := mustMatcher(t, "labels", Matcher{SubsetOf: []Scalar{{Value: half}}})
		if got := newArgEval(map[string]any{"labels": []any{half, half}}).eval(cm); got != Unevaluable {
			t.Fatalf("got %s, want unevaluable", got)
		}
	})
	t.Run("a path is charged once however many matchers read it", func(t *testing.T) {
		almost := strings.Repeat("a", maxBudgetBytes-10)
		e := newArgEval(map[string]any{"s": almost})
		for i := 0; i < 50; i++ {
			cm := mustMatcher(t, "s", Matcher{Prefix: strPtr("a")})
			if got := e.eval(cm); got != Holds {
				t.Fatalf("matcher %d: got %s, want holds (duplicate matchers must not add cost)", i, got)
			}
		}
	})
	t.Run("budget spent by one path makes the next unevaluable", func(t *testing.T) {
		e := newArgEval(map[string]any{"s": big, "t": "x"})
		if got := e.eval(mustMatcher(t, "s", Matcher{Prefix: strPtr("a")})); got != Holds {
			t.Fatalf("first path: got %s", got)
		}
		if got := e.eval(mustMatcher(t, "t", Matcher{Equals: &Scalar{Value: "x"}})); got != Unevaluable {
			t.Fatalf("second path after the budget is spent: got %s, want unevaluable", got)
		}
	})
	t.Run("prepared: over the budget makes every path unevaluable, in any order", func(t *testing.T) {
		for _, order := range [][]string{{"s", "t"}, {"t", "s"}} {
			e := newArgEval(map[string]any{"s": big, "t": "x"})
			e.prepare(order, false)
			for _, p := range order {
				if got := e.eval(mustMatcher(t, p, Matcher{Prefix: strPtr("")})); got != Unevaluable {
					t.Fatalf("order %v, path %s: got %s, want unevaluable", order, p, got)
				}
			}
		}
	})
	t.Run("prepared whole tree counts object keys", func(t *testing.T) {
		e := newArgEval(map[string]any{strings.Repeat("k", maxBudgetBytes+1): true})
		if e.chargeWhole() {
			t.Fatal("a 1 MiB key fit the budget")
		}
	})
	t.Run("unrelated large arguments cost nothing", func(t *testing.T) {
		e := newArgEval(map[string]any{"blob": big + big, "force": true})
		if got := e.eval(mustMatcher(t, "force", Matcher{Equals: &Scalar{Value: true}})); got != Holds {
			t.Fatalf("got %s, want holds", got)
		}
	})
}

// TestMatcherCompileRejectsWhatValidateRejects: compileMatcher is the
// run-time twin of the validator and refuses the same shapes, so a matcher
// that slipped past validation can never compile to "always holds".
func TestMatcherCompileRejects(t *testing.T) {
	for name, m := range map[string]Matcher{
		"no kind":        {},
		"two kinds":      {Prefix: strPtr("a"), Suffix: strPtr("b")},
		"bad regex":      {Matches: strPtr("(")},
		"relative path":  {PathPrefix: []string{"work"}},
		"empty path set": {PathPrefix: []string{}},
	} {
		if _, err := compileMatcher("x", m); err == nil {
			t.Errorf("%s: compileMatcher accepted it", name)
		}
	}
	if _, err := compileMatcher("a..b", Matcher{Prefix: strPtr("a")}); err == nil {
		t.Error("empty path segment accepted")
	}
}

func mustMatcher(t testing.TB, path string, m Matcher) *compiledMatcher {
	t.Helper()
	cm, err := compileMatcher(path, m)
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

func strPtr(s string) *string { return &s }

func parseOutcome(s string) (Outcome, bool) {
	switch s {
	case "holds":
		return Holds, true
	case "fails":
		return Fails, true
	case "unevaluable":
		return Unevaluable, true
	}
	return Unevaluable, false
}

// TestMatcherBudget_PathsNeverCostMoreThanTheTree: absent keys are not
// charged, so a set of paths costs at most what the whole tree costs.
func TestMatcherBudget_PathsNeverCostMoreThanTheTree(t *testing.T) {
	items := make([]any, maxBudgetNodes-2)
	for i := range items {
		items[i] = 1
	}
	args := map[string]any{"items": items}
	whole := newArgEval(args)
	if !whole.chargeWhole() {
		t.Fatal("setup: the whole tree must fit")
	}
	e := newArgEval(args)
	e.prepare([]string{"items", "x", "y", "z.w"}, false)
	if e.spent || e.nodes > whole.nodes {
		t.Fatalf("paths cost %d nodes (spent=%v), the whole tree %d", e.nodes, e.spent, whole.nodes)
	}
	e.prepare([]string{"items", "q"}, true)
	if e.spent || e.nodes != whole.nodes {
		t.Fatalf("after the whole tree: %d nodes, want %d", e.nodes, whole.nodes)
	}
}
