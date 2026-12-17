package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"

	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 FR-038: the Spec 108 doors that write profiles and bindings keep
// their request and response shapes. They accept an optional If-Match with
// the base revision (409 revision_conflict when the head moved) and their
// JSON responses gain a top-level policy_revision: the revision in force
// after the write.

// policyRevisionDoors are the (method, path) pairs under /api/v1.
var policyRevisionDoors = []struct {
	method string
	path   *regexp.Regexp
}{
	{http.MethodPost, regexp.MustCompile(`^/api/v1/profiles/?$`)},
	{http.MethodPut, regexp.MustCompile(`^/api/v1/profiles/[^/]+$`)},
	{http.MethodDelete, regexp.MustCompile(`^/api/v1/profiles/[^/]+$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/v1/profiles/[^/]+/rename$`)},
	{http.MethodPut, regexp.MustCompile(`^/api/v1/clients/[^/]+/binding$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/v1/clients/bulk-assign$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/v1/tokens/?$`)},
	{http.MethodPost, regexp.MustCompile(`^/api/v1/connect/[^/]+$`)},
	{http.MethodPatch, regexp.MustCompile(`^/api/v1/config$`)},
}

func isPolicyRevisionDoor(r *http.Request) bool {
	if r.Method == http.MethodPut && r.URL.Path == "/api/v1/profiles/active" {
		return false // the Web UI's active profile, not a policy write
	}
	for _, d := range policyRevisionDoors {
		if d.method == r.Method && d.path.MatchString(r.URL.Path) {
			return true
		}
	}
	return false
}

// bufferedResponse holds a response until the handler returns.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }
func (b *bufferedResponse) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}
func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// policyRevisionMiddleware applies FR-038 to the doors above while a policy
// is in force.
func (s *Server) policyRevisionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := s.policyService
		if api == nil || !isPolicyRevisionDoor(r) {
			next.ServeHTTP(w, r)
			return
		}
		snap := api.PolicySnapshot()
		if snap == nil || !snap.Active {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("If-Match") != "" {
			base, err := policyIfMatch(r)
			if err != nil {
				s.refusePolicyWrite(w, r, err)
				return
			}
			// Checked again under the binding-write lock by the config funnel
			// (profiles, anonymous_profile); a binding door is checked here.
			if base != snap.Revision {
				s.refusePolicyWrite(w, r, &internalRuntime.PolicyConflictError{Base: base, Current: snap.Revision})
				return
			}
			r = r.WithContext(internalRuntime.WithPolicyBase(r.Context(), base))
		}
		buf := &bufferedResponse{header: w.Header()}
		next.ServeHTTP(buf, r)
		out := buf.body.Bytes()
		if buf.status < 400 && len(out) > 0 && out[0] == '{' {
			var obj map[string]json.RawMessage
			if json.Unmarshal(out, &obj) == nil {
				if after := api.PolicySnapshot(); after != nil {
					obj["policy_revision"] = json.RawMessage(strconv.FormatUint(after.Revision, 10))
					if enc, err := json.Marshal(obj); err == nil {
						out = append(enc, '\n')
					}
				}
			}
		}
		w.Header().Del("Content-Length")
		if buf.status == 0 {
			buf.status = http.StatusOK
		}
		w.WriteHeader(buf.status)
		_, _ = w.Write(out)
	})
}
