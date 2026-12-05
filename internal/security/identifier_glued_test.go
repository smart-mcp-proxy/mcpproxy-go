package security

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/patterns"
)

// Follow-up to issue #2113: the prefix-anchored credential patterns (fw_,
// hf_, sk-, sk_live_, AKIA, AIza, …) have no left boundary, so identifiers in
// code_execution source were reported as API keys in the activity record.
// The reporting path (Detector.Scan) keeps the detection — callers such as the
// credential input screen rely on Detected staying fail-closed — but marks a
// match that continues an identifier as is_likely_example. Masking
// (MaskText / Redact) is unchanged and still replaces a glued key.
//
// Every key-shaped value below is assembled at run time so the source file
// never holds a literal that secret scanners would flag.

// scanTypeOf scans content as an argument payload and returns the detection
// of the given type, or nil.
func scanTypeOf(t *testing.T, content, typ string) *Detection {
	t.Helper()
	r := NewDetector(nil).Scan(content, "")
	for i := range r.Detections {
		if r.Detections[i].Type == typ {
			return &r.Detections[i]
		}
	}
	return nil
}

// codeArgs wraps source code the way code_execution arguments reach Scan.
func codeArgs(t *testing.T, code string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestScan_IdentifierGluedPrefixIsLikelyExample(t *testing.T) {
	cases := []struct {
		name, code, typ string
	}{
		{"fireworks method", `device.get_` + "fw" + `_versionInformationForDevice()`, "fireworks_key"},
		{"openai in kebab string", `const s = "check-di` + "sk" + `-usage-monitoring-service-for-cluster"`, "openai_key"},
		{"huggingface member call", `x.` + "hf" + `_downloadRepositoryFilesRecursively()`, "huggingface_token"},
		{"stripe identifier", `const ma` + "sk_live" + `_previewComponentForTheDashboard = 1`, "stripe_key"},
		{"aws after identifier", `const x = myAK` + "IA" + strings.Repeat("Q", 16) + `;`, "aws_access_key"},
		{"google after dollar", `$AI` + "za" + strings.Repeat("b", 35), "gcp_api_key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, content := range []string{tc.code, codeArgs(t, tc.code)} {
				det := scanTypeOf(t, content, tc.typ)
				if det == nil {
					t.Fatalf("expected a %s detection to be kept for %q", tc.typ, content)
				}
				if !det.IsLikelyExample {
					t.Errorf("%s in %q: identifier-glued match must be marked is_likely_example", tc.typ, content)
				}
			}
		})
	}
}

func TestScan_DelimitedPrefixIsReal(t *testing.T) {
	fw := "fw" + "_" + strings.Repeat("Ab3", 8)
	hf := "hf" + "_" + strings.Repeat("aB1", 11) + "x"
	oai := "sk" + "-proj-" + strings.Repeat("aB3d", 9)
	cases := []struct {
		name, content, typ string
	}{
		{"space", "key " + fw, "fireworks_key"},
		{"quote in JSON", codeArgs(t, `k = "`+fw+`"`), "fireworks_key"},
		{"equals", "FIREWORKS_API_KEY=" + fw, "fireworks_key"},
		{"start of content", hf, "huggingface_token"},
		{"json newline escape", codeArgs(t, "line\n"+hf), "huggingface_token"},
		{"json tab escape", codeArgs(t, "k:\t"+oai), "openai_key"},
		{"json backspace escape", codeArgs(t, "line\b"+hf), "huggingface_token"},
		{"json form feed escape", codeArgs(t, "line\f"+hf), "huggingface_token"},
		{"unicode escape of a delimiter", `{"k":"a\u0020` + oai + `"}`, "openai_key"},
		{"colon", "token:" + oai, "openai_key"},
		{"dash", "x-" + oai, "openai_key"},
		{"period ending a sentence", "Key: . " + oai, "openai_key"},
		{"escaped delimiter before a period", `{"k":"line\b.` + hf + `"}`, "huggingface_token"},
		{"unicode space before a period", `{"k":"a\u0020.` + hf + `"}`, "huggingface_token"},
		{"newline before a period", codeArgs(t, "line\n."+hf), "huggingface_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			det := scanTypeOf(t, tc.content, tc.typ)
			if det == nil {
				t.Fatalf("expected a %s detection for %q", tc.typ, tc.content)
			}
			if det.IsLikelyExample {
				t.Errorf("%s in %q: a delimited key must not be marked as an example", tc.typ, tc.content)
			}
		})
	}
}

// A unicode escape that decodes to an identifier character glues the key just
// like the raw character would.
func TestScan_UnicodeEscapedIdentifierCharGlues(t *testing.T) {
	content := `{"k":"x\u0061` + "hf" + `_downloadRepositoryFilesRecursively"}`
	det := scanTypeOf(t, content, "huggingface_token")
	if det == nil || !det.IsLikelyExample {
		t.Fatalf("expected an is_likely_example huggingface_token detection, got %+v", det)
	}
}

