package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Client credentials in `mcpproxy connect` (Spec 108 FR-024). Connect never
// writes the instance admin API key: with a running daemon the write goes
// through POST /api/v1/connect/{client} (the daemon mints, guards, records and
// notifies); with no daemon the same clients service runs locally over
// config.db with the strictest guard.

var (
	connectProfile    string
	connectLock       bool
	connectSwitchable bool
	connectKeyless    bool
	connectAuth       = connect.AuthKey
)

func addConnectCredentialFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&connectProfile, "profile", "all",
		`Profile the client's credential binds to: a profile name, or "all" for all servers. `+
			`Default: all servers for a new credential; a reconnect keeps the client's existing binding`)
	cmd.Flags().BoolVar(&connectLock, "lock", false, "Lock the client to its profile: it can never switch (default for a named profile)")
	cmd.Flags().BoolVar(&connectSwitchable, "switchable", false, "Let the client switch profiles within its profile's switchable_to (default for all servers)")
	cmd.Flags().BoolVar(&connectKeyless, "keyless", false, "Write an entry with no credential (only while require_mcp_auth is off; the client is unidentified)")
	cmd.Flags().StringVar(&connectAuth, "auth", connect.AuthKey,
		`How the client signs in: "key" writes an API-key entry, "oauth" writes only the client's browser sign-in address `+
			`(no credential; needs mcp_oauth_enabled and a client that supports it, currently claude-code)`)
	cmd.MarkFlagsMutuallyExclusive("lock", "switchable")
}

// connectIntentFromFlags builds the credential intent from the flags, refusing
// the combinations that cannot work before anything is read or written.
func connectIntentFromFlags(cmd *cobra.Command) (connect.CredentialIntent, error) {
	intent := connect.CredentialIntent{Keyless: connectKeyless, Surface: string(profile.SurfaceCLI)}
	switch connectAuth {
	case connect.AuthKey:
	case connect.AuthOAuth:
		if connectKeyless || connectLock || connectSwitchable || cmd.Flags().Changed("profile") {
			return intent, newFlagValidationError("--auth oauth cannot be combined with --profile, --lock, --switchable or --keyless: the access is chosen on the consent page")
		}
		intent.Auth = connect.AuthOAuth
	default:
		return intent, newFlagValidationError("--auth must be key or oauth, got %q", connectAuth)
	}
	profileGiven := cmd.Flags().Changed("profile")
	if profileGiven {
		p := connectProfile
		if strings.EqualFold(p, "all") {
			p = ""
		}
		intent.Profile = &p
	}
	switch {
	case connectLock:
		m := auth.ProfileModeLocked
		intent.Mode = &m
	case connectSwitchable:
		m := auth.ProfileModeSwitchable
		intent.Mode = &m
	}
	if connectKeyless && ((intent.Profile != nil && *intent.Profile != "") || intent.Mode != nil) {
		return intent, newFlagValidationError("--keyless cannot be combined with --profile, --lock or --switchable: an unidentified client has no binding")
	}
	if connectLock && intent.Profile != nil && *intent.Profile == "" {
		return intent, newFlagValidationError("--lock needs a profile: all servers is always switchable")
	}
	return intent, nil
}

// connectBackend performs a connect write for the CLI.
type connectBackend interface {
	connect(clientID, serverName string, force bool, intent connect.CredentialIntent) (*connect.ConnectResult, error)
	// disconnect removes the entry and revokes the client's credential
	// (CredentialRevoked / CredentialRevokeError on the result).
	disconnect(clientID, serverName string) (*connect.ConnectResult, error)
	close()
	// viaDaemon reports whether the daemon already recorded the connection
	// (so the CLI must not relay it again).
	viaDaemon() bool
}

// newConnectBackend picks the daemon when one is reachable, else the local
// fallback (plan D22).
func newConnectBackend(cfg *config.Config) (connectBackend, error) {
	if client, ok := newDaemonClient(cfg, nil); ok {
		return &daemonConnectBackend{client: client}, nil
	}
	return newOfflineConnectBackend(cfg)
}

// --- daemon ---------------------------------------------------------------

