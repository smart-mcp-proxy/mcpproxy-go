package resourceaddr

import (
	"strings"
	"testing"
)

func TestEncode_Examples(t *testing.T) {
	cases := []struct{ server, uri, want string }{
		{"docs", "file:///guide.md", "mcpproxy://upstream/docs/file:///guide.md"},
		{"my server", "db://t/1", "mcpproxy://upstream/my%20server/db://t/1"},
		{"a/b", "x:y", "mcpproxy://upstream/a%2Fb/x:y"},
		{"Roblox_Studio-1.2~", "r://x", "mcpproxy://upstream/Roblox_Studio-1.2~/r://x"},
		{"{x}%", "u:1", "mcpproxy://upstream/%7Bx%7D%25/u:1"},
		{"ü", "u:1", "mcpproxy://upstream/%C3%BC/u:1"},
	}
	for _, c := range cases {
		if got := Encode(c.server, c.uri); got != c.want {
			t.Errorf("Encode(%q,%q) = %q, want %q", c.server, c.uri, got, c.want)
		}
		s, u, ok := Decode(c.want)
		if !ok || s != c.server || u != c.uri {
			t.Errorf("Decode(%q) = %q,%q,%v", c.want, s, u, ok)
		}
	}
}

func TestDecode_RefusesNonCanonical(t *testing.T) {
	for _, addr := range []string{
		"",
		"file:///x",
		"mcpproxy://upstream/",
		"mcpproxy://upstream/docs",           // no separator
		"mcpproxy://upstream/docs/",          // empty original
		"mcpproxy://upstream//file:///x",     // empty server
		"mcpproxy://upstream/my%2/x:y",       // truncated escape
		"mcpproxy://upstream/my%zz/x:y",      // not hex
		"mcpproxy://upstream/a%2fb/x:y",      // lowercase hex
		"mcpproxy://upstream/%64ocs/x:y",     // encoded unreserved byte
		"mcpproxy://upstream/my server/x:y",  // raw byte that must be encoded
		"MCPPROXY://upstream/docs/x:y",       // prefix is exact
		"mcpproxy://upstream/d{o}cs/x:y",     // template characters in segment
		"mcpproxy://Upstream/docs/file:///x", // prefix is exact
	} {
		if s, u, ok := Decode(addr); ok {
			t.Errorf("Decode(%q) accepted: %q %q", addr, s, u)
		}
	}
}

func TestPrefixTemplate(t *testing.T) {
	got := PrefixTemplate("my server", "file:///{+path}")
	want := "mcpproxy://upstream/my%20server/file:///{+path}"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// The prefix holds no template expression characters, so expanding the
	// prefixed template equals prefix + the upstream expansion.
	prefix := strings.TrimSuffix(got, "file:///{+path}")
	if strings.ContainsAny(prefix, "{}") {
		t.Fatalf("prefix %q holds template characters", prefix)
	}
	if ServerPrefix("my server") != prefix {
		t.Fatalf("ServerPrefix = %q, want %q", ServerPrefix("my server"), prefix)
	}
}

func TestIsSkill(t *testing.T) {
	if !IsSkillAddress("skill://demo/SKILL.md") || IsSkillAddress("file:///skill://x") {
		t.Fatal("IsSkillAddress")
	}
	// URI schemes are case-insensitive (RFC 3986 3.1).
	if !IsSkillAddress("SKILL://demo/SKILL.md") || !IsSkillAddress("Skill://x") {
		t.Fatal("IsSkillAddress must ignore scheme case")
	}
	if !IsSkillTemplate("SkIlL://{name}") || !IsSkillTemplate("SK{x}") {
		t.Fatal("IsSkillTemplate must ignore scheme case")
	}
	if !IsSkillTemplate("skill://{name}/SKILL.md") || IsSkillTemplate("file:///{name}") {
		t.Fatal("IsSkillTemplate")
	}
	// A template whose literal start is a prefix of skill:// could still
	// expand into the namespace: "{scheme}://x" or "sk{x}". Treat any
	// template whose literal head is a prefix of "skill://" and that has an
	// expression before the head reaches "skill://" as a skill template.
	for _, tmpl := range []string{"{scheme}://x", "sk{rest}", "skill:{/p}", "{+all}"} {
		if !IsSkillTemplate(tmpl) {
			t.Errorf("IsSkillTemplate(%q) = false, want true (can expand into skill://)", tmpl)
		}
	}
}

func FuzzRoundTrip(f *testing.F) {
	f.Add("docs", "file:///a")
	f.Add("a/b c%", "x")
	f.Add("", "x")
	f.Fuzz(func(t *testing.T, server, uri string) {
		addr := Encode(server, uri)
		s, u, ok := Decode(addr)
		if server == "" || uri == "" {
			if ok {
				t.Fatalf("accepted empty part: %q", addr)
			}
			return
		}
		if !ok || s != server || u != uri {
			t.Fatalf("round trip %q %q -> %q -> %q %q %v", server, uri, addr, s, u, ok)
		}
	})
}

func FuzzDecode(f *testing.F) {
	f.Add("mcpproxy://upstream/docs/file:///x")
	f.Add("mcpproxy://upstream/%ZZ/x")
	f.Fuzz(func(t *testing.T, addr string) {
		s, u, ok := Decode(addr)
		if ok && Encode(s, u) != addr {
			t.Fatalf("non-canonical accepted: %q -> %q %q", addr, s, u)
		}
	})
}

func TestValidOriginalAndTemplate(t *testing.T) {
	for uri, want := range map[string]bool{
		"file:///a.md": true, "db://t/1?x=1#f": true, "x:%2Fa": true, "u:a(b)!$&'*+,;=@": true,
		"": false, "https://[::1]/doc": false, "file:///a b": false, "x:%zz": false, "x:%2": false,
		"file:///ü": false, "x:\n": false, "x:{y}": false, `x:"y"`: false,
	} {
		if got := ValidOriginal(uri); got != want {
			t.Errorf("ValidOriginal(%q) = %v, want %v", uri, got, want)
		}
	}
	for tmpl, want := range map[string]bool{
		"file:///{+path}": true, "db://{t}/{id}?q={q}": true, "{+all}": true,
		"": false, "https://[::1]/{p}": false, "file:///{p": false, "file:///p}": false, "a b{x}": false,
		"file:///{}": false, "file:///{a{b}": false,
	} {
		if got := ValidTemplate(tmpl); got != want {
			t.Errorf("ValidTemplate(%q) = %v, want %v", tmpl, got, want)
		}
	}
}
