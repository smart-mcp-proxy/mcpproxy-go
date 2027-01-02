package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// Spec 139 FR-021 / SC-006: on streamable HTTP, a read whose answer is ten
// times over the cap is refused, mcpproxy stops reading near the cap, and the
// memory it holds for the read is bounded by the cap. The upstream declares no
// length, so only the reader itself can notice.
func TestClient_ReadResource_TenTimesOverTheCapStaysBounded(t *testing.T) {
	disableOAuthForTest(t)
	const body = 10 * MaxResourceResponseBytes
	var sent, peak, base atomic.Int64
	liveHeap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	ended := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.ID == nil:
			w.WriteHeader(http.StatusAccepted)
		case req.Method == "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"resources":{}},"serverInfo":{"name":"big","version":"1"}}}`, req.ID)
		case req.Method == "resources/read":
			defer close(ended)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"contents":[{"uri":"big://x","text":"`, req.ID)
			chunk := make([]byte, 256<<10)
			for i := range chunk {
				chunk[i] = 'a'
			}
			for n := 0; n < body; n += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				sent.Add(int64(len(chunk)))
				if used := liveHeap() - base.Load(); used > peak.Load() {
					peak.Store(used)
				}
			}
			_, _ = io.WriteString(w, `"}]}}`)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
		}
	}))
	t.Cleanup(ts.Close)

	c, err := NewClient("big-client", &config.ServerConfig{Name: "big", Protocol: "streamable-http", URL: ts.URL, Enabled: true},
		zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { _ = c.Disconnect() })

	base.Store(liveHeap()) // before the read starts, so everything held for it counts
	_, err = c.ReadResource(ctx, "big://x")
	var tooLarge *ResourceTooLargeError
	require.True(t, errors.As(err, &tooLarge), "got %v", err)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the upstream is still sending: the connection was not ended at the cap")
	}
	t.Logf("sent %d KiB, peak live heap +%d KiB", sent.Load()>>10, peak.Load()>>10)
	assert.Less(t, sent.Load(), int64(3*MaxResourceResponseBytes), "reading stops near the cap")
	// The reader doubles its buffer, so just before the cap it can hold the old
	// buffer and one of twice the size at once: three times the cap, whatever
	// the size of the answer.
	assert.Less(t, peak.Load(), int64(4*MaxResourceResponseBytes), "memory for the read is bounded by the cap, not by the answer")
}