type daemonConnectBackend struct{ client *cliclient.Client }

func (d *daemonConnectBackend) close()          {}
func (d *daemonConnectBackend) viaDaemon() bool { return true }

type connectRequestBody struct {
	ServerName string  `json:"server_name,omitempty"`
	Force      bool    `json:"force,omitempty"`
	Profile    *string `json:"profile,omitempty"`
	Mode       *string `json:"mode,omitempty"`
	Keyless    bool    `json:"keyless,omitempty"`
	Auth       string  `json:"auth,omitempty"`
}

func (d *daemonConnectBackend) connect(clientID, serverName string, force bool, intent connect.CredentialIntent) (*connect.ConnectResult, error) {
	body, err := json.Marshal(connectRequestBody{
		ServerName: serverName, Force: force, Profile: intent.Profile, Mode: intent.Mode, Keyless: intent.Keyless,
		Auth: intent.Auth,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := d.client.DoRaw(ctx, http.MethodPost, "/api/v1/connect/"+clientID, body)
	if err != nil {
		return nil, fmt.Errorf("connect request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	res, perr := parseConnectResponse(resp.StatusCode, raw, clientID)
	if perr != nil && intent.Auth == connect.AuthOAuth && resp.StatusCode == http.StatusBadRequest {
		// A refused auth choice is the caller's input, not a config error: its
		// text mentions the config switch, which the exit-code heuristics
		// would otherwise read as a config-file failure.
		return nil, flagValidationError{perr}
	}
	return res, perr
}

// disconnect asks the daemon to remove the entry; the daemon also revokes the
// client credential and records the presence change itself.
func (d *daemonConnectBackend) disconnect(clientID, serverName string) (*connect.ConnectResult, error) {
	body, err := json.Marshal(connectRequestBody{ServerName: serverName})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := d.client.DoRaw(ctx, http.MethodDelete, "/api/v1/connect/"+clientID, body)
	if err != nil {
		return nil, fmt.Errorf("disconnect request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseDisconnectResponse(resp.StatusCode, raw, clientID)
}

// parseDisconnectResponse maps a DELETE /api/v1/connect/{client} answer. A 404
// for a known client is the "entry not found" result (exit 0, like the local
// path); a 404 for an unknown client stays an error.
func parseDisconnectResponse(status int, raw []byte, clientID string) (*connect.ConnectResult, error) {
	if status == http.StatusNotFound && connect.FindClient(clientID) != nil {
		var env struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		return &connect.ConnectResult{Client: clientID, Action: "not_found", Message: env.Error}, nil
	}
	return parseConnectResponse(status, raw, clientID)
}

// parseConnectResponse maps a POST /api/v1/connect/{client} answer to a result
// or to the same typed errors the local path returns, so both render alike.
func parseConnectResponse(status int, raw []byte, clientID string) (*connect.ConnectResult, error) {
	var env struct {
		Success          bool                  `json:"success"`
		Data             connect.ConnectResult `json:"data"`
		Error            string                `json:"error"`
		Action           string                `json:"action"`
		Code             string                `json:"code"`
		Field            string                `json:"field"`
		Bindings         []runtime.BindingRef  `json:"bindings"`
		Fixes            []runtime.GuardFix    `json:"fixes"`
		ConflictingToken string                `json:"conflicting_token"`
		Remediation      string                `json:"remediation"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unexpected response (%d): %s", status, strings.TrimSpace(string(raw)))
	}
	switch {
	case status == http.StatusOK && env.Success:
		res := env.Data
		return &res, nil
	case status == http.StatusConflict && env.Action != "":
		// already_exists / precondition_failed: a result, not a failure.
		res := env.Data
		return &res, nil
	case status == http.StatusConflict && env.Code == profile.ErrorCodeBindingBypassable:
		return nil, &runtime.BindingGuardError{Bindings: env.Bindings, Fixes: env.Fixes}
	case status == http.StatusConflict && env.ConflictingToken != "":
		return nil, &connectConflictError{Token: env.ConflictingToken, Remediation: env.Remediation}
	}
	msg := env.Error
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	return nil, errors.New(msg)
}

// --- offline --------------------------------------------------------------

// offlineConnectBackend runs the clients service locally over config.db when
// no daemon is reachable. Its guard is runtime.StrictOfflineBindingGuard: it
// cannot evaluate the tool-dependent reachability comparison without a
// published snapshot, so while require_mcp_auth is off it refuses any new or
// changed named binding; a reconnect that keeps the recorded binding is
// allowed. Only ever stricter than the daemon's.
type offlineConnectBackend struct {
	sm      *storage.Manager
	svc     *connect.Service
	clients *runtime.ClientsService
	audit   *offlineAuditor // nil when there is no audit file
}

// close releases the audit file before the database: once config.db is free a
// core may start and become the file's writer.
func (o *offlineConnectBackend) close() {
	o.audit.close()
	_ = o.sm.Close()
}

func (o *offlineConnectBackend) viaDaemon() bool { return false }

func newOfflineConnectBackend(cfg *config.Config) (*offlineConnectBackend, error) {
	oauthKey, err := resolveCLIOAuthTokenKey(cfg)
	if err != nil {
		return nil, err
	}
	sm, err := storage.NewManager(cfg.DataDir, zap.NewNop().Sugar(), storage.WithOAuthTokenKey(oauthKey))
	if err != nil {
		var locked *storage.DatabaseLockedError
		if errors.As(err, &locked) {
			return nil, errors.New("a running mcpproxy holds the database; its socket was not reachable")
		}
		return nil, fmt.Errorf("cannot open the client credential store: %w", err)
	}
	deps := runtime.ClientsServiceDeps{
		Store:    sm,
		HMACKey:  func() ([]byte, error) { return auth.GetOrCreateHMACKey(cfg.DataDir) },
		Config:   func() *config.Config { return cfg },
		Guard:    func() runtime.BindingGuard { return runtime.StrictOfflineBindingGuard{} },
		Activity: sm.SaveActivity,
	}
	auditor := newOfflineAuditor(cfg)
	if auditor != nil { // a nil *offlineAuditor in the interface would read as "on"
		deps.AdminAuditor = auditor
	}
	clients := runtime.NewClientsService(deps)
	svc := connect.NewService(cfg.Listen, cfg.APIKey).
		WithRequireMCPAuth(config.EffectiveRequireMCPAuth(cfg)).
		WithMCPOAuthEnabled(func() bool { return cfg.MCPOAuthEnabled }).
		WithTLSEnabled(func() bool { return cfg.TLS != nil && cfg.TLS.Enabled }).
		WithCredentialMinter(clients.ConnectMinter())
	clients.SetConfigReader(svc)
	return &offlineConnectBackend{sm: sm, svc: svc, clients: clients, audit: auditor}, nil
}

func (o *offlineConnectBackend) connect(clientID, serverName string, force bool, intent connect.CredentialIntent) (*connect.ConnectResult, error) {
	intent.ActorKind = "cli_offline"
	intent.Surface = string(profile.SurfaceCLI)
	// Resolve a rotation an earlier interrupted connect left staged (its new
	// secret may already be in the client config) before staging another one,
	// which would silently replace it. Best effort: an unreadable config keeps
	// both secrets, exactly as the daemon's reconciler does.
	// A browser-login connect never touches the client's API key, so it skips
	// the reconcile (and a refused one has not even been allowed to start one).
	if oauth, authErr := o.svc.CheckAuth(clientID, intent); authErr == nil && !oauth {
		_ = o.clients.ReconcileClient(context.Background(), clientID)
	}
	return o.svc.ConnectWithOptions(clientID, serverName, connect.ConnectOptions{Force: force, Intent: intent})
}

// disconnect removes the entry, then revokes the client credential. Like the
// daemon, a revoke failure never turns a completed disconnect into an error.
func (o *offlineConnectBackend) disconnect(clientID, serverName string) (*connect.ConnectResult, error) {
	result, err := o.svc.Disconnect(clientID, serverName)
	if err != nil || result == nil || !result.Success || !auth.ValidClientID(clientID) {
		return result, err
	}
	cred, gerr := o.clients.Get(clientID)
	if gerr != nil {
		result.CredentialRevokeError = gerr.Error()
		return result, nil
	}
	if cred == nil {
		return result, nil
	}
	actor := runtime.Actor{Kind: "cli_offline", Surface: profile.SurfaceCLI}
	view, ferr := o.clients.Forget(context.Background(), actor, clientID, true)
	var none *runtime.NoClientCredentialError
	switch {
	case ferr == nil:
		result.CredentialRevoked = view.TokenName
	case errors.As(ferr, &none):
	default:
		result.CredentialRevokeError = ferr.Error()
	}
	return result, nil
}

// --- errors and rendering -------------------------------------------------

// connectConflictError is the name-conflict refusal: client-<id> is held by a
// regular agent token, which connect never touches.
type connectConflictError struct{ Token, Remediation string }

func (e *connectConflictError) Error() string {
	return fmt.Sprintf("token name %s is held by a regular agent token", e.Token)
}

// describeConnectFailure turns a connect error into the CLI's message: the
// refusal text, then the fixes or remediation. The result is a
// flagValidationError so it always exits 1 (the message text mentions
// "config", which the string heuristics would otherwise map to exit 4).
func describeConnectFailure(err error, clientID string) error {
	var guardErr *runtime.BindingGuardError
	var conflict *connectConflictError
	var val *runtime.ValidationError
	var authChoice *connect.AuthChoiceError
	var busy *runtime.ConnectInProgressError
	var superseded *runtime.CredentialSupersededError
	var b strings.Builder
	switch {
	case errors.As(err, &authChoice):
		b.WriteString(authChoice.Error())
	case errors.As(err, &busy):
		b.WriteString(busy.Error())
	case errors.As(err, &superseded):
		b.WriteString(superseded.Error())
	case errors.As(err, &guardErr):
		b.WriteString(guardErr.Error())
		b.WriteString("\nFixes:")
		for _, fix := range guardErr.Fixes {
			b.WriteString("\n  - ")
			b.WriteString(guardFixText(fix, guardErr))
		}
	case errors.As(err, &conflict):
		b.WriteString(conflict.Error())
		remediation := conflict.Remediation
		if remediation == "" {
			remediation = fmt.Sprintf("revoke or delete token %s, then connect again", conflict.Token)
		}
		b.WriteString("\n" + remediation)
	case errors.Is(err, storage.ErrClientCredentialConflict):
		name := auth.ClientTokenName(clientID)
		fmt.Fprintf(&b, "token name %s is held by a regular agent token\nrevoke or delete token %s, then connect again", name, name)
	case errors.As(err, &val):
		b.WriteString(val.Message)
	default:
		return err
	}
	return flagValidationError{errors.New(b.String())}
}

func guardFixText(fix runtime.GuardFix, guardErr *runtime.BindingGuardError) string {
	name := ""
	if len(guardErr.Bindings) > 0 {
		name = guardErr.Bindings[0].Profile
	}
	return guardFixLine(fix, name)
}

// connectAuthLine is the line a browser-login connect prints in place of the
// credential line: the config holds only the sign-in address. Empty for an
// API-key entry.
func connectAuthLine(r *connect.ConnectResult) string {
	if r.Auth != connect.AuthOAuth {
		return ""
	}
	return "Sign-in: browser (the config holds only the address; no credential was written)"
}

// connectCredentialLine is the credential line of a successful connect:
//
//	Credential: mcp_cli_•••• (token client-cursor, profile ro, locked)
//	Credential: mcp_cli_•••• (token client-cursor, all servers, switchable)
//	Credential: none (keyless)
//
// It is empty when the result carries no credential information (a result
// from a daemon that predates Spec 108).
func connectCredentialLine(r *connect.ConnectResult) string {
	switch {
	case r.Keyless:
		return "Credential: none (keyless)"
	case r.Credential != "":
		scope := "all servers"
		if r.Profile != "" {
			scope = "profile " + r.Profile
		}
		return fmt.Sprintf("Credential: %s (token %s, %s, %s)", r.Credential, r.TokenName, scope, r.Mode)
	}
	return ""
}
