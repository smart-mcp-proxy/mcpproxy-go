package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// RemoteOAuthService is the runtime half of Spec 145's remote browser login:
// a client signs in through the operator's own tunnel and the administrator
// approves the request on a local surface by typing the code the remote
// browser shows.
//
// Everything is separate from Spec 132's loopback login: its own client
// records (remote clients, a namespace no API key, agent token or loopback
// binding can share), registrations, grants, request store, code and token
// prefixes, and rate buckets. A remote client is always bound to one named
// profile whose allow_remote switch is on; that is checked at approval, at
// the code exchange, at every refresh and at every MCP request.
//
// LOCK ORDER. Every path that pairs a storage write with the request store
// takes the runtime's bindingWriteMu first:
//
//	bindingWriteMu -> configCommitMu (Exchange only) -> lifecycleMu -> RemoteStore.mu -> storage
//
// The config commit hook (beginConfigChange) takes lifecycleMu and then the
// request store's mutex; it never takes bindingWriteMu, and nothing that
// holds RemoteStore.mu or lifecycleMu takes bindingWriteMu or configCommitMu.
type RemoteOAuthService struct {
	store      RemoteOAuthStore
	hmacKey    func() ([]byte, error)
	cfg        func() *config.Config
	activity   func(*storage.ActivityRecord) error
	publish    func(Event)
	now        func() time.Time
	mu         sync.Locker
	commitLock sync.Locker
	logger     *zap.Logger

	reqMu sync.Mutex
	reqs  *mcplogin.RemoteStore

	lifecycleMu sync.Mutex
	// epoch advances whenever remote access as a whole is cut (remote mode
	// switched off, origin changed, reset), so open streams authenticated
	// before end even if the change is reverted within one check interval.
	epoch atomic.Uint64

	// scopeSeq counts per-scope cut-offs; scopeCut records, per profile
	// ("p:<name>": switched off, renamed, deleted) and per client
	// ("c:<id>": rebound), the sequence number of its last cut-off. A request
	// that read the sequence before it authenticated ends if its profile or
	// client was cut since, and nobody else's does.
	scopeMu  sync.Mutex
	scopeSeq uint64
	scopeCut map[string]uint64

	touchMu   sync.Mutex
	lastTouch map[string]time.Time

	// capHits records when a remote request was refused at the pending cap,
	// for the doctor (FR-035 (6)); at most the last remoteCapHitsKept.
	capMu   sync.Mutex
	capHits []time.Time

	// probe reads the ingress state the server keeps (marker, counters);
	// set by the server at start (SetIngressProbe).
	probe atomic.Pointer[func() RemoteIngressProbe]

	// adminAudit writes the Spec 133 admin_action lines; set by the runtime.
	adminAudit *adminAuditHolder

	// testHookBeforeCommit runs inside the exchange's commit callback.
	testHookBeforeCommit func()
}

// RemoteOAuthStore is the storage the service needs; *storage.Manager
// implements it.
type RemoteOAuthStore interface {
	CreateRemoteOAuthClient(c storage.RemoteOAuthClient) error
	GetRemoteOAuthClient(id string) (*storage.RemoteOAuthClient, error)
	ListRemoteOAuthClients() ([]storage.RemoteOAuthClient, error)
	SetRemoteOAuthClientProfile(id, profile string, now time.Time) error
	SetRemoteOAuthClientNative(id string, native bool, now time.Time) error
	RenameRemoteOAuthClientsProfile(from, to string, now time.Time) (int, error)
	DeleteRemoteOAuthClient(id string, now time.Time) ([]storage.RemoteOAuthGrant, error)
	CreateRemoteOAuthRegistration(reg storage.RemoteOAuthRegistration) error
	GetRemoteOAuthRegistration(id string) (*storage.RemoteOAuthRegistration, error)
	TouchRemoteOAuthRegistration(id string, at time.Time) error
	CommitRemoteOAuthGrant(g storage.RemoteOAuthGrant, expectProfile string) error
	GetRemoteOAuthGrant(id string) (*storage.RemoteOAuthGrant, error)
	ListRemoteOAuthGrants(clientID string) ([]storage.RemoteOAuthGrant, error)
	AuthenticateRemoteOAuthAccess(hash string, now time.Time) (*storage.RemoteOAuthGrant, error)
	RotateRemoteOAuthRefresh(grantID, presentedSecretHash, newRefreshHash, newRefreshPrefix, newAccessHash, newDisplayPrefix string, now time.Time, accessTTL, refreshTTL time.Duration) (storage.RefreshOutcome, storage.RemoteOAuthGrant, error)
	RevokeRemoteOAuthGrant(id, reason string, now time.Time) (bool, error)
	RevokeRemoteOAuthGrantsWhere(match func(storage.RemoteOAuthGrant) bool, reason string, now time.Time) ([]storage.RemoteOAuthGrant, error)
	TouchRemoteOAuthGrant(id string, at time.Time) error
	ResetRemoteOAuthState() ([]storage.RemoteOAuthGrant, error)
	RemoteClientAuditName(clientID string) (ref string, idExplicit bool, err error)
}

// RemoteOAuthAbsoluteLifetime is the absolute lifetime of a remote grant
// (FR-024): the client signs in again after it, whatever its refreshes.
const RemoteOAuthAbsoluteLifetime = 90 * 24 * time.Hour

// RemoteOAuthDeps wires a RemoteOAuthService. Zero values are safe in tests.
type RemoteOAuthDeps struct {
	Store            RemoteOAuthStore
	HMACKey          func() ([]byte, error)
	Config           func() *config.Config
	Activity         func(*storage.ActivityRecord) error
	Publish          func(Event)
	Now              func() time.Time
	Mu               sync.Locker
	ConfigCommitLock sync.Locker
	Logger           *zap.Logger
	// Requests is the in-memory request store (tests inject one with a fake
	// clock); nil builds one on first use.
	Requests *mcplogin.RemoteStore
}

// NewRemoteOAuthService builds the service.
func NewRemoteOAuthService(d RemoteOAuthDeps) *RemoteOAuthService {
	s := &RemoteOAuthService{store: d.Store, hmacKey: d.HMACKey, cfg: d.Config, activity: d.Activity,
		publish: d.Publish, now: d.Now, mu: d.Mu, commitLock: d.ConfigCommitLock, logger: d.Logger, reqs: d.Requests}
	if s.now == nil {
		s.now = time.Now
	}
	if s.mu == nil {
		s.mu = &sync.Mutex{}
	}
	if s.logger == nil {
		s.logger = zap.NewNop()
	}
	if s.cfg == nil {
		s.cfg = func() *config.Config { return nil }
	}
	return s
}

// RemoteOAuthService returns the runtime's remote browser-login service.
func (r *Runtime) RemoteOAuthService() *RemoteOAuthService { return r.remoteOAuthService }

// remoteOrigin returns the configured public origin when remote mode is on
// and usable in cfg (FR-001, FR-002), else "".
func remoteOrigin(cfg *config.Config) string {
	if cfg == nil || !cfg.RemoteOAuthEnabled() || !cfg.MCPOAuthEnabled {
		return ""
	}
	return cfg.RemoteOAuth.NormalizedPublicOrigin()
}

// configuredRemoteOrigin is the configured public origin, on or off.
func configuredRemoteOrigin(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.RemoteOAuth.NormalizedPublicOrigin()
}

// Origin is the configured public origin while remote mode is on, else "".
func (s *RemoteOAuthService) Origin() string { return remoteOrigin(s.cfg()) }

// Epoch is the remote cut-off counter (see the field).
func (s *RemoteOAuthService) Epoch() uint64 { return s.epoch.Load() }

// ScopeSeq is the current per-scope cut-off sequence; read it before
// authenticating a request.
func (s *RemoteOAuthService) ScopeSeq() uint64 {
	if s == nil {
		return 0
	}
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	return s.scopeSeq
}

// ScopeUnchangedSince reports whether neither the profile nor the client was
// cut off (profile switched off, renamed or deleted; client rebound) after
// seq was read, even if that was reverted since.
func (s *RemoteOAuthService) ScopeUnchangedSince(clientID, profile string, seq uint64) bool {
	if s == nil {
		return true
	}
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	return s.scopeCut["p:"+profile] <= seq && s.scopeCut["c:"+clientID] <= seq
}

func (s *RemoteOAuthService) bumpScope(keys ...string) {
	s.scopeMu.Lock()
	defer s.scopeMu.Unlock()
	if s.scopeCut == nil {
		s.scopeCut = map[string]uint64{}
	}
	s.scopeSeq++
	for _, k := range keys {
		s.scopeCut[k] = s.scopeSeq
	}
}

