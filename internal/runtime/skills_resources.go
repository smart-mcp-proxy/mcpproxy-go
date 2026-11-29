package runtime

// HasSkillRecords reports whether any skill record is stored for the server
// (Spec 139 FR-017). A server that ever served skills keeps its records when
// it stops announcing the skills extension, so resource aggregation can keep
// it out: a file it once offered inside an unapproved skill must not become
// readable as a plain resource by dropping the extension. Without storage
// there are no records.
func (r *Runtime) HasSkillRecords(serverName string) (bool, error) {
	if r.storageManager == nil {
		return false, nil
	}
	recs, err := r.storageManager.ListSkillApprovals(serverName)
	if err != nil {
		return false, err
	}
	return len(recs) > 0, nil
}
