package runtime

import (
	"sync"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// firstIndexMarks counts, per server, the discovery passes that publish a
// connection's first tool set and have not finished updating the indexes.
type firstIndexMarks struct {
	mu     sync.Mutex
	counts map[string]int
}

func (m *firstIndexMarks) set(name string) (clear func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = map[string]int{}
	}
	m.counts[name]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.counts[name]--; m.counts[name] <= 0 {
			delete(m.counts, name)
		}
	}
}

func (m *firstIndexMarks) has(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[name] > 0
}

// DiscoveryReady reports whether a search can find the tools of the server's
// live connection: its tool set was discovered, and the pass that published it
// has finished with the shared and the profile indexes (Spec 128 FR-011a).
func (r *Runtime) DiscoveryReady(name string) bool {
	// The mark is set before the discovery is published, so read it second.
	_, ok := r.currentDiscovery(name)
	return ok && !r.firstIndex.has(name)
}

// markFirstIndex marks a pass that will publish the first tool set of the
// server's connection. A later pass on that connection sets nothing, so a
// ready server never goes back to not ready.
func (r *Runtime) markFirstIndex(name string) (done func()) {
	if _, ok := r.currentDiscovery(name); ok {
		return func() {}
	}
	return r.firstIndex.set(name)
}

// currentDiscovery returns the server's state when a discovery has completed
// on its live connection.
func (r *Runtime) currentDiscovery(name string) (*stateview.ServerStatus, bool) {
	inc, ok := r.ServerIncarnation(name)
	if !ok || r.Supervisor() == nil {
		return nil, false
	}
	status, ok := r.Supervisor().StateView().GetServer(name)
	if !ok || status == nil || !status.Connected || !status.ToolsDiscovered || status.Incarnation != inc {
		return nil, false
	}
	// A connection edit can retire a client before StateView catches up.
	if r.upstreamManager != nil {
		client, found := r.upstreamManager.GetClient(name)
		if !found || client == nil || !client.IsConnected() || client.ConnectionEpoch() != status.DiscoveryEpoch {
			return nil, false
		}
	}
	return status, true
}
