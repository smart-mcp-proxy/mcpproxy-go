//go:build !server

package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 145 PR-2: the administrator surface of remote browser login. Every
// route is administrator-only and local: REST is never routed for a remote
// request (the remote choke point answers it 404 first).

// RemoteOAuthResetResponse is the data of POST /api/v1/oauth/remote/reset.
type RemoteOAuthResetResponse struct {
	Reset bool `json:"reset"`
	// LoginsRevoked counts the remote logins the reset revoked.
	LoginsRevoked int `json:"logins_revoked"`
}

// RemoteClientRequest is the body of POST /api/v1/oauth/remote/clients.
type RemoteClientRequest struct {
	ClientID    string `json:"client_id"`
	DisplayName string `json:"display_name,omitempty"`
	Profile     string `json:"profile"`
	// Native marks a desktop client whose sign-in returns to a loopback
	// address on its own computer (default false).
	Native bool `json:"native,omitempty"`
}

// RemoteNativeRequest is the body of PUT /api/v1/oauth/remote/clients/{client}/native.
type RemoteNativeRequest struct {
	// Native is required: an empty body must not switch the flag off.
	Native *bool `json:"native" validate:"required"`
}

// RemoteBindingRequest is the body of PUT /api/v1/oauth/remote/clients/{client}/binding.
type RemoteBindingRequest struct {
	Profile string `json:"profile"`
}

// RemoteApproveRequest is the body of POST /api/v1/oauth/remote/requests/approve.
type RemoteApproveRequest struct {
	// Code is the code the remote browser shows, typed by the administrator.
	Code string `json:"code"`
	// RequestID, when given, must be the request the code belongs to.
	RequestID string `json:"request_id,omitempty"`
}

// RemoteRevokeResponse is the data of the remote client revoke and forget.
type RemoteRevokeResponse struct {
	LoginsRevoked int `json:"logins_revoked"`
}

// RemoteClientsResponse is the data of GET /api/v1/oauth/remote/clients.
type RemoteClientsResponse struct {
	Clients []runtime.RemoteClientView `json:"clients"`
}

// RemoteRequestsResponse is the data of GET /api/v1/oauth/remote/requests.
type RemoteRequestsResponse struct {
	Requests []runtime.RemoteRequestView `json:"requests"`
}

// registerRemoteOAuthAdminRoutes mounts the remote client and request routes.
func (s *Server) registerRemoteOAuthAdminRoutes(r chi.Router) {
	adminRead := s.requireAdminReadMiddleware("Admin credentials required to read remote sign-in state")
	admin := func(h http.HandlerFunc) http.HandlerFunc { return s.requireServerOp(auth.ServerOpConfigWrite, h) }
	r.With(adminRead).Get("/oauth/remote/status", s.handleRemoteOAuthStatus)
	r.With(adminRead).Get("/oauth/remote/clients", s.handleListRemoteClients)
	r.With(adminRead).Get("/oauth/remote/clients/{client}", s.handleGetRemoteClient)
	// guarded: RemoteOAuthService checks the profile allows remote
	// connections before a client is created or rebound (FR-020a).
	r.Post("/oauth/remote/clients", admin(s.handleCreateRemoteClient))
	r.Put("/oauth/remote/clients/{client}/binding", admin(s.handlePutRemoteClientBinding))
	// guarded: RemoteOAuthService.SetClientNative; turning it off ends the
	// client's open requests, turning it on widens only that client's
	// return addresses to loopback.
	r.Put("/oauth/remote/clients/{client}/native", admin(s.handlePutRemoteClientNative))
	// exempt: a revoke and a forget only remove access.
	r.Post("/oauth/remote/clients/{client}/revoke", admin(s.handleRevokeRemoteClient))
	r.Delete("/oauth/remote/clients/{client}", admin(s.handleForgetRemoteClient))
	r.With(adminRead).Get("/oauth/remote/requests", s.handleListRemoteRequests)
	r.With(adminRead).Get("/oauth/remote/requests/{id}", s.handleGetRemoteRequest)
	// guarded: RemoteOAuthService.ApproveByCode checks the client's
	// eligibility before the code (FR-018).
	r.Post("/oauth/remote/requests/approve", admin(s.handleApproveRemoteRequest))
	r.Post("/oauth/remote/requests/{id}/deny", admin(s.handleDenyRemoteRequest))
}

