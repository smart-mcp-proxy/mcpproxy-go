package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 139 PR-2 (FR-025, FR-026, FR-031): resource list changes.
//
// mcpproxy advertises resources.listChanged itself (an after-initialize hook
// edits the answer; mcp-go's own flag stays off, so replacing the SDK's
// registrations never broadcasts to every session). Lists are answered from
// the published generation (resourceViewFor), and the same function gives a
// listener's view. A listener is one client that listed resources or
// templates: the instance it listed on, the route (URL profile), the
// authenticated principal and the session object together. After every
// rebuild each listener's credential is re-validated, its view recomputed
// with its own request context, and one notifications/resources/list_changed
// is written to that session object when the view differs from the one it
// was last given (or told about). A frame is never re-addressed by session
// id: two credentials or two routes on one session id are two listeners.

// resourceListenerKey identifies a listener.
type resourceListenerKey struct {
	srv       *mcpserver.MCPServer
	route     string
	principal string
	sess      mcpserver.ClientSession
}

// resourceListener is one registered listener and what it last saw.
type resourceListener struct {
	key resourceListenerKey
	// ctx is the context of the list that registered the listener, without
	// its cancellation: the caller's identity, route and session, from which
	// its view is recomputed.
	ctx context.Context
	// apiKeyHash is the hash of the global API key that authenticated it
	// (CredentialKindAPIKey only), so a rotated key ends the listener.
	apiKeyHash [sha256.Size]byte

	mu  sync.Mutex
	seq uint64 // generation the view below was computed from
	fp  string // fingerprint of the view the client was last given or told about
}

// resourceListenerRegistry holds the listeners.
type resourceListenerRegistry struct {
	mu sync.Mutex
	m  map[resourceListenerKey]*resourceListener
}

// resourceListenerCount is how many listeners are registered (tests).
func (p *MCPProxyServer) resourceListenerCount() int {
	p.resourceListeners.mu.Lock()
	defer p.resourceListeners.mu.Unlock()
	return len(p.resourceListeners.m)
}

// resourcePrincipalKey is the identity part of a listener key: everything
// that tells one credential from another.
func resourcePrincipalKey(ac *auth.AuthContext) string {
	if ac == nil {
		return "in-process"
	}
	return strings.Join([]string{ac.Type, string(ac.CredentialKind), ac.UserID, ac.AgentName,
		ac.TokenGeneration, ac.GrantID, ac.ClientID}, "\x00")
}

// resourceRouteKey is the route part of a listener key: the URL profile the
// request came through (/mcp/p/<slug>), which shares its SDK instance with
// another route.
func resourceRouteKey(ctx context.Context) string {
	if sc := profile.ProfileScopeFromContext(ctx); sc != nil {
		return "profile:" + sc.Name
	}
	return ""
}

func hashAPIKey(key string) [sha256.Size]byte { return sha256.Sum256([]byte(key)) }

// registerResourceListener records (or refreshes) the listener of a list
// request on srv with the view it was just given (computed from generation
// seq). A request without a session has nowhere to be told and registers
// nothing.
func (p *MCPProxyServer) registerResourceListener(ctx context.Context, srv *mcpserver.MCPServer, seq uint64, fp string) {
	sess := mcpserver.ClientSessionFromContext(ctx)
	if sess == nil || srv == nil {
		return
	}
	ac := auth.AuthContextFromContext(ctx)
	key := resourceListenerKey{srv: srv, route: resourceRouteKey(ctx), principal: resourcePrincipalKey(ac), sess: sess}
	reg := &p.resourceListeners
	reg.mu.Lock()
	l, ok := reg.m[key]
	if !ok {
		l = &resourceListener{key: key, ctx: context.WithoutCancel(ctx)}
		if ac != nil && ac.CredentialKind == auth.CredentialKindAPIKey {
			if cfg := p.currentConfig(); cfg != nil {
				l.apiKeyHash = hashAPIKey(cfg.APIKey)
			}
		}
		if reg.m == nil {
			reg.m = map[resourceListenerKey]*resourceListener{}
		}
		reg.m[key] = l
	}
	reg.mu.Unlock()
	l.mu.Lock()
	if !ok || seq >= l.seq {
		l.seq, l.fp = seq, fp
	}
	l.mu.Unlock()
}

// unregisterResourceListeners drops every listener of a session that ended.
func (p *MCPProxyServer) unregisterResourceListeners(sess mcpserver.ClientSession) {
	if sess == nil {
		return
	}
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for k := range reg.m {
		if k.sess == sess {
			delete(reg.m, k)
		}
	}
}