func (s *RemoteOAuthService) requests() (*mcplogin.RemoteStore, error) {
	if st := s.existingRequests(); st != nil {
		return st, nil
	}
	key, err := s.hmacKey()
	if err != nil {
		return nil, err
	}
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if s.reqs == nil {
		s.reqs = mcplogin.NewRemoteStore(key, s.now)
	}
	return s.reqs, nil
}

func (s *RemoteOAuthService) existingRequests() *mcplogin.RemoteStore {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	return s.reqs
}

// ErrRemoteDisabled is the refusal of a remote entry point while remote mode
// is off; the HTTP layer answers 404.
var ErrRemoteDisabled = errors.New("remote browser login is disabled")

// --- eligibility (FR-018, FR-020, FR-020a) -------------------------------------

// Why a remote client cannot be used.
const (
	RemoteIneligibleNotRemote   = "not_remote_client"
	RemoteIneligibleNoBinding   = "no_binding"
	RemoteIneligibleProfileGone = "profile_missing"
	RemoteIneligibleRemoteOff   = "allow_remote_off"
	// RemoteIneligibleNotDesktop: a sign-in that returns to a loopback
	// address, for a client not marked as a desktop client.
	RemoteIneligibleNotDesktop = "not_desktop_client"
)

// RemoteIneligibleError says why a client cannot sign in or act remotely.
type RemoteIneligibleError struct {
	ClientID string
	Profile  string
	Reason   string
}

func (e *RemoteIneligibleError) Error() string {
	switch e.Reason {
	case RemoteIneligibleNotRemote:
		return fmt.Sprintf("client %q is not a remote client (create one with `mcpproxy oauth remote clients add %s --profile <profile>`)", e.ClientID, e.ClientID)
	case RemoteIneligibleNoBinding:
		return fmt.Sprintf("remote client %q is not bound to a profile", e.ClientID)
	case RemoteIneligibleProfileGone:
		return fmt.Sprintf("remote client %q is bound to profile %q, which does not exist", e.ClientID, e.Profile)
	case RemoteIneligibleNotDesktop:
		return fmt.Sprintf("remote client %q is not marked as a desktop client, so its sign-in cannot return to a loopback address", e.ClientID)
	default:
		return fmt.Sprintf("profile %q does not allow remote connections: switch on \"Allow remote connection through the tunnel\" (allow_remote) on it", e.Profile)
	}
}

// Code is the wire `code`.
func (e *RemoteIneligibleError) Code() string { return "remote_" + e.Reason }

// ErrNoRemoteProfile is FR-020a's refusal when no profile allows remote
// connections at all.
var ErrNoRemoteProfile = errors.New("no profile allows remote connections — switch on 'Allow remote connection through the tunnel' on the profile this client should use")

func profileByName(cfg *config.Config, name string) (config.ProfileConfig, bool) {
	if cfg == nil || name == "" {
		return config.ProfileConfig{}, false
	}
	for _, p := range cfg.Profiles {
		if p.Name == name {
			return p, true
		}
	}
	return config.ProfileConfig{}, false
}

func anyRemoteProfile(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, p := range cfg.Profiles {
		if p.RemoteAllowed() {
			return true
		}
	}
	return false
}

// checkProfile reports why profile name cannot hold a remote client in cfg.
func checkRemoteProfile(cfg *config.Config, clientID, name string) error {
	if name == "" {
		return &RemoteIneligibleError{ClientID: clientID, Reason: RemoteIneligibleNoBinding}
	}
	p, ok := profileByName(cfg, name)
	if !ok {
		return &RemoteIneligibleError{ClientID: clientID, Profile: name, Reason: RemoteIneligibleProfileGone}
	}
	if !p.RemoteAllowed() {
		return &RemoteIneligibleError{ClientID: clientID, Profile: name, Reason: RemoteIneligibleRemoteOff}
	}
	return nil
}

// getClient returns the remote client, or storage.ErrRemoteClientNotFound.
func (s *RemoteOAuthService) getClient(id string) (*storage.RemoteOAuthClient, error) {
	c, err := s.store.GetRemoteOAuthClient(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, storage.ErrRemoteClientNotFound
	}
	return c, nil
}

// eligible resolves clientID to its remote record and checks its binding
// against cfg. A storage error is returned as is (callers fail closed).
func (s *RemoteOAuthService) eligible(cfg *config.Config, clientID string) (*storage.RemoteOAuthClient, error) {
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return nil, &RemoteIneligibleError{ClientID: clientID, Reason: RemoteIneligibleNotRemote}
		}
		return nil, err
	}
	if err := checkRemoteProfile(cfg, clientID, c.Profile); err != nil {
		return nil, err
	}
	return c, nil
}

// --- remote clients (FR-020) -----------------------------------------------------

