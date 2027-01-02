package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server/tokens"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// Spec 104: under routing_mode "auto" every initialize on /mcp measures the
// three candidate listings that session could be served and binds it to the one
// that fits context_budget_tokens (auto_routing_serve.go).

// maxCountedPayloads bounds the token-count cache.
const maxCountedPayloads = 256

type autoRouter struct {
	p          *MCPProxyServer
	tracker    *autoroute.Tracker
	admissions *autoroute.Admissions[*config.ServerConfig]
	// maxResultSize is what the served instances were built with.
	maxResultSize func() int

	// countMu also serializes tokenizing, so a burst of sessions counts one
	// new catalog once.
	countMu sync.Mutex
	counts  map[string]int

	// surfaces are the served instances, one per rung. The direct ones are
	// published under directRefreshMu, both from one catalog.
	surfaces map[autoroute.Rung]*mcpserver.MCPServer
	directFP map[autoroute.Rung]string

	mu       sync.Mutex
	bindings map[string]*autoBinding // by session id
	streams  map[*autoStream]struct{}
}

func newAutoRouter(p *MCPProxyServer, now func() time.Time) *autoRouter {
	r := &autoRouter{
		p:             p,
		tracker:       autoroute.NewTracker(now),
		admissions:    autoroute.NewAdmissions(now, config.ConnectionEquivalent),
		maxResultSize: func() int { return p.config.EffectiveMaxResultSizeChars() },
		counts:        map[string]int{},
		surfaces:      map[autoroute.Rung]*mcpserver.MCPServer{},
		directFP:      map[autoroute.Rung]string{},
		bindings:      map[string]*autoBinding{},
		streams:       map[*autoStream]struct{}{},
	}
	for _, rung := range autoroute.Rungs {
		r.surfaces[rung] = r.newSurface(rung)
	}
	r.publishCompact(p.buildCallToolModeTools())
	if cat := p.loadDirectCatalog(); cat != nil {
		r.publishDirect(r.renderDirect(cat))
	}
	r.observeConfig()
	return r
}

// initAutoRouting switches the mode on when it is the configured one at
// construction. routing_mode is restart-gated, so that is the served one.
func (p *MCPProxyServer) initAutoRouting() {
	if p.config.RoutingMode != config.RoutingModeAuto || p.hooks == nil {
		return
	}
	p.autoRouting = newAutoRouter(p, time.Now)
	p.installAutoRoutingHooks()
}

// observeConfig feeds the admission windows and the budget. It runs on every
// configuration or fleet event, so a change nobody connected during counts too.
func (r *autoRouter) observeConfig() {
	cfg := r.p.currentConfig()
	servers := map[string]autoroute.Admittable[*config.ServerConfig]{}
	for _, sc := range cfg.Servers {
		if awaitable(sc) {
			servers[sc.Name] = autoroute.Admittable[*config.ServerConfig]{
				Config:  sc,
				Waiting: r.p.upstreamManager.WaitForServices(sc.DependsOn) != nil,
			}
		}
	}
	r.admissions.Observe(servers)
	r.tracker.ObserveBudget(cfg.EffectiveContextBudgetTokens())
}

func awaitable(sc *config.ServerConfig) bool {
	return sc != nil && sc.Enabled && !sc.Quarantined
}

func hashJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(err.Error())
	}
	return hashBytes(raw)
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// maxMeasurements bounds how often a policy edit restarts one measurement.
const maxMeasurements = 3