func (p *MCPProxyServer) dropResourceListener(l *resourceListener) {
	reg := &p.resourceListeners
	reg.mu.Lock()
	if reg.m[l.key] == l {
		delete(reg.m, l.key)
	}
	reg.mu.Unlock()
}

// errListenerCredential ends a listener whose credential no longer holds.
var errListenerCredential = errors.New("listener credential no longer valid")

// listenerContext re-validates the listener's credential and returns its
// context with the live identity (FR-025, plan PR-2: "at delivery the
// listener's credential is re-validated and its reach recomputed").
//
//   - agent token / client credential: the record still holds the secret
//     that authenticated (same generation), not revoked or expired, owner
//     live; the live record's scope and pin apply.
//   - browser login (Spec 132): the grant is still active; its client's
//     live binding (pin, mode) applies.
//   - global API key: it is still the configured key.
//   - anonymous: require_mcp_auth is still off.
//   - socket (tray): OS-level, always.
//   - a session principal (cookie, user JWT) cannot be replayed without its
//     raw credential: refused (fail closed).
//
// A context without an identity, or an administrator context with no
// credential kind, is an in-process caller and stays as it is.
func (p *MCPProxyServer) listenerContext(l *resourceListener) (context.Context, error) {
	ac := auth.AuthContextFromContext(l.ctx)
	if ac == nil {
		return l.ctx, nil
	}
	cfg := p.currentConfig()
	switch ac.CredentialKind {
	case auth.CredentialKindAgentToken:
		if p.storage == nil {
			return nil, errListenerCredential
		}
		rec, err := p.storage.RevalidateAgentTokenKind(ac.UserID, ac.AgentName, ac.TokenGeneration, ac.TokenKind)
		if err != nil || rec == nil {
			return nil, errListenerCredential
		}
		return auth.WithAuthContext(l.ctx, rec.AuthContext()), nil
	case auth.CredentialKindOAuth:
		if p.mainServer == nil || p.mainServer.runtime == nil {
			return nil, errListenerCredential
		}
		live, ok := p.mainServer.runtime.OAuthLoginService().GrantAuthContext(ac.GrantID)
		if !ok || live.ClientID != ac.ClientID {
			return nil, errListenerCredential
		}
		return auth.WithAuthContext(l.ctx, live), nil
	case auth.CredentialKindAPIKey:
		if cfg == nil || cfg.APIKey == "" || hashAPIKey(cfg.APIKey) != l.apiKeyHash {
			return nil, errListenerCredential
		}
		return l.ctx, nil
	case auth.CredentialKindAnonymous:
		if config.EffectiveRequireMCPAuth(cfg) {
			return nil, errListenerCredential
		}
		return l.ctx, nil
	case auth.CredentialKindSocket:
		return l.ctx, nil
	case "":
		if ac.Type == auth.AuthTypeAdmin {
			return l.ctx, nil
		}
		return nil, errListenerCredential
	default:
		return nil, errListenerCredential
	}
}

// notifyResourceListeners sends one notifications/resources/list_changed to
// every listener whose authorized view changed since it was last given or
// told about one. Called after a rebuild published its generation and
// registrations. It never blocks: delivery is a non-blocking channel write.
func (p *MCPProxyServer) notifyResourceListeners() {
	reg := &p.resourceListeners
	reg.mu.Lock()
	listeners := make([]*resourceListener, 0, len(reg.m))
	for _, l := range reg.m {
		listeners = append(listeners, l)
	}
	reg.mu.Unlock()

	for _, l := range listeners {
		if !l.key.sess.Initialized() {
			continue
		}
		ctx, err := p.listenerContext(l)
		if err != nil {
			p.dropResourceListener(l)
			if p.logger != nil {
				p.logger.Debug("resource listener dropped: its credential no longer holds",
					zap.String("session_id", l.key.sess.SessionID()))
			}
			continue
		}
		seq := p.resourceAgg.currentSeq()
		var fp string
		if fctx, ferr := p.freshResourceContext(ctx); ferr != nil {
			// The URL profile is gone or no longer selectable: its view is
			// empty (deny-all, FR-014).
			fp = resourceViewFingerprint(nil, nil)
		} else {
			rs, ts := p.resourceViewFor(fctx, l.key.srv)
			fp = resourceViewFingerprint(rs, ts)
		}
		l.mu.Lock()
		changed := fp != l.fp && seq >= l.seq
		if changed {
			l.seq, l.fp = seq, fp
		}
		l.mu.Unlock()
		if !changed {
			continue
		}
		srv := l.key.srv
		if err := srv.SendNotificationToClient(srv.WithContext(context.Background(), l.key.sess),
			mcp.MethodNotificationResourcesListChanged, nil); err != nil && p.logger != nil {
			p.logger.Debug("resources/list_changed not delivered",
				zap.String("session_id", l.key.sess.SessionID()), zap.Error(err))
		}
	}
}