// RemoteClientView is a remote client as the admin surfaces show it.
type RemoteClientView struct {
	ClientID     string    `json:"client_id"`
	DisplayName  string    `json:"display_name,omitempty"`
	Profile      string    `json:"profile"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
	Usable       bool      `json:"usable"`
	BlockedBy    string    `json:"blocked_by,omitempty"`
	Logins       int       `json:"logins"`
	LastUsedAt   time.Time `json:"last_used_at,omitempty"`
	ResourcePath string    `json:"resource_path"`
	// MCPURL is the address to paste into the client: the public origin +
	// ResourcePath. Empty while remote mode is off or has no usable public
	// origin, so no surface shows a half-built address.
	MCPURL string `json:"mcp_url,omitempty"`
	// Native: a desktop client whose sign-in may return to a loopback
	// address on its own machine (Spec 145 "Desktop clients").
	Native bool `json:"native"`
}

// RemoteClientExistsError: the id is taken by a remote or local client.
type RemoteClientExistsError struct{ ClientID string }

func (e *RemoteClientExistsError) Error() string {
	return fmt.Sprintf("client id %q is already used by another client", e.ClientID)
}

// Code is the wire `code`.
func (e *RemoteClientExistsError) Code() string { return "client_exists" }

// RemoteClientNotFoundError: no remote client has the id.
type RemoteClientNotFoundError struct{ ClientID string }

func (e *RemoteClientNotFoundError) Error() string {
	return fmt.Sprintf("remote client %q not found", e.ClientID)
}

func (s *RemoteOAuthService) view(cfg *config.Config, c storage.RemoteOAuthClient) RemoteClientView {
	v := RemoteClientView{ClientID: c.ClientID, DisplayName: c.DisplayName, Profile: c.Profile,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, ResourcePath: mcplogin.ResourcePath(c.ClientID), Native: c.Native}
	if origin := remoteOrigin(cfg); origin != "" {
		v.MCPURL = origin + v.ResourcePath
	}
	if err := checkRemoteProfile(cfg, c.ClientID, c.Profile); err != nil {
		var ie *RemoteIneligibleError
		if errors.As(err, &ie) {
			v.BlockedBy = ie.Reason
		}
	} else if remoteOrigin(cfg) == "" {
		v.BlockedBy = "remote_disabled"
	} else {
		v.Usable = true
	}
	if grants, err := s.store.ListRemoteOAuthGrants(c.ClientID); err == nil {
		now := s.now()
		for _, g := range grants {
			if g.Live(now) {
				v.Logins++
			}
			if g.LastUsedAt != nil && g.LastUsedAt.After(v.LastUsedAt) {
				v.LastUsedAt = *g.LastUsedAt
			}
		}
	}
	return v
}

// RemoteClientOptions are the optional settings of a new remote client.
type RemoteClientOptions struct {
	// Native marks a desktop client (loopback return address allowed).
	Native bool
}

// CreateClient creates a remote client bound to profileName, which must
// allow remote connections (FR-020, FR-020a).
func (s *RemoteOAuthService) CreateClient(ctx context.Context, a Actor, clientID, displayName, profileName string) (*RemoteClientView, error) {
	return s.CreateClientWith(ctx, a, clientID, displayName, profileName, RemoteClientOptions{})
}

// CreateClientWith is CreateClient with options.
func (s *RemoteOAuthService) CreateClientWith(ctx context.Context, a Actor, clientID, displayName, profileName string, opts RemoteClientOptions) (*RemoteClientView, error) {
	if !auth.ValidClientID(clientID) {
		return nil, &ValidationError{Field: "client_id", Message: "client id must be 1-56 lower-case letters, digits, '-' or '_', starting with a letter or digit"}
	}
	displayName = mcplogin.StripFormat(strings.TrimSpace(displayName))
	if len(displayName) > 80 {
		return nil, &ValidationError{Field: "display_name", Message: "display name must be at most 80 characters"}
	}
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.cfg()
	if !anyRemoteProfile(cfg) {
		return nil, ErrNoRemoteProfile
	}
	if err := checkRemoteProfile(cfg, clientID, profileName); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	c := storage.RemoteOAuthClient{ClientID: clientID, DisplayName: displayName, Profile: profileName,
		CreatedAt: now, UpdatedAt: now, CreatedBy: storage.OAuthActor{Kind: a.Kind, Name: a.Name}, Native: opts.Native}
	if err := s.store.CreateRemoteOAuthClient(c); err != nil {
		if errors.Is(err, storage.ErrRemoteClientIDTaken) {
			return nil, &RemoteClientExistsError{ClientID: clientID}
		}
		return nil, err
	}
	s.auditName(clientID).created(&out, &c)
	meta := map[string]interface{}{"remote_client": "created"}
	if opts.Native {
		meta["native"] = true
	}
	s.writeRow(ctx, a, profile.ChangeAssign, profileName, "", clientID, meta)
	v := s.view(cfg, c)
	return &v, nil
}

// ListClients returns every remote client.
func (s *RemoteOAuthService) ListClients() ([]RemoteClientView, error) {
	list, err := s.store.ListRemoteOAuthClients()
	if err != nil {
		return nil, err
	}
	cfg := s.cfg()
	out := make([]RemoteClientView, 0, len(list))
	for _, c := range list {
		out = append(out, s.view(cfg, c))
	}
	return out, nil
}

// ClientView returns one remote client.
func (s *RemoteOAuthService) ClientView(clientID string) (*RemoteClientView, error) {
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return nil, &RemoteClientNotFoundError{ClientID: clientID}
		}
		return nil, err
	}
	v := s.view(s.cfg(), *c)
	return &v, nil
}

// RebindClient binds the client to another profile, which must allow remote
// connections; pending requests of the client are cancelled (the decision
// would be made about another profile).
func (s *RemoteOAuthService) RebindClient(ctx context.Context, a Actor, clientID, profileName string) (*RemoteClientView, error) {
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.cfg()
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return nil, &RemoteClientNotFoundError{ClientID: clientID}
		}
		return nil, err
	}
	if err := checkRemoteProfile(cfg, clientID, profileName); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	if err := s.store.SetRemoteOAuthClientProfile(clientID, profileName, now); err != nil {
		return nil, err
	}
	name := s.auditName(clientID)
	s.cancelForClient(clientID, name, &out)
	if c.Profile != profileName {
		name.client(&out, audit.ActionClientBind, now, []audit.Change{audit.Withheld(audit.Path("profile_pin"), audit.WithheldValue)})
	}
	// Open requests were authorized under the old profile: end them.
	s.bumpScope("c:" + clientID)
	s.writeRow(ctx, a, profile.ChangeAssign, profileName, c.Profile, clientID, map[string]interface{}{"remote_client": "rebound"})
	c.Profile = profileName
	v := s.view(cfg, *c)
	return &v, nil
}

// SetClientNative marks or unmarks the client as a desktop client. Turning
// it off ends the client's open sign-in requests; a code already delivered to
// a loopback callback is refused at the token endpoint (Exchange re-checks
// the flag). Existing logins are kept, as when an https callback leaves the
// allow-list; `revoke` ends them.
func (s *RemoteOAuthService) SetClientNative(ctx context.Context, a Actor, clientID string, native bool) (*RemoteClientView, error) {
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return nil, &RemoteClientNotFoundError{ClientID: clientID}
		}
		return nil, err
	}
	if c.Native != native {
		name := s.auditName(clientID)
		now := s.now().UTC()
		// Under lifecycleMu, so a request BeginAuthorization is creating
		// either sees the new flag or is cancelled here.
		s.lifecycleMu.Lock()
		err := s.store.SetRemoteOAuthClientNative(clientID, native, now)
		if err == nil && !native {
			s.cancelForClient(clientID, name, &out)
		}
		s.lifecycleMu.Unlock()
		if err != nil {
			return nil, err
		}
		name.client(&out, audit.ActionClientBind, now, []audit.Change{audit.Literal(audit.Path("native"), audit.Bool(c.Native), audit.Bool(native))})
		s.writeRow(ctx, a, profile.ChangeAssign, c.Profile, c.Profile, clientID, map[string]interface{}{"remote_client": "native_changed", "native": native})
		c.Native = native
	}
	v := s.view(s.cfg(), *c)
	return &v, nil
}

// anyNativeClient reports whether some remote client is a desktop client
// (loopback registrations are refused otherwise). A storage error counts as
// none.
func (s *RemoteOAuthService) anyNativeClient() bool {
	list, err := s.store.ListRemoteOAuthClients()
	if err != nil {
		return false
	}
	for _, c := range list {
		if c.Native {
			return true
		}
	}
	return false
}

// ForgetClient deletes a remote client and revokes its logins.
func (s *RemoteOAuthService) ForgetClient(ctx context.Context, a Actor, clientID string) (int, error) {
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return 0, &RemoteClientNotFoundError{ClientID: clientID}
		}
		return 0, err
	}
	name := s.auditName(clientID)
	s.cancelForClient(clientID, name, &out)
	now := s.now().UTC()
	revoked, err := s.store.DeleteRemoteOAuthClient(clientID, now)
	if err != nil {
		return 0, err
	}
	n := unexpiredGrants(revoked, now)
	name.forgotten(&out, n, now)
	s.writeRow(ctx, a, profile.ChangeForget, "", c.Profile, clientID, map[string]interface{}{"remote_client": "forgotten", "revoked_logins": n})
	return n, nil
}

// RevokeClientLogins revokes every login of the client, keeping the client.
func (s *RemoteOAuthService) RevokeClientLogins(ctx context.Context, a Actor, clientID string) (int, error) {
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.getClient(clientID)
	if err != nil {
		if errors.Is(err, storage.ErrRemoteClientNotFound) {
			return 0, &RemoteClientNotFoundError{ClientID: clientID}
		}
		return 0, err
	}
	name := s.auditName(clientID)
	s.cancelForClient(clientID, name, &out)
	now := s.now().UTC()
	revoked, err := s.store.RevokeRemoteOAuthGrantsWhere(func(g storage.RemoteOAuthGrant) bool { return g.Client == clientID },
		storage.OAuthRevokeAdmin, now)
	if err != nil {
		return 0, err
	}
	name.revoked(&out, revoked, now)
	for _, g := range revoked {
		s.writeGrantRow(ctx, profile.ChangeRevoke, a, g, c.Profile, "admin")
	}
	return unexpiredGrants(revoked, now), nil
}

// unexpiredGrants counts the logins a revoke, forget or reset ended. The
// store also revokes grants that had already expired, but those were no
// longer logins: the client list (Logins) does not count them, so neither
// does the reported number. Every grant passed here was unrevoked before
// the call.
func unexpiredGrants(grants []storage.RemoteOAuthGrant, now time.Time) int {
	n := 0
	for i := range grants {
		if !grants[i].Expired(now) {
			n++
		}
	}
	return n
}

// ProfileRenamed moves remote bindings with a profile rename (FR-020a: the
// binding follows the rename as Spec 108 bindings do).
func (s *RemoteOAuthService) ProfileRenamed(from, to string) {
	if s == nil || s.store == nil {
		return
	}
	if _, err := s.store.RenameRemoteOAuthClientsProfile(from, to, s.now().UTC()); err != nil {
		s.logger.Error("remote login: cannot move remote client bindings with a profile rename",
			zap.String("from", from), zap.String("to", to), zap.Error(err))
	}
}

// --- registration (FR-026, FR-027) -------------------------------------------------

// Register validates an RFC 7591 request against the redirect allow-list and
// stores a remote registration.
func (s *RemoteOAuthService) Register(ctx context.Context, req mcplogin.RegistrationRequest) (map[string]any, *mcplogin.RegError, error) {
	cfg := s.cfg()
	if remoteOrigin(cfg) == "" {
		return nil, nil, ErrRemoteDisabled
	}
	reg, regErr := mcplogin.ValidateRemoteRegistrationWith(req, cfg.RemoteOAuth.EffectiveRedirectURIs(), s.anyNativeClient())
	if regErr != nil {
		return nil, regErr, nil
	}
	id, err := mcplogin.NewClientID()
	if err != nil {
		return nil, nil, err
	}
	reg.ClientID = id
	now := s.now().UTC()
	if err := s.store.CreateRemoteOAuthRegistration(storage.RemoteOAuthRegistration{
		ClientID: id, ReportedName: reg.ClientName, RedirectURIs: reg.RedirectURIs,
		SoftwareID: reg.SoftwareID, SoftwareVersion: reg.SoftwareVersion, CreatedAt: now, LastUsedAt: now,
	}); err != nil {
		return nil, nil, err
	}
	s.adminAudit.record(ctx, AdminRecord{
		At: now, Action: audit.ActionLoginRegister, Target: audit.LoginRegistrationTarget(id),
		Decider: &Decider{Kind: DeciderAnonymous},
	})
	s.logger.Info("remote login: client registered", zap.String("registration", id))
	return reg.Response(now), nil, nil
}

// --- authorization (FR-014, FR-015) --------------------------------------------------

// RemoteAuthorizeInput is a remote authorization request.
type RemoteAuthorizeInput struct {
	RegistrationID, RedirectURI, State, CodeChallenge, Method, Resource, ResponseType string
	// Repeated names a parameter the query held more than once
	// (mcplogin.RepeatedParam over mcplogin.AuthorizeParams), or "". The
	// fields above then hold its first value only.
	Repeated string
	// RequesterAddr is the address the tunnel reported (display only).
	RequesterAddr string
}

// RemoteAuthorizeResult is a created remote request.
type RemoteAuthorizeResult struct {
	Handle       string
	CookieSecret string
	ExpiresAt    time.Time
}

// redirectAllowed reports whether uri is in the current allow-list.
func redirectAllowed(cfg *config.Config, uri string) bool {
	if cfg == nil || cfg.RemoteOAuth == nil {
		return false
	}
	return slices.Contains(cfg.RemoteOAuth.EffectiveRedirectURIs(), uri)
}

// callbackFor resolves the presented redirect URI of a registration. An
// https URI must equal, byte for byte, a registered entry that is still in
// the redirect_uris allow-list (RFC 6749 §3.1.2, FR-026). A loopback URI must
// match a registered loopback entry with only the port free (RFC 8252 §7.3),
// and clientID (from the resource) must be an eligible remote client marked
// as a desktop client. The result is built from the stored registration (and,
// for loopback, the validated port), never copied from the request.
func (s *RemoteOAuthService) callbackFor(cfg *config.Config, reg *storage.RemoteOAuthRegistration, clientID, presented string) (string, bool) {
	if mcplogin.IsNativeRedirectForm(presented) {
		target, ok := mcplogin.MatchNativeRedirect(reg.RedirectURIs, presented)
		if !ok || !s.nativeClientOK(cfg, clientID) {
			return "", false
		}
		return target, true
	}
	i := slices.Index(reg.RedirectURIs, presented)
	if i < 0 || !redirectAllowed(cfg, reg.RedirectURIs[i]) {
		return "", false
	}
	return reg.RedirectURIs[i], true
}

// nativeClientOK: clientID is an eligible remote client marked as a desktop
// client.
func (s *RemoteOAuthService) nativeClientOK(cfg *config.Config, clientID string) bool {
	if clientID == "" {
		return false
	}
	c, err := s.eligible(cfg, clientID)
	return err == nil && c.Native
}

// redirectStillAllowed re-checks the callback stored in a request or grant
// for clientID: an https one must still be in the allow-list, a loopback one
// needs the client to still be a desktop client.
func (s *RemoteOAuthService) redirectStillAllowed(cfg *config.Config, clientID, uri string) bool {
	if mcplogin.IsNativeRedirectForm(uri) {
		if _, ok := mcplogin.ParseNativeRedirect(uri); !ok {
			return false
		}
		c, err := s.getClient(clientID)
		return err == nil && c.Native
	}
	return redirectAllowed(cfg, uri)
}

// resourceClient returns the remote client a resource names ("" for the
// generic address or anything else).
func resourceClient(origin, resource string) string {
	clientID, generic, ok := mcplogin.ParseResource(origin, resource)
	if !ok || generic {
		return ""
	}
	return clientID
}

// RemoteCallback re-checks a client callback at the moment of the redirect
// (FR-025): see callbackFor. resource is the request's resource parameter,
// which names the client a loopback callback must belong to. The caller
// redirects to the returned value only.
func (s *RemoteOAuthService) RemoteCallback(registrationID, resource, uri string) (string, bool) {
	if s == nil || s.store == nil {
		return "", false
	}
	reg, err := s.store.GetRemoteOAuthRegistration(registrationID)
	if err != nil || reg == nil {
		return "", false
	}
	// The configuration is read after the registration, so a callback
	// removed while the read was pending is already gone from it.
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return "", false
	}
	return s.callbackFor(cfg, reg, resourceClient(origin, resource), uri)
}

// BeginAuthorization validates a remote authorization request and creates a
// pending remote request with a user code. Unknown, local-only, unbound and
// ineligible client addresses all get the same not-found answer (FR-012).
// Errors redirect only to an exact registered URI that is still in the
// current allow-list (FR-025).
func (s *RemoteOAuthService) BeginAuthorization(in RemoteAuthorizeInput) (*RemoteAuthorizeResult, *AuthorizeError) {
	notFound := &AuthorizeError{Kind: AuthorizeNotFound, Code: "not_found", Description: "not found"}
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return nil, notFound
	}
	if aerr := repeatedNoRedirect(in.Repeated); aerr != nil {
		return nil, aerr
	}
	if in.Repeated == "state" {
		in.State = "" // which of the values is the client's own is unknown
	}
	reg, err := s.store.GetRemoteOAuthRegistration(in.RegistrationID)
	if err != nil || reg == nil {
		return nil, authzNoRedirect("unknown client_id")
	}
	// The callback is built from the registration (RFC 6749 §3.1.2 exact
	// match for https; RFC 8252 §7.3 any port for a desktop client's
	// loopback), never copied from the request.
	redirect, rok := s.callbackFor(cfg, reg, resourceClient(origin, in.Resource), in.RedirectURI)
	if !rok {
		return nil, authzNoRedirect("redirect_uri is not registered")
	}
	fail := func(code, desc string) *AuthorizeError {
		// A loopback callback is never reached before the operator
		// approves: an error there would let anyone who can register send
		// a browser to a path of a local service (FR-026d).
		if mcplogin.IsNativeRedirectForm(redirect) {
			return authzNoRedirect(desc)
		}
		return &AuthorizeError{Kind: AuthorizeRedirect, Code: code, Description: desc, RedirectURI: redirect, State: in.State}
	}
	// A repeated parameter is refused before its first value decides
	// anything else: a repeated resource naming an unknown client first was
	// a 404, the other order invalid_target.
	if in.Repeated != "" {
		return nil, fail(repeatedRedirect(in.Repeated))
	}
	clientID, generic, ok := mcplogin.ParseResource(origin, in.Resource)
	if ok && !generic {
		if _, err := s.eligible(cfg, clientID); err != nil {
			return nil, notFound
		}
	}
	if in.ResponseType != "code" {
		return nil, fail("unsupported_response_type", "only response_type=code is supported")
	}
	if in.Method != "S256" || !mcplogin.ValidChallenge(in.CodeChallenge) {
		return nil, fail("invalid_request", "a PKCE S256 code_challenge is required")
	}
	if !ok || generic {
		return nil, fail("invalid_target", "resource must be this server's address for one remote client")
	}
	reqs, err := s.requests()
	if err != nil {
		s.logger.Error("remote login: cannot build the request store", zap.Error(err))
		return nil, fail("temporarily_unavailable", "try again")
	}
	s.lifecycleMu.Lock()
	if remoteOrigin(s.cfg()) != origin || !s.redirectStillAllowed(s.cfg(), clientID, redirect) {
		s.lifecycleMu.Unlock()
		return nil, notFound
	}
	req, cookie, err := reqs.Create(mcplogin.RemoteRequest{
		RegistrationID: reg.ClientID, ClientID: clientID, RedirectURI: redirect, State: in.State,
		CodeChallenge: in.CodeChallenge, Resource: origin + mcplogin.ResourcePath(clientID), Issuer: origin,
		ReportedName: reg.ReportedName, RequesterAddr: in.RequesterAddr,
	})
	s.lifecycleMu.Unlock()
	if err != nil {
		if errors.Is(err, mcplogin.ErrTooManyPending) || errors.Is(err, mcplogin.ErrTooManyPendingForClient) {
			s.noteCapHit()
			return nil, fail("temporarily_unavailable", "too many sign-in requests are waiting")
		}
		s.logger.Error("remote login: cannot store the request", zap.Error(err))
		return nil, fail("temporarily_unavailable", "try again")
	}
	if err := s.store.TouchRemoteOAuthRegistration(reg.ClientID, s.now().UTC()); err != nil {
		s.logger.Debug("remote login: cannot touch the registration", zap.Error(err))
	}
	if s.publish != nil {
		s.publish(newEvent(EventTypeOAuthAuthorizationPending, map[string]any{
			"request_id": req.Handle, "client_id": clientID, "client_label": clientLabel(reg.ReportedName), "remote": true,
		}))
	}
	s.logger.Info("remote login: sign-in request created", zap.String("client", clientID))
	return &RemoteAuthorizeResult{Handle: req.Handle, CookieSecret: cookie, ExpiresAt: req.ExpiresAt}, nil
}

// RemoteWaitView is what the waiting page shows or does.
type RemoteWaitView struct {
	Status       mcplogin.Status
	Bound        bool
	ClientID     string
	DisplayName  string
	ReportedName string
	RedirectHost string
	UserCode     string
	ExpiresAt    time.Time
	// Redirect is set when the bound browser must go back to the client.
	Redirect string
	// Native: this sign-in returns to a loopback address, i.e. to a
	// program on the computer the browser runs on.
	Native bool
}

// Wait is the waiting page's view (FR-015). It redirects only a bound browser
// and only to a stored redirect URI that is still allowed.
func (s *RemoteOAuthService) Wait(handle, cookieSecret string) (*RemoteWaitView, error) {
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return nil, ErrRemoteDisabled
	}
	reqs := s.existingRequests()
	if reqs == nil {
		return nil, mcplogin.ErrRequestNotFound
	}
	d, err := reqs.Deliver(handle, cookieSecret)
	if err != nil {
		return nil, err
	}
	r := d.Request
	v := &RemoteWaitView{Status: d.Status, Bound: d.Bound, ClientID: r.ClientID, ReportedName: r.ReportedName,
		RedirectHost: hostOf(r.RedirectURI), UserCode: mcplogin.FormatUserCode(r.UserCode), ExpiresAt: r.ExpiresAt}
	if c, err := s.getClient(r.ClientID); err == nil {
		v.DisplayName = c.DisplayName
	}
	loopback := mcplogin.IsNativeRedirectForm(r.RedirectURI)
	v.Native = loopback
	if !d.Bound {
		return v, nil
	}
	if !s.redirectStillAllowed(cfg, r.ClientID, r.RedirectURI) || r.Issuer != origin {
		v.Status = mcplogin.StatusCancelled
		return v, nil
	}
	params := map[string]string{"iss": origin}
	if r.State != "" {
		params["state"] = r.State
	}
	switch {
	case d.Code != "":
		params["code"] = d.Code
	case loopback:
		// Only an approved code goes back to a loopback callback; a
		// refusal stays on this page (FR-026d).
		return v, nil
	case d.Status == mcplogin.StatusDenied || d.Status == mcplogin.StatusCancelled || d.Status == mcplogin.StatusExpired:
		params["error"] = "access_denied"
	default:
		return v, nil
	}
	target, err := mcplogin.BuildRedirect(r.RedirectURI, params)
	if err != nil {
		return v, nil
	}
	v.Redirect = target
	return v, nil
}

func hostOf(uri string) string {
	if n, ok := mcplogin.ParseNativeRedirect(uri); ok {
		// For a loopback callback the path is shown too: it names the
		// program the browser will be sent to.
		h := n.Host
		if n.Port != 0 {
			h += ":" + strconv.Itoa(n.Port)
		}
		return h + n.PathQuery
	}
	rest, ok := strings.CutPrefix(uri, "https://")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// --- local approval (FR-016, FR-017, FR-018) ------------------------------------------

// RemoteRequestView is a pending remote request for the local approval view.
type RemoteRequestView struct {
	RequestID      string    `json:"request_id"`
	ClientID       string    `json:"client_id"`
	DisplayName    string    `json:"display_name,omitempty"`
	Profile        string    `json:"profile,omitempty"`
	ProfileMaxTier string    `json:"profile_max_tier,omitempty"`
	Eligible       bool      `json:"eligible"`
	BlockedBy      string    `json:"blocked_by,omitempty"`
	RedirectHost   string    `json:"redirect_host"`
	ReportedName   string    `json:"reported_name,omitempty"`
	RequesterAddr  string    `json:"requester_address"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	ExistingLogins int       `json:"existing_logins"`
	Status         string    `json:"status"`
	// Native: this sign-in returns to a loopback address on the requesting
	// computer (a desktop client).
	Native bool `json:"native"`
}