// propose returns the binding for the session initializing on ctx, and publish,
// which records it once the transport accepted the session and counts that
// session on its scope. It never fails: an initialize must not depend on it.
func (r *autoRouter) propose(ctx context.Context) (b *autoBinding, publish func()) {
	var in autoroute.Input
	defer func() {
		if rec := recover(); rec != nil {
			r.p.logger.Error("auto routing measurement panicked", zap.Any("panic", rec))
			if in.ScopeKey == "" {
				b, publish = r.floorBinding(autoroute.MeasurementError), func() {}
				b.decided = true
				return
			}
			in.Fallback = autoroute.MeasurementError
			b, publish = r.proposal(in)
		}
	}()

	if auth.AuthContextFromContext(ctx).IsRemote() {
		return r.floorBinding(""), func() {} // the tunnel serves its own fixed surface
	}
	// Resolve the profile the way tools/list does, and record nothing on the
	// session. The box makes the direct filters answer as for a listing.
	ctx = withDirectRequestKindBox(listOnlyProfileResolution(ctx))
	setDirectRequestKind(ctx, directRequestKindList)

	// One profile index for the key, the listing filters and the counts: a
	// reload in between must not store its measurement under the earlier key.
	ctx = withProfileRequestIndex(ctx, r.p.profileIndexCurrent(ctx))

	r.observeConfig()
	for attempt := 1; ; attempt++ {
		// The filters also read the policy document, which no context carries.
		policy := r.p.policySnapshot()
		cfg := r.p.currentConfig()
		caller := r.callerOf(ctx)
		in = autoroute.Input{ScopeKey: caller.key, Scope: caller.label, Budget: cfg.EffectiveContextBudgetTokens()}
		// Outcomes off, or names withheld: the direct pages carry no list, so
		// nothing is reserved. The count itself is filled once the catalog settles.
		if cfg.AgentServerOutcomesEnabled() && cfg.AdvertiseUpstreamServersEnabled() {
			in.ReachableServers = -1
		}
		r.measure(ctx, cfg, caller, &in)
		if samePolicy(policy, r.p.policySnapshot()) {
			break
		}
		if attempt == maxMeasurements {
			in.Fallback = autoroute.MeasurementError
			break
		}
	}
	return r.proposal(in)
}

func (r *autoRouter) proposal(in autoroute.Input) (*autoBinding, func()) {
	rec, decided := r.tracker.Propose(in)
	r.p.logger.Debug("auto routing verdict",
		zap.String("rung", string(rec.Rung)),
		zap.String("reason", string(rec.Reason)),
		zap.Int("budget_tokens", rec.BudgetTokens))
	b := newAutoBinding(rec, in.ScopeKey)
	b.decided = decided
	return b, func() { r.tracker.Publish(in, rec) }
}

// countSession tells telemetry that a session was bound to b.
func (r *autoRouter) countSession(b *autoBinding) {
	session := telemetry.AutoBinding{Rung: b.rung, Reason: b.reason, Decided: b.decided}
	if b.scope != (autoroute.Scope{}) {
		session.ScopeKey = hashJSON(b.scope)
	}
	telemetry.RecordAutoBindingOn(r.p.telemetryRegistry(), session)
}

func (r *autoRouter) telemetryState() telemetry.AutoRoutingState {
	state := telemetry.AutoRoutingState{BudgetTokens: r.p.currentConfig().EffectiveContextBudgetTokens()}
	if d := r.tracker.Admin().Decision; d != nil && !d.Historical && d.Scope.Category == autoroute.ScopeUnscoped {
		state.UnscopedVerdict = true
		state.UnscopedTokens = d.Candidates[slices.Index(autoroute.Rungs[:], autoroute.DirectFull)].Tokens
	}
	return state
}

// autoCaller is the authorization a verdict is measured for.
type autoCaller struct {
	auth       *auth.AuthContext
	resolution ProfileResolution
	key        string
	label      autoroute.Scope
}

