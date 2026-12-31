package server

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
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
	// apiKeyHash is the keyed digest (hashAPIKey) of the global API key that authenticated it
	// (CredentialKindAPIKey only), so a rotated key ends the listener.
	apiKeyHash [sha256.Size]byte

	// mu serialises a list's update and a notification's evaluate-and-send.
	mu sync.Mutex

	// seqR/fpR and seqT/fpT: the generation each half was computed from and
	// the fingerprint of the half the client was last given or told about.
	seqR, seqT uint64
	fpR, fpT   string
	// revR/revT count the updates of each half's baseline, so a notification
	// commits a half only if no list updated it since the final comparison.
	revR, revT uint64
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
	// retrySeq is the generation the retry budget of a session belongs to:
	// a newer generation starts a fresh budget. retryTicket identifies the
	// armed retry; a successful write invalidates it.
	retrySeq    map[mcpserver.ClientSession]uint64
	retryTicket map[mcpserver.ClientSession]uint64
	// sessLocks serialise each session's evaluate-and-send.
	sessLocks map[mcpserver.ClientSession]*sync.Mutex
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

// apiKeyDigestKey keys hashAPIKey: a per-process random secret, so the digest
// a listener keeps is never a plain hash of the key (as headerfwd.Digest).
var apiKeyDigestKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("resources: cannot seed the API-key digest key: " + err.Error())
	}
	return k
}()

