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
