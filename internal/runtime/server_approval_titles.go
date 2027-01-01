package runtime

import (
	"fmt"
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-012: titles approved together with a server. The approval hook
// checks and stages them; the commit writes them in the storage transaction
// that clears the quarantine (commit.go step 6).

// stagedTitleApproval is one tool's title write plus the activity rows to
// publish once it is committed.
type stagedTitleApproval struct {
	write  storage.ToolTitleApproval
	events []titleEvent
}

// validateServerTitleTargetsHeld checks every named tool before the approval
// writes anything: the rules of the per-tool door, and not a changed tool,
// whose contract a server approval never approves.
func (r *Runtime) validateServerTitleTargetsHeld(serverName string, titles []string, expected map[string]string) error {
	if len(titles) == 0 {
		return nil
	}
	targets, err := r.validateTitleTargetsHeld(serverName, titles, expected)
	if err != nil {
		return err
	}
	var changed []string
	for name, rec := range targets {
		if rec.Status == storage.ToolApprovalStatusChanged {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return r.staleReviewError(serverName, changed, nil, nil)
}

// stageServerTitleApprovalsHeld reads the named records after the contract
// promotion and returns the title writes. The caller still holds the approval
// lock, so the live titles are the ones the fingerprints covered.
func (r *Runtime) stageServerTitleApprovalsHeld(serverName string, titles []string) ([]stagedTitleApproval, error) {
	var staged []stagedTitleApproval
	seen := make(map[string]bool, len(titles))
	for _, name := range titles {
		if seen[name] {
			continue
		}
		seen[name] = true
		rec, err := r.storageManager.GetToolApproval(serverName, name)
		if err != nil {
			return nil, fmt.Errorf("read tool approval %s:%s: %w", serverName, name, err)
		}
		staged = append(staged, stagedTitleApproval{
			write: storage.ToolTitleApproval{
				ServerName: serverName, ToolName: name,
				Title: rec.CurrentTitle, AnnotationsTitle: rec.CurrentAnnotationsTitle,
			},
			events: approveRecordTitles(rec),
		})
	}
	return staged, nil
}

// withServerTitleGate runs apply (the commit's storage transaction) under the
// server's title gate, as every title write does, and then records which of
// the written tools show a title. A failed transaction changed no record, so
// nothing is suppressed.
func (r *Runtime) withServerTitleGate(serverName string, writes []storage.ToolTitleApproval, apply func() error) error {
	gate := r.titleGate.gate(serverName)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if err := apply(); err != nil {
		return err
	}
	for _, w := range writes {
		if rec, err := r.storageManager.GetToolApproval(serverName, w.ToolName); err == nil {
			r.titleGate.noteShowingLocked(rec)
		}
	}
	return nil
}

// publishServerTitleApprovals emits the audit rows and change events of
// committed title approvals. Called without the approval lock.
func (r *Runtime) publishServerTitleApprovals(serverName string, staged []stagedTitleApproval) {
	if len(staged) == 0 {
		return
	}
	for _, s := range staged {
		for _, ev := range s.events {
			r.emitToolTitleEvent(serverName, s.write.ToolName, ev)
		}
	}
	r.emitReviewChanged(serverName)
	r.emitServersChanged("tool_titles_changed", map[string]any{"server": serverName})
}
