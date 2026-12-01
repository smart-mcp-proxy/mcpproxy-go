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
	"time"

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

// resourceListener is one registered listener and what it last saw. The two
// lists are tracked apart: a resources/list answer says nothing about the
// templates the client holds, and the reverse.
type resourceListener struct {
	key resourceListenerKey
	// ctx is the context of the list that registered the listener, without
	// its cancellation: the caller's identity, route and session, from which
	// its view is recomputed.
	ctx context.Context
	// apiKeyHash is the hash of the global API key that authenticated it
	// (CredentialKindAPIKey only), so a rotated key ends the listener.
	apiKeyHash [sha256.Size]byte

	// mu serialises a list's update and a notification's evaluate-and-send.
	mu sync.Mutex

	// seqR/fpR and seqT/fpT: the generation each half was computed from and
	// the fingerprint of the half the client was last given or told about.
	seqR, seqT uint64
	fpR, fpT   string
}

// resourceListenerRegistry holds the listeners, the sessions that are live
// (registered with their MCP server and not yet unregistered) and the
// principal each session belongs to.
type resourceListenerRegistry struct {
	mu    sync.Mutex
	m     map[resourceListenerKey]*resourceListener
	live  map[mcpserver.ClientSession]struct{}
	owner map[mcpserver.ClientSession]string
	// retry holds, per session whose channel could not take a frame, the
	// number of retries scheduled so far; armed sessions have one pending.
	retry      map[mcpserver.ClientSession]int
	retryArmed map[mcpserver.ClientSession]bool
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

type apiKeyHashKey struct{}

// withAuthenticatedAPIKey records, on a request the global API key
// authenticated, the hash of the key it presented: a listener is bound to
// that key, not to whatever key is configured when it registers.
func withAuthenticatedAPIKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, apiKeyHashKey{}, hashAPIKey(key))
}

func apiKeyHashFromContext(ctx context.Context) ([sha256.Size]byte, bool) {
	h, ok := ctx.Value(apiKeyHashKey{}).([sha256.Size]byte)
	return h, ok
}

// resourcePrincipalKeyFor is resourcePrincipalKey of the request's identity,
// with the presented API key's hash for a request the global key
// authenticated, so two keys are two principals.
func resourcePrincipalKeyFor(ctx context.Context) string {
	k := resourcePrincipalKey(auth.AuthContextFromContext(ctx))
	if h, ok := apiKeyHashFromContext(ctx); ok {
		k += "\x00" + hex.EncodeToString(h[:])
	}
	return k
}

// markResourceSessionLive records that sess is registered with its server.
func (p *MCPProxyServer) markResourceSessionLive(sess mcpserver.ClientSession) {
	if sess == nil {
		return
	}
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.live == nil {
		reg.live = map[mcpserver.ClientSession]struct{}{}
	}
	reg.live[sess] = struct{}{}
}

// claimResourceSession binds sess to the principal that initialized it. A
// session's notifications go out on its one stream, so only that principal
// may register listeners on it: another credential presenting the same
// session id is never registered (and is never told about a view that is
// not its own, nor the owner about the other's).
func (p *MCPProxyServer) claimResourceSession(sess mcpserver.ClientSession, principal string) {
	if sess == nil {
		return
	}
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.owner == nil {
		reg.owner = map[mcpserver.ClientSession]string{}
	}
	if cur, ok := reg.owner[sess]; ok && cur != principal {
		// Re-initialized under another credential: what was registered under
		// the previous one goes.
		for k := range reg.m {
			if k.sess == sess {
				delete(reg.m, k)
			}
		}
	}
	reg.owner[sess] = principal
}

