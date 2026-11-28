package toollisting

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// ---- FR-002: titles -------------------------------------------------------

func TestNormalizeTitle(t *testing.T) {
	long := strings.Repeat("é", MaxTitleRunes) // runes, not bytes
	cases := []struct {
		name        string
		raw         string
		tool        string
		want        string
		wantReason  string
		wantPreview string
	}{
		{name: "absent", raw: "", tool: "t", want: ""},
		{name: "plain", raw: "Create issue", tool: "create_issue", want: "Create issue"},
		{name: "outer spaces trimmed", raw: "  Create issue  ", tool: "x", want: "Create issue"},
		{name: "inner spaces kept", raw: "Create  issue", tool: "x", want: "Create  issue"},
		{name: "only spaces is absent", raw: "    ", tool: "x", want: ""},
		{name: "equal to raw name is absent", raw: "create_issue", tool: "create_issue", want: ""},
		{name: "equal to raw name after trim is absent", raw: " create_issue ", tool: "create_issue", want: ""},
		{name: "case differs from name is kept", raw: "Create_Issue", tool: "create_issue", want: "Create_Issue"},
		{name: "exactly 256 runes", raw: long, tool: "x", want: long},
		{name: "257 runes too long", raw: long + "a", tool: "x", wantReason: ReasonTooLong, wantPreview: strings.Repeat("é", MaxPreviewRunes)},
		{name: "spaces do not count after trim", raw: " " + long + " ", tool: "x", want: long},
		{name: "leading tab invalid, not trimmed", raw: "\tTitle", tool: "x", wantReason: ReasonControlChar, wantPreview: `\u{0009}Title`},
		{name: "trailing LF invalid", raw: "Title\n", tool: "x", wantReason: ReasonControlChar, wantPreview: `Title\u{000A}`},
		{name: "CR inside", raw: "a\rb", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{000D}b`},
		{name: "DEL", raw: "a\x7fb", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{007F}b`},
		{name: "C1 control", raw: "a\u0085b", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{0085}b`},
		{name: "line separator", raw: "a\u2028b", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{2028}b`},
		{name: "paragraph separator", raw: "a\u2029b", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{2029}b`},
		{name: "RLO", raw: "Create \u202Eeussi", tool: "x", wantReason: ReasonBidiControl, wantPreview: `Create \u{202E}eussi`},
		{name: "LRE", raw: "\u202Ax", tool: "x", wantReason: ReasonBidiControl, wantPreview: `\u{202A}x`},
		{name: "isolate FSI", raw: "x\u2068", tool: "x", wantReason: ReasonBidiControl, wantPreview: `x\u{2068}`},
		{name: "PDI", raw: "x\u2069", tool: "x", wantReason: ReasonBidiControl, wantPreview: `x\u{2069}`},
		{name: "LRM", raw: "x\u200E", tool: "x", wantReason: ReasonBidiControl, wantPreview: `x\u{200E}`},
		{name: "RLM", raw: "x\u200F", tool: "x", wantReason: ReasonBidiControl, wantPreview: `x\u{200F}`},
		{name: "ALM", raw: "x\u061C", tool: "x", wantReason: ReasonBidiControl, wantPreview: `x\u{061C}`},
		// Invalidity takes precedence over equality and over trimming.
		{name: "invalid even when equal to name", raw: "a\tb", tool: "a\tb", wantReason: ReasonControlChar, wantPreview: `a\u{0009}b`},
		// The first offending character decides the reason.
		{name: "bidi before control", raw: "\u202Ea\tb", tool: "x", wantReason: ReasonBidiControl, wantPreview: `\u{202E}a\u{0009}b`},
		{name: "control before bidi", raw: "a\tb\u202E", tool: "x", wantReason: ReasonControlChar, wantPreview: `a\u{0009}b\u{202E}`},
		// Invalidity is checked before length.
		{name: "long with control", raw: long + "\t", tool: "x", wantReason: ReasonControlChar},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, inv := NormalizeTitle(tc.raw, tc.tool)
			if tc.wantReason == "" {
				if inv != nil {
					t.Fatalf("unexpected invalid %+v", inv)
				}
				if got != tc.want {
					t.Fatalf("title = %q, want %q", got, tc.want)
				}
				return
			}
			if got != "" {
				t.Fatalf("an invalid title must yield no value, got %q", got)
			}
			if inv == nil || inv.Reason != tc.wantReason {
				t.Fatalf("invalid = %+v, want reason %q", inv, tc.wantReason)
			}
			if tc.wantPreview != "" && inv.Preview != tc.wantPreview {
				t.Fatalf("preview = %q, want %q", inv.Preview, tc.wantPreview)
			}
			if n := len([]rune(inv.Preview)); n > MaxPreviewRunes {
				t.Fatalf("preview has %d characters, cap %d", n, MaxPreviewRunes)
			}
		})
	}
}

func TestTitlePreviewBoundedAndEscapesWhole(t *testing.T) {
	// 70 tabs: each escape is 8 characters; the preview never cuts one.
	_, inv := NormalizeTitle(strings.Repeat("\t", 70), "x")
	if inv == nil {
		t.Fatal("expected invalid")
	}
	if len([]rune(inv.Preview)) > MaxPreviewRunes {
		t.Fatalf("preview too long: %d", len([]rune(inv.Preview)))
	}
	if inv.Preview != strings.Repeat(`\u{0009}`, MaxPreviewRunes/8) {
		t.Fatalf("preview = %q", inv.Preview)
	}
	// No raw control or bidi character survives in any preview.
	_, inv = NormalizeTitle("a\u202Eb\x00c\u2066", "x")
	for _, r := range inv.Preview {
		if isControl(r) || isBidi(r) {
			t.Fatalf("raw %U in preview %q", r, inv.Preview)
		}
	}
}

// ---- FR-003: icons --------------------------------------------------------

func dataURI(mime string, payloadBytes int) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(make([]byte, payloadBytes))
}

func TestValidateIconsRules(t *testing.T) {
	okPNG := dataURI("image/png", 16)
	cases := []struct {
		name   string
		icon   Icon
		reason string // "" = kept
	}{
		{"https ok", Icon{Src: "https://example.com/i.png"}, ""},
		{"https with mime sizes theme", Icon{Src: "https://example.com/i.png", MIMEType: "image/png", Sizes: []string{"48x48", "any"}, Theme: "dark"}, ""},
		{"https uppercase scheme", Icon{Src: "HTTPS://example.com/i.png"}, ""},
		{"http", Icon{Src: "http://example.com/i.png"}, ReasonScheme},
		{"javascript", Icon{Src: "javascript:alert(1)"}, ReasonScheme},
		{"file", Icon{Src: "file:///etc/passwd"}, ReasonScheme},
		{"ftp", Icon{Src: "ftp://example.com/i.png"}, ReasonScheme},
		{"relative", Icon{Src: "/icons/i.png"}, ReasonScheme},
		{"protocol relative", Icon{Src: "//example.com/i.png"}, ReasonScheme},
		{"empty", Icon{Src: ""}, ReasonScheme},
		{"https no host", Icon{Src: "https:///i.png"}, ReasonScheme},
		{"https port only", Icon{Src: "https://:443/i.png"}, ReasonScheme},
		{"https bracketed non-IP host", Icon{Src: "https://[not-an-ip]/i.png"}, ReasonScheme},
		{"https bracketed IPv4", Icon{Src: "https://[127.0.0.1]/i.png"}, ReasonScheme},
		{"https IPv6 zone", Icon{Src: "https://[fe80::1%25en0]/i.png"}, ReasonScheme},
		{"https IPv6 literal", Icon{Src: "https://[2001:db8::1]:8443/i.png"}, ""},
		{"https unbracketed IPv6", Icon{Src: "https://2001:db8::1/i.png"}, ReasonScheme},
		{"https unicode host", Icon{Src: "https://\u4f8b\u3048.jp/i.png"}, ReasonScheme},
		{"https punycode host", Icon{Src: "https://xn--r8jz45g.jp/i.png"}, ""},
		{"https IPv4 host", Icon{Src: "https://192.0.2.1/i.png"}, ""},
		{"https port ok", Icon{Src: "https://example.com:8443/i.png"}, ""},
		{"https port too big", Icon{Src: "https://example.com:99999/i.png"}, ReasonScheme},
		{"https port zero", Icon{Src: "https://example.com:0/i.png"}, ReasonScheme},
		{"https port leading zeros", Icon{Src: "https://example.com:00443/i.png"}, ""},
		{"https bad query escape", Icon{Src: "https://example.com/i.png?v=%ZZ"}, ReasonScheme},
		{"https raw non-ASCII path", Icon{Src: "https://cdn.example.com/caf\u00e9.png"}, ReasonScheme},
		{"https percent-encoded non-ASCII path", Icon{Src: "https://cdn.example.com/caf%C3%A9.png"}, ""},
		{"https two hashes", Icon{Src: "https://example.com/i.png#a#b"}, ReasonScheme},
		{"https bracket in path", Icon{Src: "https://example.com/[i].png"}, ReasonScheme},
		{"https bracket in query", Icon{Src: "https://example.com/i.png?a=[1]"}, ReasonScheme},
		{"https truncated escape", Icon{Src: "https://example.com/i.png%4"}, ReasonScheme},
		{"https valid escapes", Icon{Src: "https://example.com/a%20b.png?q=%2F#frag"}, ""},
		{"https space in path", Icon{Src: "https://example.com/a b.png"}, ReasonScheme},
		{"https quote in query", Icon{Src: "https://example.com/i.png?x=\"y"}, ReasonScheme},
		{"https angle bracket", Icon{Src: "https://example.com/<i>.png"}, ReasonScheme},
		{"https backslash", Icon{Src: "https://example.com\\i.png"}, ReasonScheme},
		{"https port many zeros then big", Icon{Src: "https://example.com:0000000065536/i.png"}, ReasonScheme},
		{"https port all zeros", Icon{Src: "https://example.com:000/i.png"}, ReasonScheme},
		{"https empty port", Icon{Src: "https://example.com:/i.png"}, ReasonScheme},
		{"https opaque", Icon{Src: "https:example.com"}, ReasonScheme},
		{"https userinfo", Icon{Src: "https://user:pw@example.com/i.png"}, ReasonScheme},
		{"https user only", Icon{Src: "https://user@example.com/i.png"}, ReasonScheme},
		{"https exactly 2048", Icon{Src: "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/"))}, ""},
		{"https 2049", Icon{Src: "https://example.com/" + strings.Repeat("a", 2049-len("https://example.com/"))}, ReasonTooLong},
		{"data png", Icon{Src: okPNG}, ""},
		{"data jpeg", Icon{Src: dataURI("image/jpeg", 4)}, ""},
		{"data gif", Icon{Src: dataURI("image/gif", 4)}, ""},
		{"data webp", Icon{Src: dataURI("image/webp", 4)}, ""},
		{"data svg", Icon{Src: dataURI("image/svg+xml", 4)}, ""},
		{"data text/html", Icon{Src: dataURI("text/html", 4)}, ReasonMIME},
		{"data type with params", Icon{Src: "data:image/png;charset=x;base64,AAAA"}, ReasonMIME},
		{"data uppercase type", Icon{Src: dataURI("IMAGE/PNG", 4)}, ReasonMIME},
		{"data not base64 form", Icon{Src: "data:image/png,AAAA"}, ReasonBadDataURI},
		{"data bad base64", Icon{Src: "data:image/png;base64,!!!!"}, ReasonBadDataURI},
		{"data base64 bad padding", Icon{Src: "data:image/png;base64,AAA"}, ReasonBadDataURI},
		{"data base64 with newline", Icon{Src: "data:image/png;base64,AAAA\nAAAA"}, ReasonBadDataURI},
		{"data base64 urlsafe alphabet", Icon{Src: "data:image/png;base64,-_-_"}, ReasonBadDataURI},
		{"data empty payload", Icon{Src: "data:image/png;base64,"}, ReasonBadDataURI},
		{"data mime match", Icon{Src: okPNG, MIMEType: "image/png"}, ""},
		{"data mime mismatch", Icon{Src: okPNG, MIMEType: "image/jpeg"}, ReasonMIMEMismatch},
		{"mime not allowed", Icon{Src: "https://example.com/i", MIMEType: "text/html"}, ReasonMIME},
		{"sizes 9 entries", Icon{Src: "https://example.com/i", Sizes: []string{"1x1", "2x2", "3x3", "4x4", "5x5", "6x6", "7x7", "8x8", "9x9"}}, ReasonSizes},
		{"sizes 8 entries", Icon{Src: "https://example.com/i", Sizes: []string{"1x1", "2x2", "3x3", "4x4", "5x5", "6x6", "7x7", "4096x4096"}}, ""},
		{"sizes zero", Icon{Src: "https://example.com/i", Sizes: []string{"0x16"}}, ReasonSizes},
		{"sizes too big", Icon{Src: "https://example.com/i", Sizes: []string{"4097x16"}}, ReasonSizes},
		{"sizes leading zero", Icon{Src: "https://example.com/i", Sizes: []string{"016x16"}}, ReasonSizes},
		{"sizes garbage", Icon{Src: "https://example.com/i", Sizes: []string{"big"}}, ReasonSizes},
		{"sizes ANY uppercase", Icon{Src: "https://example.com/i", Sizes: []string{"ANY"}}, ReasonSizes},
		{"sizes signed", Icon{Src: "https://example.com/i", Sizes: []string{"+16x16"}}, ReasonSizes},
		{"theme light", Icon{Src: "https://example.com/i", Theme: "light"}, ""},
		{"theme other", Icon{Src: "https://example.com/i", Theme: "sepia"}, ReasonTheme},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, dropped := ValidateIcons([]Icon{tc.icon})
			if tc.reason == "" {
				if len(kept) != 1 || dropped != nil {
					t.Fatalf("kept=%v dropped=%+v, want kept", kept, dropped)
				}
				if kept[0].Src != tc.icon.Src {
					t.Fatalf("src changed: %q", kept[0].Src)
				}
				return
			}
			if len(kept) != 0 {
				t.Fatalf("kept %v, want dropped (%s)", kept, tc.reason)
			}
			if dropped == nil || dropped.Count != 1 || len(dropped.Items) != 1 || dropped.Items[0].Reason != tc.reason || dropped.Items[0].Index != 0 {
				t.Fatalf("dropped = %+v, want one %q at index 0", dropped, tc.reason)
			}
		})
	}
}

func TestValidateIconsDataURISizeCap(t *testing.T) {
	prefix := "data:image/png;base64,"
	// Largest payload whose whole src fits 32 KiB exactly (base64 length a multiple of 4).
	b64Len := (MaxDataURIIconSrcBytes - len(prefix)) / 4 * 4
	fit := prefix + strings.Repeat("A", b64Len)
	if len(fit) > MaxDataURIIconSrcBytes {
		t.Fatal("bad fixture")
	}
	if kept, _ := ValidateIcons([]Icon{{Src: fit}}); len(kept) != 1 {
		t.Fatalf("a data URI within 32 KiB must be kept (len %d)", len(fit))
	}
	// No allowed media type gives a prefix that makes exactly 32 KiB valid
	// base64, so the over-cap case is the largest fit plus one quantum.
	over := fit + "AAAA"
	if len(over) <= MaxDataURIIconSrcBytes {
		t.Fatal("bad fixture")
	}
	if _, d := ValidateIcons([]Icon{{Src: over}}); d == nil || d.Items[0].Reason != ReasonTooLong {
		t.Fatalf("over 32 KiB: %+v", d)
	}
	// The WHOLE payload is decoded: an invalid character at the very end drops it.
	tail := prefix + strings.Repeat("A", b64Len-4) + "AAA!"
	if _, d := ValidateIcons([]Icon{{Src: tail}}); d == nil || d.Items[0].Reason != ReasonBadDataURI {
		t.Fatalf("invalid tail: %+v", d)
	}
}

func TestValidateIconsCountAndOrder(t *testing.T) {
	var in []Icon
	in = append(in, Icon{Src: "http://bad.example/0"}) // index 0 invalid
	for i := 1; i <= 10; i++ {
		in = append(in, Icon{Src: fmt.Sprintf("https://example.com/%d", i)})
	}
	kept, dropped := ValidateIcons(in)
	if len(kept) != MaxIcons {
		t.Fatalf("kept %d, want %d", len(kept), MaxIcons)
	}
	for i, ic := range kept { // upstream order, first 8 valid
		if want := fmt.Sprintf("https://example.com/%d", i+1); ic.Src != want {
			t.Fatalf("kept[%d] = %q, want %q", i, ic.Src, want)
		}
	}
	if dropped == nil || dropped.Count != 3 {
		t.Fatalf("dropped = %+v, want count 3", dropped)
	}
	want := []IconDrop{{0, ReasonScheme}, {9, ReasonCount}, {10, ReasonCount}}
	for i, w := range want {
		if dropped.Items[i] != w {
			t.Fatalf("items[%d] = %+v, want %+v", i, dropped.Items[i], w)
		}
	}
}

func TestValidateIconsEmptyAndNil(t *testing.T) {
	for _, in := range [][]Icon{nil, {}} {
		kept, dropped := ValidateIcons(in)
		if kept != nil || dropped != nil {
			t.Fatalf("empty icons must store nothing: %v %+v", kept, dropped)
		}
	}
}

func TestValidateIconsDropRecordsBounded(t *testing.T) {
	var in []Icon
	for i := 0; i < 1000; i++ {
		in = append(in, Icon{Src: "javascript:x"})
	}
	kept, dropped := ValidateIcons(in)
	if len(kept) != 0 || dropped.Count != 1000 || len(dropped.Items) != MaxIconDropRecords {
		t.Fatalf("kept=%d dropped=%+v", len(kept), dropped)
	}
	for i, it := range dropped.Items {
		if it.Index != i {
			t.Fatalf("items must be the first drops in order: %+v", dropped.Items)
		}
	}
}

func TestValidateIconsToolBudget(t *testing.T) {
	// Three 30,000-byte data URIs: 2 fit in 64 KiB, the third does not and is
	// dropped; a later small icon that still fits is kept.
	mk := func(n int) string {
		prefix := "data:image/png;base64,"
		return prefix + strings.Repeat("A", (n-len(prefix))/4*4)
	}
	a := mk(30000)
	kept, dropped := ValidateIcons([]Icon{{Src: a}, {Src: a}, {Src: a}, {Src: "https://example.com/small"}})
	if len(kept) != 3 || kept[2].Src != "https://example.com/small" {
		t.Fatalf("kept %d", len(kept))
	}
	if dropped == nil || dropped.Count != 1 || dropped.Items[0] != (IconDrop{2, ReasonToolBudget}) {
		t.Fatalf("dropped = %+v", dropped)
	}

	// Exact fit: total src bytes == 64 KiB is kept.
	first := mk(32766)
	second := mk(32670)
	third := "https://example.com/" + strings.Repeat("a", MaxToolIconSrcBytes-len(first)-len(second)-len("https://example.com/"))
	if len(first)+len(second)+len(third) != MaxToolIconSrcBytes {
		t.Fatalf("fixture: %d", len(first)+len(second)+len(third))
	}
	kept, dropped = ValidateIcons([]Icon{{Src: first}, {Src: second}, {Src: third}})
	if len(kept) != 3 || dropped != nil {
		t.Fatalf("exact fit dropped: %+v", dropped)
	}
	kept, dropped = ValidateIcons([]Icon{{Src: first}, {Src: second}, {Src: third + "a"}})
	if len(kept) != 2 || dropped == nil || dropped.Items[0] != (IconDrop{2, ReasonToolBudget}) {
		t.Fatalf("one byte over must drop: kept=%d %+v", len(kept), dropped)
	}
}

func TestValidateIconsNeverStoresDroppedSrc(t *testing.T) {
	_, dropped := ValidateIcons([]Icon{{Src: "javascript:secret-marker"}})
	b, _ := json.Marshal(dropped)
	if strings.Contains(string(b), "secret-marker") {
		t.Fatalf("dropped icon src leaked: %s", b)
	}
}

// ---- FR-004: _meta --------------------------------------------------------

func TestCapMeta(t *testing.T) {
	if raw, reason := CapMeta(nil); raw != nil || reason != "" {
		t.Fatalf("nil: %s %q", raw, reason)
	}
	if raw, reason := CapMeta(map[string]any{}); raw != nil || reason != "" {
		t.Fatalf("empty: %s %q", raw, reason)
	}
	if raw, reason := CapMeta(map[string]any{"progressToken": "p"}); raw != nil || reason != "" {
		t.Fatalf("only progressToken: %s %q", raw, reason)
	}
	in := map[string]any{"z": 1.0, "a": map[string]any{"y": true, "b": "x"}, "progressToken": 7.0}
	raw, reason := CapMeta(in)
	if reason != "" || string(raw) != `{"a":{"b":"x","y":true},"z":1}` {
		t.Fatalf("canonical: %s %q", raw, reason)
	}
	if _, ok := in["progressToken"]; !ok {
		t.Fatal("CapMeta must not mutate its input")
	}

	// Exact 16 KiB kept, one byte more dropped.
	overhead := len(`{"k":""}`)
	exact := map[string]any{"k": strings.Repeat("x", MaxMetaBytes-overhead)}
	if raw, reason := CapMeta(exact); reason != "" || len(raw) != MaxMetaBytes {
		t.Fatalf("exact fit: len=%d reason=%q", len(raw), reason)
	}
	over := map[string]any{"k": strings.Repeat("x", MaxMetaBytes-overhead+1)}
	if raw, reason := CapMeta(over); raw != nil || reason != ReasonTooLarge {
		t.Fatalf("over: len=%d reason=%q", len(raw), reason)
	}
}

// ---- FR-005 ----------------------------------------------------------------

func TestNormalizeTaskSupport(t *testing.T) {
	cases := map[string]string{"": "", "forbidden": "forbidden", "optional": "optional", "required": "required", "Required": TaskSupportUnknown, "maybe": TaskSupportUnknown}
	for in, want := range cases {
		if got := NormalizeTaskSupport(in); got != want {
			t.Errorf("NormalizeTaskSupport(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---- FR-004a: per-server budget ------------------------------------------

func extrasOfSize(t *testing.T, n int) *Extras {
	t.Helper()
	overhead := len(`{"k":""}`)
	raw, reason := CapMeta(map[string]any{"k": strings.Repeat("x", n-overhead)})
	if reason != "" || len(raw) != n {
		t.Fatalf("fixture %d: %d %q", n, len(raw), reason)
	}
	return &Extras{Meta: raw}
}

func TestApplyServerBudget(t *testing.T) {
	// 128 tools x 16 KiB of _meta == 2 MiB exactly: all kept.
	var tools []*Extras
	for i := 0; i < MaxServerExtrasBytes/MaxMetaBytes; i++ {
		tools = append(tools, extrasOfSize(t, MaxMetaBytes))
	}
	ApplyServerBudget(tools)
	for i, e := range tools {
		if e.Meta == nil || e.MetaDropped != "" {
			t.Fatalf("exact fit: tool %d dropped", i)
		}
	}

	// One byte over: the tool that crosses the budget and every later one lose
	// icons and _meta; titles, defer_loading and task_support stay.
	tools = tools[:0]
	for i := 0; i < MaxServerExtrasBytes/MaxMetaBytes-1; i++ {
		tools = append(tools, extrasOfSize(t, MaxMetaBytes))
	}
	tools = append(tools, extrasOfSize(t, MaxMetaBytes-10)) // fits, leaves 10 bytes
	crossing := extrasOfSize(t, 11)
	crossing.Title = "Kept title"
	crossing.DeferLoading = true
	crossing.TaskSupport = "optional"
	crossing.Icons = []Icon{{Src: "https://example.com/a"}}
	tools = append(tools, crossing)
	later := &Extras{Icons: []Icon{{Src: "https://example.com/b"}}} // would fit on its own
	tools = append(tools, &Extras{Title: "no extras"}, later)
	ApplyServerBudget(tools)

	if tools[len(tools)-4].Meta == nil {
		t.Fatal("the last fitting tool must keep its _meta")
	}
	if crossing.Meta != nil || crossing.MetaDropped != ReasonServerBudget || crossing.Icons != nil {
		t.Fatalf("crossing tool not dropped: %+v", crossing)
	}
	if crossing.IconsDropped == nil || crossing.IconsDropped.Count != 1 || crossing.IconsDropped.Items[0] != (IconDrop{0, ReasonServerBudget}) {
		t.Fatalf("crossing icons drop record: %+v", crossing.IconsDropped)
	}
	if crossing.Title != "Kept title" || !crossing.DeferLoading || crossing.TaskSupport != "optional" {
		t.Fatalf("budget must not touch titles/flags: %+v", crossing)
	}
	if later.Icons != nil || later.IconsDropped == nil || later.IconsDropped.Items[0].Reason != ReasonServerBudget {
		t.Fatalf("every later tool is dropped too: %+v", later)
	}
	if later.MetaDropped != "" {
		t.Fatal("no _meta to drop means no meta_dropped")
	}
}

func TestApplyServerBudgetRecordsUpstreamIconIndex(t *testing.T) {
	big := extrasOfSize(t, MaxMetaBytes)
	var tools []*Extras
	for i := 0; i < MaxServerExtrasBytes/MaxMetaBytes; i++ {
		tools = append(tools, big)
	}
	e := &Extras{}
	e.CaptureIcons([]Icon{{Src: "http://example.com/bad.png"}, {Src: "https://example.com/good.png"}})
	ApplyServerBudget(append(tools, e))
	want := []IconDrop{{0, ReasonScheme}, {1, ReasonServerBudget}}
	if e.IconsDropped == nil || e.IconsDropped.Count != 2 || e.IconsDropped.Items[0] != want[0] || e.IconsDropped.Items[1] != want[1] {
		t.Fatalf("drop records = %+v, want %+v", e.IconsDropped, want)
	}
}

func TestApplyServerBudgetCountsIconsWithoutHTMLEscaping(t *testing.T) {
	// An icon URL with '&' must be counted as the canonical (unescaped) bytes
	// _meta is counted with, so an exact fit stays a fit.
	icons := []Icon{{Src: "https://example.com/i?a=1&b=2"}}
	iconBytes, _ := canonicalJSON(icons)
	var tools []*Extras
	for i := 0; i < MaxServerExtrasBytes/MaxMetaBytes-1; i++ {
		tools = append(tools, extrasOfSize(t, MaxMetaBytes))
	}
	last := extrasOfSize(t, MaxMetaBytes-len(iconBytes))
	last.Icons = icons
	ApplyServerBudget(append(tools, last))
	if last.Icons == nil || last.Meta == nil {
		t.Fatalf("exact fit with '&' in an icon URL was dropped: %+v", last)
	}
}

func TestApplyServerBudgetMergesIconDropRecords(t *testing.T) {
	// A tool that already dropped icons keeps its own records, and the budget
	// drops are appended within the 8-item bound with an exact total.
	e := &Extras{
		Icons:        []Icon{{Src: "https://e.com/a"}, {Src: "https://e.com/b"}},
		IconsDropped: &IconsDropped{Count: 10, Items: []IconDrop{{0, ReasonScheme}, {1, ReasonScheme}, {2, ReasonScheme}, {3, ReasonScheme}, {4, ReasonScheme}, {5, ReasonScheme}, {6, ReasonScheme}}},
	}
	big := extrasOfSize(t, MaxMetaBytes)
	tools := []*Extras{}
	for i := 0; i < MaxServerExtrasBytes/MaxMetaBytes; i++ {
		tools = append(tools, big)
	}
	ApplyServerBudget(append(tools, e))
	if e.IconsDropped.Count != 12 || len(e.IconsDropped.Items) != MaxIconDropRecords {
		t.Fatalf("merged = %+v", e.IconsDropped)
	}
	if e.IconsDropped.Items[7] != (IconDrop{0, ReasonServerBudget}) {
		t.Fatalf("budget record missing: %+v", e.IconsDropped.Items)
	}
}

// ---- digest ---------------------------------------------------------------

func TestListingDigest(t *testing.T) {
	if ListingDigest(nil) != "" || ListingDigest(&Extras{}) != "" {
		t.Fatal("no extras = empty digest")
	}
	// Titles and title diagnostics never move the digest.
	titled := &Extras{Title: "A", TitleInvalid: &InvalidTitle{Reason: ReasonTooLong}, AnnotationsTitleInvalid: &InvalidTitle{Reason: ReasonBidiControl}}
	if ListingDigest(titled) != "" {
		t.Fatal("title-only extras must have an empty digest")
	}
	base := &Extras{Icons: []Icon{{Src: "https://e.com/a"}}}
	d := ListingDigest(base)
	if len(d) != 64 {
		t.Fatalf("digest %q", d)
	}
	withTitle := *base
	withTitle.Title = "different"
	if ListingDigest(&withTitle) != d {
		t.Fatal("a title change must not change the digest")
	}
	for name, mut := range map[string]func(e *Extras){
		"icons":         func(e *Extras) { e.Icons = []Icon{{Src: "https://e.com/b"}} },
		"icons_dropped": func(e *Extras) { e.IconsDropped = &IconsDropped{Count: 1, Items: []IconDrop{{0, ReasonScheme}}} },
		"meta":          func(e *Extras) { e.Meta = json.RawMessage(`{"a":1}`) },
		"meta_dropped":  func(e *Extras) { e.MetaDropped = ReasonTooLarge },
		"defer":         func(e *Extras) { e.DeferLoading = true },
		"task":          func(e *Extras) { e.TaskSupport = "optional" },
	} {
		c := *base
		mut(&c)
		if ListingDigest(&c) == d {
			t.Errorf("%s change must move the digest", name)
		}
	}
}

// ---- FR-024 ---------------------------------------------------------------

func TestOwnedMetaKeys(t *testing.T) {
	for _, k := range []string{"app.mcpproxy/direct-tool-identity", "anthropic/maxResultSizeChars"} {
		if !IsOwnedMetaKey(k) {
			t.Errorf("%q must be owned", k)
		}
	}
	if IsOwnedMetaKey("vendor/x") {
		t.Error("foreign key reported as owned")
	}
}

func TestExtrasIsZero(t *testing.T) {
	if !(*Extras)(nil).IsZero() || !(&Extras{}).IsZero() {
		t.Fatal("zero extras")
	}
	if (&Extras{DeferLoading: true}).IsZero() || (&Extras{TitleInvalid: &InvalidTitle{}}).IsZero() {
		t.Fatal("non-zero extras")
	}
}
