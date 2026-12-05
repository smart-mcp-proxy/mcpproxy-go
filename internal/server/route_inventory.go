package server

import (
	"net/http"
	"slices"
	"sync"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// routeRegistrar is what the route-registering helpers need; both
// *http.ServeMux (unit tests) and *routeInventory (the main router) satisfy
// it.
type routeRegistrar interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// routeInventory records every pattern registered on the main router (Spec
// 145 FR-008). The remote route walk enumerates it and sends each pattern as
// a remote request; the source guard (route_inventory_source_test.go) fails
// when a pattern is registered on the main router any other way.
type routeInventory struct {
	mux *http.ServeMux

	mu       sync.Mutex
	patterns []string
}

func newRouteInventory(mux *http.ServeMux) *routeInventory {
	return &routeInventory{mux: mux}
}

// Handle registers pattern on the main router and records it.
func (ri *routeInventory) Handle(pattern string, handler http.Handler) {
	ri.mu.Lock()
	ri.patterns = append(ri.patterns, pattern)
	ri.mu.Unlock()
	ri.mux.Handle(pattern, handler)
}

// HandleFunc registers pattern on the main router and records it.
func (ri *routeInventory) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	ri.Handle(pattern, http.HandlerFunc(handler))
}

// Patterns returns the recorded patterns, sorted.
func (ri *routeInventory) Patterns() []string {
	if ri == nil {
		return nil
	}
	ri.mu.Lock()
	defer ri.mu.Unlock()
	out := slices.Clone(ri.patterns)
	slices.Sort(out)
	return out
}

// installRemoteMode builds the remote-mode state and registers the
// pre-publish observer that writes the remote-mode marker the moment a
// configuration that switches remote mode on is published (FR-025a), so a
// tunnel left running after a later switch-off still reaches nothing. The
// write happens once (and again only for a new client_ip_header); a failed
// write is retried by the choke point, which refuses every remote request
// until the marker is stored.
func (s *Server) installRemoteMode() {
	s.remote = newRemoteMode(func() remoteMarkerStore {
		if s.runtime == nil {
			return nil
		}
		if sm := s.runtime.StorageManager(); sm != nil {
			return sm
		}
		return nil
	}, s.logger)
	if s.runtime == nil {
		return
	}
	if svc := s.runtime.ConfigService(); svc != nil {
		svc.AddPrePublishObserver(func(cfg *config.Config) {
			if cfg.RemoteOAuthEnabled() {
				_, _ = s.remote.ensure(configuredClientIPHeader(cfg))
			}
		})
	}
	if cfg := s.liveConfig(); cfg.RemoteOAuthEnabled() {
		_, _ = s.remote.ensure(configuredClientIPHeader(cfg))
	}
}

// ResetRemoteOAuth implements `mcpproxy oauth remote reset` (FR-025a): it is
// refused while remote mode is on, and otherwise deletes the remote-mode
// marker so the install behaves as if remote mode was never used. PR-1 has no
// remote grants or remote clients yet; later slices revoke them here first.
func (s *Server) ResetRemoteOAuth() error {
	if s.remote == nil {
		return nil
	}
	return s.remote.reset(s.remoteConfig)
}

// RemoteOAuthMarkerPresent reports whether the remote-mode marker exists
// (read through the cache).
func (s *Server) RemoteOAuthMarkerPresent() bool {
	if s.remote == nil {
		return false
	}
	return s.remote.current().present
}

var _ remoteMarkerStore = (*storage.Manager)(nil)