// hashAPIKey is HMAC-SHA256 of key under apiKeyDigestKey. Never log it.
func hashAPIKey(key string) [sha256.Size]byte {
	m := hmac.New(sha256.New, apiKeyDigestKey)
	m.Write([]byte(key))
	var out [sha256.Size]byte
	copy(out[:], m.Sum(nil))
	return out
}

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
			l.revR++
		}
		if !listedResources && seq >= l.seqT {
			l.seqT, l.fpT = seq, fpT
			l.revT++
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
	delete(reg.retrySeq, sess)
	delete(reg.retryTicket, sess)
	delete(reg.sessLocks, sess)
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
		return auth.WithAuthContext(l.ctx, p.policyBind(rec.AuthContext())), nil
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
		if cfg == nil || cfg.APIKey == "" {
			return nil, errListenerCredential
		}
		if live := hashAPIKey(cfg.APIKey); !hmac.Equal(live[:], l.apiKeyHash[:]) {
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

// notifyResourceListeners tells, after a rebuild published its generation
// and registrations, every session one of whose listeners' view changed
// (notifyResourceSession).
func (p *MCPProxyServer) notifyResourceListeners() {
	reg := &p.resourceListeners
	reg.mu.Lock()
	bySession := map[mcpserver.ClientSession][]*resourceListener{}
	for k, l := range reg.m {
		bySession[k.sess] = append(bySession[k.sess], l)
	}
	reg.mu.Unlock()
	for sess, ls := range bySession {
		p.notifyResourceSessionWith(sess, ls, nil)
	}
}

// testHookResourceSessionBeforeWrite runs after a session's listeners were
// evaluated, before the last check and the write (tests). Nil outside tests.
var testHookResourceSessionBeforeWrite func()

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
//
// Everything is read live every time (credential, reach, admission). The
// caller holds l.mu.
func (p *MCPProxyServer) listenerView(l *resourceListener) (fpR, fpT, reach string, err error) {
	ctx, err := p.listenerContext(l)
	if err != nil {
		return "", "", "", err
	}
	reach = resourceReachKey(auth.AuthContextFromContext(ctx))
	var rs []mcp.Resource
	var ts []mcp.ResourceTemplate
	if fctx, ferr := p.freshResourceContext(ctx); ferr == nil {
		rs, ts = p.resourceViewFor(fctx, l.key.srv)
	}
	fpR, fpT = p.viewFingerprints(l.key.srv, rs, ts)
	return fpR, fpT, reach, nil
}

// resourceChange is a listener whose view differs from its baseline, with
// the view it would be told about.
type resourceChange struct {
	l          *resourceListener
	seq        uint64
	fpR, fpT   string
	revR, revT uint64 // the baseline revisions the final comparison saw
}

// evaluateResourceListener compares l's current view with its baseline. An
// unchanged view moves the baseline's generation (so a slower list computed
// from an older generation cannot overwrite it) and returns nil. The view is
// computed again right before it is reported: a credential revoked meanwhile
// drops the listener, and a change of reach meanwhile is decided on the view
// under the new reach.
func (p *MCPProxyServer) evaluateResourceListener(l *resourceListener) *resourceChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.key.sess.Initialized() {
		return nil
	}
	seq := p.resourceAgg.currentSeq()
	if seq < l.seqR && seq < l.seqT {
		return nil
	}
	fpR, fpT, _, err := p.listenerView(l)
	if err != nil {
		p.dropListenerForCredential(l)
		return nil
	}
	changed := func() bool {
		return (seq >= l.seqR && fpR != l.fpR) || (seq >= l.seqT && fpT != l.fpT)
	}
	// A changed view is computed again right before the write, under the
	// current credential and reach (notifyResourceSessionWith, finalCompare).
	if changed() && testHookResourceNotifyBeforeSend != nil {
		testHookResourceNotifyBeforeSend()
	}
	if !changed() {
		l.seqR, l.seqT = max(l.seqR, seq), max(l.seqT, seq)
		return nil
	}
	return &resourceChange{l: l, seq: seq, fpR: fpR, fpT: fpT}
}

// revisions are l's baseline revisions.
func (l *resourceListener) revisions() (uint64, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.revR, l.revT
}

// finalCompare computes c's view once more and compares it with its
// listener's baseline, all with the listener's lock held, and records the
// baseline revisions it compared against (for commit).
func (c *resourceChange) finalCompare(p *MCPProxyServer) (bool, error) {
	l := c.l
	l.mu.Lock()
	defer l.mu.Unlock()
	fpR, fpT, _, err := p.listenerView(l)
	if err != nil {
		return false, err
	}
	c.fpR, c.fpT = fpR, fpT
	c.revR, c.revT = l.revR, l.revT
	return (c.seq >= l.seqR && c.fpR != l.fpR) || (c.seq >= l.seqT && c.fpT != l.fpT), nil
}

// commit records that l was told about the view of c.
func (c *resourceChange) commit() {
	l := c.l
	l.mu.Lock()
	defer l.mu.Unlock()
	// A half a list updated after the final comparison keeps what the list
	// recorded: the client was given that answer.
	if c.seq >= l.seqR && l.revR == c.revR {
		l.seqR, l.fpR = c.seq, c.fpR
		l.revR++
	}
	if c.seq >= l.seqT && l.revT == c.revT {
		l.seqT, l.fpT = c.seq, c.fpT
		l.revT++
	}
}

// sessionLock is the lock that makes a session's evaluate-and-send one
// operation: a rebuild's pass and a retry never interleave on one session.
func (p *MCPProxyServer) sessionLock(sess mcpserver.ClientSession) *sync.Mutex {
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	// A session that ended gets no lock: nothing would remove it again.
	if _, live := reg.live[sess]; !live {
		return nil
	}
	if reg.sessLocks == nil {
		reg.sessLocks = map[mcpserver.ClientSession]*sync.Mutex{}
	}
	mu, ok := reg.sessLocks[sess]
	if !ok {
		mu = &sync.Mutex{}
		reg.sessLocks[sess] = mu
	}
	return mu
}

// notifyResourceSession evaluates every listener of sess and, when any view
// changed, writes one notifications/resources/list_changed to the session
// (FR-025: at most one per rebuild, even with listeners on several routes of
// one instance). Only after that one write succeeds do the changed listeners
// record the views they were told about; a write the session's channel could
// not take is retried as a whole (armResourceNotifyRetry). The frame is
// written only while the session is live and still owned by the principal
// of a changed listener that is still registered, under the registry lock,
// so a listener removed meanwhile (session ended, instance retired) gets
// nothing. It never blocks on the client: delivery is a non-blocking write.
func (p *MCPProxyServer) notifyResourceSession(sess mcpserver.ClientSession) {
	p.notifyResourceSessionWith(sess, nil, nil)
}

// notifyResourceSessionWith is notifyResourceSession for the listeners ls
// of sess a rebuild's pass already collected (nil: look them up), whose pass
// runs only when proceed (checked under the session lock, before anything is
// evaluated) allows it; nil always proceeds.
func (p *MCPProxyServer) notifyResourceSessionWith(sess mcpserver.ClientSession, ls []*resourceListener, proceed func() bool) {
	mu := p.sessionLock(sess)
	if mu == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if proceed != nil && !proceed() {
		return
	}
	// The whole pass sees one generation: none is published between the
	// evaluations of two listeners and the write (shared publication lock).
	p.resourceAgg.publishMu.RLock()
	defer p.resourceAgg.publishMu.RUnlock()

	reg := &p.resourceListeners
	reg.mu.Lock()
	if ls == nil {
		for k, l := range reg.m {
			if k.sess == sess {
				ls = append(ls, l)
			}
		}
	} else {
		// Only those still registered (a listener registered after the
		// collection recorded a baseline of the current generation).
		kept := ls[:0]
		for _, l := range ls {
			if reg.m[l.key] == l {
				kept = append(kept, l)
			}
		}
		ls = kept
	}
	reg.mu.Unlock()

	var changes []*resourceChange
	for _, l := range ls {
		if c := p.evaluateResourceListener(l); c != nil {
			changes = append(changes, c)
		}
	}
	if len(changes) == 0 {
		return
	}

	// Right before the write every candidate is computed once more under
	// the current credential and reach: a revocation (noticed now or by
	// another route's evaluation) ends every listener of the session, and a
	// candidate whose view went back to its baseline meanwhile is dropped.
	if testHookResourceSessionBeforeWrite != nil {
		testHookResourceSessionBeforeWrite()
	}
	if p.sessionLostListener(sess, ls) {
		p.dropSessionListeners(sess)
		return
	}
	kept := changes[:0]
	for _, c := range changes {
		// The final view is computed and compared with l.mu held, so no list
		// can move the baseline in between (a list waits for the lock); the
		// revisions it saw guard the commit.
		changed, err := c.finalCompare(p)
		if err != nil {
			p.dropSessionListeners(sess)
			return
		}
		if changed {
			kept = append(kept, c)
		}
	}
	changes = kept
	if len(changes) == 0 {
		return
	}

	reg.mu.Lock()
	_, live := reg.live[sess]
	var target *resourceListener
	for _, c := range changes {
		if reg.m[c.l.key] == c.l && reg.owner[sess] == c.l.key.principal {
			target = c.l
			break
		}
	}
	var sendErr error
	if live && target != nil {
		srv := target.key.srv
		sendErr = srv.SendNotificationToClient(srv.WithContext(context.Background(), sess),
			mcp.MethodNotificationResourcesListChanged, nil)
		if sendErr == nil {
			// Delivered: a retry still armed for an earlier write has nothing
			// left to deliver.
			delete(reg.retry, sess)
			if reg.retryArmed != nil {
				reg.retryArmed[sess] = false
				reg.retryTicket[sess]++
			}
		}
	}
	reg.mu.Unlock()
	if !live || target == nil {
		return
	}
	if sendErr != nil {
		if p.logger != nil {
			p.logger.Debug("resources/list_changed not delivered; retrying",
				zap.String("session_id", sess.SessionID()), zap.Error(sendErr))
		}
		p.armResourceNotifyRetry(sess, changes[0].seq)
		return
	}
	for _, c := range changes {
		c.commit()
	}
}

// sessionLostListener reports whether one of the listeners ls of sess that
// were evaluated in this pass is no longer registered (its credential failed
// during the evaluation).
func (p *MCPProxyServer) sessionLostListener(sess mcpserver.ClientSession, ls []*resourceListener) bool {
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, l := range ls {
		if reg.m[l.key] != l {
			if _, live := reg.live[sess]; live {
				return true
			}
		}
	}
	return false
}

// dropSessionListeners forgets every listener of sess (its principal's
// credential no longer holds); the session itself stays live.
func (p *MCPProxyServer) dropSessionListeners(sess mcpserver.ClientSession) {
	reg := &p.resourceListeners
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for k := range reg.m {
		if k.sess == sess {
			delete(reg.m, k)
		}
	}
	if p.logger != nil {
		p.logger.Debug("resource listeners of a session dropped: its credential no longer holds",
			zap.String("session_id", sess.SessionID()))
	}
}

// resourceNotifyRetryDelay and maxResourceNotifyRetries bound the retries of
// a frame whose session channel was full: the invalidation is not left to the
// next rebuild, which may never come.
var resourceNotifyRetryDelay = time.Second

const maxResourceNotifyRetries = 30

// armResourceNotifyRetry schedules one more notifyResourceSession of sess
// for a write of generation seq: one retry at a time per session, at most
// maxResourceNotifyRetries per generation (a newer one starts a fresh
// budget), none after the session ended or the server shut down.
func (p *MCPProxyServer) armResourceNotifyRetry(sess mcpserver.ClientSession, seq uint64) {
	reg := &p.resourceListeners
	reg.mu.Lock()
	if _, live := reg.live[sess]; !live {
		reg.mu.Unlock()
		return
	}
	if reg.retry == nil {
		reg.retry = map[mcpserver.ClientSession]int{}
		reg.retryArmed = map[mcpserver.ClientSession]bool{}
		reg.retrySeq = map[mcpserver.ClientSession]uint64{}
		reg.retryTicket = map[mcpserver.ClientSession]uint64{}
	}
	if seq > reg.retrySeq[sess] {
		reg.retrySeq[sess] = seq
		reg.retry[sess] = 0
	}
	if reg.retryArmed[sess] || reg.retry[sess] >= maxResourceNotifyRetries {
		reg.mu.Unlock()
		return
	}
	reg.retryArmed[sess] = true
	reg.retry[sess]++
	reg.retryTicket[sess]++
	ticket := reg.retryTicket[sess]
	reg.mu.Unlock()
	time.AfterFunc(resourceNotifyRetryDelay, func() {
		p.resourceAgg.flightMu.Lock()
		closed := p.resourceAgg.closed
		p.resourceAgg.flightMu.Unlock()
		if closed {
			return
		}
		// The ticket is checked and consumed under the session lock: a write
		// that delivered while this retry waited for the lock invalidated it.
		p.notifyResourceSessionWith(sess, nil, func() bool {
			reg.mu.Lock()
			defer reg.mu.Unlock()
			if _, live := reg.live[sess]; !live || reg.retryTicket[sess] != ticket {
				return false
			}
			reg.retryArmed[sess] = false
			return true
		})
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

// viewFingerprints are the digests of a view's two lists on srv. Each
// entry's digest is computed once per generation (entryDigest), so a view
// digest combines cached entry digests and never encodes the lists again:
// a rebuild's fan-out costs one lookup per entry and listener.
func (p *MCPProxyServer) viewFingerprints(srv *mcpserver.MCPServer, rs []mcp.Resource, ts []mcp.ResourceTemplate) (string, string) {
	kind := "a"
	if !p.isRoutingModeServer(srv) {
		// /mcp/s/<server> lists original URIs: its entries are encoded
		// apart from the namespaced ones.
		name, _ := p.singleServerNameFor(context.Background(), srv)
		kind = "s\x00" + name
	}
	a := &p.resourceAgg
	hr := sha256.New()
	for _, r := range rs {
		d := a.entryDigest(kind+"\x00r\x00"+r.URI, r)
		hr.Write(d[:])
	}
	ht := sha256.New()
	for _, t := range ts {
		d := a.entryDigest(kind+"\x00t\x00"+templateRaw(t), t)
		ht.Write(d[:])
	}
	return hex.EncodeToString(hr.Sum(nil)), hex.EncodeToString(ht.Sum(nil))
}

// entryDigest is the digest of one list entry, cached for the generation it
// belongs to (the cache is replaced at every publication; an address names
// one entry within a generation and a view kind).
func (a *resourceAggregation) entryDigest(key string, entry any) [sha256.Size]byte {
	a.digestMu.Lock()
	if d, ok := a.digests[key]; ok {
		a.digestMu.Unlock()
		return d
	}
	a.digestMu.Unlock()
	b, err := json.Marshal(entry)
	if err != nil {
		b = []byte("unencodable")
	}
	d := sha256.Sum256(b)
	a.digestMu.Lock()
	if a.digests == nil {
		a.digests = map[string][sha256.Size]byte{}
	}
	a.digests[key] = d
	a.digestMu.Unlock()
	return d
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

// announceResourcesListChanged sets resources.listChanged, and subscribe where
// subscriptions are answered (mcp_resources_subs_http.go), in an initialize
// answer of an instance that has served this feature's resources (FR-026),
// also after a hot off. mcp-go builds the capabilities afresh for every
// answer, so this changes nothing the SDK acts on: its own flag stays off
// and it never broadcasts. With the feature off from start no instance
// carries this feature and nothing changes (FR-004).
func (p *MCPProxyServer) announceResourcesListChanged(ctx context.Context, result *mcp.InitializeResult) {
	if result == nil || result.Capabilities.Resources == nil {
		return
	}
	// An instance that exposed the feature keeps announcing it after a hot
	// off: it still lists (nothing) and still tells its listeners when the
	// feature comes back.
	if p.resourceEverExposed(mcpserver.ServerFromContext(ctx)) {
		result.Capabilities.Resources.ListChanged = true
		result.Capabilities.Resources.Subscribe = resourceSubscriptionsServed(ctx)
	}
}
