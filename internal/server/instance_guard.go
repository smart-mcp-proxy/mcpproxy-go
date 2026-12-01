package server

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

// InstanceHeader carries the id of the HTTP serving run (Spec 141 FR-009c).
const InstanceHeader = "X-MCPProxy-Instance"

// instanceRestartedBody is the 404 body for a request carrying another run's id.
const instanceRestartedBody = `{"error":"MCPProxy restarted; start a new session"}`

// newInstanceID returns a random id for one HTTP serving run: 16 bytes, hex.
func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on supported platforms; a fixed id would
		// defeat the guard, so fail loudly.
		panic("instance id: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// isMCPPath reports whether path is one of the core's MCP mounts.
func isMCPPath(path string) bool {
	switch {
	case path == "/mcp", strings.HasPrefix(path, "/mcp/"):
		return true
	case path == "/v1/tool_code", path == "/v1/tool-code":
		return true
	}
	return false
}

// instanceGuard wraps the whole mux of one serving run (FR-009c). It sets
// X-MCPProxy-Instance on every MCP path and on /ready, and answers 404 before
// authentication and dispatch when an MCP request names another run's id: a
// restarted core would otherwise accept the old session id silently (mcp-go's
// default session manager tracks nothing) and run the request without the
// client's handshake and profile. Requests without the header are unaffected.
func instanceGuard(id string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpPath := isMCPPath(r.URL.Path)
		if mcpPath || r.URL.Path == "/ready" {
			w.Header().Set(InstanceHeader, id)
		}
		if mcpPath {
			// Any value other than this run's id — an empty one or a second
			// value included — is refused; only a request without the header
			// is unaffected.
			if vals, present := r.Header[http.CanonicalHeaderKey(InstanceHeader)]; present && (len(vals) != 1 || vals[0] != id) {
				w.Header().Set("Content-Type", "application/json")
				// The refusal depends on the request's instance header and
				// must never be served from a cache to another request.
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Add("Vary", InstanceHeader)
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(instanceRestartedBody))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
