package mcplogin

import (
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
)

// Spec 145 FR-021/FR-024: remote codes and tokens have their own prefixes,
// distinct from Spec 132's, and the remote refresh MAC never verifies a
// loopback refresh token (or the other way round).

func TestRemotePrefixesMatchTheChokePoint(t *testing.T) {
	want := []string{RemoteCodePrefix, RemoteAccessTokenPrefix, RemoteRefreshTokenPrefix}
	if strings.Join(want, ",") != strings.Join(remoteingress.RemoteCredentialPrefixes, ",") {
		t.Fatalf("prefixes %v differ from the choke point's %v", want, remoteingress.RemoteCredentialPrefixes)
	}
	for _, p := range want {
		if p == AccessTokenPrefix || p == RefreshTokenPrefix {
			t.Fatalf("remote prefix %q equals a loopback prefix", p)
		}
	}
}

func TestRemoteAccessToken(t *testing.T) {
	tok, err := NewRemoteAccessToken()
	if err != nil {
		t.Fatal(err)
	}
	if !IsRemoteAccessToken(tok) || IsAccessToken(tok) {
		t.Fatalf("token %q has the wrong class", tok)
	}
	if len(tok) != len(RemoteAccessTokenPrefix)+secretLen {
		t.Fatalf("token length %d", len(tok))
	}
}

func TestRemoteRefreshTokenRoundTripAndClassSeparation(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	gid, _ := NewGrantID()
	tok, secret, err := NewRemoteRefreshToken(key, gid)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, RemoteRefreshTokenPrefix) {
		t.Fatalf("prefix: %q", tok)
	}
	g, s, ok := ParseRemoteRefreshToken(key, tok)
	if !ok || g != gid || s != secret {
		t.Fatalf("round trip failed: %v %q %q", ok, g, s)
	}
	// A remote refresh token never parses as a loopback one and vice versa,
	// even when only the prefix is swapped (the MAC labels differ).
	if _, _, ok := ParseRefreshToken(key, tok); ok {
		t.Fatal("remote refresh token parsed as loopback")
	}
	swapped := RefreshTokenPrefix + strings.TrimPrefix(tok, RemoteRefreshTokenPrefix)
	if _, _, ok := ParseRefreshToken(key, swapped); ok {
		t.Fatal("prefix-swapped remote token verified as loopback")
	}
	local, _, _ := NewRefreshToken(key, gid)
	if _, _, ok := ParseRemoteRefreshToken(key, local); ok {
		t.Fatal("loopback refresh token parsed as remote")
	}
	swappedLocal := RemoteRefreshTokenPrefix + strings.TrimPrefix(local, RefreshTokenPrefix)
	if _, _, ok := ParseRemoteRefreshToken(key, swappedLocal); ok {
		t.Fatal("prefix-swapped loopback token verified as remote")
	}
	if _, _, ok := ParseRemoteRefreshToken([]byte("another key another key 12345678"), tok); ok {
		t.Fatal("verified under another key")
	}
}

func TestUserCode(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c, err := NewUserCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != UserCodeLen {
			t.Fatalf("code %q length", c)
		}
		for _, r := range c {
			if !strings.ContainsRune(userCodeAlphabet, r) {
				t.Fatalf("code %q has %q outside the alphabet", c, r)
			}
		}
		seen[c] = true
	}
	if len(seen) < 195 {
		t.Fatalf("codes repeat too often: %d distinct of 200", len(seen))
	}
	if len(userCodeAlphabet) != 32 {
		t.Fatalf("alphabet has %d symbols, want 32", len(userCodeAlphabet))
	}
	for _, amb := range "01IO" {
		if strings.ContainsRune(userCodeAlphabet, amb) {
			t.Fatalf("ambiguous symbol %q in alphabet", amb)
		}
	}
}

func TestNormalizeUserCode(t *testing.T) {
	for in, want := range map[string]string{
		"K7QM-4XTP":   "K7QM4XTP",
		"k7qm4xtp":    "K7QM4XTP",
		" k7qm 4xtp ": "K7QM4XTP",
		"K7QM-4XT":    "",
		"K7QM-4XTPX":  "",
		"K7QM-4XT0":   "", // 0 is not in the alphabet
		"K7QM--4XTP":  "",
		"":            "",
	} {
		got, ok := NormalizeUserCode(in)
		if (want == "") == ok || got != want {
			t.Errorf("NormalizeUserCode(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if FormatUserCode("K7QM4XTP") != "K7QM-4XTP" {
		t.Fatal("format")
	}
}

func TestValidateRemoteRegistration(t *testing.T) {
	allowed := []string{"https://chatgpt.com/connector_platform_oauth_redirect", "https://claude.ai/api/mcp/auth_callback"}
	ok := RegistrationRequest{RedirectURIs: []string{allowed[0]}, ClientName: "ChatGPT"}
	if _, err := ValidateRemoteRegistration(ok, allowed); err != nil {
		t.Fatalf("allow-listed: %v", err)
	}
	for name, uris := range map[string][]string{
		"none":       nil,
		"loopback":   {"http://127.0.0.1:5000/cb"},
		"prefix":     {allowed[0] + "/x"},
		"case":       {"https://ChatGPT.com/connector_platform_oauth_redirect"},
		"query":      {allowed[0] + "?a=b"},
		"one bad":    {allowed[0], "https://evil.example/cb"},
		"too many":   {allowed[0], allowed[0], allowed[0], allowed[0], allowed[0]},
		"trailing /": {"https://claude.ai/api/mcp/auth_callback/"},
	} {
		if _, err := ValidateRemoteRegistration(RegistrationRequest{RedirectURIs: uris}, allowed); err == nil || err.Code != ErrCodeInvalidRedirectURI {
			t.Errorf("%s: accepted %v", name, uris)
		}
	}
	// A non-https allow-list entry (validation refuses one) never matches.
	if _, err := ValidateRemoteRegistration(RegistrationRequest{RedirectURIs: []string{"http://x.example/cb"}}, []string{"http://x.example/cb"}); err == nil {
		t.Fatal("http entry matched")
	}
}
