//go:build server

package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/serveredition/broker"
)

// Connection-status values surfaced by GET /api/v1/user/credentials. They carry
// no secret material (FR-026).
const (
	credStatusConnected    = "connected"     // a valid, non-expired per-user credential exists
	credStatusExpired      = "expired"       // a credential exists but its access token has expired
	credStatusNotConnected = "not_connected" // no per-user credential exists for this upstream
	credStatusUnavailable  = "unavailable"   // the credential store is disabled (no encryption key)
)

// credentialConnectSuccessRedirect is where the browser lands after a successful
// or denied connect flow. The Web UI surfaces the resulting state.
const credentialConnectSuccessRedirect = "/ui/"

// CredentialHandlers exposes per-user brokered-credential surfaces for the
// server edition: listing connection status, disconnecting, and driving the
// per-user OAuth connect flow (Path B, spec 074 T5). Every operation is scoped
// to the authenticated user (FR-027) and never returns secret values (FR-026).
type CredentialHandlers struct {
	store         broker.CredentialStore
	brokerServers []*config.ServerConfig // admin-configured shared servers; broker ones are filtered at use
	adminServers  AdminServersProvider
	connectors    *connectorProvider
	logger        *zap.SugaredLogger

	// entitlement is the ONE tenant predicate (Spec 107 FR-004) every
	// credential surface selects its upstreams through. Installed by setup.go
	// (SetEntitlement) with the same UserHandlers the /user/servers doors
	// use. These handlers hold no user store of their own, so with no
	// predicate installed every door fails closed (503): a credential surface
	// that cannot decide entitlement must not connect anything.
	entitlement *UserHandlers
}

// NewCredentialHandlers builds the handlers over a credential store and the set
// of shared servers (only those carrying an auth_broker block are brokered). The
// audit sink (spec 074 T10) records per-user connect-flow events to the activity
// log; a nil sink disables audit emission.
func NewCredentialHandlers(store broker.CredentialStore, sharedServers []*config.ServerConfig, audit broker.AuditSink, logger *zap.SugaredLogger) *CredentialHandlers {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &CredentialHandlers{
		store:         store,
		brokerServers: sharedServers,
		connectors:    newConnectorProvider(store, logger.Desugar(), audit),
		logger:        logger,
	}
}

func (h *CredentialHandlers) SetAdminServersProvider(provider AdminServersProvider) {
	h.adminServers = provider
}

// SetEntitlement installs the shared entitlement predicate (Spec 107 FR-004).
func (h *CredentialHandlers) SetEntitlement(e *UserHandlers) {
	h.entitlement = e
}

// SetFrontDoor installs server_edition.public_url and the live trusted-proxy
// provider the connect flow's base URL is resolved from (Spec 107 FR-025/027).
func (h *CredentialHandlers) SetFrontDoor(publicURL string, trusted config.TrustedProxiesProvider) {
	h.connectors.setFrontDoor(publicURL, trusted)
}

func (h *CredentialHandlers) currentAdminServers() []*config.ServerConfig {
	if h.adminServers != nil {
		return h.adminServers()
	}
	return h.brokerServers
}

// RegisterRoutes registers credential routes on the provided router.
func (h *CredentialHandlers) RegisterRoutes(r chi.Router) {
	r.Route("/user/credentials", func(r chi.Router) {
		r.Get("/", h.listCredentials)
		r.Delete("/{server}", h.deleteCredential)
		r.Get("/{server}/connect", h.connect)
		r.Get("/{server}/callback", h.callback)
	})
}

// RegisterRoutesWithPrefix registers credential routes with a path prefix.
func (h *CredentialHandlers) RegisterRoutesWithPrefix(r chi.Router, prefix string) {
	r.Get(prefix+"/user/credentials", h.listCredentials)
	r.Delete(prefix+"/user/credentials/{server}", h.deleteCredential)
	r.Get(prefix+"/user/credentials/{server}/connect", h.connect)
	r.Get(prefix+"/user/credentials/{server}/callback", h.callback)
}

// --- Response types ---

