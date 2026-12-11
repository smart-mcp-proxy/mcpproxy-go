package runtime

import (
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// readOnlyPrecedenceNoticeMessage is the one-time #2231 startup notice.
const readOnlyPrecedenceNoticeMessage = "Approved tools annotated readOnlyHint=true and destructiveHint=true are now classified read, " +
	"not destructive (the MCP schema makes destructiveHint meaningful only when readOnlyHint is false). " +
	"Their approval stands unchanged; they are now routed through call_tool_read and are reachable by read-only " +
	"agent tokens and by profiles with max_tier \"read\". Review them, or block them, if that is not what you want."

// readOnlyPrecedenceReleaseMessage is the one-time #2231 notice for held
// tools the new rule releases.
const readOnlyPrecedenceReleaseMessage = "Held tools whose held change includes dropping destructiveHint from a readOnlyHint=true tool " +
	"are no longer held for that part: under the MCP rule the tool was read before and after. If nothing else changed they are " +
	"released to approved on their next discovery; any other change is decided by the server's trust mode as usual (scan may approve it). " +
	"Released tools are reachable by read-only agent tokens and profiles with max_tier \"read\". Review them, or block them, if that is not what you want."

// warnReadOnlyPrecedenceOnce logs, once per installation, which APPROVED tools
// moved from the destructive tier to read when explicit readOnlyHint=true
// started to outrank destructiveHint=true (#2231). Their approval hash folds
// in the effective hints, which did not change, and the Spec 120 dispatch
// check compares two snapshots through the same (new) classifier, so nothing
// holds them: the approval is kept, deliberately (the administrator approved
// these exact hints under the stricter label), and this notice makes the
// re-classification visible instead of silent. It also names the held
// (changed) records whose only held change was the old destructive -> read
// dispatch move (Spec 120 FR-009): previousHintsProveRevert now sees no
// dispatch change, so the next discovery pass restores them to approved, and
// that release is reported here rather than happening silently. The notice
// runs at startup, before the first discovery pass. Records with no captured
// annotations are skipped: their hints are unknown. A marker read error logs
// nothing and writes nothing (the next start retries).
func (r *Runtime) warnReadOnlyPrecedenceOnce() {
	if r.storageManager == nil {
		return
	}
	cfg := r.Config()
	if cfg == nil {
		return
	}
	state, err := r.storageManager.LoadReadOnlyPrecedenceNoticeState()
	if err != nil {
		r.logger.Debug("read-only precedence notice: could not read marker, skipping", zap.Error(err))
		return
	}
	if state != nil {
		return
	}
	var tools, released []string
	for _, srv := range cfg.Servers {
		if srv == nil {
			continue
		}
		records, err := r.storageManager.ListToolApprovals(srv.Name)
		if err != nil {
			r.logger.Debug("read-only precedence notice: could not list approvals, skipping",
				zap.String("server", srv.Name), zap.Error(err))
			return
		}
		for _, rec := range records {
			if rec == nil {
				continue
			}
			switch {
			case rec.Status == storage.ToolApprovalStatusApproved && movedByReadOnlyPrecedence(rec.CurrentAnnotations):
				tools = append(tools, srv.Name+":"+rec.ToolName)
			case holdReleasedByReadOnlyPrecedence(rec):
				released = append(released, srv.Name+":"+rec.ToolName)
			}
		}
	}
	sort.Strings(tools)
	sort.Strings(released)
	if len(tools) > 0 {
		r.logger.Warn(readOnlyPrecedenceNoticeMessage,
			zap.Strings("tools", tools),
			zap.String("issue", "2231"))
	}
	if len(released) > 0 {
		r.logger.Warn(readOnlyPrecedenceReleaseMessage,
			zap.Strings("tools", released),
			zap.String("issue", "2231"))
	}
	if err := r.storageManager.SaveReadOnlyPrecedenceNoticeState(storage.ReadOnlyPrecedenceNoticeState{NoticedAt: time.Now().UTC(), Tools: tools, ReleasedHolds: released}); err != nil {
		r.logger.Debug("read-only precedence notice: could not write marker", zap.Error(err))
	}
}

// movedByReadOnlyPrecedence reports whether #2231 changed the tool's
// classification: explicit readOnlyHint=true with explicit
// destructiveHint=true was destructive before and is read now. Every other
// combination (readOnly=true with destructive false or unset included) was
// already classified the same way.
func movedByReadOnlyPrecedence(a *config.ToolAnnotations) bool {
	return a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint &&
		a.DestructiveHint != nil && *a.DestructiveHint
}

// holdReleasedByReadOnlyPrecedence reports whether a held (changed) record
// was held, at least in part, for the dispatch move #2231 removes: one side
// of the approved/live pair is readOnly=true with destructive=true, and under
// the new rule the hints of the pair prove a revert (equal effective hints,
// same call_tool variant). With an unchanged hash the discovery pass's
// hash-match path restores it to approved; with a changed hash the rest of
// the change is decided as usual (scan mode may approve it, manual keeps it
// held), so the dispatch move alone no longer holds it either way.
func holdReleasedByReadOnlyPrecedence(rec *storage.ToolApprovalRecord) bool {
	if rec.Status != storage.ToolApprovalStatusChanged || rec.PreviousAnnotations == nil {
		return false
	}
	if !movedByReadOnlyPrecedence(rec.PreviousAnnotations) && !movedByReadOnlyPrecedence(rec.CurrentAnnotations) {
		return false
	}
	return previousHintsProveRevert(rec.PreviousAnnotations, rec.CurrentAnnotations)
}