func (s *RemoteOAuthService) requestView(cfg *config.Config, r mcplogin.RemoteRequest) RemoteRequestView {
	v := RemoteRequestView{RequestID: r.Handle, ClientID: r.ClientID, RedirectHost: hostOf(r.RedirectURI), Native: mcplogin.IsNativeRedirectForm(r.RedirectURI),
		ReportedName: r.ReportedName, RequesterAddr: r.RequesterAddr, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
		Status: string(r.Status)}
	if v.RequesterAddr == "" {
		v.RequesterAddr = "unknown"
	}
	c, err := s.eligible(cfg, r.ClientID)
	if err != nil {
		var ie *RemoteIneligibleError
		if errors.As(err, &ie) {
			v.BlockedBy = ie.Reason
			v.Profile = ie.Profile
		}
	} else {
		v.Eligible = true
		v.DisplayName = c.DisplayName
		v.Profile = c.Profile
		if p, ok := profileByName(cfg, c.Profile); ok {
			v.ProfileMaxTier = p.MaxTier
		}
	}
	if grants, err := s.store.ListRemoteOAuthGrants(r.ClientID); err == nil {
		now := s.now()
		for _, g := range grants {
			if g.Live(now) {
				v.ExistingLogins++
			}
		}
	}
	return v
}

