package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// Spec 139 PR-3 (FR-027 to FR-030): resource subscriptions.
//
// A subscription belongs to a listener (instance, route, principal, session,
// the identity of mcp_resources_listeners.go) and names one resource of one
// server. All subscriptions to the same resource share one upstream
// subscription, held on one upstream session. settle brings that one in line
// with who still wants it: it is the only place that subscribes, moves to a
// new session, or unsubscribes upstream, and everything that may change the
// answer (a client request, a session's end, a published generation, the
// sweep) just runs it again.
//
// A subscriber's full read admission (subscriptionStatus) is decided again,
// under its re-validated credential, before every upstream subscribe and
// before every update it is sent.

var (
	// resourceSubSweepInterval is how often every subscription is settled
	// again: it ends those whose credential was revoked, retries a failed
	// upstream subscribe, and asks for a rebuild that a lost signal left out.
	resourceSubSweepInterval = 30 * time.Second
	// resourceSubTimeout bounds one upstream subscribe or unsubscribe.
	resourceSubTimeout = 10 * time.Second
)

// maxResourceSubsPerSession bounds what one client session can hold.
const maxResourceSubsPerSession = 256

type resourceSubKey struct {
	listener    resourceListenerKey
	server, uri string
}

type resourceUpstreamKey struct{ server, uri string }

// resourceSub is one client's subscription.
type resourceSub struct {
	key resourceSubKey
	// l carries the caller's identity for re-validation; it is not a
	// registered list listener.
	l       *resourceListener
	address string // the address the client used, and is told about

	// dirty: an update that arrived on session stamp is still to be sent.
	// Guarded by the registry's mu.
	dirty bool
	stamp upstream.ResourceStamp
}

// upstreamSubState is what is known about the subscription on stamp.
type upstreamSubState int

const (
	upstreamSubNone upstreamSubState = iota
	upstreamSubHeld
	// upstreamSubUnknown: a subscribe failed after it may have been sent.
	upstreamSubUnknown
)

// resourceUpstreamSub is the one upstream subscription of (server, URI).
type resourceUpstreamSub struct {
	key resourceUpstreamKey
	// lock (a one-slot channel) serialises settle; it guards state and stamp.
	lock  chan struct{}
	state upstreamSubState
	stamp upstream.ResourceStamp

	// Guarded by the registry's mu.
	subs       map[resourceSubKey]*resourceSub
	delivering bool
	retries    int
}

// resourceSubPass is one server's running settle pass.
type resourceSubPass struct{ again, ask bool }

type resourceSubRegistry struct {
	mu         sync.Mutex
	upstreams  map[resourceUpstreamKey]*resourceUpstreamSub
	perSession map[mcpserver.ClientSession]int
	passes     map[string]*resourceSubPass
	sweeping   bool
	closed     bool
	workers    sync.WaitGroup
}

// subscriptionStatus is the outcome of a subscriber's admission.
type subscriptionStatus int

const (
	subscriptionDenied subscriptionStatus = iota
	// subscriptionPending: nothing speaks against it, but the server is
	// disconnected or its current session is in no published generation yet.
	subscriptionPending
	subscriptionAdmitted
)

var (
	errSubscriptionPending     = errors.New("the server's resources are not listed yet")
	errSubscriptionUnsupported = errors.New("resource subscriptions are not supported here")
	errSubscriptionLimit       = errors.New("too many resource subscriptions in this session")
	errSubscriptionSession     = errors.New("resource subscriptions need a session this client initialized")
	errSubscriptionsClosed     = errors.New("the server is shutting down")
)

// subscriptionStatus runs the read admission (FR-015: feature switch, server
// state, reach, the published generation) for the caller in ctx, telling a
// refusal apart from a generation that is only not published yet (FR-028).
// The returned stamp is the session an admitted answer holds for.
func (p *MCPProxyServer) subscriptionStatus(ctx context.Context, server, uri string) (subscriptionStatus, upstream.ResourceStamp) {
	none := upstream.ResourceStamp{}
	if resourceInstanceRetired(ctx) || resourceaddr.IsSkillAddress(uri) ||
		!p.resourceServerConfigured(server) || p.resourceServerServedSkills(server) {
		return subscriptionDenied, none
	}
	fctx, err := p.freshResourceContext(ctx)
	if err != nil {
		return subscriptionDenied, none
	}
	fctx, scope := p.resourceProfileScope(fctx, false)
	if !promptServerAllowed(auth.AuthContextFromContext(fctx), scope)(server) {
		return subscriptionDenied, none
	}
	cur, ok := p.currentResourceStamp(server)
	if !ok {
		return subscriptionPending, none
	}
	if p.upstreamManager.ServerDeclinesResources(server) {
		return subscriptionDenied, none
	}
	return p.resourceAgg.subscriptionOffer(server, uri, cur), cur
}

