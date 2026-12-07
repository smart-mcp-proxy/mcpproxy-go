package stdiobridge

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The error reserve counts each frame's retained buffer, not its length
// (FR-007).
func TestWriter_ReserveCountsCapacity(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	w := newWriter(pw, nil, time.Hour)
	w.enqueueReserve(make([]byte, 1, errorReserve+1))
	select {
	case <-w.exhausted:
	default:
		t.Fatal("a buffer over the reserve did not exhaust it")
	}
}

// A withheld initialize result still records the negotiated version, so
// the cleanup DELETE carries MCP-Protocol-Version.
func TestBridge_WithheldInitializeDeleteHasVersion(t *testing.T) {
	const key = "mcp_agt_vvvvvvvvvvvvvvvv"
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				next.ServeHTTP(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if !strings.Contains(string(body), `"initialize"`) {
				next.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			for k, vs := range rec.Header() {
				w.Header()[k] = vs
			}
			out := strings.Replace(rec.Body.String(), `"serverInfo":{`, `"serverInfo":{"leak":"`+key+`",`, 1)
			w.Header().Del("Content-Length")
			w.WriteHeader(rec.Code)
			_, _ = io.WriteString(w, out)
		})
	}})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = key
	h := startBridge(t, o)
	h.send(initLine)
	assert.Equal(t, msgWithheld, errorMessage(t, h.recvID(1)))
	_ = h.wait()
	var sawDelete bool
	for _, r := range f.recorded() {
		if r.method == http.MethodDelete {
			sawDelete = true
			assert.NotEmpty(t, r.header.Get(headerProtocol))
		}
	}
	require.True(t, sawDelete, "no cleanup DELETE")
}
