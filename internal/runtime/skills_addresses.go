package runtime

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"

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

// SkillExclusion is SkillAddresses plus whether those records can be trusted
// to name every skill file of the server (Spec 139 FR-017): the skills
// feature is on and the server is exposed to it, its last skills refresh
// finished without an error, a truncated listing or a failed entry, and no
// stored skill reached the per-skill file limit (beyond which files are not
// recorded). A server that announces the skills extension is served on the
// plain resource path only while this is true.
func (r *Runtime) SkillExclusion(serverName string) (map[string]struct{}, bool, error) {
	addrs, err := r.SkillAddresses(serverName)
	if err != nil {
		return nil, false, err
	}
	if serverName == "" || !r.skillsEligible(serverName) {
		return addrs, false, nil
	}
	st := r.SkillsStatus(serverName)
	if st.LastRefresh.IsZero() || st.Error != "" || st.Truncated || st.EntryErrors > 0 {
		return addrs, false, nil
	}
	// The records describe the connection they were read from. After a
	// reconnect they stay untrusted until a refresh of the new connection
	// has been applied.
	if um := r.upstreamManager; um != nil {
		epoch, connected := um.ServerConnectionEpoch(serverName)
		if !connected || epoch != st.Epoch {
			return addrs, false, nil
		}
	}
	recs, err := r.ListSkillRecords(serverName)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range recs {
		if rec != nil && len(rec.Current.Files) >= skills.MaxFilesPerSkill {
			return addrs, false, nil
		}
	}
	return addrs, true, nil
}
