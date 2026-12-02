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
