package runtime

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
	r.publishEvent(newEvent(EventTypeUpstreamResourcesChanged, nil))
}
