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

// warnReadOnlyPrecedenceOnce logs, once per installation, which APPROVED tools
// moved from the destructive tier to read when explicit readOnlyHint=true
// started to outrank destructiveHint=true (#2231). Their approval hash folds
// in the effective hints, which did not change, and the Spec 120 dispatch
// check compares two snapshots through the same (new) classifier, so nothing
// holds them: the approval is kept, deliberately (the administrator approved
// these exact hints under the stricter label), and this notice makes the
// re-classification visible instead of silent. Records with no captured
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
	var tools []string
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
			if rec != nil && rec.Status == storage.ToolApprovalStatusApproved && movedByReadOnlyPrecedence(rec.CurrentAnnotations) {
				tools = append(tools, srv.Name+":"+rec.ToolName)
			}
		}
	}
	sort.Strings(tools)
	if len(tools) > 0 {
		r.logger.Warn(readOnlyPrecedenceNoticeMessage,
			zap.Strings("tools", tools),
			zap.String("issue", "2231"))
	}
	if err := r.storageManager.SaveReadOnlyPrecedenceNoticeState(storage.ReadOnlyPrecedenceNoticeState{NoticedAt: time.Now().UTC(), Tools: tools}); err != nil {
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