func (r *autoRouter) callerOf(ctx context.Context) autoCaller {
	idx, ok := profileRequestIndexFromContext(ctx)
	if !ok {
		idx = r.p.profileIndexCurrent(ctx)
	}
	res := r.p.resolveProfileV3(ctx, idx)
	requestAuth := auth.AuthContextFromContext(ctx)
	confined := (requestAuth == nil || requestAuth.Anonymous) && res.anonymousConfinementActive()
	c := autoCaller{auth: auth.ScopedView(requestAuth, confined), resolution: res}

	identity := struct {
		Type, Kind, User, Profile    string
		Rules, Policy                string
		Anonymous, ProfileScoped     bool
		Servers, Tiers, ProfileReach []string
	}{Profile: res.Name, Policy: r.p.policyProfileHash(res.Name), ProfileScoped: res.Scope != nil, ProfileReach: sorted(res.Scope.AllowedServerNames())}
	if res.Policy != nil && res.Policy.AllServers {
		// Its reach is a rule, not today's server list: a new server is a
		// catalog change and must not drop the scope's history.
		identity.ProfileReach = []string{config.ProfileAllServers}
	}
	if res.Policy != nil {
		identity.Rules = hex.EncodeToString(res.Policy.Fingerprint[:])
	}
	if a := c.auth; a != nil {
		identity.Type, identity.Kind, identity.User, identity.Anonymous = a.Type, a.TokenKind, a.UserID, a.Anonymous
		identity.Servers, identity.Tiers = sorted(a.GrantedServers()), sorted(a.Permissions)
	}
	c.key = hashJSON(identity)

	switch {
	case res.Name != "":
		c.label = autoroute.Scope{Category: autoroute.ScopeProfile, Profile: res.Name}
	case isScopeRestrictedCaller(c.auth):
		c.label = autoroute.Scope{Category: autoroute.ScopeToken}
	default:
		c.label = autoroute.Scope{Category: autoroute.ScopeUnscoped}
	}
	return c
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// measure fills in the three candidates, or the reason there are none.
func (r *autoRouter) measure(ctx context.Context, cfg *config.Config, caller autoCaller, in *autoroute.Input) {
	servers := map[string]*stateview.ServerStatus{}
	if s := r.p.mainServer; s != nil && s.runtime != nil {
		servers = s.runtime.Supervisor().StateView().Snapshot().Servers
	}
	covered := map[string]bool{}
	for _, sc := range cfg.Servers {
		if sc != nil && r.p.serverInScope(caller.auth, caller.resolution.Scope, sc.Name) {
			covered[sc.Name] = true
		}
	}
	in.Servers = sorted(slices.Collect(maps.Keys(covered))) // also of a fallback
	cat := r.p.loadDirectCatalog()
	if cat == nil || !r.settled(cfg, caller, servers, cat) {
		in.Fallback = autoroute.CatalogPending
		return
	}
	tokenizer := r.tokenizer()
	if tokenizer == nil {
		in.Fallback = autoroute.TokenizerUnavailable
		return
	}

	hashes := make([]string, 0, len(autoroute.Rungs))
	for i, rung := range autoroute.Rungs {
		result, err := r.list(ctx, rung)
		if err != nil {
			r.p.logger.Warn("auto routing could not list a candidate surface", zap.String("rung", string(rung)), zap.Error(err))
			in.Fallback = autoroute.MeasurementError
			return
		}
		raw, err := json.Marshal(result)
		if err != nil {
			in.Fallback = autoroute.MeasurementError
			return
		}
		count, hash, err := r.count(tokenizer, raw)
		if err != nil {
			r.p.logger.Warn("auto routing could not count tokens", zap.Error(err))
			in.Fallback = autoroute.TokenizerUnavailable
			return
		}
		hashes = append(hashes, hash)
		in.Candidates[i] = autoroute.Candidate{Rung: rung, Tokens: autoroute.Int(count)}
		if err := r.countTools(&in.Candidates[i], cfg, caller, cat, result.Tools, covered); err != nil {
			r.p.logger.Warn("auto routing could not count tools", zap.String("rung", string(rung)), zap.Error(err))
			in.Fallback = autoroute.MeasurementError
			return
		}
	}
	in.Servers = sorted(slices.Collect(maps.Keys(covered))) // with those only the catalog still holds
	if in.ReachableServers < 0 {
		// How many of those the caller can reach. A short outage does not
		// change this, so the reserved room stays put (#2569).
		in.ReachableServers = len(in.Servers)
	}
	in.Encoding = tokens.SafeGetDefaultEncoding(tokenizer)
	// The budget stays outside the hash: it is read from the override registry,
	// which also holds the API key, and CodeQL cannot tell the two apart.
	// The reachable count is in it: adding a server changes the reserved room
	// even when the measured listings do not.
	in.Revision = fmt.Sprintf("%d-%d-%s", in.Budget, in.ReachableServers, hashJSON([]any{hashes, in.Encoding, in.ScopeKey}))
}

func (r *autoRouter) tokenizer() tokens.Tokenizer {
	if r.p.mainServer == nil || r.p.mainServer.runtime == nil {
		return nil
	}
	t := r.p.mainServer.runtime.Tokenizer()
	// A disabled tokenizer answers 0 for everything, which would always fit.
	if e, ok := t.(interface{ IsEnabled() bool }); t == nil || (ok && !e.IsEnabled()) {
		return nil
	}
	return t
}

// settled reports whether every server this caller can reach has published its
// tools, gave up, or had its admission window.
func (r *autoRouter) settled(cfg *config.Config, caller autoCaller, servers map[string]*stateview.ServerStatus, cat *directCatalog) bool {
	published := cat.servers()
	for _, sc := range cfg.Servers {
		if !awaitable(sc) || !r.p.serverInScope(caller.auth, caller.resolution.Scope, sc.Name) {
			continue
		}
		if st := servers[sc.Name]; st != nil {
			// Discovery completes before the direct catalog is rebuilt.
			if st.Connected && st.ToolsDiscovered && (len(st.Tools) == 0 || published[sc.Name]) {
				continue
			}
			if st.RetryStopped {
				continue
			}
		}
		if w := r.p.upstreamManager.WaitForServices(sc.DependsOn); w != nil && w.NeedsConfigChange {
			continue // it will not connect until someone edits the services
		}
		if !r.admissions.Elapsed(sc.Name) {
			return false
		}
	}
	return true
}

// servers names the servers this catalog holds or withholds a tool of.
func (c *directCatalog) servers() map[string]bool {
	out := map[string]bool{}
	for _, e := range c.byDisplayName {
		out[e.ServerName] = true
	}
	for _, w := range c.withheld {
		for _, o := range w.Origins {
			out[o.ServerName] = true
		}
	}
	return out
}

// list answers tools/list on the rung's surface as the caller on ctx would be,
// without the session and activity hooks.
func (r *autoRouter) list(ctx context.Context, rung autoroute.Rung) (*mcp.ListToolsResult, error) {
	hooks := &mcpserver.Hooks{}
	registerMaxResultSizeHook(hooks, r.maxResultSize())
	opts := append(cacheHintServerOptions(), mcpserver.WithToolCapabilities(true), mcpserver.WithHooks(hooks))
	opts = append(opts, r.toolFilterOptions(rung)...)
	srv := mcpserver.NewMCPServer("mcpproxy-go", mcpServerVersion(), opts...)

	var tools []mcpserver.ServerTool
	for _, st := range r.surfaces[rung].ListTools() {
		tools = append(tools, *st)
	}
	srv.SetTools(tools...)
	result, err := ask(ctx, srv, "tools/list")
	if err != nil {
		return nil, err
	}
	switch result := result.(type) {
	case *mcp.ListToolsResult:
		return result, nil
	case mcp.ListToolsResult:
		return &result, nil
	default:
		return nil, fmt.Errorf("unexpected tools/list result %T", result)
	}
}

func (r *autoRouter) toolFilterOptions(rung autoroute.Rung) []mcpserver.ServerOption {
	opts := r.p.sharedToolFilterOptions()
	if rung != autoroute.RetrieveCompact {
		opts = append(opts, r.p.directToolFilterOptions()...)
	}
	return opts
}

// ask sends srv a list request and returns its result.
func ask(ctx context.Context, srv *mcpserver.MCPServer, method string) (any, error) {
	switch resp := srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":"auto-routing","method":"`+method+`"}`)).(type) {
	case mcp.JSONRPCResponse:
		return resp.Result, nil
	case mcp.JSONRPCError:
		return nil, fmt.Errorf("%s refused: %s", method, resp.Error.Message)
	default:
		return nil, fmt.Errorf("unexpected %s response %T", method, resp)
	}
}

