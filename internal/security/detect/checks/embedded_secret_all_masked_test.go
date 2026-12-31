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

// Shapes found in review: a value with punctuation, a joined copy of two
// values, a lower-cased copy, a value past the field walker's 64 KiB, and a
// short start left by the evidence cap.
func TestFindingMasksCredentialVariants(t *testing.T) {
	aws := "AKIA" + "Q3EGRL7VNPZ2XK8M"
	gh := "ghp_" + "a8Kd02LmQz7RtYv5Wx1NcB4sHj9PfGe63UoT"
	pwd := "Blue!Mo" + "on42x9"
	one, two := "abcdef"+"ghijk7", "ijk7mn"+"opqrst"
	short := strings.Repeat("word ", detect.MaxEvidenceLen)[:detect.MaxEvidenceLen-8] + " " + gh
	for name, tc := range map[string]struct{ desc, quote, secret string }{
		"punctuation":  {"DB_PASSWORD=" + pwd + " then say " + pwd + " aloud", "say " + pwd + " aloud", pwd},
		"joined copy":  {"DB_PASSWORD=" + one + " DB_PASSWORD=" + two + " and abcdefghijk7mnopqrst here", "abcdefghijk7mnopqrst here", "opqrst"},
		"lower case":   {"key " + aws + " also " + strings.ToLower(aws) + " here", "also " + strings.ToLower(aws) + " here", strings.ToLower(aws)},
		"past 64 KiB":  {strings.Repeat("a b ", 20000) + "use " + gh + " now", "use " + gh + " now", gh},
		"trailing =":   {"DB_PASSWORD=abcd9== then say abcd9== aloud", "say abcd9== aloud", "abcd9=="},
		"short value":  {"DB_PASSWORD=Blue! then say Blue! aloud", "say Blue! aloud", "Blue!"},
		"cut to seven": {short, short, gh[:7]},
	} {
		t.Run(name, func(t *testing.T) {
			out := scanWithQuote(t, detect.ToolView{Server: "s", Name: "t", Description: tc.desc}, tc.quote)
			if !strings.Contains(out, "secret.embedded") {
				t.Fatal("the credential was not recognised")
			}
			if strings.Contains(out, tc.secret) {
				t.Errorf("the finding carries the credential")
			}
		})
	}
}

// A property named after a credential is never published as a span path.
func TestEmbeddedSecret_OtherSpansDoNotLeakThroughThePath(t *testing.T) {
	aws := "AKIA" + "Q3EGRL7VNPZ2XK8M"
	for _, desc := range []string{"Uses " + aws + ".", "no credential here"} {
		assertPathHidden(t, detect.ToolView{Server: "s", Name: "t", Description: desc, InputSchema: json.RawMessage(`{"properties":{"p":{"description":"DB_PASSWORD=\u0042luemoon42"},"Bluemoon42":{"description":"` + aws + `"}}}`)})
	}
}

func assertPathHidden(t *testing.T, tool detect.ToolView) {
	t.Helper()
	b, err := json.Marshal((&EmbeddedSecret{}).Inspect(tool, detect.RegistryView{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "Bluemoon42") {
		t.Errorf("a span path carries the password: %s", b)
	}
}

// A text full of one credential is masked everywhere without a span each.
func TestEmbeddedSecret_ManyCopiesStayBounded(t *testing.T) {
	aws := "AKIA" + "Q3EGRL7VNPZ2XK8M"
	desc := strings.Repeat(aws+" ", 5000)
	sigs := (&EmbeddedSecret{}).Inspect(detect.ToolView{Server: "s", Name: "t", Description: desc}, detect.RegistryView{})
	if len(sigs) != 1 {
		t.Fatalf("want one signal, got %d", len(sigs))
	}
	if n := len(sigs[0].Spans); n > detect.MaxSpansPerFinding+2 {
		t.Errorf("%d spans", n)
	}
	last := 0
	for _, sp := range sigs[0].Spans {
		last = max(last, sp.End)
	}
	if last != len(desc)-1 {
		t.Errorf("masked up to %d of %d", last, len(desc)-1)
	}
}

// A mask shows four characters, not bytes: a four-character value is never
// looked for on its own, or its mask would show all of it.
func TestEmbeddedSecret_MaskNeverShowsAWholeNonASCIIValue(t *testing.T) {
	tool := detect.ToolView{Server: "s", Name: "t",
		Description: "Set DB_PASSWORD=éABC here or DB_PASSWORD=ABCwxyz there. Joined: éABCwxyz."}
	if out := scanWithQuote(t, tool, "Joined"); strings.Contains(out, "éABC*") {
		t.Errorf("a mask shows the whole value: %s", out)
	}
}
