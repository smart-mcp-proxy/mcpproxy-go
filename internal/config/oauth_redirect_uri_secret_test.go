package config

import (
	"strings"
	"testing"
)

// A redirect_uri with userinfo is refused, and no refusal repeats a credential
// the operator put into the value: the message reaches the log, last_error and
// the REST and MCP write replies.
func TestParseLoopbackRedirectURI_RefusalNeverQuotesCredentials(t *testing.T) {
	const user, pass, query, frag = "cbuser", "hunter2pw", "querysecret", "fragsecret"
	tests := []struct{ name, uri, wantErr string }{
		{"user and password", "http://cbuser:hunter2pw@localhost:7777/cb", "user name or password"},
		{"user only", "http://cbuser@127.0.0.1:7777/cb", "user name or password"},
		{"empty userinfo", "http://@127.0.0.1:7777/cb", "user name or password"},
		{"ipv6", "http://cbuser:hunter2pw@[::1]:7777/cb", "user name or password"},
		{"wrong scheme", "https://cbuser:hunter2pw@localhost:7777/cb", "http scheme"},
		{"no scheme", "cbuser:hunter2pw@localhost:7777/cb", "http scheme"},
		{"not loopback", "http://cbuser:hunter2pw@evil.example.com/cb", "user name or password"},
		{"no port", "http://cbuser:hunter2pw@localhost/cb", "user name or password"},
		{"password in the host", "http://hunter2pw:7777/cb", "loopback host"},
		{"missing @", "http://cbuser:hunter2pwlocalhost:7777/cb", "oauth.redirect_uri"},
		{"unparseable port", "http://localhost:hunter2pw/cb", "not a valid URL"},
		{"unparseable userinfo", "http://cbuser:hunter2pw%zz@localhost:7777/cb", "not a valid URL"},
		{"query", "http://localhost:7777/cb?k=querysecret", "query string or fragment"},
		{"fragment", "http://localhost:7777/cb#fragsecret", "query string or fragment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := ParseLoopbackRedirectURI(tt.uri)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "oauth.redirect_uri") {
				t.Errorf("got %q, want it to name oauth.redirect_uri and contain %q", err, tt.wantErr)
			}
			for _, secret := range []string{user, pass, query, frag} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("message repeats %q: %q", secret, err)
				}
			}
		})
	}
}