// renderCopy returns a catalog that can be rendered in another serialization
// without touching the published one: rendering writes into its entries.
func (c *directCatalog) renderCopy(mode string) *directCatalog {
	out := &directCatalog{mode: mode, displayNames: c.displayNames, byDisplayName: make(map[string]*directCatalogEntry, len(c.byDisplayName))}
	for name, e := range c.byDisplayName {
		entry := *e
		out.byDisplayName[name] = &entry
	}
	return out
}

// count returns the token count and hash of a listing, tokenizing only bytes
// it has not seen.
func (r *autoRouter) count(tokenizer tokens.Tokenizer, raw []byte) (int, string, error) {
	hash := hashBytes(raw)
	r.countMu.Lock()
	defer r.countMu.Unlock()
	if n, ok := r.counts[hash]; ok {
		return n, hash, nil
	}
	n, err := tokenizer.CountTokens(string(raw))
	if err != nil {
		return 0, "", err
	}
	if len(r.counts) >= maxCountedPayloads {
		clear(r.counts)
	}
	r.counts[hash] = n
	return n, hash, nil
}

// countTools fills in how many upstream tools and servers the caller sees
// listed, and can find, on the candidate surface, and adds those servers to
// covered: the published catalog can lag behind cfg.
func (r *autoRouter) countTools(c *autoroute.Candidate, cfg *config.Config, caller autoCaller, cat *directCatalog, listed []mcp.Tool, covered map[string]bool) error {
	tools, seen := 0, map[string]bool{}
	if c.Rung != autoroute.RetrieveCompact {
		// The direct surfaces have no search: what is listed is all there is.
		for _, tool := range listed {
			if e, ok := cat.Lookup(tool.Name); ok {
				tools++
				seen[e.ServerName] = true
			}
		}
		c.ListedTools, c.ListedServers = autoroute.Int(tools), autoroute.Int(len(seen))
	} else {
		// What a search can return: the index, which keeps the tools of an
		// offline server and never holds one that waits for approval.
		for _, sc := range cfg.Servers {
			if sc == nil || !sc.Enabled || !r.p.serverInScope(caller.auth, caller.resolution.Scope, sc.Name) {
				continue
			}
			indexed, err := r.p.index.GetToolsByServer(sc.Name)
			if err != nil {
				return err
			}
			for _, tool := range indexed {
				if ok, _ := r.p.indexedToolVisible(caller.auth, caller.resolution.Scope, caller.resolution.Policy, sc.Name, config.RawToolName(tool)); ok {
					tools++
					seen[sc.Name] = true
				}
			}
		}
		c.ListedTools, c.ListedServers = autoroute.Int(0), autoroute.Int(0)
	}
	maps.Copy(covered, seen)
	c.DiscoverableTools, c.DiscoverableServers = autoroute.Int(tools), autoroute.Int(len(seen))
	return nil
}