// registerResourceListener records (or refreshes) the listener of a list
// request on srv: listedResources says which half the client was just given,
// fpR/fpT are both halves of its view computed from generation seq. A
// request without a live session, a session owned by another principal, or
// an instance that no longer serves this feature registers nothing.
//
// With create false only an existing listener is updated (a list answered
// while the feature is off).
func (p *MCPProxyServer) registerResourceListener(ctx context.Context, srv *mcpserver.MCPServer, seq uint64, fpR, fpT string, listedResources, create bool) *resourceListener {
	sess := mcpserver.ClientSessionFromContext(ctx)
	if sess == nil || srv == nil {
		return nil
	}
	ac := auth.AuthContextFromContext(ctx)
	principal := resourcePrincipalKeyFor(ctx)
	if ac != nil && ac.CredentialKind == auth.CredentialKindAPIKey {
		// The listener must be bound to the key the request proved; without
		// that record it cannot be re-validated.
		if _, ok := apiKeyHashFromContext(ctx); !ok {
			return nil
		}
	}
	key := resourceListenerKey{srv: srv, route: resourceRouteKey(ctx), principal: principal, sess: sess}
	reg := &p.resourceListeners
	reg.mu.Lock()
	if _, live := reg.live[sess]; !live {
		reg.mu.Unlock()
		return nil
	}
	if owner, ok := reg.owner[sess]; ok && owner != principal {
		reg.mu.Unlock()
		return nil
	}
	if reg.owner == nil {
		reg.owner = map[mcpserver.ClientSession]string{}
	}
	reg.owner[sess] = principal
	l, ok := reg.m[key]
	if !ok && !create {
		reg.mu.Unlock()
		return nil
	}
	if !ok {
		l = &resourceListener{key: key, ctx: context.WithoutCancel(ctx), seqR: seq, seqT: seq, fpR: fpR, fpT: fpT}
		if h, ok := apiKeyHashFromContext(ctx); ok {
			l.apiKeyHash = h
		}
		if reg.m == nil {
			reg.m = map[resourceListenerKey]*resourceListener{}
		}
		reg.m[key] = l
	}
	reg.mu.Unlock()

	// An instance retired while this list ran drops its listeners before it
	// stops being resource-bearing; a registration that lands after that is
	// taken back here.
	if create && !p.resourceEverExposed(srv) {
		p.dropResourceListener(l)
		return nil
	}
	if ok {
		l.mu.Lock()
		if listedResources && seq >= l.seqR {
			l.seqR, l.fpR = seq, fpR
		}
		if !listedResources && seq >= l.seqT {
			l.seqT, l.fpT = seq, fpT
		}
		l.mu.Unlock()
	}
	return l
}

// unregisterResourceSession forgets a session that ended: its listeners,
// its owner and its liveness.
func (p *MCPProxyServer) unregisterResourceSession(sess mcpserver.ClientSession) {
	if sess == nil {
		return
	}
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	delete(reg.live, sess)
	delete(reg.owner, sess)
	delete(reg.retry, sess)
	delete(reg.retryArmed, sess)
	for k := range reg.m {
		if k.sess == sess {
			delete(reg.m, k)
		}
	}
}

// dropResourceListenersOf forgets every listener of a retired instance.
func (p *MCPProxyServer) dropResourceListenersOf(srv *mcpserver.MCPServer) {
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for k := range reg.m {
		if k.srv == srv {
			delete(reg.m, k)
		}
	}
}

