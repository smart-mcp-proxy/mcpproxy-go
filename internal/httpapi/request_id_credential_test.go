package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
)

// A client that sends the admin API key, or a credential-shaped value, as
// X-Request-Id gets a fresh id: the value would otherwise be echoed in the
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
