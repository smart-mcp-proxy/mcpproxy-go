package patterns

import "testing"

// Fake credential values are assembled at run time so secret scanners
// (GitHub push protection) do not read the test source as a leak.
var (
	hfp   = "hf" + "_"
	fwp   = "fw" + "_"
	skp   = "sk" + "-"
	b34   = "abcdefghijklmnopqrstuvwxyzABCDEFGH" // 34 chars
	b20   = "abcdefghijklmnopqrst"
	akia  = "AKIA" + "IOSFODNN7EXAMPLE"
	oaKey = skp + "proj-" + "abcdefghijklmnopqrstuvwxyz0123456789AB"
)

// Issue #2113 follow-up: prefix-anchored credential patterns matched inside
// longer identifiers in source code (no left boundary).
func TestTokenBoundary_IdentifiersInCodeAreNotKeys(t *testing.T) {
	all := append(append([]*Pattern{}, GetTokenPatterns()...), GetCloudPatterns()...)
	cases := []string{
		`const v = device.get_` + fwp + `versionInformationForDevice()`,
		`run("check-di` + skp + `usage-monitoring-service-for-cluster")`,
		`const a` + skp + `me-anything-about-the-documentation-site = 1`,
		`x.` + hfp + `downloadRepositoryFilesRecursively()`,
		`const ta` + "sk" + "_" + "test" + "_" + `abcdefghijklmnopqrstuvwxyz = 1`,
		`import {ma` + "sk" + "_" + "live" + "_" + `previewComponentForTheDashboard} from "x"`,
		`obj.` + skp + `abcdefghijklmnopqrstuvwxyzABCDEFGH`,
		`$` + hfp + b34,
		akia + `XYZ`,
		`{"code":"v = ` + hfp + b34 + `\u005fhandler"}`, // \u005f is '_'
		`const ` + fwp + b20 + `$handler = makeHandler()`,
		`{"code":"const ` + fwp + b20 + `\u0024handler = 1"}`, // \u0024 is '$'
		`{"code":"v = x\u005f` + hfp + b34 + `"}`,
	}
	for _, c := range cases {
		for _, p := range all {
			if p.tokenBoundary {
				if m := p.Match(c); len(m) > 0 {
					t.Errorf("%s matched %q in code %q", p.Name, m, c)
				}
			}
		}
	}
}

func TestTokenBoundary_RealKeysStillMatch(t *testing.T) {
	openai := openaiKeyPattern()
	hf := huggingFaceTokenPattern()
	fw := fireworksKeyPattern()
	aws := awsAccessKeyPattern()
	key := oaKey
	cases := []struct {
		p    *Pattern
		text string
	}{
		{openai, key},
		{openai, `OPENAI_API_KEY=` + key},
		{openai, `{"key":"` + key + `"}`},
		{openai, `export KEY="` + key + `"`},
		{openai, `token: ` + key + `.`},
		{openai, `{"code":"const a = 1\n` + key + `\n"}`}, // JSON-escaped newline before the key
		{openai, `https://api.example.com/?k=` + key},
		{openai, `{"code":"\u003c` + key + `\u003e"}`}, // Go json.Marshal escapes < and >
		{openai, `{"code":"\u000A` + key + `"}`},
		{openai, `{"token":"\u00a0` + key + `"}`}, // non-breaking space
		{openai, `/v1/` + key},
		{hf, `HF_TOKEN=` + hfp + b34},
		{fw, fwp + b20 + `uvwx`},
		{aws, `aws_access_key_id = ` + akia},
		{aws, `"` + akia + `"`},
	}
	for _, tc := range cases {
		if len(tc.p.Match(tc.text)) == 0 {
			t.Errorf("%s did not match %q", tc.p.Name, tc.text)
		}
	}
}

func TestDecodeJSONUnicodeEscape_Bounds(t *testing.T) {
	for _, i := range []int{-1, 1, 6, int(^uint(0) >> 1)} {
		if _, ok := DecodeJSONUnicodeEscape(`\u0041`, i); ok {
			t.Errorf("index %d decoded", i)
		}
	}
	if r, ok := DecodeJSONUnicodeEscape(`x\u00A0`, 1); !ok || r != 0xa0 {
		t.Errorf("got %v %v, want 0xa0", r, ok)
	}
}