// subscriptionOffer is how the published generation answers uri of server
// while the server is on cur: pending when that session is not the listed one
// or was not listed whole.
func (a *resourceAggregation) subscriptionOffer(server, uri string, cur upstream.ResourceStamp) subscriptionStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) {
		return subscriptionPending
	}
	if !a.complete[server] {
		// Its listings failed or were cut: that says nothing about uri.
		return subscriptionPending
	}
	if a.withheldLocked(server, uri) {
		return subscriptionDenied
	}
	if _, ok := a.exact[server][uri]; ok {
		return subscriptionAdmitted
	}
	for _, t := range a.templates[server] {
		if t != nil && t.Template != nil && t.Match(uri) != nil {
			return subscriptionAdmitted
		}
	}
	return subscriptionDenied
}

// subscriberStatus is subscriptionStatus for a stored subscription: the
// session must still belong to its principal, and the credential is
// re-validated and its live reach applies.
func (p *MCPProxyServer) subscriberStatus(s *resourceSub) (subscriptionStatus, upstream.ResourceStamp) {
	if !p.ownsLiveResourceSession(s.key.listener.sess, s.key.listener.principal) {
		return subscriptionDenied, upstream.ResourceStamp{}
	}
	ctx, err := p.listenerContext(s.l)
	if err != nil {
		return subscriptionDenied, upstream.ResourceStamp{}
	}
	return p.subscriptionStatus(ctx, s.key.server, s.key.uri)
}

// resourceSessionOfAnother reports whether a live session with this id was
// initialized by another principal than the caller in ctx.
func (p *MCPProxyServer) resourceSessionOfAnother(ctx context.Context, id string) bool {
	principal := resourcePrincipalKeyFor(ctx)
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for sess, owner := range reg.owner {
		if owner != principal && sess.SessionID() == id {
			return true
		}
	}
	return false
}

// ownsLiveResourceSession reports whether sess is live and belongs to
// principal.
func (p *MCPProxyServer) ownsLiveResourceSession(sess mcpserver.ClientSession, principal string) bool {
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	_, live := reg.live[sess]
	owner, owned := reg.owner[sess]
	return live && owned && owner == principal
}

// resourceSubFor builds the subscription a request for address on srv names.
// It decides nothing about the caller's reach. ok is false when the address
// names no server's resource on this surface.
func (p *MCPProxyServer) resourceSubFor(ctx context.Context, srv *mcpserver.MCPServer, address string) (*resourceSub, bool) {
	var server, uri string
	var ok bool
	if p.isRoutingModeServer(srv) {
		server, uri, ok = resourceaddr.Decode(address)
	} else {
		server, ok = p.singleServerNameFor(ctx, srv)
		uri = address
		if ep := singleServerEndpointFrom(ctx); ep != nil {
			ctx = context.WithValue(ctx, resourceRetiredKey{}, (<-chan struct{})(ep.retired))
		}
	}
	if !ok {
		return nil, false
	}
	lk := resourceListenerKey{srv: srv, route: resourceRouteKey(ctx),
		principal: resourcePrincipalKeyFor(ctx), sess: mcpserver.ClientSessionFromContext(ctx)}
	l := &resourceListener{key: lk, ctx: context.WithoutCancel(ctx)}
	l.apiKeyHash, _ = apiKeyHashFromContext(ctx)
	return &resourceSub{key: resourceSubKey{listener: lk, server: server, uri: uri}, l: l, address: address}, true
}