// ListRequests returns the pending remote requests.
func (s *RemoteOAuthService) ListRequests() []RemoteRequestView {
	reqs := s.existingRequests()
	out := []RemoteRequestView{}
	if reqs == nil {
		return out
	}
	cfg := s.cfg()
	for _, r := range reqs.ListPending() {
		out = append(out, s.requestView(cfg, r))
	}
	return out
}

// GetRequest returns one remote request.
func (s *RemoteOAuthService) GetRequest(handle string) (*RemoteRequestView, error) {
	reqs := s.existingRequests()
	if reqs == nil {
		return nil, mcplogin.ErrRequestNotFound
	}
	r, ok := reqs.Get(handle)
	if !ok {
		return nil, mcplogin.ErrRequestNotFound
	}
	v := s.requestView(s.cfg(), r)
	return &v, nil
}

// ErrRemoteWrongCode is a wrong user code (counted, FR-016).
var ErrRemoteWrongCode = errors.New("the code does not match a pending remote sign-in request")

// ErrRemoteTooManyWrongCodes: the fifth wrong code cancelled every pending
// remote request.
var ErrRemoteTooManyWrongCodes = errors.New("too many wrong codes: every pending remote sign-in request was cancelled")

// ApproveByCode approves the pending request whose user code is typed; when
// requestID is given the code must be that request's (REST, Web UI). The
// client's eligibility is checked before the code (FR-018): a refusal there
// does not count as a wrong code. The answer never carries the redirect or
// the authorization code (FR-016).
func (s *RemoteOAuthService) ApproveByCode(ctx context.Context, a Actor, requestID, typed string) (*RemoteRequestView, error) {
	if remoteOrigin(s.cfg()) == "" {
		return nil, ErrRemoteDisabled
	}
	reqs, err := s.requests()
	if err != nil {
		return nil, err
	}
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.cfg()
	handle := requestID
	if handle != "" {
		r, ok := reqs.Get(handle)
		if !ok {
			return nil, mcplogin.ErrRequestNotFound
		}
		if !anyRemoteProfile(cfg) {
			return nil, ErrNoRemoteProfile
		}
		if _, err := s.eligible(cfg, r.ClientID); err != nil {
			return nil, err
		}
	} else {
		// Nothing can be approved while no profile allows remote
		// connections: refuse before the code is checked (no strike).
		if !anyRemoteProfile(cfg) {
			return nil, ErrNoRemoteProfile
		}
		if handle, err = reqs.FindByCode(typed); err != nil {
			return nil, s.mapCodeErr(err)
		}
	}
	r, ok := reqs.Get(handle)
	if !ok {
		return nil, mcplogin.ErrRequestNotFound
	}
	if !anyRemoteProfile(cfg) {
		return nil, ErrNoRemoteProfile
	}
	c, err := s.eligible(cfg, r.ClientID)
	if err != nil {
		return nil, err
	}
	if mcplogin.IsNativeRedirectForm(r.RedirectURI) && !c.Native {
		return nil, &RemoteIneligibleError{ClientID: r.ClientID, Profile: c.Profile, Reason: RemoteIneligibleNotDesktop}
	}
	if err := reqs.Approve(handle, typed, mcplogin.RemoteDecision{Profile: c.Profile, ActorKind: a.Kind, ActorName: a.Name}); err != nil {
		return nil, s.mapCodeErr(err)
	}
	s.auditName(r.ClientID).decision(&out, audit.ActionLoginApprove, handle, s.now())
	r, _ = reqs.Get(handle)
	s.writeRequestRow(ctx, a, profile.ChangeApprove, r, c.Profile, map[string]interface{}{"code_matched": true})
	s.publishDecided(handle, string(mcplogin.StatusApproved))
	v := s.requestView(cfg, r)
	return &v, nil
}