// CredentialStatus is the non-secret connection view for one brokered upstream.
// It deliberately omits access_token / refresh_token (FR-026).
type CredentialStatus struct {
	Server      string     `json:"server"`
	Mode        string     `json:"mode"`
	Status      string     `json:"status"`
	TokenType   string     `json:"token_type,omitempty"`
	Scopes      []string   `json:"scopes,omitempty"`
	Audience    string     `json:"audience,omitempty"`
	ObtainedVia string     `json:"obtained_via,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	// ConnectPath is the actionable connect endpoint for oauth_connect upstreams
	// that are not currently connected (or whose credential expired).
	ConnectPath string `json:"connect_path,omitempty"`
}

// CredentialListResponse wraps the per-user credential statuses.
type CredentialListResponse struct {
	Credentials []CredentialStatus `json:"credentials"`
}

// --- Handlers ---

// listCredentials returns the connection status of every brokered upstream for
// the authenticated user. Secret values are never included (FR-026).
func (h *CredentialHandlers) listCredentials(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	servers, err := h.brokerServerList(r, userID)
	if err != nil {
		h.writeEntitlementError(w, userID, err)
		return
	}

	storeEnabled := h.store != nil && h.store.Enabled()

	out := make([]CredentialStatus, 0)
	for _, srv := range servers {
		status := CredentialStatus{
			Server: srv.Name,
			Mode:   srv.AuthBroker.Mode,
		}

		switch {
		case !storeEnabled:
			status.Status = credStatusUnavailable
		default:
			cred, gerr := h.store.Get(userID, oauth.GenerateServerKey(srv.Name, srv.URL))
			switch {
			case errors.Is(gerr, broker.ErrNotFound):
				status.Status = credStatusNotConnected
			case gerr != nil:
				h.logger.Warnw("failed to load brokered credential", "user_id", userID, "server", srv.Name, "error", gerr)
				status.Status = credStatusUnavailable
			default:
				status.populateFromCredential(cred)
			}
		}

		// Offer an actionable connect path for connect-flow upstreams that are
		// not currently usable.
		if srv.AuthBroker.Mode == config.AuthBrokerModeOAuthConnect &&
			(status.Status == credStatusNotConnected || status.Status == credStatusExpired) {
			status.ConnectPath = connectInitiatePath(srv.Name)
		}

		out = append(out, status)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Server < out[j].Server })
	writeJSON(w, http.StatusOK, CredentialListResponse{Credentials: out})
}

// populateFromCredential fills the non-secret metadata and the connected/expired
// status from a stored credential. It never copies token material (FR-026).
func (s *CredentialStatus) populateFromCredential(cred *broker.UpstreamCredential) {
	if cred.IsExpired() {
		s.Status = credStatusExpired
	} else {
		s.Status = credStatusConnected
	}
	s.TokenType = cred.TokenType
	s.Scopes = cred.Scopes
	s.Audience = cred.Audience
	s.ObtainedVia = cred.ObtainedVia
	if !cred.ExpiresAt.IsZero() {
		t := cred.ExpiresAt
		s.ExpiresAt = &t
	}
	if !cred.UpdatedAt.IsZero() {
		t := cred.UpdatedAt
		s.UpdatedAt = &t
	}
}

// deleteCredential disconnects (revokes) the authenticated user's credential for
// a brokered upstream. Only the caller's own record is affected (FR-027).
func (h *CredentialHandlers) deleteCredential(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	srv, ok := h.lookupServer(w, r, userID)
	if !ok {
		return
	}

	if h.store == nil || !h.store.Enabled() {
		writeError(w, http.StatusServiceUnavailable, "Credential broker is not enabled")
		return
	}

	if err := h.store.Delete(userID, oauth.GenerateServerKey(srv.Name, srv.URL)); err != nil {
		h.logger.Errorw("failed to delete brokered credential", "user_id", userID, "server", srv.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to disconnect credential")
		return
	}

	h.logger.Infow("brokered credential disconnected", "user_id", userID, "server", srv.Name)
	writeJSON(w, http.StatusOK, map[string]string{
		"message": fmt.Sprintf("Disconnected credential for %q", srv.Name),
	})
}

// connect initiates Path B: it builds the upstream authorize URL bound to the
// authenticated user and redirects the browser there (spec 074 T5, FR-011).
func (h *CredentialHandlers) connect(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	srv, ok := h.lookupServer(w, r, userID)
	if !ok {
		return
	}
	if srv.AuthBroker.Mode != config.AuthBrokerModeOAuthConnect {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Server %q does not use the OAuth connect flow", srv.Name))
		return
	}

	conn, err := h.connectors.connector(r, srv)
	if err != nil {
		h.logger.Errorw("failed to build connector", "user_id", userID, "server", srv.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to initiate connect flow")
		return
	}

	authURL, _, err := conn.BuildAuthorizationURL(userID)
	if err != nil {
		h.logger.Errorw("failed to build authorize URL", "user_id", userID, "server", srv.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to initiate connect flow")
		return
	}

	h.logger.Infow("brokered credential connect initiated", "user_id", userID, "server", srv.Name)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// callback completes Path B: it validates the state, exchanges the code for a
// per-user upstream credential (persisted by the connector under the initiating
// user), and redirects back to the Web UI. A denied/failed authorization clears
// the pending flow and stores nothing.
func (h *CredentialHandlers) callback(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	srv, ok := h.lookupServer(w, r, userID)
	if !ok {
		return
	}
	if srv.AuthBroker.Mode != config.AuthBrokerModeOAuthConnect {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Server %q does not use the OAuth connect flow", srv.Name))
		return
	}

	// Spec 135 FR-001: one strict parse before any exchange or provider
	// error report. A rejected request does not touch the pending flow, so
	// the provider's real callback for the same state can still complete it.
	// It runs before the connector is resolved, so a malformed request cannot
	// evict a cached connector that holds a pending login.
	q, perr := oauth.ParseCallbackQuery(r.URL.RawQuery)
	if perr != nil {
		h.logger.Warnw("brokered credential connect callback rejected", "server", srv.Name, "error", perr)
		http.Redirect(w, r, credentialConnectRedirect(srv.Name, "connect_failed"), http.StatusFound)
		return
	}
	conn, err := h.connectors.connector(r, srv)
	if err != nil {
		h.logger.Errorw("failed to resolve connector for callback", "server", srv.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to complete connect flow")
		return
	}

	state := q.Get("state")

	// Spec 135 US7: before the error branch, so another server's error is not
	// reported as the provider's answer.
	if err := conn.CheckIssuer(q); err != nil {
		_ = conn.Deny(state, "issuer_mismatch")
		h.logger.Warnw("brokered credential connect callback refused", "server", srv.Name, "error", err)
		http.Redirect(w, r, credentialConnectRedirect(srv.Name, "connect_failed"), http.StatusFound)
		return
	}

	// Authorization-server-side error (e.g. user denied consent).
	// The raw asErr query value is fully AS-controlled and may embed secrets or
	// echoed input, so the coerced label is the ONLY form ever written to the
	// audit sink, the application log, or reflected back into the browser
	// redirect (FR-029 / SC-005).
	if asErr := q.Get("error"); asErr != "" {
		auditReason := sanitizeCallbackError(asErr)
		_ = conn.Deny(state, auditReason)
		h.logger.Infow("brokered credential connect denied", "server", srv.Name, "reason", auditReason)
		http.Redirect(w, r, credentialConnectRedirect(srv.Name, auditReason), http.StatusFound)
		return
	}

	code := q.Get("code")
	if _, err := conn.Complete(r.Context(), state, code); err != nil {
		h.logger.Warnw("brokered credential connect callback failed", "server", srv.Name, "error", err)
		http.Redirect(w, r, credentialConnectRedirect(srv.Name, "connect_failed"), http.StatusFound)
		return
	}

	h.logger.Infow("brokered credential connected", "server", srv.Name)
	http.Redirect(w, r, credentialConnectRedirect(srv.Name, ""), http.StatusFound)
}

// --- Helpers ---

// lookupServer resolves the {server} path param to a brokered upstream the
// caller is entitled to, writing a 4xx/5xx and returning ok=false otherwise.
// The entitlement is resolved BEFORE the name is looked up, so a brokered
// server outside the caller's grant answers exactly like one that never
// existed (FR-010 status parity) and performs no credential-store read.
func (h *CredentialHandlers) lookupServer(w http.ResponseWriter, r *http.Request, userID string) (*config.ServerConfig, bool) {
	name := chi.URLParam(r, "server")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	name = strings.TrimSpace(name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "Server name is required")
		return nil, false
	}
	srv, err := h.brokerServerByName(r, userID, name)
	if err != nil {
		h.writeEntitlementError(w, userID, err)
		return nil, false
	}
	if srv == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Brokered server %q not found", name))
		return nil, false
	}
	return srv, true
}

// brokerEntitled reports whether a per-user credential surface may act on an
// upstream the caller is ENTITLED to (the entitlement itself is decided
// upstream of this, by the one predicate — see brokerServerList): only a
// brokered upstream has a credential to connect.
//
// Issue #1161 follow-up: setup.go hands these handlers `deps.Config.Servers`
// — the admin's WHOLE server list. Selecting on `AuthBroker != nil` over that
// list reached admin upstreams the admin deliberately did not share,
// disclosing their existence and broker mode through the list, and letting
// any authenticated user drive the connect flow against the admin's
// registered OAuth client for a server they were never granted. Spec 107
// FR-004 moves the sharing/group term into entitledServerNamesFor, so every
// credential surface now selects through that predicate and then this one;
// a new surface cannot reintroduce the gap by copying two-thirds of the
// condition.
func brokerEntitled(s *config.ServerConfig) bool {
	return s != nil && s.AuthBroker != nil
}

// errNoEntitlement marks a credential door reached with no predicate
// installed: these handlers cannot decide entitlement on their own.
var errNoEntitlement = errors.New("credential handlers have no entitlement predicate installed")

// brokerServerList returns the caller's ENTITLED shared servers that carry an
// auth_broker block (the administrator projection for an admin_user).
func (h *CredentialHandlers) brokerServerList(r *http.Request, userID string) ([]*config.ServerConfig, error) {
	if h.entitlement == nil {
		return nil, errNoEntitlement
	}
	visible, err := h.entitlement.visibleSharedServers(r, userID)
	if err != nil {
		return nil, err
	}
	out := make([]*config.ServerConfig, 0, len(visible))
	for _, s := range visible {
		if brokerEntitled(s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// brokerServerByName finds a brokered upstream the caller is entitled to,
// by name (exact for a tenant; the administrator projection keeps its
// historical case-insensitive match). nil = hidden or absent, indistinguishably.
func (h *CredentialHandlers) brokerServerByName(r *http.Request, userID, name string) (*config.ServerConfig, error) {
	if h.entitlement == nil {
		return nil, errNoEntitlement
	}
	srv, err := h.entitlement.visibleSharedServer(r, userID, name)
	if err != nil {
		return nil, err
	}
	if !brokerEntitled(srv) {
		return nil, nil
	}
	return srv, nil
}

// writeEntitlementError answers a credential door whose entitlement could
// not be decided: fail closed, and say nothing about any server.
func (h *CredentialHandlers) writeEntitlementError(w http.ResponseWriter, userID string, err error) {
	h.logger.Errorw("failed to resolve server entitlement for credentials", "user_id", userID, "error", err)
	writeError(w, http.StatusServiceUnavailable, "Server entitlement unavailable")
}

// sanitizeCallbackError coerces a raw OAuth authorization-server error code into
// a fixed, secret-free label suitable for the audit sink (FR-029). Unknown error
// codes map to the generic "authorization_denied" label rather than leaking the
// upstream's error string.
func sanitizeCallbackError(err string) string {
	switch err {
	case "access_denied":
		return "access_denied"
	case "invalid_scope":
		return "invalid_scope"
	case "server_error":
		return "server_error"
	case "temporarily_unavailable":
		return "temporarily_unavailable"
	case "interaction_required":
		return "interaction_required"
	case "login_required":
		return "login_required"
	case "account_selection_required":
		return "account_selection_required"
	case "consent_required":
		return "consent_required"
	default:
		return "authorization_denied"
	}
}

// credentialConnectRedirect builds the post-callback Web UI redirect, tagging
// the outcome so the UI can surface success or an error without exposing secrets.
func credentialConnectRedirect(serverName, errCode string) string {
	v := url.Values{}
	v.Set("credential_server", serverName)
	if errCode != "" {
		v.Set("credential_error", errCode)
	} else {
		v.Set("credential_connected", "1")
	}
	return credentialConnectSuccessRedirect + "?" + v.Encode()
}
