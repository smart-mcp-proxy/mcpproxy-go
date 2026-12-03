package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// A socket client (no key needed) that sends the admin API key, or any
// client that sends a credential-shaped value, as X-Request-Id gets a fresh id: the value would otherwise be echoed in the
// response, written to request-scoped logs and stored on activity rows.
func TestRequestIDMiddleware_ReplacesCredentialValues(t *testing.T) {
	adminKey := strings.Repeat("0123456789abcdef", 4)
	mw := requestIDMiddleware(func() string { return adminKey })
	for name, sent := range map[string]string{
		"admin key":          adminKey,
		"admin key prefixed": "trace-" + adminKey,
		"admin key suffixed": adminKey + "-7",
		"admin key embedded": "run_" + adminKey + "_2",
		"agent token":        "mcp_agt_" + strings.Repeat("a1B2", 8),
		"github pat":         "ghp_" + strings.Repeat("x", 36),
	} {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req = req.WithContext(transport.TagConnectionContext(req.Context(), transport.ConnectionSourceTray))
		req.Header.Set(reqcontext.RequestIDHeader, sent)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if seen == sent || seen == "" {
			t.Errorf("%s: context request id = %q, want a fresh id", name, seen)
		}
		if got := rec.Header().Get(reqcontext.RequestIDHeader); got != seen {
			t.Errorf("%s: response X-Request-Id = %q, want %q", name, got, seen)
		}
	}

	var seen string
	h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = reqcontext.GetRequestID(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "my-run-42" {
		t.Errorf("ordinary id = %q, want it kept", seen)
	}
}

// An id that carries a credential presented on the same request (a session
// cookie, a bearer token, the X-API-Key header or ?apikey=) is replaced too:
// a server-edition session id is a plain UUID, the same shape as an ordinary
// request id, so only the request itself can tell them apart.
func TestRequestIDMiddleware_ReplacesCredentialsOfTheSameRequest(t *testing.T) {
	session := "3f2b8c1e-9d4a-4b7e-8f21-6c5d0a9e7b13"
	mw := requestIDMiddleware(nil)
	cases := map[string]struct {
		sent  string
		setup func(*http.Request)
	}{
		"session cookie": {session, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "mcpproxy_session", Value: session})
		}},
		"session cookie embedded": {"trace-" + session, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "mcpproxy_session", Value: session})
		}},
		"bearer token": {session, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+session)
		}},
		"x-api-key header": {session, func(r *http.Request) {
			r.Header.Set("X-API-Key", session)
		}},
		"apikey query": {session, func(r *http.Request) {
			r.URL.RawQuery = "apikey=" + session
		}},
	}
	for name, tc := range cases {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.Header.Set(reqcontext.RequestIDHeader, tc.sent)
		tc.setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == tc.sent || seen == "" {
			t.Errorf("%s: context request id = %q, want a fresh id", name, seen)
		}
	}

	// A short cookie value (a preference such as theme=dark) is not a
	// credential and must not knock out a label that happens to contain it.
	var seen string
	h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = reqcontext.GetRequestID(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set(reqcontext.RequestIDHeader, "dark-run-42")
	req.AddCookie(&http.Cookie{Name: "theme", Value: "dark"})
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "dark-run-42" {
		t.Errorf("label with a short cookie value = %q, want it kept", seen)
	}
}

// Every value of a repeated credential header or parameter counts, and a
// request presenting more candidates than the scan bound gets a fresh id
// without the scan (bounded work before authentication, fail closed).
func TestRequestIDMiddleware_RepeatedAndManyPresentedValues(t *testing.T) {
	secret := "3f2b8c1e-9d4a-4b7e-8f21-6c5d0a9e7b13"
	mw := requestIDMiddleware(nil)
	run := func(sent string, setup func(*http.Request)) string {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.Header.Set(reqcontext.RequestIDHeader, sent)
		setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}
	if got := run(secret, func(r *http.Request) {
		r.Header.Add("Authorization", "Bearer "+strings.Repeat("z", 32))
		r.Header.Add("Authorization", "Bearer "+secret)
	}); got == secret {
		t.Error("second Authorization value: id kept, want a fresh id")
	}
	if got := run(secret, func(r *http.Request) {
		r.Header.Add("X-API-Key", strings.Repeat("z", 32))
		r.Header.Add("X-API-Key", secret)
	}); got == secret {
		t.Error("second X-API-Key value: id kept, want a fresh id")
	}
	if got := run(secret, func(r *http.Request) {
		r.URL.RawQuery = "apikey=" + strings.Repeat("z", 32) + "&apikey=" + secret
	}); got == secret {
		t.Error("second apikey value: id kept, want a fresh id")
	}
	if got := run("my-run-42", func(r *http.Request) {
		for i := 0; i <= maxPresentedSecrets; i++ {
			r.AddCookie(&http.Cookie{Name: fmt.Sprintf("c%d", i), Value: fmt.Sprintf("%032d", i)})
		}
	}); got == "my-run-42" {
		t.Error("more presented values than the bound: id kept, want a fresh id")
	}
}

