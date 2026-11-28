package runtime

// SkillAddresses returns every address the stored skill records of a server
// name: each skill's own URI and the URIs of the files of its current and
// approved copies, whatever the approval state (Spec 139 FR-017). The plain
// resource path excludes them, so skill files reach clients only through
// Spec 125's gate. An empty server name yields an empty set.
func (r *Runtime) SkillAddresses(serverName string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if serverName == "" {
		return out, nil
	}
	recs, err := r.ListSkillRecords(serverName)
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		if rec == nil || rec.ServerName != serverName {
			continue
		}
		if rec.SkillURI != "" {
			out[rec.SkillURI] = struct{}{}
		}
		for _, f := range rec.Current.Files {
			if f.URI != "" {
				out[f.URI] = struct{}{}
			}
		}
		if rec.Approved != nil {
			for _, f := range rec.Approved.Files {
				if f.URI != "" {
					out[f.URI] = struct{}{}
				}
			}
		}
	}
	return out, nil
}
