package mcplogin

import (
	"sort"
	"time"
)

// CancelAllReport cancels every pending and approved-but-unconsumed request in
// ONE critical section and returns the ids of the requests that were still
// pending, so a caller can announce them without a race between listing and
// cancelling, and the approved ones, whose code stops working.
func (s *Store) CancelAllReport() (pendingIDs []string, approved []CancelledApproval, cancelled int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cancelled = s.cancelWhere(func(r *Request) bool {
		if r.Status == StatusApproved {
			approved = append(approved, CancelledApproval{RequestID: r.ID, ClientID: r.Decision.ClientID, At: s.now()})
		} else {
			pendingIDs = append(pendingIDs, r.ID)
		}
		return true
	})
	sort.Strings(pendingIDs)
	sort.Slice(approved, func(i, j int) bool { return approved[i].RequestID < approved[j].RequestID })
	return pendingIDs, approved, cancelled
}

// CancelledApproval is one approved request whose unused code a cancellation
// made worthless.
type CancelledApproval struct {
	RequestID string
	ClientID  string
	At        time.Time
}

// CancelForClientReport is CancelForClient that also returns the approved
// requests it cancelled, read in the same critical section. Pending requests
// are only counted: nothing was granted yet.
func (s *Store) CancelForClientReport(clientID string) (approved []CancelledApproval, cancelled int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cancelled = s.cancelWhere(func(r *Request) bool {
		if !r.targets(clientID) {
			return false
		}
		if r.Status == StatusApproved {
			approved = append(approved, CancelledApproval{RequestID: r.ID, ClientID: r.Decision.ClientID, At: s.now()})
		}
		return true
	})
	sort.Slice(approved, func(i, j int) bool { return approved[i].RequestID < approved[j].RequestID })
	return approved, cancelled
}
