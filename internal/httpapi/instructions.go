package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// Spec 146: reviewed upstream server instructions. Administrator only; the
// gate runs before any controller call.

const instructionsDenialMessage = "Agent tokens cannot read or decide upstream instructions"

// InstructionsController is the runtime capability behind the instructions
// doors. It is optional so test controllers that predate Spec 146 still build;
// a controller without it answers 503.
type InstructionsController interface {
	InstructionsView(serverName string) (internalRuntime.InstructionsView, error)
	ApproveInstructionsReviewedAt(ctx context.Context, serverName, expectedHash, approvedBy string, expectedIncarnation int64) (bool, error)
	SetInstructionsBlockedAt(ctx context.Context, serverName string, blocked bool, by string, expectedIncarnation int64) (bool, error)
}

func (s *Server) instructionsPrelude(w http.ResponseWriter, r *http.Request) (InstructionsController, string, bool) {
	if !s.requireAdminRead(w, r, instructionsDenialMessage) {
		return nil, "", false
	}
	ic, ok := s.controller.(InstructionsController)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "Upstream instructions review is unavailable")
		return nil, "", false
	}
	return ic, chi.URLParam(r, "id"), true
}

func instructionsScanView(sc *storage.InstructionsScan) *contracts.InstructionsScanView {
	if sc == nil {
		return nil
	}
	v := &contracts.InstructionsScanView{
		Hash: sc.Hash, BundleDigest: sc.BundleDigest, Verdict: sc.Verdict, Complete: sc.Complete,
		HoldReason: sc.HoldReason, Signals: nonNilStrings(sc.Signals), ScannedAt: sc.ScannedAt,
		Findings: []contracts.InstructionsFinding{},
	}
	for _, f := range sc.Findings {
		v.Findings = append(v.Findings, contracts.InstructionsFinding{Rule: f.Rule, Severity: f.Severity, Evidence: f.Evidence, Signals: f.Signals})
	}
	return v
}

// instructionsResponse renders a runtime view as the REST body.
func instructionsResponse(v internalRuntime.InstructionsView) contracts.InstructionsResponse {
	rec := v.Record
	out := contracts.InstructionsResponse{
		Server:          v.Server,
		Incarnation:     v.Incarnation,
		Status:          internalRuntime.InstructionsDisplayStatus(rec, v.Off),
		ApprovedHistory: []contracts.InstructionsCopy{},
		Served:          v.Served,
	}
	if rec == nil {
		return out
	}
	out.RecordStatus = rec.Status
	out.Blocked = rec.Blocked
	out.OperatorReviewRequired = rec.OperatorReviewRequired
	if rec.HasApproved() {
		out.Approved = &contracts.InstructionsCopy{Text: *rec.Approved, Hash: rec.ApprovedHash, ApprovedAt: rec.ApprovedAt, ApprovedBy: rec.ApprovedBy}
	}
	for _, h := range rec.ApprovedHistory {
		out.ApprovedHistory = append(out.ApprovedHistory, contracts.InstructionsCopy{Text: h.Text, Hash: h.Hash, ApprovedAt: h.ApprovedAt, ApprovedBy: h.ApprovedBy})
	}
	if rec.PreviousApproved != nil {
		prev := &contracts.InstructionsCopy{Text: *rec.PreviousApproved, Hash: rec.PreviousApprovedHash}
		for _, h := range rec.ApprovedHistory {
			if h.Hash == rec.PreviousApprovedHash {
				prev.ApprovedAt, prev.ApprovedBy = h.ApprovedAt, h.ApprovedBy
			}
		}
		out.PreviousApproved = prev
	}
	if rec.CurrentHash != "" {
		out.Current = &contracts.InstructionsCurrent{Text: rec.Current, Hash: rec.CurrentHash, Bytes: rec.CurrentBytes}
	}
	if rec.UnusableReason != "" {
		reason := rec.UnusableReason
		out.UnusableReason = &reason
	}
	out.Scan = instructionsScanView(rec.Scan)
	out.ServedCheck = instructionsScanView(rec.ServedCheck)
	return out
}