func (p *MCPProxyServer) dropResourceListener(l *resourceListener) {
	if l == nil {
		return
	}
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
//     that authenticated (same generation and kind), not revoked or
//     expired, owner live; the live record's scope and pin apply.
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

// notifyResourceListeners evaluates every listener after a rebuild
// published its generation and registrations (notifyResourceListener). A
// session that carries several listeners (one principal on two /mcp/p/<slug>
// routes of one instance) is sent at most one frame per pass (FR-025): a
// later listener of a session already told this pass only moves its
// baseline.
func (p *MCPProxyServer) notifyResourceListeners() {
	reg := &p.resourceListeners
	reg.mu.Lock()
	listeners := make([]*resourceListener, 0, len(reg.m))
	for _, l := range reg.m {
		listeners = append(listeners, l)
	}
	reg.mu.Unlock()
	told := map[mcpserver.ClientSession]bool{}
	for _, l := range listeners {
		if p.evaluateResourceListener(l, told[l.key.sess]) {
			told[l.key.sess] = true
		}
	}
}

// testHookResourceNotifyBeforeSend runs right before a notification's last
// credential check (tests). Nil outside tests.
var testHookResourceNotifyBeforeSend func()

// resourceReachKey is everything of an identity that decides a view: who it
// is and what it may reach. Two checks that give the same key computed the
// same view from the same generation.
func resourceReachKey(ac *auth.AuthContext) string {
	if ac == nil {
		return "in-process"
	}
	return strings.Join([]string{resourcePrincipalKey(ac), ac.ProfilePin, ac.ProfileMode,
		strings.Join(ac.AllowedServers, ","), strings.Join(ac.Permissions, ",")}, "\x00")
}

// listenerView is l's current view: its credential re-validated, the URL
// profile re-resolved (a profile that is gone leaves it empty, FR-014), the
// fingerprints of both halves and the reach key they were computed under.
func (p *MCPProxyServer) listenerView(l *resourceListener) (fpR, fpT, reach string, err error) {
	ctx, err := p.listenerContext(l)
	if err != nil {
		return "", "", "", err
	}
	var rs []mcp.Resource
	var ts []mcp.ResourceTemplate
	if fctx, ferr := p.freshResourceContext(ctx); ferr == nil {
		rs, ts = p.resourceViewFor(fctx, l.key.srv)
	}
	return resourceListFingerprint(rs), resourceListFingerprint(ts), resourceReachKey(auth.AuthContextFromContext(ctx)), nil
}

// evaluateResourceListener sends one notifications/resources/list_changed to
// l when its authorized view (either half) differs from the one it was last
// given or told about, unless frameQueued says its session already got one
// this pass (then only the baseline moves). The view is computed again right
// before the write: a credential revoked meanwhile is not told, and a change
// of reach meanwhile is decided on the view under the new reach. The frame
// is written only while l is still registered for a live session, under the
// registry lock, so a listener removed meanwhile (session ended, instance
// retired) gets nothing. A frame that could not be queued leaves what the
// listener was last told unchanged, so the next rebuild tries again. It
// never blocks: delivery is a non-blocking channel write. It reports whether
// a frame was queued.
func (p *MCPProxyServer) evaluateResourceListener(l *resourceListener, frameQueued bool) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.key.sess.Initialized() {
		return false
	}
	seq := p.resourceAgg.currentSeq()
	if seq < l.seqR && seq < l.seqT {
		return false
	}
	fpR, fpT, reach, err := p.listenerView(l)
	if err != nil {
		p.dropListenerForCredential(l)
		return false
	}
	changed := func() bool {
		return (seq >= l.seqR && fpR != l.fpR) || (seq >= l.seqT && fpT != l.fpT)
	}
	commit := func() {
		l.seqR, l.fpR = max(l.seqR, seq), fpR
		l.seqT, l.fpT = max(l.seqT, seq), fpT
	}
	if !changed() {
		// Nothing to tell: the evaluation still moves the baseline, so a
		// slower list computed from an older generation cannot overwrite it.
		l.seqR, l.seqT = max(l.seqR, seq), max(l.seqT, seq)
		return false
	}
	if testHookResourceNotifyBeforeSend != nil {
		testHookResourceNotifyBeforeSend()
	}
	fpR2, fpT2, reach2, err := p.listenerView(l)
	if err != nil {
		p.dropListenerForCredential(l)
		return false
	}
	if reach2 != reach || fpR2 != fpR || fpT2 != fpT {
		fpR, fpT = fpR2, fpT2
		if !changed() {
			l.seqR, l.seqT = max(l.seqR, seq), max(l.seqT, seq)
			return false
		}
	}
	if frameQueued {
		commit()
		return false
	}
	reg := &p.resourceListeners
	reg.mu.Lock()
	_, live := reg.live[l.key.sess]
	registered := reg.m[l.key] == l && live && reg.owner[l.key.sess] == l.key.principal
	var sendErr error
	if registered {
		srv := l.key.srv
		sendErr = srv.SendNotificationToClient(srv.WithContext(context.Background(), l.key.sess),
			mcp.MethodNotificationResourcesListChanged, nil)
		if sendErr == nil {
			delete(reg.retry, l.key.sess)
		}
	}
	reg.mu.Unlock()
	if !registered {
		return false
	}
	if sendErr != nil {
		if p.logger != nil {
			p.logger.Debug("resources/list_changed not delivered; retrying",
				zap.String("session_id", l.key.sess.SessionID()), zap.Error(sendErr))
		}
		p.armResourceNotifyRetry(l.key.sess)
		return false
	}
	commit()
	return true
}