// Discovery is bounded too: a query string or cookie header larger than the
// parsing budget replaces the id before anything is parsed.
func TestRequestIDMiddleware_OversizedCredentialInputs(t *testing.T) {
	mw := requestIDMiddleware(nil)
	for name, setup := range map[string]func(*http.Request){
		"query":  func(r *http.Request) { r.URL.RawQuery = "x=" + strings.Repeat("a", maxPresentedInputBytes) },
		"cookie": func(r *http.Request) { r.Header.Set("Cookie", "x="+strings.Repeat("a", maxPresentedInputBytes)) },
	} {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == "my-run-42" {
			t.Errorf("%s over the budget: id kept, want a fresh id", name)
		}
	}
}

// Over TCP the admin key is checked only as a credential the request itself
// presents: a standalone check would let an unauthenticated caller test key
// guesses on /healthz by watching whether its id is echoed. An authenticated
// administrator presents the key, so its id is still replaced.
func TestRequestIDMiddleware_AdminKeyIsNoOracleOverTCP(t *testing.T) {
	adminKey := strings.Repeat("0123456789abcdef", 4)
	mw := requestIDMiddleware(func() string { return adminKey })
	run := func(setup func(*http.Request)) string {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set(reqcontext.RequestIDHeader, "trace-"+adminKey)
		setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}
	if got := run(func(*http.Request) {}); got != "trace-"+adminKey {
		t.Errorf("unauthenticated TCP guess: id = %q, want it echoed unchanged (no oracle)", got)
	}
	if got := run(func(r *http.Request) { r.Header.Set("X-API-Key", adminKey) }); got == "trace-"+adminKey {
		t.Error("TCP request presenting the admin key: id kept, want a fresh id")
	}
}

// A credential slot (Authorization, X-API-Key, ?apikey=) counts whatever its
// length: an operator may configure a short admin key. Only cookie values
// need the minimum, since short ones are preferences rather than secrets.
func TestRequestIDMiddleware_ShortPresentedKey(t *testing.T) {
	short := "Abc123def456ghi" // 15 bytes, a valid configured key
	mw := requestIDMiddleware(func() string { return short })
	for name, setup := range map[string]func(*http.Request){
		"x-api-key": func(r *http.Request) { r.Header.Set("X-API-Key", short) },
		"bearer":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+short) },
		"apikey":    func(r *http.Request) { r.URL.RawQuery = "apikey=" + short },
	} {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.Header.Set(reqcontext.RequestIDHeader, "run-"+short)
		setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == "run-"+short {
			t.Errorf("%s: short presented key kept in the id, want a fresh id", name)
		}
	}
}

// The budget covers every credential source and charges each header field,
// so many empty fields or one huge Authorization value cannot make the
// pre-authentication scan walk the whole 1 MiB header allowance.
func TestRequestIDMiddleware_BudgetCoversFieldsAndAuthorization(t *testing.T) {
	mw := requestIDMiddleware(nil)
	for name, setup := range map[string]func(*http.Request){
		"many empty cookie fields": func(r *http.Request) {
			for i := 0; i < maxPresentedInputBytes/presentedFieldCost+1; i++ {
				r.Header.Add("Cookie", "")
			}
		},
		"oversized authorization": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+strings.Repeat("a", maxPresentedInputBytes))
		},
		"oversized x-api-key": func(r *http.Request) {
			r.Header.Set("X-API-Key", strings.Repeat("a", maxPresentedInputBytes))
		},
	} {
		var seen string
		h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		setup(req)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == "my-run-42" {
			t.Errorf("%s: id kept, want a fresh id", name)
		}
	}
}

// A bearer token after a tab is presented like one after a space: an id
// carrying it is replaced.
func TestRequestIDMiddleware_TabSeparatedAuthorization(t *testing.T) {
	token := "opaque-" + strings.Repeat("t0k3n", 6)
	var seen string
	h := requestIDMiddleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = reqcontext.GetRequestID(r.Context())
	}))
	for name, auth := range map[string]string{
		"single tab":                  "Bearer\t" + token,
		"tab then space":              "Bearer\t " + token,
		"spaces and tabs, both sides": "Bearer \t \t" + token + "\t ",
	} {
		seen = ""
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("Authorization", auth)
		req.Header.Set(reqcontext.RequestIDHeader, "trace-"+token)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == "" || strings.Contains(seen, token) {
			t.Errorf("%s: id %q kept the bearer token", name, seen)
		}
	}
}

