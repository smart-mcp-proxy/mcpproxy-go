package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

type reviewReader interface {
	GetReviewQueue(ctx context.Context) (*internalRuntime.ReviewQueue, error)
	GetServerReview(ctx context.Context, serverName string) (*internalRuntime.ServerReview, error)
}

// reviewQueueWithSkillsReader is the optional caller-aware queue read.
type reviewQueueWithSkillsReader interface {
	GetReviewQueueWithSkills(ctx context.Context, includeSkills bool) (*internalRuntime.ReviewQueue, error)
}

// handleGetReviewQueue godoc
// @Summary Get the server review queue
// @Description Returns one row per quarantined server, trusted server with pending or changed tools, or (Spec 125) server with held skills (kind skill_review; skills_pending / skills_changed counts). Scoped callers see only servers they may enumerate (for a profile-pinned token: servers within its pin), with count recomputed; held-skill counts and skill_review rows are administrator-only.
// @Tags review
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Review queue"
// @Failure 500 {object} contracts.ErrorResponse "Failed to load review queue"
// @Router /api/v1/review [get]
func (s *Server) handleGetReviewQueue(w http.ResponseWriter, r *http.Request) {
	reader, ok := s.controller.(reviewReader)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "Review service unavailable")
		return
	}
	// Spec 125 FR-019a: a caller that may not see held skills gets a queue
	// composed without reading any skill approval, so the cost of its request
	// does not depend on how many skills are held. The narrowing below stays
	// for a controller that offers only the full queue.
	var queue *internalRuntime.ReviewQueue
	var err error
	if aware, ok := s.controller.(reviewQueueWithSkillsReader); ok {
		queue, err = aware.GetReviewQueueWithSkills(r.Context(), skillVisibleTo(r.Context()))
	} else {
		queue, err = reader.GetReviewQueue(r.Context())
	}
	if err != nil {
		s.logger.Errorw("Failed to load review queue", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to load review queue")
		return
	}
	if queue == nil {
		queue = &internalRuntime.ReviewQueue{Servers: []internalRuntime.ReviewQueueRow{}}
	}
	if auth.IsScopedCaller(r.Context()) {
		visible := make([]internalRuntime.ReviewQueueRow, 0, len(queue.Servers))
		for _, row := range queue.Servers {
			if canSeeServer(r.Context(), row.Server) {
				visible = append(visible, row)
			}
		}
		queue = &internalRuntime.ReviewQueue{Count: len(visible), Servers: visible}
	}
	// Spec 125 FR-019a: held skills are administrator-only data.
	if !skillVisibleTo(r.Context()) {
		queue = withoutHeldSkills(queue)
	}
	s.writeSuccess(w, queue)
}

// handleGetServerReview godoc
// @Summary Get review details for a server
// @Description Returns redacted server configuration, captured tool definitions, annotations, scan verdicts, and diffs. Scoped callers receive the same 404 for invisible and missing servers.
// @Tags review
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Success 200 {object} contracts.SuccessResponse "Server review"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Failed to load server review"
// @Router /api/v1/servers/{id}/review [get]
func (s *Server) handleGetServerReview(w http.ResponseWriter, r *http.Request) {
	serverName := chi.URLParam(r, "id")
	if serverName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}
	reader, ok := s.controller.(reviewReader)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "Review service unavailable")
		return
	}
	review, err := reader.GetServerReview(r.Context(), serverName)
	if err != nil {
		if errors.Is(err, internalRuntime.ErrReviewServerNotFound) {
			s.writeError(w, r, http.StatusNotFound, "Server not found: "+serverName)
			return
		}
		s.logger.Errorw("Failed to load server review", "server", serverName, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to load server review")
		return
	}
	// Spec 137 FR-013a/FR-013c: pending and invalid title text, and the
	// title-bound fingerprint, are for positively authenticated
	// administrators only.
	if tier, _ := disclosureTier(r); tier != preflight.TierOperator {
		review = review.ForScopedCaller()
	}
	s.writeSuccess(w, review)
}
