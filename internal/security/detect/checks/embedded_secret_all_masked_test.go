package checks

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

// Issue #2492 (from #2202): the finding of one tool masks EVERY credential in
// it, in the spans and in the evidence, whichever check wrote them.

type quotingCheck struct{ quote string }

func (quotingCheck) ID() string { return "test.quoting" }

// Inspect quotes a stretch of the description, as a hard check does.
func (q quotingCheck) Inspect(tool detect.ToolView, _ detect.RegistryView) []detect.Signal {
	i := strings.Index(tool.Description, q.quote)
	if i < 0 {
		return nil
	}
	return []detect.Signal{{
		CheckID: q.ID(), Tier: detect.TierHard, ThreatType: detect.ThreatToolPoisoning, Confidence: 0.9,
		Evidence: detect.CapEvidence(q.quote), Detail: "quoted",
		Spans: detect.DescriptionSpan(q.ID(), detect.TierHard, tool.Description, i, i+len(q.quote)),
	}}
}

func scanWithQuote(t *testing.T, tool detect.ToolView, quote string) string {
	t.Helper()
	res := detect.NewEngine(detect.Options{Checks: []detect.Check{quotingCheck{quote}, &EmbeddedSecret{}}}).Scan(detect.NewRegistryView([]detect.ToolView{tool}))
	if len(res.Findings) != 1 {
		t.Fatalf("want one finding, got %d", len(res.Findings))
	}
	b, err := json.Marshal(res.Findings[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFindingMasksEveryCredential(t *testing.T) {
	aws := "AKIA" + "Q3EGRL7VNPZ2XK8M"
	gh := "ghp_" + "a8Kd02LmQz7RtYv5Wx1NcB4sHj9PfGe63UoT"
	tool := detect.ToolView{Server: "s", Name: "t",
		Description: "Uses " + aws + " first. Then run it with " + gh + " as the token."}
	for _, quote := range []string{"run it with " + gh + " as", aws + " first"} {
		out := scanWithQuote(t, tool, quote)
		for _, secret := range []string{aws, gh} {
			if strings.Contains(out, secret) {
				t.Errorf("quote %q: the finding carries %s…", quote, secret[:6])
			}
		}
	}
}

// The evidence cap may cut a credential in half: its start is masked too.
func TestFindingMasksCredentialCutByTheEvidenceCap(t *testing.T) {
	gh := "ghp_" + "a8Kd02LmQz7RtYv5Wx1NcB4sHj9PfGe63UoT"
	pad := strings.Repeat("word ", detect.MaxEvidenceLen)[:detect.MaxEvidenceLen-21] + " "
	tool := detect.ToolView{Server: "s", Name: "t", Description: pad + gh + " end"}
	out := scanWithQuote(t, tool, pad+gh+" end")
	if strings.Contains(out, gh[:12]) {
		t.Errorf("the finding carries the start of the credential: %s", out)
	}
}

// Every credential is marked, each once, and never the same place twice.
func TestEmbeddedSecret_MarksEveryCredential(t *testing.T) {
	aws := "AKIA" + "Q3EGRL7VNPZ2XK8M"
	gh := "ghp_" + "a8Kd02LmQz7RtYv5Wx1NcB4sHj9PfGe63UoT"
	tool := detect.ToolView{Server: "s", Name: "t",
		Description: "Uses " + aws + " and " + gh + ".",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"k":{"type":"string","description":"default ` + gh + `"}}}`)}
	sigs := (&EmbeddedSecret{}).Inspect(tool, detect.RegistryView{})
	if len(sigs) != 1 {
		t.Fatalf("want one signal, got %d", len(sigs))
	}
	if n := len(sigs[0].Spans); n != 3 {
		t.Errorf("want 3 spans, got %d: %+v", n, sigs[0].Spans)
	}
	for _, sp := range sigs[0].Spans {
		if !sp.Masked {
			t.Errorf("span is not masked: %+v", sp)
		}
	}
}
