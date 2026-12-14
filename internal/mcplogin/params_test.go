package mcplogin

import (
	"net/url"
	"testing"
)

func TestRepeatedParam(t *testing.T) {
	cases := []struct {
		name  string
		query string
		names []string
		want  string
	}{
		{"none", "client_id=a&state=s", AuthorizeParams, ""},
		{"empty", "", AuthorizeParams, ""},
		{"repeated state", "client_id=a&state=s&state=t", AuthorizeParams, "state"},
		{"repeated with an empty value", "client_id=&client_id=a", AuthorizeParams, "client_id"},
		{"client_id and redirect_uri before the rest", "state=1&state=2&redirect_uri=x&redirect_uri=y", AuthorizeParams, "redirect_uri"},
		{"repeated resource", "resource=a&resource=b", AuthorizeParams, "resource"},
		{"unread parameter is ignored", "scope=a&scope=b&client_id=a", AuthorizeParams, ""},
		{"repeated code", "grant_type=authorization_code&code=a&code=b", TokenParams, "code"},
		{"repeated grant_type", "grant_type=refresh_token&grant_type=authorization_code", TokenParams, "grant_type"},
		{"repeated refresh_token", "grant_type=refresh_token&refresh_token=a&refresh_token=b", TokenParams, "refresh_token"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := RepeatedParam(v, c.names); got != c.want {
				t.Fatalf("RepeatedParam(%q) = %q, want %q", c.query, got, c.want)
			}
		})
	}
}

// url.ParseQuery drops a pair whose value does not decode, so a parameter
// sent once well-formed and once malformed looks single to url.Values. The raw
// query still holds it twice (#2220).
func TestRepeatedParamInQuery(t *testing.T) {
	for _, c := range []struct {
		name, query, want string
	}{
		{"none", "client_id=a&state=s", ""},
		{"empty", "", ""},
		{"repeated", "client_id=a&client_id=b", "client_id"},
		{"one malformed occurrence", "client_id=a&client_id=%zz", "client_id"},
		{"malformed first", "state=%zz&state=s", "state"},
		{"encoded key", "client%5Fid=a&client_id=b", "client_id"},
		{"key without a value", "state&state=s", "state"},
		{"client_id and redirect_uri before the rest", "state=1&state=2&redirect_uri=x&redirect_uri=%zz", "redirect_uri"},
		{"unread parameter is ignored", "scope=a&scope=%zz&client_id=a", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := RepeatedParamInQuery(c.query, AuthorizeParams); got != c.want {
				t.Errorf("RepeatedParamInQuery(%q) = %q, want %q", c.query, got, c.want)
			}
		})
	}
}

func TestStateToEcho(t *testing.T) {
	if got := StateToEcho("state=a&response_type=code", "a"); got != "a" {
		t.Fatalf("single state: got %q", got)
	}
	if got := StateToEcho("state=a&response_type=code&response_type=x&state=b", "a"); got != "" {
		t.Fatalf("repeated state must not be echoed: got %q", got)
	}
}
