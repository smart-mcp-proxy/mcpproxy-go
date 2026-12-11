package httpx

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestURLParseReason_NeverQuotesTheURL(t *testing.T) {
	const secret = "S3CRETVALUE"
	for _, raw := range []string{
		"http://user:" + secret + "@host:80x/p?token=" + secret + "#" + secret,
		"http://host:" + secret + "/p",
		"http://user:" + secret + "/p",
		"http://host/%zz?token=" + secret,
		"http://us er:" + secret + "@host/",
		"http://ho st/?token=" + secret,
		"http://host/\x7f?token=" + secret,
		":" + secret,
	} {
		_, err := url.Parse(raw)
		if err == nil {
			t.Fatalf("url.Parse(%q) succeeded; the case is useless", raw)
		}
		reason := URLParseReason(err)
		if reason == "" {
			t.Errorf("URLParseReason(%v) is empty", err)
		}
		if strings.Contains(reason, secret) {
			t.Errorf("URLParseReason(%v) = %q, leaks the secret", err, reason)
		}
	}
	if got := URLParseReason(errors.New("plain")); got != "plain" {
		t.Errorf("URLParseReason(plain) = %q", got)
	}
	if got := URLParseReason(nil); got != "" {
		t.Errorf("URLParseReason(nil) = %q", got)
	}
}
