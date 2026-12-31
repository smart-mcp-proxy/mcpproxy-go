package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// subscribeFixture is a streamable-HTTP upstream that records subscription
// requests and can push resources/updated on its GET stream.
type subscribeFixture struct {
	mu   sync.Mutex
	seq  int
	live map[string]bool
	reqs []string // "<session> <method> <uri>"
	push chan string
}

func (f *subscribeFixture) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func (f *subscribeFixture) forgetSessions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live = map[string]bool{}
}

func (f *subscribeFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get("Mcp-Session-Id")
	f.mu.Lock()
	live := f.live[sid]
	f.mu.Unlock()
	if r.Method == http.MethodGet {
		if !live {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case uri := <-f.push:
				_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%q}}\n\n", uri)
				w.(http.Flusher).Flush()
			}
		}
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
			URI             string `json:"uri"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &req)
	result := map[string]any{}
	switch {
	case r.Method == http.MethodDelete:
		return
	case req.Method == "initialize":
		f.mu.Lock()
		f.seq++
		sid = fmt.Sprintf("s%d", f.seq)
		f.live[sid] = true
		f.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", sid)
		result = map[string]any{"protocolVersion": req.Params.ProtocolVersion, "serverInfo": map[string]any{"name": "sub", "version": "1"},
			"capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{"subscribe": true}}}
	case !live:
		w.WriteHeader(http.StatusNotFound)
		return
	case len(req.ID) == 0:
		w.WriteHeader(http.StatusAccepted)
		return
	case req.Method == "tools/list":
		result = map[string]any{"tools": []any{}}
	case req.Method == "resources/subscribe" || req.Method == "resources/unsubscribe":
		f.mu.Lock()
		f.reqs = append(f.reqs, sid+" "+req.Method+" "+req.Params.URI)
		f.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func newSubscribeManager(t *testing.T) (*Manager, *subscribeFixture) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	f := &subscribeFixture{live: map[string]bool{}, push: make(chan string, 8)}
	ts := httptest.NewServer(f)
	t.Cleanup(func() { closeHTTPFixture(ts) })
	m := newTestManager(t)
	require.NoError(t, m.AddServerConfig("s", &config.ServerConfig{Name: "sub", Enabled: true, Protocol: "streamable-http", URL: ts.URL}))
	connectSubscribeServer(t, m)
	return m, f
}

func connectSubscribeServer(t *testing.T, m *Manager) {
	t.Helper()
	c, ok := m.GetClient("s")
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
}

func currentStamp(t *testing.T, m *Manager) ResourceStamp {
	t.Helper()
	stamp, ok := m.CurrentResourceStamp("sub")
	require.True(t, ok)
	return stamp
}

func TestManager_SubscribeResource_UpdateCarriesTheStamp(t *testing.T) {
	m, f := newSubscribeManager(t)
	type update struct {
		server, uri string
		stamp       ResourceStamp
	}
	got := make(chan update, 4)
	m.SetResourceUpdatedCallback(func(server, uri string, stamp ResourceStamp) { got <- update{server, uri, stamp} })
	require.True(t, m.ServerSupportsResourceSubscriptions("sub"))
	assert.False(t, m.ServerSupportsResourceSubscriptions("nowhere"))

	stamp := currentStamp(t, m)
	require.NoError(t, m.SubscribeResource(context.Background(), "sub", "file:///a", stamp))
	f.push <- "file:///a"
	select {
	case u := <-got:
		assert.Equal(t, update{"sub", "file:///a", stamp}, u)
	case <-time.After(5 * time.Second):
		t.Fatal("no update")
	}
	require.NoError(t, m.UnsubscribeResource(context.Background(), "sub", "file:///a", stamp))
	assert.Equal(t, []string{"s1 resources/subscribe file:///a", "s1 resources/unsubscribe file:///a"}, f.requests())
}

// A subscription is made only on the session the caller checked: a session
// lost meanwhile is re-initialized, and the caller is told to check again.
func TestManager_SubscribeResource_NeverOnAnUncheckedSession(t *testing.T) {
	m, f := newSubscribeManager(t)
	ctx := context.Background()

	stamp := currentStamp(t, m)
	f.forgetSessions()
	require.ErrorIs(t, m.SubscribeResource(ctx, "sub", "file:///a", stamp), core.ErrSessionChanged)
	assert.Empty(t, f.requests())
	next := currentStamp(t, m)
	require.NotEqual(t, stamp, next, "the session was recovered")
	mc, _ := m.GetClient("s")
	require.EqualValues(t, 1, mc.SessionReinitCount(), "recovery completed, its tools/list included")
	require.NoError(t, m.SubscribeResource(ctx, "sub", "file:///a", next))

	// A reconnect.
	c, _ := m.GetClient("s")
	require.NoError(t, c.Disconnect())
	require.ErrorIs(t, m.SubscribeResource(ctx, "sub", "file:///a", next), ErrResourceServerUnavailable)
	connectSubscribeServer(t, m)
	require.ErrorIs(t, m.SubscribeResource(ctx, "sub", "file:///a", next), core.ErrSessionChanged)
	require.NoError(t, m.UnsubscribeResource(ctx, "sub", "file:///a", next))
	assert.Len(t, f.requests(), 1, "neither reaches the new connection")
}

func TestManager_SubscribeResource_AdminState(t *testing.T) {
	no := false
	for name, change := range map[string]func(*config.ServerConfig){
		"quarantined": func(c *config.ServerConfig) { c.Quarantined = true },
		"disabled":    func(c *config.ServerConfig) { c.Enabled = false },
		"opted out":   func(c *config.ServerConfig) { c.ExposeResources = &no },
	} {
		t.Run(name, func(t *testing.T) {
			m, f := newSubscribeManager(t)
			stamp := currentStamp(t, m)
			c, _ := m.GetClient("s")
			cfg := *c.GetConfig()
			change(&cfg)
			c.SetConfig(&cfg)
			require.ErrorIs(t, m.SubscribeResource(context.Background(), "sub", "file:///a", stamp), ErrResourceServerUnavailable)
			assert.Empty(t, f.requests())
			assert.False(t, m.ServerSupportsResourceSubscriptions("sub"))

			// Only an opted-out server is still told that a subscription ended.
			require.NoError(t, m.UnsubscribeResource(context.Background(), "sub", "file:///a", stamp))
			assert.Equal(t, name == "opted out", len(f.requests()) == 1)
		})
	}
}
