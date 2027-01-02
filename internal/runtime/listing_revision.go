package runtime

import (
	"sync/atomic"
	"time"
)

// reasonToolsChanged is the servers.changed reason for a pass that changed the
// server's indexed tools.
const reasonToolsChanged = "tools_changed"

// listingRevisionBase keeps the revisions of one core start apart from those
// of an earlier start, so a page open across a restart sees a new value.
var listingRevisionBase = time.Now().UnixMilli()

// bumpListingRevision moves the server's listing revision when reason says its
// served tool listing changed (Spec 137 FR-021).
func (r *Runtime) bumpListingRevision(reason string, extra map[string]any) {
	switch reason {
	case reasonToolTitlesChanged, reasonToolListingChanged, reasonToolsChanged:
	default:
		return
	}
	server, _ := extra["server"].(string)
	if server == "" {
		return
	}
	n, _ := r.listingRevisions.LoadOrStore(server, new(atomic.Int64))
	n.(*atomic.Int64).Add(1)
}

// listingRevision is zero until the first listing change after a core start.
func (r *Runtime) listingRevision(server string) int64 {
	n, ok := r.listingRevisions.Load(server)
	if !ok {
		return 0
	}
	return listingRevisionBase + n.(*atomic.Int64).Load()
}

func (r *Runtime) addListingRevision(row map[string]interface{}, server string) {
	if rev := r.listingRevision(server); rev != 0 {
		row["listing_revision"] = rev
	}
}