func (s *Server) remoteOAuthOrWrite(w http.ResponseWriter, r *http.Request) (*runtime.RemoteOAuthService, bool) {
	if s.remoteOAuthService == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "remote browser login is not available")
		return nil, false
	}
	return s.remoteOAuthService, true
}

func (s *Server) writeRemoteOAuthFailure(w http.ResponseWriter, r *http.Request, err error) {
	if code, status, ok := runtime.RemoteOAuthErrorStatus(err); ok {
		s.writeClientBindingError(w, r, status, code, "", err.Error())
		return
	}
	s.logger.Errorw("remote sign-in operation failed", "error", err)
	s.writeError(w, r, http.StatusInternalServerError, "the remote sign-in operation failed")
}

// decodeRemoteBody decodes a small JSON body; an empty body decodes to zero.
func (s *Server) decodeRemoteBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthApprovalBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		// Exactly one JSON value: trailing data is refused.
		if _, extra := dec.Token(); extra != io.EOF {
			err = errors.New("trailing data")
		}
	} else if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		s.writeClientBindingError(w, r, http.StatusBadRequest, "invalid_body", "", "the request body is not valid JSON for this route")
		return false
	}
	return true
}

// handleListRemoteClients godoc
// @Summary     List remote sign-in clients (Spec 145)
// @Description Remote clients with their profile, whether they can sign in now (usable, blocked_by), their live login count and last use. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Success     200 {object} contracts.APIResponse{data=RemoteClientsResponse}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Router      /api/v1/oauth/remote/clients [get]
func (s *Server) handleListRemoteClients(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	list, err := svc.ListClients()
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	if list == nil {
		list = []runtime.RemoteClientView{}
	}
	s.writeSuccess(w, RemoteClientsResponse{Clients: list})
}

