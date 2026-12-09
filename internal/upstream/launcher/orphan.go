package launcher

import "os"

// OrphanRecord identifies a launched child's process group and the mcpproxy
// process that launched it, so that a later run can stop a child an earlier
// run left behind when it died without stopping it (a crash, SIGKILL, OOM).
// On Unix the child runs in its own process group and outlives mcpproxy; on
// Windows its Job Object closes with mcpproxy, so nothing is recorded there.
// Start times guard against reused process IDs. On Linux they count from
// boot, so the record also names the boot it was written in.
type OrphanRecord struct {
	PID        int    `json:"pid"`
	Start      uint64 `json:"start"`
	Owner      int    `json:"owner"`
	OwnerStart uint64 `json:"owner_start"`
	Boot       string `json:"boot,omitempty"`
	// CIDFile is the --cidfile of a `docker run` child: its container
	// outlives the child, so the reaper removes it too.
	CIDFile string `json:"cidfile,omitempty"`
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
	return OrphanRecord{PID: pid, Start: start, Owner: owner, OwnerStart: ownerStart, Boot: bootID()}, ok
}

// Reap kills the recorded process group when the mcpproxy process that
// launched it is gone and its leader is still the recorded process. A live
// owner still manages its child (another process on the same data directory,
// such as a CLI command, must not stop the daemon's), and a start time that
// differs means a process ID was reused by an unrelated process. Nothing a
// record from another boot names still runs. spent reports a record that can
// be removed: every record but one whose owner still runs.
func (r OrphanRecord) Reap() (killed, spent bool) {
	if r.PID <= 0 || r.Boot != bootID() {
		return false, true
	}
	if start, ok := processStartTime(r.Owner); ok && start == r.OwnerStart {
		return false, false
	}
	if start, ok := processStartTime(r.PID); !ok || start != r.Start {
		return false, true
	}
	return killGroup(r.PID) == nil, true
}
