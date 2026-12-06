package remoteingress

import (
	"net/http"
	"strings"
	"testing"
)

func TestStrictLoopbackAuthority(t *testing.T) {
	good := []string{
		"localhost", "LOCALHOST", "LocalHost:8080", "127.0.0.1", "127.0.0.1:8080",
		"127.255.255.254:1", "127.1.2.3:65535", "[::1]", "[::1]:8080", "localhost:08080",
		"127.0.0.0", "127.0.0.1:1",
	}
	bad := []string{
		"", "localhost.", "localhost.:8080", "localhost:abc", "localhost:", "localhost:0",
		"localhost:65536", "localhost:123456", "user@localhost", "@localhost", "127.1",
		"127.0.1", "127.0.0.01", "0127.0.0.1", "127.0.0.1.", "128.0.0.1", "0.0.0.0",
		"[::ffff:127.0.0.1]", "[0:0:0:0:0:0:0:1]", "::1", "[::1", "[::1]x", "[::1]:",
		"foo.localhost", "localhost.evil", "localhost.evil.com", "evil.com", "mcp.example.com",
		"127.0.0.1%2f", "%6cocalhost", "127.0.0.1 ", " localhost", "localhost:8080:1",
		"10.0.0.1:8080", "[fe80::1%25lo0]", "127.0.0.256", "127.0.0.1:+80", "127.0.0.1:-1",
		"localhost:8080/", "LOCALHOST\x00", "locałhost",
	}
	for _, a := range good {
		if !StrictLoopbackAuthority(a) {
			t.Errorf("%q must be a strict loopback authority", a)
		}
	}
	for _, a := range bad {
		if StrictLoopbackAuthority(a) {
			t.Errorf("%q must NOT be a strict loopback authority", a)
		}
	}
}

func newReq(method, target, host string) *http.Request {
	r, err := http.NewRequest(method, "http://placeholder"+target, nil)
	if err != nil {
		panic(err)
	}
	r.RequestURI = target
	r.Host = host
	r.RemoteAddr = "127.0.0.1:50000"
	return r
}

