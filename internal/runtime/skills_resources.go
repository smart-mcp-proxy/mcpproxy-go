package runtime

import "go.uber.org/zap"

// HasSkillHistory reports whether the server ever announced the skills
// extension or has any skill record stored (Spec 139 FR-017). A server that
// served skills stays out of resource aggregation when it stops announcing
// the extension: a file it once offered inside a skill must not become
// readable as a plain resource by dropping the extension. The marker is
// written on every handshake that announces skills, whether or not skills
// are switched on, and only removing the server clears it. Without storage
// there is no history.
func (r *Runtime) HasSkillHistory(serverName string) (bool, error) {
	if r.storageManager == nil {
		return false, nil
	}
	return r.storageManager.HasSkillHistory(serverName)
}

// noteSkillsAnnounced persists the skills marker when the server's current
// session announces the skills extension.
func (r *Runtime) noteSkillsAnnounced(serverName string) {
	um, sm := r.upstreamManager, r.storageManager
	if um == nil || sm == nil || !um.ServerAnnouncesSkills(serverName) {
		return
	}
	if err := sm.MarkSkillsAnnounced(serverName); err != nil {
		r.logger.Warn("could not record that a server announced skills",
			zap.String("server", serverName), zap.Error(err))
	}
}

// onUpstreamSessionReinitialized runs after a server's session was
// re-initialized in place: the new session may announce skills, and the
// resource inventory listed on the old one no longer applies.
func (r *Runtime) onUpstreamSessionReinitialized(serverName string) {
	r.noteSkillsAnnounced(serverName)
	r.publishEvent(newEvent(EventTypeUpstreamResourcesChanged, nil))
}
