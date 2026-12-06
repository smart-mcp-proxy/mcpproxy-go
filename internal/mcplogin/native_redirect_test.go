package mcplogin

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNativeRedirect_Accepts(t *testing.T) {
	for raw, want := range map[string]NativeRedirect{
		"http://127.0.0.1:1455/callback":        {Host: "127.0.0.1", Port: 1455, PathQuery: "/callback"},
		"http://127.0.0.1/callback":             {Host: "127.0.0.1", PathQuery: "/callback"},
		"http://[::1]:65535/cb/a%20b":           {Host: "[::1]", Port: 65535, PathQuery: "/cb/a%20b"},
		"http://localhost:5555/oauth/callback":  {Host: "localhost", Port: 5555, PathQuery: "/oauth/callback"},
		"http://127.0.0.1:1/":                   {Host: "127.0.0.1", Port: 1, PathQuery: "/"},
		"http://127.0.0.1:8080/a-b_c.d~e/f:g@h": {Host: "127.0.0.1", Port: 8080, PathQuery: "/a-b_c.d~e/f:g@h"},
	} {
		got, ok := ParseNativeRedirect(raw)
		require.True(t, ok, raw)
		assert.Equal(t, want, got, raw)
		assert.Equal(t, raw, got.String(), "round trip of %q", raw)
	}
}

func TestParseNativeRedirect_Refuses(t *testing.T) {
	for _, raw := range []string{
		"",
		"https://127.0.0.1/callback",         // https is the allow-list's business
		"HTTP://127.0.0.1/callback",          // scheme must be exactly http
		"http://127.0.0.1",                   // a path is required
		"http://127.0.0.1:1455",              // a path is required
		"http://127.0.0.1?x=1",               // query before path
		"http://127.0.0.1:1455/cb#frag",      // fragment
		"http://127.0.0.1.evil.com/callback", // suffix trick
		"http://127.0.0.1.evil.com:80/callback",
		"http://evil.com/127.0.0.1/callback",
		"http://127.1/callback",                // short IPv4
		"http://2130706433/callback",           // numeric IPv4
		"http://0x7f000001/callback",           // hex IPv4
		"http://0177.0.0.1/callback",           // octal
		"http://127.0.0.2/callback",            // only the canonical loopback address
		"http://0.0.0.0/callback",              // unspecified
		"http://[::ffff:127.0.0.1]/callback",   // mapped
		"http://[0:0:0:0:0:0:0:1]/callback",    // non-canonical IPv6
		"http://[::1%25lo0]/callback",          // zone
		"http://::1/callback",                  // unbracketed IPv6
		"http://LOCALHOST/callback",            // exact spelling only
		"http://localhost./callback",           // trailing dot
		"http://foo.localhost/callback",        // subdomain
		"http://user@127.0.0.1/callback",       // userinfo
		"http://user:pw@127.0.0.1/callback",    // userinfo
		"http://evil.com@127.0.0.1/callback",   // userinfo
		"http://127.0.0.1@evil.com/callback",   // userinfo the other way
		"http://127.0.0.1:/callback",           // empty port
		"http://127.0.0.1:0/callback",          // port 0
		"http://127.0.0.1:65536/callback",      // port out of range
		"http://127.0.0.1:01455/callback",      // leading zero
		"http://127.0.0.1:+80/callback",        // sign
		"http://127.0.0.1:1455:1/callback",     // two ports
		"http://127.0.0.1\\@evil.com/callback", // backslash
		"http://127.0.0.1/call back",           // space
		"http://127.0.0.1/callback\n",          // control
		"http://127.0.0.1/a/../callback",       // dot segment
		"http://127.0.0.1/./callback",          // dot segment
		"http://127.0.0.1//evil.com/callback",  // empty first segment
		"http://127.0.0.1/%zz",                 // bad percent-encoding
		"http://127.0.0.1/cb?x=1",              // no query at all
		"http://127.0.0.1/cb?code=x&state=y",   // no smuggled response parameters
		"http://127.0.0.1/cb?",                 // empty query
		"http://127.0.0.1/<script>",            // not a URI character
		"http://127.0.0.1/" + strings.Repeat("a", 600),
		"myapp://callback",                 // custom scheme
		"cursor://anysphere.cursor-mcp/cb", // custom scheme
		"http://*/callback",                // wildcard
		"http://127.0.0.1\t/callback",
		" http://127.0.0.1/callback",
	} {
		_, ok := ParseNativeRedirect(raw)
		assert.False(t, ok, "%q must be refused", raw)
	}
}

