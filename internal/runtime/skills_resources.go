package runtime

import (
	"time"

	"go.uber.org/zap"
)

// HasSkillHistory reports whether the server ever announced the skills
// extension or has any skill record stored (Spec 139 FR-017). A server that
// served skills stays out of resource aggregation when it stops announcing
// the extension: a file it once offered inside a skill must not become
// readable as a plain resource by dropping the extension. The marker is
// written synchronously by the handshake that announced skills, before that
// handshake is published, whatever the skills switch; only removing the
// server clears it. Without storage there is no history.
func (r *Runtime) HasSkillHistory(serverName string) (bool, error) {
	if r.storageManager == nil {
		return false, nil
	}
	return r.storageManager.HasSkillHistory(serverName)
}

// markSkillsAnnounced is the upstream manager's skills-announced hook: it
// persists the marker. It runs inside the client's handshake, so it touches
// storage only.
func (r *Runtime) markSkillsAnnounced(serverName string) error {
	sm := r.storageManager
	if sm == nil {
		return nil
	}
	return sm.MarkSkillsAnnounced(serverName)
}

// onUpstreamSessionReinitialized runs after a server's session was
// re-initialized in place: the resource inventory listed on the old session
// no longer applies.
func (r *Runtime) onUpstreamSessionReinitialized(string) {
	r.requestResourcesRefresh()
}

// SetResourcesRefresher installs the MCP layer's coalesced resource rebuild
// request (Spec 139). Rebuild requests then go straight to it instead of
// through the shared event loop, which can be busy with another rebuild for
// many seconds (SC-007: a rebuild starts within 2 s when none is running).
func (r *Runtime) SetResourcesRefresher(f func()) {
	if f == nil {
		r.resourcesRefresher.Store(nil)
		return
	}
	r.resourcesRefresher.Store(&f)
}

// requestResourcesRefresh asks for a rebuild of the aggregated resources:
// through the installed refresher, or as an event when there is none.
func (r *Runtime) requestResourcesRefresh() {
	if f := r.resourcesRefresher.Load(); f != nil {
		(*f)()
		return
	}
	r.publishEvent(newEvent(EventTypeUpstreamResourcesChanged, nil))
}

// resourcesRefreshDebounceWindow collapses a burst of upstream
// notifications/resources/list_changed into one rebuild request (Spec 139
// FR-025, SC-007: the rebuild starts within 2 s of the notification).
const resourcesRefreshDebounceWindow = time.Second

// onUpstreamResourcesListChanged is the upstream manager's resources-changed
// callback: while aggregate_upstream_resources is on (read live, so a hot
// flip applies at once) it asks for a debounced rebuild of the aggregated
// set, which the MCP layer runs off the event listener, coalesced. It never
// blocks the notification goroutine.
func (r *Runtime) onUpstreamResourcesListChanged(serverName string) {
	cfg := r.Config()
	if cfg == nil || !cfg.AggregateUpstreamResources {
		return
	}
	r.resourcesRefreshOnce.Do(func() {
		r.resourcesRefresh = newPromptsRefreshDebouncer(resourcesRefreshDebounceWindow, r.requestResourcesRefresh)
	})
	if r.logger != nil {
		r.logger.Debug("upstream resources/list_changed received; scheduling resource rebuild",
			zap.String("server", serverName))
	}
	r.resourcesRefresh.trigger()
}
