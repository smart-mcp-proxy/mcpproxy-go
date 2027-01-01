package server

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// reviewCaptureTimeout bounds one automatic definition capture. It can reuse
// an inspection connection, but cannot request a new exemption.
const reviewCaptureTimeout = 2 * time.Minute

// maybeCaptureReviewDefinitions captures a freshly scanned, still-quarantined
// server's tool definitions for review (Spec 109 fix-review-screen, D-4), so
// the review list is not empty until someone clicks "Fetch tool definitions".
//
// It runs from the completed scan job, after maybeAutoApproveScanSettled has
// had its chance to unquarantine the server. Eligibility is decided by
// runtime.ShouldCaptureReviewDefinitionsAfterScan: still quarantined, no
// approval records yet, and a completed baseline scan that already exported
// tools (so the upstream was started and listed automatically; this adds no new
// trust exposure). The capture itself is the existing inspection-only
// CaptureScanReviewAt path (no indexing, no tool routing).
//
// It never blocks the event loop: the capture runs on its own goroutine with a
// bounded context, and a per-server single-flight guard collapses duplicate
// settle events into one capture. A failure is logged and left for the manual
// "Fetch tool definitions" action.
func (s *Server) maybeCaptureReviewDefinitions(job *scanner.ScanJob) {
	if job == nil || job.DryRun || job.ScanPass != scanner.ScanPassSecurityScan || job.ServerName == "" ||
		job.Status != scanner.ScanJobStatusCompleted || job.ScanContext == nil || job.ScanContext.ToolsExported == 0 || s.runtime == nil {
		return
	}
	serverName := job.ServerName
	inc, ok := s.ServerIncarnation(serverName)
	if !ok || inc != job.Incarnation || !s.runtime.ShouldCaptureReviewDefinitionsAfterScan(serverName) {
		return
	}
	// A re-protection job scanned stored contracts, not the live tool list this
	// capture follows up on.
	if isReprotectScan(job) {
		return
	}
	key := serverInstance{serverName, inc}
	if _, inFlight := s.reviewCaptureInFlight.LoadOrStore(key, struct{}{}); inFlight {
		return
	}
	capture := s.reviewCaptureFn
	if capture == nil {
		capture = func(ctx context.Context, name string) error {
			return s.runtime.CaptureScanReviewAt(ctx, name, inc)
		}
	}
	go func() {
		defer s.reviewCaptureInFlight.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), reviewCaptureTimeout)
		defer cancel()
		if current, found := s.ServerIncarnation(serverName); !found || current != inc {
			return
		}
		if err := capture(ctx, serverName); err != nil {
			s.logger.Info("automatic tool definition capture for review did not complete; use Fetch tool definitions",
				zap.String("server", serverName), zap.Error(err))
		}
	}()
}