// A real key anywhere in the payload wins over an identifier-glued match of
// the same pattern, whichever comes first.
func TestScan_RealMatchWinsOverGluedMatch(t *testing.T) {
	glued := `x.` + "hf" + `_downloadRepositoryFilesRecursively()`
	real := "hf" + "_" + strings.Repeat("aB1", 11) + "x"
	for _, content := range []string{glued + " " + real, real + " " + glued} {
		det := scanTypeOf(t, content, "huggingface_token")
		if det == nil {
			t.Fatalf("expected a detection for %q", content)
		}
		if det.IsLikelyExample {
			t.Errorf("%q: real key must not be hidden behind an earlier glued match", content)
		}
	}
}

// A word that ends in the prefix must not hide a real key glued right after
// it: the non-overlapping regex match starts inside the word.
func TestScan_KeyAfterWordEndingInPrefixIsReal(t *testing.T) {
	key := "sk" + "-proj-" + strings.Repeat("aB3d", 9)
	content := `{"note":"ri` + "sk-" + key + `"}`
	det := scanTypeOf(t, content, "openai_key")
	if det == nil {
		t.Fatalf("expected an openai_key detection for %q", content)
	}
	if det.IsLikelyExample {
		t.Errorf("%q: a key after a word ending in the prefix must be reported as real", content)
	}
}

// A fixed-width key whose first bytes a glued match consumed is still found:
// the re-search looks past the glued match's end.
func TestScan_FixedWidthKeyOverlappingGluedMatchIsReal(t *testing.T) {
	content := "xAI" + "za" + strings.Repeat("A", 29) + "-AI" + "za" + strings.Repeat("B", 35)
	det := scanTypeOf(t, content, "gcp_api_key")
	if det == nil || det.IsLikelyExample {
		t.Fatalf("expected a real gcp_api_key detection for %q, got %+v", content, det)
	}
}

// Several glued prefix starts before a delimited key: the key is real, and a
// run of glued starts longer than the retry bound is reported as real too.
func TestScan_ManyGluedStartsBeforeKey(t *testing.T) {
	tail := "--" + "sk" + "-proj-" + strings.Repeat("A", 32)
	for _, n := range []int{4, 8, 20} {
		content := "x" + strings.Repeat("sk-a", n) + tail
		det := scanTypeOf(t, content, "openai_key")
		if det == nil || det.IsLikelyExample {
			t.Errorf("n=%d: expected a real openai_key detection for %q, got %+v", n, content, det)
		}
	}
}

// Fail-closed callers are unaffected: the glued match is still Detected, and
// masking still replaces a key glued to other text.
func TestIdentifierGlued_FailClosedPathsUnchanged(t *testing.T) {
	d := NewDetector(nil)
	glued := `x.` + "hf" + `_downloadRepositoryFilesRecursively()`
	if r := d.Scan(glued, ""); !r.Detected {
		t.Errorf("Scan must still report Detected for %q", glued)
	}

	key := "sk" + "-proj-" + strings.Repeat("aB3d", 9)
	gluedKey := "prefix" + key
	masked, changed := d.MaskText(gluedKey)
	if !changed || strings.Contains(masked, key) {
		t.Errorf("MaskText must still mask a key glued to text, got %q", masked)
	}
	redacted, _ := d.Redact(gluedKey)
	if strings.Contains(redacted, key) {
		t.Errorf("Redact must still redact a key glued to text, got %q", redacted)
	}
}

// Every built-in pattern whose regex begins with a fixed literal credential
// prefix opts into the reporting boundary; patterns that start with a
// key-name context (mistral …, bearer …) or a structure (PEM, URLs) do not.
func TestIdentifierBoundary_PrefixAnchoredPatterns(t *testing.T) {
	want := map[string]bool{
		"aws_access_key": true, "gcp_api_key": true,
		"mcp_agent_token": true, "github_pat": true, "github_oauth": true,
		"github_app": true, "github_refresh": true, "gitlab_pat": true,
		"stripe_key": true, "slack_token": true, "sendgrid_key": true,
		"openai_key": true, "anthropic_key": true, "google_ai_key": true,
		"xai_key": true, "groq_key": true, "huggingface_token": true,
		"huggingface_org_token": true, "replicate_key": true, "perplexity_key": true,
		"fireworks_key": true, "anyscale_key": true,
	}
	var all []*patterns.Pattern
	all = append(all, patterns.GetCloudPatterns()...)
	all = append(all, patterns.GetTokenPatterns()...)
	all = append(all, patterns.GetKeyPatterns()...)
	all = append(all, patterns.GetDatabasePatterns()...)
	all = append(all, patterns.GetCreditCardPatterns()...)
	seen := map[string]bool{}
	for _, p := range all {
		seen[p.Name] = true
		if got := p.IdentifierBoundary(); got != want[p.Name] {
			t.Errorf("%s: IdentifierBoundary() = %v, want %v", p.Name, got, want[p.Name])
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("expected built-in pattern %q not found (renamed?)", name)
		}
	}
}