// handleGetRemoteClient godoc
// @Summary     Get one remote sign-in client (Spec 145)
// @Description Administrator only. 404 client_not_found for an unknown client.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       client path string true "Client id"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteClientView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown client"
// @Router      /api/v1/oauth/remote/clients/{client} [get]
func (s *Server) handleGetRemoteClient(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	v, err := svc.ClientView(chi.URLParam(r, "client"))
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handleCreateRemoteClient godoc
// @Summary     Create a remote sign-in client (Spec 145)
// @Description Creates a client that may sign in through the tunnel at /mcp/oauth/{client_id}, bound to a profile that allows remote connections (allow_remote). 409 remote_allow_remote_off / no_remote_profile when the profile does not allow them, 409 client_exists when the id is taken. Administrator only.
// @Tags        clients
// @Accept      json
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       body body RemoteClientRequest true "Client"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteClientView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     409 {object} ClientBindingErrorResponse "Profile does not allow remote connections, or the id is taken"
// @Failure     422 {object} ClientBindingErrorResponse "Invalid client id or display name"
// @Router      /api/v1/oauth/remote/clients [post]
func (s *Server) handleCreateRemoteClient(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	var req RemoteClientRequest
	if !s.decodeRemoteBody(w, r, &req) {
		return
	}
	v, err := svc.CreateClientWith(r.Context(), actorFromRequest(r), strings.TrimSpace(req.ClientID), req.DisplayName, strings.TrimSpace(req.Profile),
		runtime.RemoteClientOptions{Native: req.Native})
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handlePutRemoteClientBinding godoc
// @Summary     Bind a remote sign-in client to another profile (Spec 145)
// @Description The new profile must allow remote connections. Existing logins of the client follow the new profile on their next request. Administrator only.
// @Tags        clients
// @Accept      json
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       client path string true "Client id"
// @Param       body body RemoteBindingRequest true "Profile"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteClientView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown client"
// @Failure     409 {object} ClientBindingErrorResponse "Profile does not allow remote connections"
// @Router      /api/v1/oauth/remote/clients/{client}/binding [put]
func (s *Server) handlePutRemoteClientBinding(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	var req RemoteBindingRequest
	if !s.decodeRemoteBody(w, r, &req) {
		return
	}
	v, err := svc.RebindClient(r.Context(), actorFromRequest(r), chi.URLParam(r, "client"), strings.TrimSpace(req.Profile))
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handlePutRemoteClientNative godoc
// @Summary     Mark a remote sign-in client as a desktop app (Spec 145)
// @Description native=true lets the client's sign-in return to a loopback address on its own computer (http://127.0.0.1, http://[::1] or http://localhost, any port, path and query exact, RFC 8252 §7.3). native=false restores the https allow-list only, ends the client's open requests and refuses a code not yet exchanged; existing logins stay. Administrator only.
// @Tags        clients
// @Accept      json
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       client path string true "Client id"
// @Param       body body RemoteNativeRequest true "Desktop app flag (required)"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteClientView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown client"
// @Router      /api/v1/oauth/remote/clients/{client}/native [put]
func (s *Server) handlePutRemoteClientNative(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	var req RemoteNativeRequest
	if !s.decodeRemoteBody(w, r, &req) {
		return
	}
	if req.Native == nil {
		s.writeClientBindingError(w, r, http.StatusBadRequest, "invalid_body", "", "native (true or false) is required")
		return
	}
	v, err := svc.SetClientNative(r.Context(), actorFromRequest(r), chi.URLParam(r, "client"), *req.Native)
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handleRevokeRemoteClient godoc
// @Summary     Revoke every login of a remote client (Spec 145)
// @Description The client stays; its logins stop working on their next request and open requests end. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       client path string true "Client id"
// @Success     200 {object} contracts.APIResponse{data=RemoteRevokeResponse}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown client"
// @Router      /api/v1/oauth/remote/clients/{client}/revoke [post]
func (s *Server) handleRevokeRemoteClient(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	n, err := svc.RevokeClientLogins(r.Context(), actorFromRequest(r), chi.URLParam(r, "client"))
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, RemoteRevokeResponse{LoginsRevoked: n})
}

// handleForgetRemoteClient godoc
// @Summary     Remove a remote sign-in client (Spec 145)
// @Description Revokes every login of the client and removes it. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       client path string true "Client id"
// @Success     200 {object} contracts.APIResponse{data=RemoteRevokeResponse}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown client"
// @Router      /api/v1/oauth/remote/clients/{client} [delete]
func (s *Server) handleForgetRemoteClient(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	n, err := svc.ForgetClient(r.Context(), actorFromRequest(r), chi.URLParam(r, "client"))
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, RemoteRevokeResponse{LoginsRevoked: n})
}

// handleRemoteOAuthStatus godoc
// @Summary     Remote sign-in status (Spec 145)
// @Description Remote mode, the public origin, whether the remote-mode marker exists, counts of remote requests in the last 24 hours by classifying signal and refusal reason, pending requests, remote clients and active logins, the profiles that allow remote connections, and the doctor warnings (FR-035). While remote mode is off and was never used, everything is empty. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Success     200 {object} contracts.APIResponse{data=contracts.RemoteOAuthReport}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Router      /api/v1/oauth/remote/status [get]
func (s *Server) handleRemoteOAuthStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	rep := svc.Report()
	if rep == nil {
		rep = &contracts.RemoteOAuthReport{ClassifiedLast24h: map[string]int{}, RefusedLast24h: map[string]int{},
			AllowRemoteProfiles: []string{}, Warnings: []contracts.RemoteOAuthWarning{}}
	}
	s.writeSuccess(w, rep)
}

// handleListRemoteRequests godoc
// @Summary     List pending remote sign-in requests (Spec 145)
// @Description Pending requests with the client, its profile and whether it may sign in now, the redirect host, the address the tunnel reported and the expiry. The approval code is never shown here: it is read from the remote browser and typed. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Success     200 {object} contracts.APIResponse{data=RemoteRequestsResponse}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Router      /api/v1/oauth/remote/requests [get]
func (s *Server) handleListRemoteRequests(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	s.writeSuccess(w, RemoteRequestsResponse{Requests: svc.ListRequests()})
}

// handleGetRemoteRequest godoc
// @Summary     Get one remote sign-in request (Spec 145)
// @Description Administrator only. 404 request_not_found for an unknown or ended request.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       id path string true "Request id"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteRequestView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown request"
// @Router      /api/v1/oauth/remote/requests/{id} [get]
func (s *Server) handleGetRemoteRequest(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	v, err := svc.GetRequest(chi.URLParam(r, "id"))
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handleApproveRemoteRequest godoc
// @Summary     Approve a remote sign-in request by its code (Spec 145)
// @Description Approves the pending request whose code the remote browser shows. With request_id the code must be that request's. The client must still be allowed to sign in (checked before the code). 422 wrong_code for a code that matches nothing; the fifth wrong code cancels every pending remote request (429 too_many_wrong_codes). The answer never carries the redirect or the authorization code. Administrator only.
// @Tags        clients
// @Accept      json
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       body body RemoteApproveRequest true "Code"
// @Success     200 {object} contracts.APIResponse{data=runtime.RemoteRequestView}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown request, or remote mode is off"
// @Failure     409 {object} ClientBindingErrorResponse "The client may not sign in remotely, or the request was decided"
// @Failure     422 {object} ClientBindingErrorResponse "Wrong or missing code"
// @Failure     429 {object} ClientBindingErrorResponse "Too many wrong codes"
// @Router      /api/v1/oauth/remote/requests/approve [post]
func (s *Server) handleApproveRemoteRequest(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	var req RemoteApproveRequest
	if !s.decodeRemoteBody(w, r, &req) {
		return
	}
	code := strings.TrimSpace(req.Code)
	if code == "" || len(code) > 32 {
		s.writeClientBindingError(w, r, http.StatusUnprocessableEntity, "invalid_code", "code", "type the code the remote browser shows")
		return
	}
	v, err := svc.ApproveByCode(r.Context(), actorFromRequest(r), strings.TrimSpace(req.RequestID), code)
	if err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, v)
}

// handleDenyRemoteRequest godoc
// @Summary     Deny a remote sign-in request (Spec 145)
// @Description The waiting browser is sent back to the client with access_denied. Administrator only.
// @Tags        clients
// @Produce     json
// @Security    ApiKeyAuth
// @Security    ApiKeyQuery
// @Param       id path string true "Request id"
// @Success     200 {object} contracts.APIResponse{data=RemoteRevokeResponse}
// @Failure     403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure     404 {object} ClientBindingErrorResponse "Unknown request"
// @Failure     409 {object} ClientBindingErrorResponse "Already decided"
// @Router      /api/v1/oauth/remote/requests/{id}/deny [post]
func (s *Server) handleDenyRemoteRequest(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.remoteOAuthOrWrite(w, r)
	if !ok {
		return
	}
	if err := svc.Deny(r.Context(), actorFromRequest(r), chi.URLParam(r, "id")); err != nil {
		s.writeRemoteOAuthFailure(w, r, err)
		return
	}
	s.writeSuccess(w, map[string]bool{"denied": true})
}

// handleRemoteOAuthReset godoc
// @Summary     Reset remote mode (Spec 145)
// @Description Forgets that remote mode was ever used: deletes the remote-mode marker, so requests are no longer classified while remote mode is off and tunnel traffic is served as before remote mode was first switched on, and removes every remote client, registration and login (FR-025a). Refused with 409 while remote_oauth.enabled is on. Administrator only; never served to a remote request.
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
	n, err := s.remoteOAuthReset(r.Context())
	if err != nil {
		if strings.Contains(err.Error(), "remote mode is on") {
			s.writeError(w, r, http.StatusConflict, err.Error())
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSuccess(w, RemoteOAuthResetResponse{Reset: true, LoginsRevoked: n})
}