// subscribeResource serves a client's resources/subscribe (FR-027). It
// returns once the upstream subscription is held. ctx is the request's
// dispatch context on srv.
func (p *MCPProxyServer) subscribeResource(ctx context.Context, srv *mcpserver.MCPServer, address string) error {
	s, ok := p.resourceSubFor(ctx, srv, address)
	if !ok {
		return resourceNotFound(ctx, address)
	}
	// A credential that cannot be re-validated later could never be sent an
	// update.
	if _, err := p.listenerContext(s.l); err != nil {
		return errSubscriptionUnsupported
	}
	switch status, _ := p.subscriptionStatus(s.l.ctx, s.key.server, s.key.uri); status {
	case subscriptionAdmitted:
	case subscriptionPending:
		// As a read finding the old generation does (FR-012).
		p.RequestResourcesRefresh()
		return resourceNotFound(ctx, address)
	default:
		return resourceNotFound(ctx, address)
	}
	if !p.upstreamManager.ServerSupportsResourceSubscriptions(s.key.server) {
		return errSubscriptionUnsupported
	}
	s, up, added, err := p.attachResourceSub(s)
	if err != nil {
		return err
	}
	err = p.settleResourceSub(ctx, up, false)
	if !errors.Is(err, errSubscriptionUnsupported) && !p.resourceSubAttached(s) {
		err = errResourceDenied // reach was lost meanwhile
	}
	if err == nil {
		return nil
	}
	// A repeated subscribe that fails takes nothing away from the first.
	if added {
		p.endResourceSubs(func(k resourceSubKey) bool { return k == s.key })
	}
	switch {
	case errors.Is(err, errSubscriptionUnsupported):
		return errSubscriptionUnsupported
	case errors.Is(err, errSubscriptionPending), errors.Is(err, errResourceDenied),
		errors.Is(err, core.ErrResourceReadRefused), errors.Is(err, core.ErrSessionChanged),
		errors.Is(err, upstream.ErrResourceServerUnavailable), errors.Is(err, mcp.ErrResourceNotFound):
		return resourceNotFound(ctx, address)
	}
	// The upstream's own words go only to a caller who may still reach it.
	if status, _ := p.subscriptionStatus(s.l.ctx, s.key.server, s.key.uri); status != subscriptionAdmitted {
		return resourceNotFound(ctx, address)
	}
	return errors.New("upstream " + s.key.server + ": " + boundResourceErrorText(scrubUpstreamText(err.Error())))
}

// unsubscribeResource serves a client's resources/unsubscribe. An address the
// caller is not subscribed to is a no-op, so the answer discloses nothing.
func (p *MCPProxyServer) unsubscribeResource(ctx context.Context, srv *mcpserver.MCPServer, address string) {
	if s, ok := p.resourceSubFor(ctx, srv, address); ok {
		p.endResourceSubs(func(k resourceSubKey) bool { return k == s.key })
	}
}

// attachResourceSub registers s and returns the registered subscription (an
// existing one, added false, when the client subscribes twice) with its
// upstream entry.
// The session is checked under the registry lock: a session that ends either
// sees the entry (endResourceSubs) or refuses it here.
func (p *MCPProxyServer) attachResourceSub(s *resourceSub) (sub *resourceSub, up *resourceUpstreamSub, added bool, err error) {
	reg := &p.resourceSubs
	sess := s.key.listener.sess
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.closed {
		return nil, nil, false, errSubscriptionsClosed
	}
	if sess == nil || !p.ownsLiveResourceSession(sess, s.key.listener.principal) {
		return nil, nil, false, errSubscriptionSession
	}
	uk := resourceUpstreamKey{server: s.key.server, uri: s.key.uri}
	up = reg.upstreams[uk]
	if up != nil && up.subs[s.key] != nil {
		return up.subs[s.key], up, false, nil
	}
	if reg.perSession[sess] >= maxResourceSubsPerSession {
		return nil, nil, false, errSubscriptionLimit
	}
	if up == nil {
		up = &resourceUpstreamSub{key: uk, lock: make(chan struct{}, 1), subs: map[resourceSubKey]*resourceSub{}}
		if reg.upstreams == nil {
			reg.upstreams = map[resourceUpstreamKey]*resourceUpstreamSub{}
			reg.perSession = map[mcpserver.ClientSession]int{}
			reg.passes = map[string]*resourceSubPass{}
		}
		reg.upstreams[uk] = up
	}
	up.subs[s.key] = s
	reg.perSession[sess]++
	p.armResourceSubSweepLocked()
	return s, up, true, nil
}