func TestNativeRedirect_MatchIgnoresOnlyThePort(t *testing.T) {
	reg := "http://127.0.0.1:1455/callback"
	for presented, want := range map[string]string{
		"http://127.0.0.1:1455/callback":  "http://127.0.0.1:1455/callback",
		"http://127.0.0.1:61234/callback": "http://127.0.0.1:61234/callback",
		"http://127.0.0.1/callback":       "http://127.0.0.1/callback",
	} {
		got, ok := MatchNativeRedirect([]string{"https://chatgpt.com/x", reg}, presented)
		require.True(t, ok, presented)
		assert.Equal(t, want, got)
	}
	for _, presented := range []string{
		"http://127.0.0.1:1455/callback/",
		"http://127.0.0.1:1455/Callback",
		"http://127.0.0.1:1455/callback?x=1",
		"http://[::1]:1455/callback",      // another host than registered
		"http://localhost:1455/callback",  // another host than registered
		"https://127.0.0.1:1455/callback", // another scheme
		"http://127.0.0.1.evil.com/callback",
		"http://127.0.0.1:1455/callback#x",
		"https://chatgpt.com/x", // an https entry is never matched here
	} {
		_, ok := MatchNativeRedirect([]string{"https://chatgpt.com/x", reg}, presented)
		assert.False(t, ok, presented)
	}
	// A registered entry that is not a valid native redirect never matches.
	_, ok := MatchNativeRedirect([]string{"http://127.1:1455/callback"}, "http://127.1:1455/callback")
	assert.False(t, ok)
}

func TestNativeRedirect_TargetComesFromTheRegistration(t *testing.T) {
	// The returned target is rebuilt from the registered entry and the
	// parsed port; nothing else of the presented string survives.
	got, ok := MatchNativeRedirect([]string{"http://[::1]/cb"}, "http://[::1]:40000/cb")
	require.True(t, ok)
	assert.Equal(t, "http://[::1]:40000/cb", got)
}

func TestValidateRemoteRegistration_Native(t *testing.T) {
	allowed := []string{"https://chatgpt.com/connector_platform_oauth_redirect"}
	req := RegistrationRequest{RedirectURIs: []string{"http://127.0.0.1:1455/callback"}, ClientName: "Codex"}

	_, regErr := ValidateRemoteRegistrationWith(req, allowed, false)
	require.NotNil(t, regErr, "loopback is refused unless a desktop client exists")
	assert.Equal(t, ErrCodeInvalidRedirectURI, regErr.Code)

	reg, regErr := ValidateRemoteRegistrationWith(req, allowed, true)
	require.Nil(t, regErr)
	assert.Equal(t, req.RedirectURIs, reg.RedirectURIs)

	for _, bad := range []string{"http://127.1:1455/callback", "myapp://cb", "http://evil.com/callback",
		"https://evil.com/callback", "http://127.0.0.1.evil.com/callback"} {
		_, regErr := ValidateRemoteRegistrationWith(RegistrationRequest{RedirectURIs: []string{bad}}, allowed, true)
		assert.NotNil(t, regErr, bad)
	}
	// Mixed https (allow-listed) and loopback is fine for a desktop client.
	_, regErr = ValidateRemoteRegistrationWith(RegistrationRequest{RedirectURIs: []string{allowed[0], "http://[::1]/cb"}}, allowed, true)
	assert.Nil(t, regErr)
	// The https rule is unchanged: exact allow-list entries only.
	_, regErr = ValidateRemoteRegistrationWith(RegistrationRequest{RedirectURIs: []string{allowed[0] + "/"}}, allowed, true)
	assert.NotNil(t, regErr)
}