// currentSeq is the number of the published generation.
func (a *resourceAggregation) currentSeq() uint64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.seq
}

// resourceViewFingerprint is a digest of a view: what the two lists return.
func resourceViewFingerprint(rs []mcp.Resource, ts []mcp.ResourceTemplate) string {
	b, err := json.Marshal(struct {
		R []mcp.Resource         `json:"r"`
		T []mcp.ResourceTemplate `json:"t"`
	}{rs, ts})
	if err != nil {
		return "unencodable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// isRoutingModeServer reports whether srv is one of the aggregated surfaces.
func (p *MCPProxyServer) isRoutingModeServer(srv *mcpserver.MCPServer) bool {
	return srv != nil && slices.Contains(p.routingModeServers(), srv)
}

// resourceBearing reports whether srv serves this feature's resources: an
// aggregated surface once resources were registered on it, or a
// /mcp/s/<server> instance that carries the plain resource path.
func (p *MCPProxyServer) resourceBearing(srv *mcpserver.MCPServer) bool {
	if srv == nil {
		return false
	}
	if p.isRoutingModeServer(srv) {
		p.resourceAgg.mu.RLock()
		defer p.resourceAgg.mu.RUnlock()
		return p.resourceAgg.registered
	}
	_, ok := p.resourceSingleInstances.Load(srv)
	return ok
}

// resourceViewFor is what a resources/list and resources/templates/list on
// srv answer the caller in ctx: on an aggregated surface the namespaced
// entries of every server it may reach, on /mcp/s/<server> the routed
// server's entries under their original URIs. Everything comes from the
// published generation, admitted per entry as PR-1's list filters admit it.
// Sorted by name, then address, as mcp-go sorts its lists.
func (p *MCPProxyServer) resourceViewFor(ctx context.Context, srv *mcpserver.MCPServer) ([]mcp.Resource, []mcp.ResourceTemplate) {
	if !p.resourcesEnabled() || srv == nil {
		return nil, nil
	}
	var rs []mcp.Resource
	var ts []mcp.ResourceTemplate
	switch {
	case p.isRoutingModeServer(srv):
		entries, templates := p.resourceAgg.allEntries()
		rs = p.filterResourcesForCaller(ctx, entries)
		ts = p.filterResourceTemplatesForCaller(ctx, templates)
	default:
		name, ok := p.singleServerNameFor(ctx, srv)
		if !ok {
			return nil, nil
		}
		if _, bearing := p.resourceSingleInstances.Load(srv); !bearing {
			return nil, nil
		}
		rs, ts = p.singleServerResourceView(ctx, name)
	}
	slices.SortFunc(rs, func(a, b mcp.Resource) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.URI, b.URI))
	})
	slices.SortFunc(ts, func(a, b mcp.ResourceTemplate) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(templateRaw(a), templateRaw(b)))
	})
	return rs, ts
}

func templateRaw(t mcp.ResourceTemplate) string {
	if t.URITemplate == nil || t.URITemplate.Template == nil {
		return ""
	}
	return t.URITemplate.Raw()
}

// allEntries copies the generation's namespaced entries.
func (a *resourceAggregation) allEntries() ([]mcp.Resource, []mcp.ResourceTemplate) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	rs := make([]mcp.Resource, 0, len(a.entries))
	for _, e := range a.entries {
		rs = append(rs, e)
	}
	ts := make([]mcp.ResourceTemplate, 0, len(a.templateEntries))
	for _, e := range a.templateEntries {
		ts = append(ts, e)
	}
	return rs, ts
}

// announceResourcesListChanged sets resources.listChanged in an initialize
// answer of an instance that serves this feature's resources while the
// feature is on (FR-026). mcp-go builds the capabilities afresh for every
// answer, so this changes nothing the SDK acts on: its own flag stays off
// and it never broadcasts. With the feature off from start no instance
// carries this feature and nothing changes (FR-004).
func (p *MCPProxyServer) announceResourcesListChanged(ctx context.Context, result *mcp.InitializeResult) {
	if result == nil || result.Capabilities.Resources == nil || !p.resourcesEnabled() {
		return
	}
	if p.resourceBearing(mcpserver.ServerFromContext(ctx)) {
		result.Capabilities.Resources.ListChanged = true
	}
}