// detachLocked forgets s if it is still the registered one.
func (reg *resourceSubRegistry) detachLocked(up *resourceUpstreamSub, s *resourceSub) {
	if up.subs[s.key] != s {
		return
	}
	delete(up.subs, s.key)
	sess := s.key.listener.sess
	if reg.perSession[sess]--; reg.perSession[sess] <= 0 {
		delete(reg.perSession, sess)
	}
}

func (p *MCPProxyServer) resourceSubAttached(s *resourceSub) bool {
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	up := reg.upstreams[resourceUpstreamKey{server: s.key.server, uri: s.key.uri}]
	return up != nil && up.subs[s.key] == s
}

// endResourceSubs forgets every subscription match selects and releases, in
// the background, the upstream subscriptions nobody wants any more. It takes
// no lock but the registry's, so session and endpoint teardown may call it.
func (p *MCPProxyServer) endResourceSubs(match func(resourceSubKey) bool) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	servers := map[string]struct{}{}
	for _, up := range reg.upstreams {
		for k, s := range up.subs {
			if match(k) {
				reg.detachLocked(up, s)
			}
		}
		if len(up.subs) == 0 {
			servers[up.key.server] = struct{}{}
		}
	}
	reg.mu.Unlock()
	for server := range servers {
		p.startResourceSubPass(server, false)
	}
}

// settleResourceSub brings the upstream subscription up in line with its
// subscribers: those no longer admitted are dropped, a subscription nobody
// wants is given up, and one that is wanted is made on the session the
// published generation was listed from. Subscribers waiting for a generation
// stay (errSubscriptionPending); with ask set it also asks for that rebuild.
// A pass that a publication started must not ask, or a server that cannot be
// listed would be rebuilt in a loop.
func (p *MCPProxyServer) settleResourceSub(ctx context.Context, up *resourceUpstreamSub, ask bool) error {
	select {
	case up.lock <- struct{}{}:
		defer func() { <-up.lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	wanted, admitted, stamp := p.admittedSubscribers(up)
	if wanted && !admitted {
		if ask {
			p.RequestResourcesRefresh()
		}
		return errSubscriptionPending
	}
	if admitted {
		if up.state == upstreamSubHeld && up.stamp == stamp {
			return nil
		}
		// What was held on another session went with it.
		up.state, up.stamp = upstreamSubNone, stamp
		sctx, cancel := context.WithTimeout(core.WithResourceSendCheck(ctx, func() error {
			if _, ok, now := p.admittedSubscribers(up); !ok || now != stamp {
				return errResourceDenied
			}
			return nil
		}), resourceSubTimeout)
		err := p.upstreamManager.SubscribeResource(sctx, up.key.server, up.key.uri, stamp)
		cancel()
		switch {
		case err == nil:
			up.state = upstreamSubHeld
		case errors.Is(err, core.ErrResourceSubscriptionsUnsupported):
			p.dropSubscribers(up)
			_ = p.releaseUpstreamSub(up)
			return errSubscriptionUnsupported
		case !errors.Is(err, core.ErrResourceReadRefused) && !errors.Is(err, core.ErrSessionChanged) &&
			!errors.Is(err, upstream.ErrResourceServerUnavailable):
			up.state = upstreamSubUnknown
		}
		if p.hasSubscribers(up) {
			return err
		}
		// The last one left while the request ran: release it below.
	}
	return p.releaseUpstreamSub(up)
}

// admittedSubscribers drops up's refused subscribers. wanted: some remain;
// admitted: at least one of them is admitted now, on session stamp.
func (p *MCPProxyServer) admittedSubscribers(up *resourceUpstreamSub) (wanted, admitted bool, stamp upstream.ResourceStamp) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	subs := make([]*resourceSub, 0, len(up.subs))
	for _, s := range up.subs {
		subs = append(subs, s)
	}
	reg.mu.Unlock()
	var denied []*resourceSub
	for _, s := range subs {
		switch status, cur := p.subscriberStatus(s); status {
		case subscriptionAdmitted:
			wanted, admitted, stamp = true, true, cur
		case subscriptionPending:
			wanted = true
		default:
			denied = append(denied, s)
		}
	}
	if len(denied) > 0 {
		reg.mu.Lock()
		for _, s := range denied {
			reg.detachLocked(up, s)
		}
		reg.mu.Unlock()
	}
	return wanted, admitted, stamp
}

func (p *MCPProxyServer) dropSubscribers(up *resourceUpstreamSub) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, s := range up.subs {
		reg.detachLocked(up, s)
	}
}

