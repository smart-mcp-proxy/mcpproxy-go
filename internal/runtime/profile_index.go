package runtime

import (
	"errors"
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/index"

	"go.uber.org/zap"
)

// profileEffectiveServers builds the desired profile -> effective-server-set map
// from the current config. Each profile's server list is filtered to servers that
// actually exist (warn-skip semantics, see config.ProfileConfig.EffectiveServers).
// Returns nil when there are no profiles.
func profileEffectiveServers(cfg *config.Config) map[string][]string {
	if cfg == nil || len(cfg.Profiles) == 0 {
		return nil
	}
	out := make(map[string][]string, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		out[p.Name] = p.EffectiveServers(cfg)
	}
	return out
}

// filterProfileIndexOwners returns the subset of servers allowed to appear in
// per-profile indexes. When upstreamManager is wired, this matches the runtime's
// index-ownership predicate (isIndexOwnerServer) so quarantined, disabled, or
// failed-build servers with leftover shared-index documents are never copied
// back into a profile index on rebuild. In minimal unit tests without an
// upstreamManager, quarantined servers are still excluded.
func (r *Runtime) filterProfileIndexOwners(servers []string) []string {
	if len(servers) == 0 {
		return nil
	}
	if r.upstreamManager != nil {
		owned := make([]string, 0, len(servers))
		for _, s := range servers {
			if r.isIndexOwnerServer(s) {
				owned = append(owned, s)
			}
		}
		return owned
	}
	cfg := r.Config()
	quarantined := make(map[string]bool)
	if cfg != nil {
		for _, sc := range cfg.Servers {
			if sc != nil && sc.Quarantined {
				quarantined[sc.Name] = true
			}
		}
	}
	owned := make([]string, 0, len(servers))
	for _, s := range servers {
		if !quarantined[s] {
			owned = append(owned, s)
		}
	}
	return owned
}

// reindexAffectedProfiles rebuilds every per-profile index that references
// serverName, after that server's tools changed in the shared index. Profiles
// that do not reference the server are left untouched (reload isolation). Called
// from applyDifferentialToolUpdate only when the shared index actually changed.
func (r *Runtime) reindexAffectedProfiles(serverName string) {
	if r.indexManager == nil {
		return
	}
	desired := profileEffectiveServers(r.Config())
	if len(desired) == 0 {
		return
	}

	r.profileIndexMu.Lock()
	defer r.profileIndexMu.Unlock()

	for name, servers := range desired {
		if !containsString(servers, serverName) {
			continue
		}
		owned := r.filterProfileIndexOwners(servers)
		if err := r.indexManager.RebuildProfileFromShared(name, owned); err != nil {
			r.logger.Error("Failed to rebuild per-profile index",
				zap.String("profile", name),
				zap.String("trigger_server", serverName),
				zap.Error(err))
			continue
		}
		r.profileMembership[name] = owned
	}
}

// purgeServerFromProfiles deletes serverName's documents from configured and
// currently open per-profile indexes without re-copying from the shared index.
// Each page re-checks index ownership under captureSnapLock (before taking
// profileIndexMu, matching the commitInventoryAt lock order) so a server that
// was re-enabled and re-indexed in the meantime never loses fresh profile
// documents, and lock holds remain bounded to one page.
func (r *Runtime) purgeServerFromProfiles(serverName string) {
	if r.indexManager == nil {
		return
	}
	candidates := make(map[string]struct{})
	for name := range profileEffectiveServers(r.Config()) {
		candidates[name] = struct{}{}
	}
	for _, slug := range r.indexManager.ProfileSlugs() {
		candidates[slug] = struct{}{}
	}
	if len(candidates) == 0 {
		return
	}
	slugs := make([]string, 0, len(candidates))
	for name := range candidates {
		slugs = append(slugs, name)
	}
	sort.Strings(slugs)

	for _, name := range slugs {
		for {
			unlock := r.lockCaptureSnap(serverName)
			if r.disableOrphanCleanup.Load() || (r.upstreamManager != nil && r.isIndexOwnerServer(serverName)) {
				unlock()
				return
			}
			r.profileIndexMu.Lock()
			pm, openErr := r.indexManager.ForProfile(name)
			var (
				more   bool
				delErr error
			)
			if openErr == nil {
				_, more, delErr = pm.DeleteServerToolsPage(serverName)
			}
			r.profileIndexMu.Unlock()
			unlock()

			if openErr != nil {
				if errors.Is(openErr, index.ErrManagerClosed) {
					return
				}
				r.logger.Warn("Failed to open per-profile index for server purge",
					zap.String("profile", name),
					zap.String("server", serverName),
					zap.Error(openErr))
				break
			}
			if delErr != nil {
				r.logger.Warn("Failed to purge server tools from per-profile index",
					zap.String("profile", name),
					zap.String("server", serverName),
					zap.Error(delErr))
				break
			}
			if !more {
				break
			}
		}
	}
}

// profileIndexInputsChanged reports whether an applied change set touched a
// field that feeds the per-profile indexes. The names are the literals
// DetectConfigChanges emits.
func profileIndexInputsChanged(changed []string) bool {
	return contains(changed, "profiles") || contains(changed, "anonymous_profile")
}

// reconcileProfileIndexes reconciles all per-profile indexes against the current
// config and shared index. It builds new profiles, rebuilds profiles whose
// effective server set changed since the last sync, and drops profiles that were
// removed from config (including orphaned index dirs left by a previous run).
// Profiles whose membership is unchanged are left untouched. Called after each
// discovery pass, and after every config apply or disk reload that changes
// profiles or anonymous_profile.
func (r *Runtime) reconcileProfileIndexes() {
	if r.indexManager == nil {
		return
	}
	desired := profileEffectiveServers(r.Config())

	r.profileIndexMu.Lock()
	defer r.profileIndexMu.Unlock()

	// Build or rebuild new / changed profiles; leave unchanged ones untouched.
	for name, servers := range desired {
		owned := r.filterProfileIndexOwners(servers)
		if prev, existed := r.profileMembership[name]; existed && stringSlicesEqual(prev, owned) {
			continue
		}
		if err := r.indexManager.RebuildProfileFromShared(name, owned); err != nil {
			r.logger.Error("Failed to (re)build per-profile index",
				zap.String("profile", name),
				zap.Error(err))
			continue
		}
		r.profileMembership[name] = owned
	}

	// Drop profiles no longer present in config — both those we tracked this run
	// and orphaned directories persisted from a prior run.
	stale := make(map[string]struct{})
	for name := range r.profileMembership {
		if _, ok := desired[name]; !ok {
			stale[name] = struct{}{}
		}
	}
	if onDisk, err := r.indexManager.ExistingProfileDirs(); err != nil {
		r.logger.Warn("Failed to list per-profile index dirs during reconcile", zap.Error(err))
	} else {
		for _, name := range onDisk {
			if _, ok := desired[name]; !ok {
				stale[name] = struct{}{}
			}
		}
	}
	for name := range stale {
		if err := r.indexManager.DropProfile(name); err != nil {
			r.logger.Error("Failed to drop removed per-profile index",
				zap.String("profile", name),
				zap.Error(err))
		}
		delete(r.profileMembership, name)
	}
}

func containsString(s []string, target string) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
