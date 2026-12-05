//go:build !server

package httpapi

import (
	"net/http"
	"strings"
)

// RemoteOAuthResetResponse is the data of POST /api/v1/oauth/remote/reset.
type RemoteOAuthResetResponse struct {
	Reset bool `json:"reset"`
}

// handleRemoteOAuthReset godoc
// @Summary     Reset remote mode (Spec 145)
// @Description Forgets that remote mode was ever used: deletes the remote-mode marker, so requests are no longer classified while remote mode is off and tunnel traffic is served as before remote mode was first switched on. Refused with 409 while remote_oauth.enabled is on. Administrator only; never served to a remote request.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Success     200 {object} contracts.APIResponse{data=RemoteOAuthResetResponse} "Reset done"
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     409 {object} contracts.ErrorResponse "Remote mode is on"
// @Router      /api/v1/oauth/remote/reset [post]
func (s *Server) handleRemoteOAuthReset(w http.ResponseWriter, r *http.Request) {
	if s.remoteOAuthReset == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "remote mode is not available")
		return
	}
	if err := s.remoteOAuthReset(); err != nil {
		if strings.Contains(err.Error(), "remote mode is on") {
			s.writeError(w, r, http.StatusConflict, err.Error())
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, RemoteOAuthResetResponse{Reset: true})
}