func (s *RemoteOAuthService) mapCodeErr(err error) error {
	switch {
	case errors.Is(err, mcplogin.ErrWrongUserCode):
		s.logger.Warn("remote login: wrong approval code submitted")
		return ErrRemoteWrongCode
	case errors.Is(err, mcplogin.ErrTooManyWrongCodes):
		s.logger.Warn("remote login: too many wrong approval codes; every pending remote request was cancelled")
		return ErrRemoteTooManyWrongCodes
	}
	return err
}

// Deny denies a pending remote request.
func (s *RemoteOAuthService) Deny(ctx context.Context, a Actor, requestID string) error {
	reqs := s.existingRequests()
	if reqs == nil {
		return mcplogin.ErrRequestNotFound
	}
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := reqs.Get(requestID)
	if !ok {
		return mcplogin.ErrRequestNotFound
	}
	if err := reqs.Deny(requestID); err != nil {
		return err
	}
	s.auditName(r.ClientID).decision(&out, audit.ActionLoginDeny, requestID, s.now())
	s.writeRequestRow(ctx, a, profile.ChangeDeny, r, "", nil)
	s.publishDecided(requestID, string(mcplogin.StatusDenied))
	return nil
}

func (s *RemoteOAuthService) publishDecided(id, status string) {
	if s.publish != nil {
		s.publish(newEvent(EventTypeOAuthAuthorizationDecided, map[string]any{"request_id": id, "status": status, "remote": true}))
	}
}

// --- tokens (FR-021, FR-024) -------------------------------------------------------------

// RemoteTokenInput is a remote token request.
type RemoteTokenInput struct {
	Code, RedirectURI, ClientID, CodeVerifier, RefreshToken, Resource string
}

type remoteTokenSet struct {
	access, refresh                                      string
	accessHash, refreshHash, refreshPrefix, accessPrefix string
}

func newRemoteTokenSet(key []byte, grantID string) (*remoteTokenSet, error) {
	access, err := mcplogin.NewRemoteAccessToken()
	if err != nil {
		return nil, err
	}
	refresh, secret, err := mcplogin.NewRemoteRefreshToken(key, grantID)
	if err != nil {
		return nil, err
	}
	return &remoteTokenSet{access: access, refresh: refresh,
		accessHash:    mcplogin.HashSecret(key, mcplogin.KindRemoteAccess, access),
		refreshHash:   mcplogin.HashSecret(key, mcplogin.KindRemoteRefresh, secret),
		refreshPrefix: mcplogin.DisplayPrefix(refresh), accessPrefix: mcplogin.DisplayPrefix(access)}, nil
}

func (t *remoteTokenSet) result(accessExpires time.Time, now time.Time) TokenResult {
	return TokenResult{AccessToken: t.access, TokenType: "Bearer",
		ExpiresIn: int(accessExpires.Sub(now) / time.Second), RefreshToken: t.refresh}
}

// AuthenticRefresh returns the grant id of a remote refresh token whose MAC
// verifies (the stateless check the HTTP layer uses for admission, FR-027).
func (s *RemoteOAuthService) AuthenticRefresh(token string) (string, bool) {
	if !strings.HasPrefix(token, mcplogin.RemoteRefreshTokenPrefix) {
		return "", false
	}
	key, err := s.hmacKey()
	if err != nil {
		return "", false
	}
	gid, _, ok := mcplogin.ParseRemoteRefreshToken(key, token)
	return gid, ok
}

// Exchange is the remote authorization-code grant. Only a remote code is
// accepted (a loopback one is unknown here and nothing is consumed); the
// code must come from the current remote-mode generation, the request's
// resource must equal the current configured resource, the client must still
// be eligible and bound to the approved profile; the grant is stored in one
// transaction.
func (s *RemoteOAuthService) Exchange(ctx context.Context, in RemoteTokenInput) (TokenResult, *TokenError) {
	if remoteOrigin(s.cfg()) == "" || !strings.HasPrefix(in.Code, mcplogin.RemoteCodePrefix) {
		return TokenResult{}, errInvalidGrant
	}
	reqs := s.existingRequests()
	if reqs == nil {
		return TokenResult{}, errInvalidGrant
	}
	key, err := s.hmacKey()
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	grantID, err := mcplogin.NewGrantID()
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	ts, err := newRemoteTokenSet(key, grantID)
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	out := adminOutbox{decider: loginPolicy(audit.PolicyLoginExchange)}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLock != nil {
		s.commitLock.Lock()
		defer s.commitLock.Unlock()
	}
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return TokenResult{}, errInvalidGrant
	}
	gen := reqs.Generation()
	var (
		grant  storage.RemoteOAuthGrant
		target bool
		// burned is the approval whose code this exchange used up.
		burned   *mcplogin.RemoteRequest
		burnedAt time.Time
	)
	commit := func(r mcplogin.RemoteRequest) error {
		burned, burnedAt = &r, s.now()
		if !mcplogin.VerifyS256(in.CodeVerifier, r.CodeChallenge) || in.ClientID != r.RegistrationID || in.RedirectURI != r.RedirectURI {
			return errExchangeRefused
		}
		current := origin + mcplogin.ResourcePath(r.ClientID)
		if r.Issuer != origin || r.Resource != current || !s.redirectStillAllowed(cfg, r.ClientID, r.RedirectURI) {
			return errExchangeRefused
		}
		if in.Resource != "" && canonicalResource(origin, in.Resource) != current {
			target = true
			return errExchangeRefused
		}
		if h := s.testHookBeforeCommit; h != nil {
			h()
		}
		now := s.now().UTC()
		g := storage.RemoteOAuthGrant{
			GrantID: grantID, RegistrationID: r.RegistrationID, Client: r.ClientID, RedirectURI: r.RedirectURI,
			Resource: r.Resource, Issuer: r.Issuer, RefreshHash: ts.refreshHash, RefreshPrefix: ts.refreshPrefix,
			AccessHash: ts.accessHash, DisplayPrefix: ts.accessPrefix,
			AccessExpiresAt: now.Add(OAuthAccessTokenTTL), RefreshExpiresAt: now.Add(OAuthRefreshTokenTTL),
			AbsoluteExpiresAt: now.Add(RemoteOAuthAbsoluteLifetime), ApprovedAt: now,
			ApprovedBy:      storage.OAuthActor{Kind: r.Decision.ActorKind, Name: r.Decision.ActorName},
			ApprovedProfile: r.Decision.Profile,
		}
		if err := s.store.CommitRemoteOAuthGrant(g, r.Decision.Profile); err != nil {
			if errors.Is(err, storage.ErrRemoteBindingChanged) || errors.Is(err, storage.ErrRemoteRegistrationGone) {
				return errExchangeRefused
			}
			return err
		}
		grant = g
		return nil
	}
	// FR-020a: a client that may not sign in right now (allow_remote off, a
	// changed binding) is refused before the code is burned.
	precheck := func(r mcplogin.RemoteRequest) error {
		c, err := s.eligible(cfg, r.ClientID)
		if err != nil || c.Profile != r.Decision.Profile {
			return errExchangeRefused
		}
		return nil
	}
	_, err = reqs.ConsumeChecked(in.Code, gen, precheck, commit)
	if err != nil && burned != nil {
		s.auditName(burned.ClientID).decision(&out, audit.ActionLoginCancel, burned.Handle, burnedAt)
	}
	switch {
	case err == nil:
	case target:
		return TokenResult{}, errInvalidTarget
	case errors.Is(err, errExchangeRefused), errors.Is(err, mcplogin.ErrCodeUnknown), errors.Is(err, mcplogin.ErrCodeReused):
		return TokenResult{}, errInvalidGrant
	default:
		s.logger.Error("remote login: token exchange failed", zap.Error(err))
		return TokenResult{}, errTokenServer
	}
	s.auditName(grant.Client).issued(&out, &grant, burned.Handle)
	s.writeGrantRow(ctx, profile.ChangeIssue, Actor{Kind: grant.ApprovedBy.Kind, Name: grant.ApprovedBy.Name}, grant, grant.ApprovedProfile, "")
	return ts.result(grant.AccessExpiresAt, grant.ApprovedAt), nil
}

