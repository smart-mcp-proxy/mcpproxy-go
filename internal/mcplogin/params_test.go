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
