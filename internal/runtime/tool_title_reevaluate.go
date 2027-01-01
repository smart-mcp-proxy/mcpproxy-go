package runtime

import (
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// errTitleScanSuperseded: the active signatures changed during every attempt
// to decide a title, so no clean verdict could be bound to its write.
var errTitleScanSuperseded = errors.New("the active signatures changed while the title was being decided")

// titleDecisionAttempts bounds the retries of one title decision.
const titleDecisionAttempts = 3

// decideRecordTitlesBound is decideRecordTitles for a caller that writes rec
// next. When a clean scan adopted a title, the signatures that called it clean
// are still the active ones and stay so until release is called (Spec 137
// FR-010); a publication in between makes it decide again. After
// titleDecisionAttempts the title is withheld as incompletely scanned and the
// error says so. release is never nil and must be called once, right after the
// write.
func (r *Runtime) decideRecordTitlesBound(rec *storage.ToolApprovalRecord, gate toolQuarantineGate) (events []titleEvent, release func(), err error) {
	type saved struct {
		appr     string
		evidence *storage.TitleHoldEvidence
	}
	var before []saved
	for _, f := range titleFields(rec) {
		before = append(before, saved{*f.appr, *f.evidence})
	}
	for attempt := 1; ; attempt++ {
		var gen uint64
		if gate.scanMode {
			gen = scanner.ServingGeneration()
		}
		events = r.decideRecordTitles(rec, gate)
		byScan := make(map[string]bool)
		for _, ev := range events {
			if ev.by == titleApprovedByScan {
				byScan[ev.field] = true
			}
		}
		if len(byScan) == 0 {
			return events, func() {}, nil
		}
		if hold, ok := scanner.HoldBundlePublication(gen); ok {
			return events, hold, nil
		}
		last := attempt == titleDecisionAttempts
		for i, f := range titleFields(rec) {
			switch {
			case !last:
				*f.appr, *f.evidence = before[i].appr, before[i].evidence
			case byScan[f.name]:
				*f.appr = before[i].appr
				*f.evidence = &storage.TitleHoldEvidence{
					Reason: storage.TitleHeldReasonScanCoverage, Verdict: "incomplete", ValueDigest: titleValueDigest(*f.cur),
				}
			}
		}
		if last {
			// In scan mode every approval event is a scan adoption.
			return nil, func() {}, errTitleScanSuperseded
		}
	}
}

// ReevaluateServerTitlesAt decides every withheld title of the server again
// from the stored live values, under its approval lock and only while the
// stored row still carries incarnation inc (0: the current one). It never
// withdraws an approved title and never changes a tool's status. The error
// joins what could not be read, decided or written, so a sweep can retry.
func (r *Runtime) ReevaluateServerTitlesAt(serverName string, inc int64) error {
	if r == nil || r.storageManager == nil || serverName == "" {
		return nil
	}
	inc, err := r.CaptureApprovalIncarnation(serverName, inc)
	if err != nil {
		return err
	}
	return r.WithServerApprovalLockAt(serverName, inc, func() error {
		recs, err := r.storageManager.ListToolApprovals(serverName)
		if err != nil {
			return fmt.Errorf("list tool approvals for %s: %w", serverName, err)
		}
		var names []string
		for _, rec := range recs {
			if rec != nil && recordTitlesPending(rec) {
				names = append(names, rec.ToolName)
			}
		}
		return r.reevaluateTitlesHeld(serverName, names)
	})
}

// reevaluateTitlesAfterCommit re-decides the withheld titles of every server
// whose title policy a published commit changed: its trust mode, or
// quarantine_enabled for all of them. It works in the background; the policy
// is read from storage under each server's approval lock, so whichever of two
// close commits is handled last decides by the newest policy.
func (r *Runtime) reevaluateTitlesAfterCommit(oldCfg, newCfg *config.Config) {
	if oldCfg == nil || newCfg == nil {
		return
	}
	type policy struct {
		mode    config.TrustMode
		skipped bool
	}
	was := make(map[string]policy, len(oldCfg.Servers))
	for _, sc := range oldCfg.Servers {
		if sc != nil {
			was[sc.Name] = policy{sc.EffectiveTrustMode(), sc.IsQuarantineSkipped()}
		}
	}
	all := oldCfg.IsQuarantineEnabled() != newCfg.IsQuarantineEnabled()
	var names []string
	for _, sc := range newCfg.Servers {
		if sc == nil {
			continue
		}
		old, existed := was[sc.Name]
		if existed && (all || old != policy{sc.EffectiveTrustMode(), sc.IsQuarantineSkipped()}) {
			names = append(names, sc.Name)
		}
	}
	if len(names) == 0 || !r.titleWork.begin() {
		return
	}
	go func() {
		defer r.titleWork.end()
		for _, name := range names {
			if r.titleWork.isClosed() {
				return
			}
			if err := r.ReevaluateServerTitlesAt(name, 0); err != nil {
				r.logger.Warn("Withheld tool titles not re-evaluated after a policy change; the next discovery does it",
					zap.String("server", name), zap.Error(err))
			}
		}
	}()
}