// resourceNotifyRetryDelay and maxResourceNotifyRetries bound the retries of
// a frame whose session channel was full: the invalidation is not left to the
// next rebuild, which may never come.
var resourceNotifyRetryDelay = time.Second

const maxResourceNotifyRetries = 30

// armResourceNotifyRetry schedules one more evaluation of the listeners of
// sess, as one pass (at most one frame for the session, like a rebuild's
// pass): one retry at a time per session, at most maxResourceNotifyRetries
// in a row, none after shutdown. Callers may hold a listener's mu.
func (p *MCPProxyServer) armResourceNotifyRetry(sess mcpserver.ClientSession) {
	reg := &p.resourceListeners
	reg.mu.Lock()
	if reg.retryArmed[sess] || reg.retry[sess] >= maxResourceNotifyRetries {
		reg.mu.Unlock()
		return
	}
	if reg.retry == nil {
		reg.retry = map[mcpserver.ClientSession]int{}
		reg.retryArmed = map[mcpserver.ClientSession]bool{}
	}
	reg.retryArmed[sess] = true
	reg.retry[sess]++
	reg.mu.Unlock()
	time.AfterFunc(resourceNotifyRetryDelay, func() {
		reg.mu.Lock()
		if _, live := reg.live[sess]; !live {
			reg.mu.Unlock()
			return
		}
		reg.retryArmed[sess] = false
		var ls []*resourceListener
		for k, l := range reg.m {
			if k.sess == sess {
				ls = append(ls, l)
			}
		}
		reg.mu.Unlock()
		p.resourceAgg.flightMu.Lock()
		closed := p.resourceAgg.closed
		p.resourceAgg.flightMu.Unlock()
		if closed {
			return
		}
		told := false
		for _, l := range ls {
			if p.evaluateResourceListener(l, told) {
				told = true
			}
		}
		if told {
			reg.mu.Lock()
			delete(reg.retry, sess)
			reg.mu.Unlock()
		}
	})
}

func (p *MCPProxyServer) dropListenerForCredential(l *resourceListener) {
	p.dropResourceListener(l)
	if p.logger != nil {
		p.logger.Debug("resource listener dropped: its credential no longer holds",
			zap.String("session_id", l.key.sess.SessionID()))
	}
}

// currentSeq is the number of the published generation.
func (a *resourceAggregation) currentSeq() uint64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.seq
}

// resourceListFingerprint is a digest of one list of a view. An empty list
// has one digest whether it is nil or empty: the wire answer is the same.
func resourceListFingerprint[T any](items []T) string {
	if items == nil {
		items = []T{}
	}
	b, err := json.Marshal(items)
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

// resourceEverExposed reports whether srv carried this feature's resources
// at some point (and so still announces the capability): an aggregated
// surface after its first registration, or a live /mcp/s/<server> instance
// with the plain resource path.
func (p *MCPProxyServer) resourceEverExposed(srv *mcpserver.MCPServer) bool {
	if srv == nil {
		return false
	}
	if p.isRoutingModeServer(srv) {
		p.resourceAgg.mu.RLock()
		defer p.resourceAgg.mu.RUnlock()
		return p.resourceAgg.everExposed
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
