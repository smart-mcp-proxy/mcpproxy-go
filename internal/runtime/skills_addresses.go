package runtime

import (
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
)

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

// SkillExclusionView is what the plain resource path needs of a server's
// skill records (Spec 139 FR-017).
type SkillExclusionView struct {
	// Addrs is every address the stored records name (SkillAddresses).
	Addrs map[string]struct{}
	// Complete: the records can be trusted to name every skill file. The
	// skills feature is on and the server is exposed to it; the last skills
	// refresh finished without an error, a truncated listing or a failed
	// entry and read the server's current connection; no stored skill reached
	// the per-skill file limit or declared its files dynamic.
	Complete bool
	// RefreshedAt is when that refresh finished (zero when none did).
	RefreshedAt time.Time
}

// SkillExclusion returns the SkillExclusionView of a server.
func (r *Runtime) SkillExclusion(serverName string) (SkillExclusionView, error) {
	addrs, err := r.SkillAddresses(serverName)
	if err != nil {
		return SkillExclusionView{}, err
	}
	view := SkillExclusionView{Addrs: addrs}
	if serverName == "" || !r.skillsEligible(serverName) {
		return view, nil
	}
	st := r.SkillsStatus(serverName)
	view.RefreshedAt = st.LastRefresh
	if st.LastRefresh.IsZero() || st.Error != "" || st.Truncated || st.EntryErrors > 0 {
		return view, nil
	}
	// The records describe the connection they were read from. After a
	// reconnect they stay untrusted until a refresh of the new connection
	// has been applied.
	if um := r.upstreamManager; um != nil {
		epoch, connected := um.ServerConnectionEpoch(serverName)
		if !connected || epoch != st.Epoch {
			return view, nil
		}
	}
	recs, err := r.ListSkillRecords(serverName)
	if err != nil {
		return SkillExclusionView{}, err
	}
	for _, rec := range recs {
		if rec == nil || !rec.Listed {
			continue
		}
		if len(rec.Current.Files) >= skills.MaxFilesPerSkill || rec.UnusableReason == skills.ReasonDynamic {
			return view, nil
		}
	}
	view.Complete = true
	return view, nil
}