// handleGetServerInstructions godoc
// @Summary Upstream instructions of a server
// @Description Administrator only (Spec 146). The review data of the instructions the server sent in its initialize handshake: status (none|checking|pending|approved|changed|unusable|absent|blocked|off), the approved copy agents receive, the previous approved copy, up to 11 recent approved copies, the current text, the scan evidence and the served-copy check. served says whether agents receive the approved copy now. A scoped agent token is refused with 403.
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Success 200 {object} contracts.InstructionsResponse "Instructions review data (inside the data envelope)"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 503 {object} contracts.ErrorResponse "Instructions review unavailable"
// @Router /api/v1/servers/{id}/instructions [get]
func (s *Server) handleGetServerInstructions(w http.ResponseWriter, r *http.Request) {
	ic, serverID, ok := s.instructionsPrelude(w, r)
	if !ok {
		return
	}
	v, err := ic.InstructionsView(serverID)
	if err != nil {
		if errors.Is(err, internalRuntime.ErrServerNotFound) {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}
		s.logger.Errorw("Failed to read upstream instructions", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to read upstream instructions")
		return
	}
	s.writeSuccess(w, instructionsResponse(v))
}

// writeStaleInstructions writes the 409 review_out_of_date answer when err is
// a *StaleInstructionsReviewError and reports whether it did.
func (s *Server) writeStaleInstructions(w http.ResponseWriter, r *http.Request, err error) bool {
	var stale *internalRuntime.StaleInstructionsReviewError
	if !errors.As(err, &stale) {
		return false
	}
	s.writeJSON(w, http.StatusConflict, contracts.InstructionsStaleReviewResponse{
		Success:     false,
		Error:       toolreview.ErrorCodeReviewOutOfDate + ": " + stale.Error(),
		ErrorCode:   toolreview.ErrorCodeReviewOutOfDate,
		Stale:       contracts.InstructionsStaleDetail{Instructions: "changed"},
		CurrentHash: stale.CurrentHash,
		RequestID:   reqcontext.GetRequestID(r.Context()),
	})
	return true
}

func (s *Server) writeInstructionsWriteError(w http.ResponseWriter, r *http.Request, serverID string, err error, prefix string) {
	var replaced *commitview.ServerReplacedError
	switch {
	case s.writeStaleInstructions(w, r, err):
	case errors.Is(err, internalRuntime.ErrInstructionsUnusable):
		s.writeSkillsError(w, r, http.StatusUnprocessableEntity, "instructions_unusable", err.Error())
	case errors.As(err, &replaced), errors.Is(err, commitview.ErrServerReplaced), errors.Is(err, internalRuntime.ErrServerNotFound):
		s.writeApprovalWriteError(w, r, err, prefix)
	default:
		s.logger.Errorw(prefix, "server", serverID, "error", err)
		s.writeApprovalWriteError(w, r, err, prefix)
	}
}

// handleApproveServerInstructions godoc
// @Summary Approve the upstream instructions of a server
// @Description Administrator only (Spec 146). Approves the server's current instructions text for exactly the text the reviewer saw: expected_hash (required) is the current hash from GET …/instructions, expected_incarnation binds the approval to the reviewed server. Checked in order: 409 server_replaced; 422 instructions_unusable (unusable, absent, none or off); 409 review_out_of_date with stale.instructions "changed" when the text changed since the review. A text in checking is approvable. The blocked mark is not touched. A scoped agent token is refused with 403.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body contracts.InstructionsApproveRequest true "The review binding"
// @Success 200 {object} contracts.InstructionsDecisionResponse "Approved (inside the data envelope)"
// @Failure 400 {object} contracts.ErrorResponse "Invalid request"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.InstructionsStaleReviewResponse "review_out_of_date or server_replaced"
// @Failure 422 {object} contracts.SkillsErrorResponse "instructions_unusable"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/instructions/approve [post]
func (s *Server) handleApproveServerInstructions(w http.ResponseWriter, r *http.Request) {
	ic, serverID, ok := s.instructionsPrelude(w, r)
	if !ok {
		return
	}
	var req contracts.InstructionsApproveRequest
	if !s.decodeSkillsBody(w, r, &req) {
		return
	}
	if req.ExpectedHash == "" {
		s.writeError(w, r, http.StatusBadRequest, "expected_hash is required")
		return
	}
	if req.ExpectedIncarnation < 0 {
		s.writeError(w, r, http.StatusBadRequest, "expected_incarnation must not be negative")
		return
	}
	changed, err := ic.ApproveInstructionsReviewedAt(r.Context(), serverID, req.ExpectedHash, skillsApprovedBy, req.ExpectedIncarnation)
	if err != nil {
		s.writeInstructionsWriteError(w, r, serverID, err, "Failed to approve upstream instructions")
		return
	}
	s.writeSuccess(w, contracts.InstructionsDecisionResponse{Status: storage.InstructionsStatusApproved, Changed: changed})
}

// handleBlockServerInstructions godoc
// @Summary Block the upstream instructions of a server
// @Description Administrator only (Spec 146). While blocked no instructions of the server reach agents, whatever it sends and whatever the trust mode. expected_incarnation is optional. 409 server_replaced when the server was removed or replaced since it was reviewed. A scoped agent token is refused with 403.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body contracts.InstructionsBlockRequest false "The review binding"
// @Success 200 {object} contracts.InstructionsDecisionResponse "Blocked (inside the data envelope)"
// @Failure 400 {object} contracts.ErrorResponse "Invalid request"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/instructions/block [post]
func (s *Server) handleBlockServerInstructions(w http.ResponseWriter, r *http.Request) {
	s.handleSetInstructionsBlocked(w, r, true)
}

// handleUnblockServerInstructions godoc
// @Summary Unblock the upstream instructions of a server
// @Description Administrator only (Spec 146). Clears the blocked mark; the approval state is not changed. expected_incarnation is optional. 409 server_replaced when the server was removed or replaced since it was reviewed. A scoped agent token is refused with 403.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body contracts.InstructionsBlockRequest false "The review binding"
// @Success 200 {object} contracts.InstructionsDecisionResponse "Unblocked (inside the data envelope)"
// @Failure 400 {object} contracts.ErrorResponse "Invalid request"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/instructions/unblock [post]
func (s *Server) handleUnblockServerInstructions(w http.ResponseWriter, r *http.Request) {
	s.handleSetInstructionsBlocked(w, r, false)
}

func (s *Server) handleSetInstructionsBlocked(w http.ResponseWriter, r *http.Request, blocked bool) {
	ic, serverID, ok := s.instructionsPrelude(w, r)
	if !ok {
		return
	}
	var req contracts.InstructionsBlockRequest
	if r.ContentLength != 0 && !s.decodeSkillsBody(w, r, &req) {
		return
	}
	if req.ExpectedIncarnation < 0 {
		s.writeError(w, r, http.StatusBadRequest, "expected_incarnation must not be negative")
		return
	}
	changed, err := ic.SetInstructionsBlockedAt(r.Context(), serverID, blocked, skillsApprovedBy, req.ExpectedIncarnation)
	verb, status := "block", internalRuntime.InstructionsDisplayBlocked
	if !blocked {
		verb, status = "unblock", "unblocked"
	}
	if err != nil {
		s.writeInstructionsWriteError(w, r, serverID, err, "Failed to "+verb+" upstream instructions")
		return
	}
	s.writeSuccess(w, contracts.InstructionsDecisionResponse{Status: status, Changed: changed})
}

// instructionsStatusReader answers instructions_status for server payloads.
type instructionsStatusReader interface {
	InstructionsStatusOf(serverName string) string
}

// enrichServersWithInstructionsStatus fills instructions_status (Spec 146
// FR-013) for administrators only; a scoped caller never sees it.
func (s *Server) enrichServersWithInstructionsStatus(ctx context.Context, servers []contracts.Server) {
	if ac := auth.AuthContextFromContext(ctx); ac != nil && !ac.IsAdmin() {
		return
	}
	rd, ok := s.controller.(instructionsStatusReader)
	if !ok {
		return
	}
	for i := range servers {
		servers[i].InstructionsStatus = rd.InstructionsStatusOf(servers[i].Name)
	}
}
