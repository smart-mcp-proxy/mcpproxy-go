package policy

import (
	"encoding/json"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 FR-022 / T085: the rules that apply to a tool, for describe_tool
// and the effective-tools view: id, effect, matchers and `when` text.
func TestApplicableRules(t *testing.T) {
	c := mustCompile(t, decideDoc)
	ids := func(rs []ApplicableRule) []string {
		out := []string{}
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}

	got := ApplicableRules(c, "ops", "github", "push", profile.TierWrite)
	if want := []string{"no-force-push", "writes-need-a-reason"}; !equalStrings(ids(got), want) {
		t.Fatalf("github:push rules %v, want %v", ids(got), want)
	}
	raw, _ := json.Marshal(got[0])
	if string(raw) != `{"id":"no-force-push","effect":"deny","tools":["github:push"],"args":{"force":{"equals":true}}}` {
		t.Fatalf("rule view %s", raw)
	}
	if got[1].Match == nil || got[1].Match.Tier != "write" {
		t.Fatalf("tier rule view %+v", got[1])
	}

	got = ApplicableRules(c, "ops", "stripe", "refund", profile.TierRead)
	if want := []string{"big-refunds", "refunds"}; !equalStrings(ids(got), want) {
		t.Fatalf("stripe:refund rules %v, want %v", ids(got), want)
	}
	for _, r := range got {
		if r.ID == "big-refunds" && r.When != "args.amount > 500" {
			t.Fatalf("when text %q", r.When)
		}
	}
	// A read tool is not selected by the write-tier rule.
	if got := ApplicableRules(c, "ops", "github", "list_issues", profile.TierRead); len(got) != 0 {
		t.Fatalf("read tool rules %v", ids(got))
	}
	if got := ApplicableRules(c, "missing", "github", "push", profile.TierWrite); got != nil {
		t.Fatalf("unknown profile: %v", got)
	}
	if got := ApplicableRules(nil, "ops", "github", "push", profile.TierWrite); got != nil {
		t.Fatal("nil compiled")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