func (p *MCPProxyServer) hasSubscribers(up *resourceUpstreamSub) bool {
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(up.subs) > 0
}

// releaseUpstreamSub gives up an upstream subscription nobody wants and
// forgets the entry, unless a subscriber joined meanwhile (whose own settle
// waits for the entry's lock). The caller holds that lock. The request is not
// bound to whoever noticed: a client that hung up still releases it.
func (p *MCPProxyServer) releaseUpstreamSub(up *resourceUpstreamSub) (err error) {
	if up.state != upstreamSubNone {
		ctx, cancel := context.WithTimeout(p.resourceAgg.lifeContext(), resourceSubTimeout)
		if err = p.upstreamManager.UnsubscribeResource(ctx, up.key.server, up.key.uri, up.stamp); err != nil && p.logger != nil {
			// Its updates, should any still come, have no subscriber.
			p.logger.Debug("upstream resource subscription not released",
				zap.String("server", up.key.server), zap.Error(err))
		}
		cancel()
		up.state = upstreamSubNone
	}
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if len(up.subs) == 0 && reg.upstreams[up.key] == up {
		delete(reg.upstreams, up.key)
	}
	return err
}

// settleResourceSubs settles every subscription in the background, one pass
// per server, so a slow server delays no other.
func (p *MCPProxyServer) settleResourceSubs(ask bool) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	servers := map[string]struct{}{}
	for k := range reg.upstreams {
		servers[k.server] = struct{}{}
	}
	reg.mu.Unlock()
	for server := range servers {
		p.startResourceSubPass(server, ask)
	}
}

// startResourceSubPass settles server's subscriptions one after another. A
// request that arrives during a pass runs one more after it.
func (p *MCPProxyServer) startResourceSubPass(server string, ask bool) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.closed {
		return
	}
	if pass := reg.passes[server]; pass != nil {
		pass.again, pass.ask = true, pass.ask || ask
		return
	}
	reg.passes[server] = &resourceSubPass{}
	reg.workers.Add(1)
	go func() {
		defer reg.workers.Done()
		for {
			p.runResourceSubPass(server, ask)
			reg.mu.Lock()
			pass := reg.passes[server]
			if !pass.again || reg.closed {
				delete(reg.passes, server)
				reg.mu.Unlock()
				return
			}
			ask = pass.ask
			pass.again, pass.ask = false, false
			reg.mu.Unlock()
		}
	}()
}

func (p *MCPProxyServer) runResourceSubPass(server string, ask bool) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	var ups []*resourceUpstreamSub
	for k, up := range reg.upstreams {
		if k.server == server {
			ups = append(ups, up)
		}
	}
	reg.mu.Unlock()
	slices.SortFunc(ups, func(a, b *resourceUpstreamSub) int { return cmp.Compare(a.key.uri, b.key.uri) })
	ctx := p.resourceAgg.lifeContext()
	for _, up := range ups {
		err := p.settleResourceSub(ctx, up, ask)
		if ctx.Err() != nil {
			return
		}
		if err != nil && p.logger != nil {
			p.logger.Debug("resource subscription not settled",
				zap.String("server", server), zap.Error(err))
		}
		// A server that does not answer is not asked for the rest now; the
		// sweep comes back to it.
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
	}
}

// armResourceSubSweepLocked schedules the next sweep while there is anything
// to sweep. The caller holds the registry's mu.
func (p *MCPProxyServer) armResourceSubSweepLocked() {
	reg := &p.resourceSubs
	if reg.sweeping || reg.closed || len(reg.upstreams) == 0 {
		return
	}
	reg.sweeping = true
	time.AfterFunc(resourceSubSweepInterval, func() {
		p.settleResourceSubs(true)
		reg.mu.Lock()
		defer reg.mu.Unlock()
		reg.sweeping = false
		p.armResourceSubSweepLocked()
	})
}