// The 32-value cap counts every source together: 16 X-API-Key and 16
// ?apikey= values that the id does not contain leave it alone, and one more
// qualifying cookie replaces it.
func TestRequestIDMiddleware_PresentedValueCapAcrossSources(t *testing.T) {
	run := func(withCookie bool) string {
		var seen string
		h := requestIDMiddleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		q := url.Values{}
		for i := 0; i < 16; i++ {
			q.Add("apikey", fmt.Sprintf("query-key-%02d", i))
		}
		req := httptest.NewRequest(http.MethodGet, "/healthz?"+q.Encode(), nil)
		for i := 0; i < 16; i++ {
			req.Header.Add("X-API-Key", fmt.Sprintf("header-key-%02d", i))
		}
		if withCookie {
			req.AddCookie(&http.Cookie{Name: "s", Value: strings.Repeat("c", minPresentedSecretLen)})
		}
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}
	if got := run(false); got != "my-run-42" {
		t.Errorf("32 values: id = %q, want it kept", got)
	}
	if got := run(true); got == "my-run-42" {
		t.Errorf("33 values across sources: id kept, want a fresh id")
	}
}

// The budget is one total over the raw query and every Authorization,
// X-API-Key and Cookie field (its untrimmed bytes plus presentedFieldCost): an
// ordinary id survives at exactly the limit, and one more byte anywhere, here
// a second space after the Bearer scheme, replaces it.
func TestRequestIDMiddleware_CombinedBudgetAtTheLimit(t *testing.T) {
	const apiKey = "short-key"
	build := func(authSep string) *http.Request {
		auth := "Bearer" + authSep + "tok"
		cookie := "a=b"
		// Sized so the single-space request totals exactly the limit.
		fixed := len(apiKey) + len("Bearer tok") + len(cookie) + 3*presentedFieldCost
		query := "q=" + strings.Repeat("x", maxPresentedInputBytes-fixed-len("q="))
		req := httptest.NewRequest(http.MethodGet, "/healthz?"+query, nil)
		req.Header.Set("X-API-Key", apiKey)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Cookie", cookie)
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		return req
	}
	run := func(req *http.Request) string {
		var seen string
		h := requestIDMiddleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}
	atLimit := build(" ")
	total := len(atLimit.URL.RawQuery) + len(apiKey) + len("Bearer tok") + len("a=b") + 3*presentedFieldCost
	if total != maxPresentedInputBytes {
		t.Fatalf("fixture total = %d, want %d", total, maxPresentedInputBytes)
	}
	if got := run(atLimit); got != "my-run-42" {
		t.Errorf("at the limit: id = %q, want it kept", got)
	}
	if got := run(build("  ")); got == "my-run-42" {
		t.Errorf("one byte over (an extra space after the scheme): id kept, want a fresh id")
	}
}

// Over HTTP/2 the server joins separate Cookie fields into one before the
// middleware runs; the cookies cost what separate HTTP/1 fields cost, so many
// tiny cookies still exhaust the budget.
func TestRequestIDMiddleware_HTTP2JoinedCookiesCostPerCookie(t *testing.T) {
	cookies := maxPresentedInputBytes/presentedFieldCost + 1

	// The joined form, as net/http hands it over for HTTP/2.
	t.Run("joined field", func(t *testing.T) {
		var seen string
		h := requestIDMiddleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("Cookie", strings.TrimSuffix(strings.Repeat("p=q; ", cookies), "; "))
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == "my-run-42" {
			t.Errorf("id kept, want a fresh id")
		}
	})

	t.Run("real HTTP/2", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(requestIDMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, r.ProtoMajor)
		})))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		client := srv.Client() // HTTP/2-capable when EnableHTTP2 is set
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < cookies; i++ {
			req.Header.Add("Cookie", "p=q")
		}
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("protocol = %s, want HTTP/2", resp.Proto)
		}
		if got := resp.Header.Get(reqcontext.RequestIDHeader); got == "my-run-42" || got == "" {
			t.Errorf("response X-Request-Id = %q, want a fresh id", got)
		}
	})
}

// Separate Cookie fields (HTTP/1) and the one field HTTP/2 joins them into
// cost exactly the same: both keep an id at the limit and replace it one byte
// over.
func TestRequestIDMiddleware_SplitAndJoinedCookiesCostTheSame(t *testing.T) {
	cookies := []string{"p=q", "r=s"}
	split := len("p=q") + len("r=s") + 2*presentedFieldCost
	run := func(queryLen int, joined bool) string {
		var seen string
		h := requestIDMiddleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen = reqcontext.GetRequestID(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/healthz?q="+strings.Repeat("x", queryLen-len("q=")), nil)
		if joined {
			req.Header.Set("Cookie", strings.Join(cookies, "; "))
		} else {
			for _, c := range cookies {
				req.Header.Add("Cookie", c)
			}
		}
		req.Header.Set(reqcontext.RequestIDHeader, "my-run-42")
		h.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}
	atLimit := maxPresentedInputBytes - split
	for _, joined := range []bool{false, true} {
		if got := run(atLimit, joined); got != "my-run-42" {
			t.Errorf("joined=%v at the limit: id = %q, want it kept", joined, got)
		}
		if got := run(atLimit+1, joined); got == "my-run-42" {
			t.Errorf("joined=%v one byte over: id kept, want a fresh id", joined)
		}
	}
}