// Refresh is the remote refresh grant. The client's eligibility (remote mode,
// binding, profile, allow_remote, resource) is checked before anything
// rotates: an ineligible client gets invalid_grant with no state change, so
// its refresh token works again once the switch is back on (OQ-17).
func (s *RemoteOAuthService) Refresh(ctx context.Context, in RemoteTokenInput) (TokenResult, *TokenError) {
	// The eligibility check and the rotation are one step against a config
	// change (allow_remote off, a rebind): same locks as Exchange.
	out := adminOutbox{decider: loginPolicy(audit.PolicyLoginReplay)}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLock != nil {
		s.commitLock.Lock()
		defer s.commitLock.Unlock()
	}
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return TokenResult{}, errInvalidGrant
	}
	key, err := s.hmacKey()
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	grantID, secret, ok := mcplogin.ParseRemoteRefreshToken(key, in.RefreshToken)
	if !ok {
		return TokenResult{}, errInvalidGrant
	}
	g, err := s.store.GetRemoteOAuthGrant(grantID)
	if err != nil || g == nil {
		return TokenResult{}, errInvalidGrant
	}
	now := s.now().UTC()
	current := origin + mcplogin.ResourcePath(g.Client)
	if !g.Live(now) || g.Issuer != origin || g.Resource != current || g.RegistrationID != in.ClientID {
		return TokenResult{}, errInvalidGrant
	}
	if in.Resource != "" && canonicalResource(origin, in.Resource) != current {
		return TokenResult{}, errInvalidTarget
	}
	if _, err := s.eligible(cfg, g.Client); err != nil {
		return TokenResult{}, errInvalidGrant
	}
	ts, err := newRemoteTokenSet(key, grantID)
	if err != nil {
		return TokenResult{}, errTokenServer
	}
	outcome, rotated, err := s.store.RotateRemoteOAuthRefresh(grantID, mcplogin.HashSecret(key, mcplogin.KindRemoteRefresh, secret),
		ts.refreshHash, ts.refreshPrefix, ts.accessHash, ts.accessPrefix, now, OAuthAccessTokenTTL, OAuthRefreshTokenTTL)
	if err != nil {
		s.logger.Error("remote login: refresh failed", zap.Error(err))
		return TokenResult{}, errTokenServer
	}
	switch outcome {
	case storage.RefreshRotated:
		return ts.result(rotated.AccessExpiresAt, now), nil
	case storage.RefreshReplay:
		s.auditName(rotated.Client).revoked(&out, []storage.RemoteOAuthGrant{rotated}, now)
		s.writeGrantRow(ctx, profile.ChangeReplayRevoke, Actor{Kind: "system", Name: "refresh_replay"}, rotated, rotated.ApprovedProfile, "replay")
		return TokenResult{}, errInvalidGrant
	}
	return TokenResult{}, errInvalidGrant
}

// --- MCP authentication (FR-021, FR-020a, FR-028) ------------------------------------------

// ErrRemoteForbidden: the token is valid but the client may not act now
// (binding, profile or allow_remote); the HTTP layer answers 403.
type ErrRemoteForbidden struct{ Reason error }

func (e *ErrRemoteForbidden) Error() string { return e.Reason.Error() }

// AuthenticateRemote authenticates a remote access token for the remote
// address of clientID. A token that is not a live remote token for exactly
// this address, origin and resource is ErrOAuthUnauthorized; a live token of
// a client that is no longer eligible is *ErrRemoteForbidden.
func (s *RemoteOAuthService) AuthenticateRemote(token, clientID string, now time.Time) (*auth.AuthContext, *storage.RemoteOAuthGrant, error) {
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" || !mcplogin.IsRemoteAccessToken(token) || !auth.ValidClientID(clientID) {
		return nil, nil, ErrOAuthUnauthorized
	}
	key, err := s.hmacKey()
	if err != nil {
		return nil, nil, ErrOAuthUnauthorized
	}
	g, err := s.store.AuthenticateRemoteOAuthAccess(mcplogin.HashSecret(key, mcplogin.KindRemoteAccess, token), now)
	if err != nil {
		if !errors.Is(err, storage.ErrOAuthGrantNotFound) {
			s.logger.Warn("remote login: access-token lookup failed", zap.Error(err))
		}
		return nil, nil, ErrOAuthUnauthorized
	}
	if g.Client != clientID || g.Issuer != origin || g.Resource != origin+mcplogin.ResourcePath(clientID) {
		return nil, nil, ErrOAuthUnauthorized
	}
	c, err := s.eligible(cfg, clientID)
	if err != nil {
		var ie *RemoteIneligibleError
		if errors.As(err, &ie) && ie.Reason != RemoteIneligibleNotRemote {
			return nil, g, &ErrRemoteForbidden{Reason: err}
		}
		return nil, nil, ErrOAuthUnauthorized
	}
	ac := auth.ClientAuthContext(auth.ClientIdentity{
		ClientID: clientID, AgentName: auth.RemoteClientTokenName(clientID),
		ProfilePin: c.Profile, ProfileMode: auth.ProfileModeLocked,
		CredentialKind: auth.CredentialKindOAuth, GrantID: g.GrantID,
		TokenPrefix: g.DisplayPrefix, TokenGeneration: g.GrantID,
	})
	ac.Remote = true
	return ac, g, nil
}

// RemoteGrantLive reports whether an open remote request authenticated with
// grantID may continue: remote mode on with the same origin, the grant live
// with the same access token (accessHash: a refresh replaces it even when the
// expiry is capped to the same absolute instant), the client still eligible
// and still bound to profile, the profile the request was pinned to. A plain
// read; errors answer false.
func (s *RemoteOAuthService) RemoteGrantLive(grantID, accessHash, profile string) bool {
	cfg := s.cfg()
	origin := remoteOrigin(cfg)
	if origin == "" {
		return false
	}
	g, err := s.store.GetRemoteOAuthGrant(grantID)
	if err != nil || g == nil {
		return false
	}
	now := s.now()
	if !g.Live(now) || g.AccessHash != accessHash || !g.AccessExpiresAt.After(now) ||
		g.Issuer != origin || g.Resource != origin+mcplogin.ResourcePath(g.Client) {
		return false
	}
	c, err := s.eligible(cfg, g.Client)
	return err == nil && c.Profile == profile
}

// Touch records a use of the grant, at most once a minute per grant.
func (s *RemoteOAuthService) Touch(grantID string) {
	now := s.now()
	s.touchMu.Lock()
	if s.lastTouch == nil {
		s.lastTouch = map[string]time.Time{}
	}
	if last, ok := s.lastTouch[grantID]; ok && now.Sub(last) < time.Minute {
		s.touchMu.Unlock()
		return
	}
	if len(s.lastTouch) > 4096 {
		s.lastTouch = map[string]time.Time{}
	}
	s.lastTouch[grantID] = now
	s.touchMu.Unlock()
	if err := s.store.TouchRemoteOAuthGrant(grantID, s.now().UTC()); err != nil {
		s.logger.Debug("remote login: cannot touch the grant", zap.Error(err))
	}
}

// --- configuration changes and reset (FR-025, FR-025a) -----------------------------------

