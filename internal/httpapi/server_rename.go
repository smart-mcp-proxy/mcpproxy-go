package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// RenameServerRequest is the body of POST /api/v1/servers/{id}/rename.
type RenameServerRequest struct {
	NewName string `json:"new_name"`
}

// ServerRenameData is the data of POST /api/v1/servers/{id}/rename.
type ServerRenameData = runtime.RenameServerResult

// serverRenamer is the controller surface the rename door needs.
type serverRenamer interface {
	RenameServer(ctx context.Context, from, to string) (*runtime.RenameServerResult, error)
}

// handleRenameServer godoc
// @Summary Rename an upstream server
// @Description Renames a server in one config commit. Its tool, prompt and skill approvals, quarantine state, OAuth tokens and DCR client, scan evidence and integrity baseline move to the new name in the same storage transaction, and every reference follows: profile server lists and allow/deny/classify rules, server-edition access grants and the scope of ownerless agent tokens. Tool-call history is purged as for a removal; activity rows keep the name they were recorded under, and a config_change server_renamed row links the two. A running server reconnects under the new name; agents see its tools as <new>:<tool>. 409 when the new name is taken or already referenced, a wildcard rule matches the two names differently, or a security scan of the server is still running.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body RenameServerRequest true "new_name"
// @Success 200 {object} contracts.APIResponse{data=ServerRenameData} "Renamed; moved and purged count the records per store"
// @Failure 400 {object} contracts.ErrorResponse "new_name missing or invalid"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "The new name is taken or already referenced, or a scan of the server is running"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/rename [post]
func (s *Server) handleRenameServer(w http.ResponseWriter, r *http.Request) {
	renamer, ok := s.controller.(serverRenamer)
	if !ok {
		s.writeError(w, r, http.StatusNotImplemented, "server rename is not available")
		return
	}
	var req RenameServerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.NewName == "" {
		s.writeError(w, r, http.StatusBadRequest, `"new_name" is required`)
		return
	}
	from := chi.URLParam(r, "id")
	res, err := renamer.RenameServer(r.Context(), from, req.NewName)
	if err != nil {
		s.writeError(w, r, renameErrorStatus(err), err.Error())
		return
	}
	s.writeSuccess(w, res)
}

// renameErrorStatus maps a rename error to its HTTP status.
func renameErrorStatus(err error) int {
	var (
		exists     *runtime.ServerExistsError
		conflict   *runtime.ServerRenameConflictError
		validation *runtime.ValidationError
	)
	switch {
	case errors.Is(err, runtime.ErrServerNotFound):
		return http.StatusNotFound
	case errors.As(err, &exists), errors.As(err, &conflict), errors.Is(err, storage.ErrRenameTargetReferenced), errors.Is(err, storage.ErrRenameScanInProgress):
		return http.StatusConflict
	case errors.As(err, &validation):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}
