package launcher

import "os"

// OrphanRecord identifies a launched child's process group and the mcpproxy
// process that launched it, so that a later run can stop a child an earlier
// run left behind when it died without stopping it (a crash, SIGKILL, OOM).
// On Unix the child runs in its own process group and outlives mcpproxy; on
// Windows its Job Object closes with mcpproxy, so nothing is recorded there.
// Start times guard against reused process IDs.
type OrphanRecord struct {
	PID        int    `json:"pid"`
	Start      uint64 `json:"start"`
	Owner      int    `json:"owner"`
	OwnerStart uint64 `json:"owner_start"`
}

// RecordFor returns the record of the running child pid, launched by this
// process. ok is false when a crash cannot orphan it (Windows) or a start
// time cannot be read.
func RecordFor(pid int) (OrphanRecord, bool) {
	start, ok := processStartTime(pid)
	if !ok {
		return OrphanRecord{}, false
	}
	owner := os.Getpid()
	ownerStart, ok := processStartTime(owner)
	return OrphanRecord{PID: pid, Start: start, Owner: owner, OwnerStart: ownerStart}, ok
}

// OwnerAlive reports whether the mcpproxy process that launched the child
// still runs.
func (r OrphanRecord) OwnerAlive() bool {
	start, ok := processStartTime(r.Owner)
	return ok && start == r.OwnerStart
}

// KillIfOrphaned kills the recorded process group when the mcpproxy process
// that launched it is gone and its leader is still the recorded process. A
// live owner still manages its child (another process on the same data
// directory, such as a CLI command, must not stop the daemon's), and a start
// time that differs means a process ID was reused by an unrelated process.
func (r OrphanRecord) KillIfOrphaned() bool {
	if r.PID <= 0 {
		return false
	}
	if r.OwnerAlive() {
		return false
	}
	start, ok := processStartTime(r.PID)
	if !ok || start != r.Start {
		return false
	}
	return killGroup(r.PID) == nil
}
