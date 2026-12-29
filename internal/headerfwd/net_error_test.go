package headerfwd

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

// A scrubbed value can be part of the upstream's own host name. The error must
// still be recognised as a network failure, without giving the value back.
func TestScrubErrorFuncKeepsNetworkErrorTypes(t *testing.T) {
	scrub := func(s string) string { return strings.ReplaceAll(s, "acme", "[x]") }
	dns := &net.DNSError{Err: "no such host", Name: "acme.example.com", IsNotFound: true, IsTimeout: true}
	raw := &url.Error{Op: "Post", URL: "https://acme.example.com/mcp",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: dns}}
	got := ScrubErrorFunc(fmt.Errorf("connect: %w", raw), scrub)

	var ue *url.Error
	var oe *net.OpError
	var de *net.DNSError
	var ne net.Error
	if !errors.As(got, &ue) || !errors.As(got, &oe) || !errors.As(got, &de) || !errors.As(got, &ne) {
		t.Fatal("network error types must stay reachable")
	}
	if !ne.Timeout() || !de.IsNotFound {
		t.Fatal("classification must survive")
	}
	for _, e := range []error{got, ue, ue.Err, oe, oe.Err, de, ne} {
		if strings.Contains(fmt.Sprintf("%v %+v", e, e), "acme") {
			t.Fatalf("value leaked: %v", e)
		}
	}
	if raw.URL != "https://acme.example.com/mcp" || dns.Name != "acme.example.com" {
		t.Fatal("the original must not be modified")
	}

	refused := ScrubErrorFunc(&url.Error{Op: "Post", URL: "http://acme/", Err: syscall.ECONNREFUSED}, scrub)
	if !errors.Is(refused, syscall.ECONNREFUSED) {
		t.Fatal("errors.Is must keep working")
	}
	if clean := errors.New("clean"); ScrubErrorFunc(clean, scrub) != clean || ScrubErrorFunc(clean, nil) != clean {
		t.Fatal("a clean error is returned unchanged")
	}
}

func TestScrubErrorFuncDropsAddressHoldingTheValue(t *testing.T) {
	scrub := func(s string) string { return strings.ReplaceAll(s, "10.9.8.7", "[x]") }
	addr := &net.TCPAddr{IP: net.IPv4(10, 9, 8, 7), Port: 80}
	got := ScrubErrorFunc(&net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: syscall.ECONNREFUSED}, scrub)
	var oe *net.OpError
	if !errors.As(got, &oe) || oe.Addr != nil || strings.Contains(oe.Error(), "10.9.8.7") {
		t.Fatalf("address leaked or type lost: %v", oe)
	}
}