func TestClassify(t *testing.T) {
	type tc struct {
		name   string
		mod    func(r *http.Request)
		ipc    bool
		extra  []string
		remote bool
		signal Signal
	}
	cases := []tc{
		{name: "plain local", remote: false},
		{name: "ipv6 local", mod: func(r *http.Request) { r.Host = "[::1]:8080"; r.RemoteAddr = "[::1]:5000" }},
		{name: "mapped peer is loopback", mod: func(r *http.Request) { r.RemoteAddr = "[::ffff:127.0.0.1]:5000" }},
		{name: "public host", mod: func(r *http.Request) { r.Host = "mcp.example.com" }, remote: true, signal: SignalAuthority},
		{name: "missing host on tcp", mod: func(r *http.Request) { r.Host = "" }, remote: true, signal: SignalAuthority},
		{name: "missing host on ipc http/1.0", ipc: true, mod: func(r *http.Request) {
			r.Host = ""
			r.RemoteAddr = ""
			r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.0", 1, 0
		}, remote: true, signal: SignalAuthority},
		{name: "empty host field on ipc http/1.1", ipc: true, mod: func(r *http.Request) { r.Host = ""; r.RemoteAddr = "" }, remote: true, signal: SignalAuthority},
		{name: "long-s localhost", mod: func(r *http.Request) { r.Host = "localho\u017ft:8080" }, remote: true, signal: SignalAuthority},
		{name: "public host on ipc", ipc: true, mod: func(r *http.Request) { r.Host = "mcp.example.com"; r.RemoteAddr = "@" }, remote: true, signal: SignalAuthority},
		{name: "ipc ignores peer", ipc: true, mod: func(r *http.Request) { r.RemoteAddr = "" }},
		{name: "h2 host header differs from authority", mod: func(r *http.Request) { r.Header["Host"] = []string{"evil.com"} }, remote: true, signal: SignalAuthority},
		{name: "h2 host header same case-insensitive", mod: func(r *http.Request) { r.Header["Host"] = []string{"LOCALHOST:8080"} }},
		{name: "h2 host header differs only by port", mod: func(r *http.Request) { r.Header["Host"] = []string{"localhost"} }, remote: true, signal: SignalAuthority},
		{name: "two host headers", mod: func(r *http.Request) { r.Header["Host"] = []string{"localhost:8080", "localhost:8080"} }, remote: true, signal: SignalAuthority},
		{name: "empty host header value", mod: func(r *http.Request) { r.Header["Host"] = []string{""} }, remote: true, signal: SignalAuthority},
		{name: "absolute form", mod: func(r *http.Request) { r.RequestURI = "http://localhost:8080/mcp" }, remote: true, signal: SignalTarget},
		{name: "connect", mod: func(r *http.Request) { r.Method = http.MethodConnect; r.RequestURI = "localhost:8080" }, remote: true, signal: SignalTarget},
		{name: "connect with path", mod: func(r *http.Request) { r.Method = http.MethodConnect }, remote: true, signal: SignalTarget},
		{name: "options star", mod: func(r *http.Request) { r.Method = http.MethodOptions; r.RequestURI = "*" }, remote: true, signal: SignalTarget},
		{name: "empty target", mod: func(r *http.Request) { r.RequestURI = "" }, remote: true, signal: SignalTarget},
		{name: "non-loopback peer", mod: func(r *http.Request) { r.RemoteAddr = "10.0.0.5:5000" }, remote: true, signal: SignalPeer},
		{name: "garbage peer", mod: func(r *http.Request) { r.RemoteAddr = "nonsense" }, remote: true, signal: SignalPeer},
		{name: "empty peer on tcp", mod: func(r *http.Request) { r.RemoteAddr = "" }, remote: true, signal: SignalPeer},
		{name: "x-forwarded-for", mod: func(r *http.Request) { r.Header.Set("X-Forwarded-For", "1.2.3.4") }, remote: true, signal: SignalHeader},
		{name: "x-forwarded-anything", mod: func(r *http.Request) { r.Header.Set("X-Forwarded-Whatever", "") }, remote: true, signal: SignalHeader},
		{name: "lower-case raw key", mod: func(r *http.Request) { r.Header["x-forwarded-proto"] = []string{"https"} }, remote: true, signal: SignalHeader},
		{name: "underscore spelling", mod: func(r *http.Request) { r.Header["X_Forwarded_For"] = []string{"1.2.3.4"} }, remote: true, signal: SignalHeader},
		{name: "empty value counts", mod: func(r *http.Request) { r.Header["Forwarded"] = []string{""} }, remote: true, signal: SignalHeader},
		{name: "nil value slice counts", mod: func(r *http.Request) { r.Header["Via"] = nil }, remote: true, signal: SignalHeader},
		{name: "via", mod: func(r *http.Request) { r.Header.Set("Via", "1.1 proxy") }, remote: true, signal: SignalHeader},
		{name: "x-real-ip", mod: func(r *http.Request) { r.Header.Set("X-Real-IP", "1.2.3.4") }, remote: true, signal: SignalHeader},
		{name: "true-client-ip", mod: func(r *http.Request) { r.Header.Set("True-Client-IP", "1.2.3.4") }, remote: true, signal: SignalHeader},
		{name: "cdn-loop", mod: func(r *http.Request) { r.Header.Set("CDN-Loop", "cloudflare") }, remote: true, signal: SignalHeader},
		{name: "cf-ray only (rewritten host)", mod: func(r *http.Request) { r.Header.Set("Cf-Ray", "abc") }, remote: true, signal: SignalHeader},
		{name: "cf-anything", mod: func(r *http.Request) { r.Header["CF-Visitor"] = []string{`{"scheme":"https"}`} }, remote: true, signal: SignalHeader},
		{name: "configured header", extra: []string{"x-visitor-addr"}, mod: func(r *http.Request) { r.Header.Set("X-Visitor-Addr", "1.2.3.4") }, remote: true, signal: SignalHeader},
		{name: "configured header mixed case", extra: []string{"X-Visitor-Addr"}, mod: func(r *http.Request) { r.Header["x-visitor-addr"] = []string{"1"} }, remote: true, signal: SignalHeader},
		{name: "header on ipc", ipc: true, mod: func(r *http.Request) { r.Header.Set("CF-Ray", "x") }, remote: true, signal: SignalHeader},
		{name: "unrelated header", mod: func(r *http.Request) { r.Header.Set("X-Forwarder", "no"); r.Header.Set("Cfg", "no") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newReq(http.MethodGet, "/mcp", "localhost:8080")
			if c.mod != nil {
				c.mod(r)
			}
			got := Classify(r, c.ipc, c.extra)
			if got.Remote != c.remote {
				t.Fatalf("remote = %v, want %v (signal %s)", got.Remote, c.remote, got.Signal)
			}
			if c.remote && got.Signal != c.signal {
				t.Fatalf("signal = %s, want %s", got.Signal, c.signal)
			}
			if !c.remote && got.Signal != SignalNone {
				t.Fatalf("local request carries signal %s", got.Signal)
			}
		})
	}
}

func TestCarriesRemoteCredential(t *testing.T) {
	for _, tok := range []string{"mcp_rat_abc", "mcp_rrt_abc", "mcp_rac_abc"} {
		r := newReq(http.MethodGet, "/mcp", "localhost")
		r.Header.Set("Authorization", "Bearer "+tok)
		if !CarriesRemoteCredential(r) {
			t.Errorf("Authorization %s not detected", tok)
		}
		r = newReq(http.MethodGet, "/mcp", "localhost")
		r.Header.Set("X-Api-Key", tok)
		if !CarriesRemoteCredential(r) {
			t.Errorf("X-API-Key %s not detected", tok)
		}
		r = newReq(http.MethodGet, "/mcp?apikey="+tok, "localhost")
		if !CarriesRemoteCredential(r) {
			t.Errorf("apikey query %s not detected", tok)
		}
		// an escaped credential next to a malformed escape (QueryUnescape of
		// the whole query fails; the MCP handler still recovers apikey)
		esc := strings.Replace(tok, "_", "%5F", 1)
		r = newReq(http.MethodGet, "/mcp?bad=%zz&apikey="+esc, "localhost")
		if !CarriesRemoteCredential(r) {
			t.Errorf("escaped apikey %s next to a malformed escape not detected", tok)
		}
		r = newReq(http.MethodGet, "/mcp", "localhost")
		r.Header["authorization"] = []string{"x", "bearer " + upper(tok)}
		if !CarriesRemoteCredential(r) {
			t.Errorf("second, upper-case Authorization %s not detected", tok)
		}
	}
	r := newReq(http.MethodGet, "/mcp", "localhost")
	r.Header.Set("Authorization", "Bearer mcp_oat_abc")
	r.Header.Set("X-API-Key", "mcp_agt_abc")
	if CarriesRemoteCredential(r) {
		t.Error("loopback and agent tokens are not remote credentials")
	}
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}
