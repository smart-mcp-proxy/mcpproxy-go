package stdiobridge

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first signal arrives while initialize is in flight and the core then
// refuses it during the grace period: the client gets the refusal, but the
// bridge exits 0 (FR-015).
func TestBridge_SignalThenRefusalInGraceExitsZero(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				next.ServeHTTP(w, r)
				return
			}
			close(entered)
			<-release
			w.Header().Set(headerInstance, "inst-1")
			http.Error(w, "bad token", http.StatusUnauthorized)
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(initLine)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("initialize not sent")
	}
	h.cancel() // the first signal
	time.Sleep(100 * time.Millisecond)
	close(release)
	m := h.recv()
	assert.NotNil(t, m["error"])
	assert.NoError(t, h.wait())
}

// A response carrying a second, conflicting instance id is an instance
// change, not only an over-bound header.
func TestSingleInstance(t *testing.T) {
	h := http.Header{}
	h.Add(headerInstance, "inst-1")
	_, one := singleInstance(h)
	require.True(t, one)
	h.Add(headerInstance, "inst-2")
	_, one = singleInstance(h)
	assert.False(t, one)
}

// A non-2xx answer to initialize whose SSE body holds the matching
// JSON-RPC error relays that error (FR-009).
func TestBridge_InitializeRefusalInSSEIsRelayed(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(headerInstance, "inst-1")
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"code\":-32602,\"message\":\"core says no\"}}\n\n"))
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(initLine)
	m := h.recv()
	assert.Equal(t, "core says no", errorMessage(t, m))
	_ = h.wait()
}