// beginConfigChange is the commit hook: it runs before the new configuration
// is published and returns what runs after a successful publish. Remote mode
// switched off cancels every request and advances the generation; a changed
// origin also revokes every grant bound to the old one, permanently; a
// removed redirect URI cancels the requests that use it. The audit records of
// the approvals and logins it ends go to out.
func (s *RemoteOAuthService) beginConfigChange(prev, next *config.Config, out *adminOutbox) (release func(), published func()) {
	if s == nil {
		return func() {}, func() {}
	}
	oldOrigin, newOrigin := remoteOrigin(prev), remoteOrigin(next)
	oldOn := prev.RemoteOAuthEnabled()
	newOn := next.RemoteOAuthEnabled()
	// Any transition to a usable origin that differs from the previous one
	// (off → on included) revokes the grants of every other origin, so an
	// origin changed while remote mode was off cannot be restored later
	// (FR-025: restoring the old origin revives nothing).
	originChanged := newOrigin != "" && oldOrigin != newOrigin
	// The configured origin is compared too, whatever the mode: setting a
	// different one while remote mode is off revokes the other origins'
	// grants at once, so changing it back later revives nothing. Clearing it
	// (or removing the block) is only "off" and keeps them (FR-025).
	rawOld, rawNew := configuredRemoteOrigin(prev), configuredRemoteOrigin(next)
	revokeOthers := originChanged || (rawNew != "" && rawNew != rawOld)
	turnedOff := (oldOn && !newOn) || (oldOrigin != "" && newOrigin == "")
	// A profile that stopped allowing remote connections (switched off,
	// renamed, deleted) ends every open remote request, even if it is
	// switched back on before a stream's next liveness check.
	var pausedKeys []string
	for _, p := range prev.Profiles {
		if p.RemoteAllowed() {
			if q, ok := profileByName(next, p.Name); !ok || !q.RemoteAllowed() {
				pausedKeys = append(pausedKeys, "p:"+p.Name)
			}
		}
	}
	paused := len(pausedKeys) > 0
	var removed []string
	if oldOn && newOn && !originChanged && next.RemoteOAuth != nil && prev.RemoteOAuth != nil {
		keep := next.RemoteOAuth.EffectiveRedirectURIs()
		for _, u := range prev.RemoteOAuth.EffectiveRedirectURIs() {
			if !slices.Contains(keep, u) {
				removed = append(removed, u)
			}
		}
	}
	if !turnedOff && !revokeOthers && len(removed) == 0 {
		if paused {
			return func() {}, func() { s.bumpScope(pausedKeys...) }
		}
		return func() {}, func() {}
	}
	s.lifecycleMu.Lock()
	reqs := s.existingRequests()
	names := s.auditNames()
	var approved cancelledRemote
	switch {
	case turnedOff || revokeOthers:
		if reqs != nil {
			reqs.CancelAllReport(func(r mcplogin.RemoteRequest) { approved.note(r, s.now()) })
		}
	default:
		if reqs != nil {
			reqs.CancelWhere(func(r mcplogin.RemoteRequest) bool {
				if !slices.Contains(removed, r.RedirectURI) {
					return false
				}
				approved.note(r, s.now())
				return true
			})
		}
	}
	approved.record(out, names)
	published = func() {}
	if paused {
		published = func() { s.bumpScope(pausedKeys...) }
	}
	if turnedOff || revokeOthers {
		pausedPublish := published
		published = func() {
			pausedPublish()
			s.epoch.Add(1)
			if revokeOthers && s.store != nil {
				now := s.now().UTC()
				if gs, err := s.store.RevokeRemoteOAuthGrantsWhere(func(g storage.RemoteOAuthGrant) bool { return g.Issuer != rawNew },
					storage.RemoteRevokeOriginChanged, now); err != nil {
					s.logger.Error("remote login: cannot revoke grants of the previous public origin", zap.Error(err))
				} else if len(gs) > 0 {
					s.logger.Info("remote login: revoked grants of the previous public origin", zap.Int("count", len(gs)))
					for i := range gs {
						names(gs[i].Client).revoked(out, gs[i:i+1], now)
					}
				}
			}
		}
	}
	return s.lifecycleMu.Unlock, published
}

// Reset removes every remote client, registration and grant and cancels every
// request (FR-025a `mcpproxy oauth remote reset`). The caller has already
// checked that remote mode is off.
func (s *RemoteOAuthService) Reset(ctx context.Context) (int, error) {
	return s.ResetGuarded(ctx, func(purge func() (int, error)) (int, error) { return purge() })
}

// ResetGuarded runs gate with the binding-write and config-commit locks held,
// so no configuration (remote mode on, a profile save) is published while it
// runs; gate checks that remote mode is off and calls purge, which removes
// every remote client, registration and grant and cancels every request.
// Lock order: bindingWriteMu → configCommitMu → (gate's own locks) →
// lifecycleMu, the order of a config commit, whose pre-publish observers
// take the remote-mode lock.
func (s *RemoteOAuthService) ResetGuarded(ctx context.Context, gate func(purge func() (int, error)) (int, error)) (int, error) {
	if s == nil || s.store == nil {
		return gate(func() (int, error) { return 0, nil })
	}
	out := adminOutbox{}
	defer s.flushAudit(ctx, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLock != nil {
		s.commitLock.Lock()
		defer s.commitLock.Unlock()
	}
	return gate(func() (int, error) { return s.purgeLocked(&out) })
}

func (s *RemoteOAuthService) purgeLocked(out *adminOutbox) (int, error) {
	s.lifecycleMu.Lock()
	if reqs := s.existingRequests(); reqs != nil {
		reqs.CancelAll()
	}
	s.lifecycleMu.Unlock()
	s.epoch.Add(1)
	// The clock is read before the delete, as revoke and forget do: a login
	// that expires while the delete commits was still one the reset ended.
	now := s.now().UTC()
	names := s.resetAuditNames()
	revoked, err := s.store.ResetRemoteOAuthState()
	if err != nil {
		return 0, err
	}
	if len(names) > 0 {
		logins := map[string]int{}
		for i := range revoked {
			if !revoked[i].Expired(now) {
				logins[revoked[i].Client]++
			}
		}
		for _, n := range names {
			if n != nil {
				n.forgotten(out, logins[n.id], now)
			}
		}
	}
	return unexpiredGrants(revoked, now), nil
}

// --- activity -----------------------------------------------------------------------------

func (s *RemoteOAuthService) writeRow(ctx context.Context, a Actor, change profile.ChangeKind, prof, prev, clientID string, meta map[string]interface{}) {
	if s.activity == nil {
		return
	}
	if meta == nil {
		meta = map[string]interface{}{}
	}
	meta["origin"] = "remote"
	writeChangeRecord(ctx, s.activity, s.logger, s.now(), a, changeRecord{
		change: change, profile: prof, previousProfile: prev,
		clientID: clientID, tokenName: auth.RemoteClientTokenName(clientID), meta: meta,
	})
}

func (s *RemoteOAuthService) writeRequestRow(ctx context.Context, a Actor, change profile.ChangeKind, r mcplogin.RemoteRequest, prof string, meta map[string]interface{}) {
	if meta == nil {
		meta = map[string]interface{}{}
	}
	meta["trigger"] = "remote_sign_in"
	s.writeRow(ctx, a, change, prof, prof, r.ClientID, meta)
}

func (s *RemoteOAuthService) writeGrantRow(ctx context.Context, change profile.ChangeKind, a Actor, g storage.RemoteOAuthGrant, prof, reason string) {
	meta := map[string]interface{}{"grant_id": g.GrantID, "trigger": "client", "credential_kind": CredentialKindBrowserLogin,
		"approved_by": map[string]interface{}{"kind": g.ApprovedBy.Kind, "name": g.ApprovedBy.Name}}
	if reason != "" {
		meta["reason"] = reason
	}
	if a.Surface == "" {
		a.Surface = profile.SurfaceAPI
	}
	s.writeRow(ctx, a, change, prof, prof, g.Client, meta)
}

// RemoteOAuthErrorStatus maps a remote sign-in refusal to its wire code and
// HTTP status for the administrator surfaces (REST, CLI). ok is false for an
// error that is not a typed refusal (an internal failure).
func RemoteOAuthErrorStatus(err error) (code string, status int, ok bool) {
	var ine *RemoteIneligibleError
	var exists *RemoteClientExistsError
	var missing *RemoteClientNotFoundError
	var ve *ValidationError
	switch {
	case errors.Is(err, ErrRemoteDisabled):
		return "remote_disabled", http.StatusNotFound, true
	case errors.Is(err, ErrNoRemoteProfile):
		return "no_remote_profile", http.StatusConflict, true
	case errors.As(err, &ine):
		return ine.Code(), http.StatusConflict, true
	case errors.As(err, &exists):
		return exists.Code(), http.StatusConflict, true
	case errors.As(err, &missing):
		return "client_not_found", http.StatusNotFound, true
	case errors.Is(err, mcplogin.ErrRequestNotFound):
		return "request_not_found", http.StatusNotFound, true
	case errors.Is(err, mcplogin.ErrAlreadyDecided):
		return "already_decided", http.StatusConflict, true
	case errors.Is(err, ErrRemoteWrongCode):
		return "wrong_code", http.StatusUnprocessableEntity, true
	case errors.Is(err, ErrRemoteTooManyWrongCodes):
		return "too_many_wrong_codes", http.StatusTooManyRequests, true
	case errors.As(err, &ve):
		return "invalid_" + ve.Field, http.StatusUnprocessableEntity, true
	}
	return "", 0, false
}