func (r *autoRouter) snapshot() autoroute.Snapshot { return r.tracker.Snapshot() }

// AutoRouting returns what the caller on ctx may see of the verdicts, nil when
// auto is not served.
func (s *Server) AutoRouting(ctx context.Context) *autoroute.Status {
	if s.mcpProxy == nil || s.mcpProxy.autoRouting == nil {
		return nil
	}
	r := s.mcpProxy.autoRouting
	status := &autoroute.Status{Applied: true, BudgetTokens: s.mcpProxy.currentConfig().EffectiveContextBudgetTokens()}
	if auth.IsScopedCaller(ctx) {
		// The key is made from the authorization as it is now, so a record of
		// a broader one is not found.
		caller := r.callerOf(listOnlyProfileResolution(ctx))
		configured := map[string]bool{}
		for _, sc := range s.mcpProxy.currentConfig().Servers {
			if sc != nil {
				configured[sc.Name] = true
			}
		}
		status.Projection = r.tracker.Caller(caller.key, func(server string) bool {
			return configured[server] && s.mcpProxy.serverInScope(caller.auth, caller.resolution.Scope, server)
		})
		return status
	}
	admin := r.tracker.Admin()
	_, admin.OverriddenByEnvironment = config.ContextBudgetFromEnvironment()
	status.Projection, status.AdminView = admin.Projection, &admin.AdminView
	return status
}

// SessionRouting returns the surface a live session on /mcp is bound to, nil
// for every other session.
func (s *Server) SessionRouting(sessionID string) *contracts.SessionRouting {
	if s.mcpProxy == nil || s.mcpProxy.autoRouting == nil {
		return nil
	}
	b := s.mcpProxy.autoRouting.bound(sessionID)
	if b == nil {
		return nil
	}
	return &contracts.SessionRouting{Rung: string(b.rung), Reason: string(b.reason), Revision: b.revision}
}