// onUpstreamResourceUpdated takes an upstream notifications/resources/updated
// (FR-029). It only marks the subscribers and never blocks.
func (p *MCPProxyServer) onUpstreamResourceUpdated(server, uri string, stamp upstream.ResourceStamp) {
	reg := &p.resourceSubs
	reg.mu.Lock()
	defer reg.mu.Unlock()
	up := reg.upstreams[resourceUpstreamKey{server: server, uri: uri}]
	if up == nil {
		return
	}
	for _, s := range up.subs {
		s.dirty, s.stamp = true, stamp
	}
	up.retries = 0
	p.startResourceDeliveryLocked(up)
}

func (p *MCPProxyServer) startResourceDeliveryLocked(up *resourceUpstreamSub) {
	reg := &p.resourceSubs
	if up.delivering || reg.closed {
		return
	}
	up.delivering = true
	reg.workers.Add(1)
	go func() {
		defer reg.workers.Done()
		p.deliverResourceUpdates(up)
	}()
}

// deliverResourceUpdates sends the marked updates of up until none is left.
// Each subscriber is admitted again right before its frame is written; one
// that is refused is unsubscribed, and an update from a session the server
// has left is dropped. A frame the client's channel could not take is tried
// again later, as a list change is.
func (p *MCPProxyServer) deliverResourceUpdates(up *resourceUpstreamSub) {
	reg := &p.resourceSubs
	type update struct {
		s     *resourceSub
		stamp upstream.ResourceStamp
	}
	for {
		reg.mu.Lock()
		var todo []update
		for _, s := range up.subs {
			if s.dirty {
				s.dirty = false
				todo = append(todo, update{s, s.stamp})
			}
		}
		if len(todo) == 0 || reg.closed {
			up.delivering = false
			reg.mu.Unlock()
			return
		}
		reg.mu.Unlock()

		var denied, full []update
		for _, u := range todo {
			switch status, cur := p.subscriberStatus(u.s); {
			case status == subscriptionDenied:
				denied = append(denied, u)
			case status == subscriptionAdmitted && cur == u.stamp:
				if err := p.writeResourceUpdated(up, u.s); err != nil {
					full = append(full, u)
				}
			}
		}
		if len(denied) == 0 && len(full) == 0 {
			continue
		}
		reg.mu.Lock()
		for _, u := range denied {
			reg.detachLocked(up, u.s)
		}
		release := len(up.subs) == 0
		if len(full) > 0 && up.retries < maxResourceNotifyRetries {
			up.retries++
			time.AfterFunc(resourceNotifyRetryDelay, func() {
				reg.mu.Lock()
				defer reg.mu.Unlock()
				for _, u := range full {
					if !u.s.dirty {
						u.s.dirty, u.s.stamp = true, u.stamp
					}
				}
				p.startResourceDeliveryLocked(up)
			})
		}
		reg.mu.Unlock()
		if release {
			p.startResourceSubPass(up.key.server, false)
		}
	}
}

// writeResourceUpdated writes one frame to the session object s was made on,
// only while s is registered and that session is live and its principal's.
func (p *MCPProxyServer) writeResourceUpdated(up *resourceUpstreamSub, s *resourceSub) error {
	subs, reg := &p.resourceSubs, &p.resourceListeners
	subs.mu.Lock()
	defer subs.mu.Unlock()
	if up.subs[s.key] != s {
		return nil
	}
	k := s.key.listener
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if _, live := reg.live[k.sess]; !live || reg.owner[k.sess] != k.principal {
		return nil
	}
	return k.srv.SendNotificationToClient(k.srv.WithContext(context.Background(), k.sess),
		mcp.MethodNotificationResourceUpdated, map[string]any{"uri": s.address})
}

// stopResourceSubs ends the background work; no upstream is told, its
// connections are about to close.
func (p *MCPProxyServer) stopResourceSubs() {
	reg := &p.resourceSubs
	reg.mu.Lock()
	reg.closed = true
	reg.mu.Unlock()
}

// resourceServerConfigured is the part of resourceServerLive that the live
// configuration alone decides: the feature switch and the server being
// configured, enabled, not quarantined and not opted out.
func (p *MCPProxyServer) resourceServerConfigured(server string) bool {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.AggregateUpstreamResources || p.upstreamManager == nil {
		return false
	}
	var sc *config.ServerConfig
	for _, s := range cfg.Servers {
		if s != nil && s.Name == server {
			sc = s
			break
		}
	}
	return sc != nil && sc.Enabled && !sc.Quarantined && (sc.ExposeResources == nil || *sc.ExposeResources)
}
