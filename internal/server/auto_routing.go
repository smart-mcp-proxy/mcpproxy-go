package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server/tokens"
)

// Spec 104, slice 1 (preview): under routing_mode "auto" every initialize on
// /mcp measures the three candidate listings that session could be served and
// records which one fits context_budget_tokens. The verdict is not applied:
// /mcp keeps serving the retrieve_tools surface.

// maxCountedPayloads bounds the token-count cache.
const maxCountedPayloads = 256

type autoRouter struct {
	p          *MCPProxyServer
	tracker    *autoroute.Tracker
	admissions *autoroute.Admissions
	// maxResultSize is what the served instances were built with.
	maxResultSize func() int

	// countMu also serializes tokenizing, so a burst of sessions counts one
	// new catalog once.
	countMu sync.Mutex
	counts  map[string]int
}

func newAutoRouter(p *MCPProxyServer, now func() time.Time) *autoRouter {
	r := &autoRouter{
		p:             p,
		tracker:       autoroute.NewTracker(now),
		admissions:    autoroute.NewAdmissions(now),
		maxResultSize: func() int { return p.config.EffectiveMaxResultSizeChars() },
		counts:        map[string]int{},
	}
	r.observeConfig()
	return r
}

// initAutoRouting switches the measurement on when auto is the configured mode
// at construction. routing_mode is restart-gated, so that is the served one.
func (p *MCPProxyServer) initAutoRouting() {
	if p.config.RoutingMode != config.RoutingModeAuto || p.hooks == nil {
		return
	}
	p.autoRouting = newAutoRouter(p, time.Now)
	p.hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest, _ *mcp.InitializeResult) {
		if ctx.Value(autoRoutedEndpointKey{}) != nil {
			p.autoRouting.decide(ctx)
		}
	})
}

type autoRoutedEndpointKey struct{}

// autoRoutedEndpoint marks the requests of /mcp and its aliases. The dedicated
// endpoints share its MCP server instance and must never decide.
func autoRoutedEndpoint(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), autoRoutedEndpointKey{}, true)))
	})
}

// observeConfig feeds the admission windows and the budget. It runs on every
// configuration or fleet event, so a change nobody connected during counts too.
func (r *autoRouter) observeConfig() {
	cfg := r.p.currentConfig()
	servers := map[string]autoroute.Admittable{}
	for _, sc := range cfg.Servers {
		if awaitable(sc) {
			servers[sc.Name] = autoroute.Admittable{
				Config:  connectionFingerprint(sc),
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

// connectionFingerprint covers the fields config.ConnectionEquivalent compares.
// Hashed: env and headers hold secrets.
func connectionFingerprint(sc *config.ServerConfig) string {
	return hashJSON([]any{
		sc.URL, sc.Protocol, sc.Command, sc.WorkingDir, sc.Args, sc.Env, sc.Headers,
		sc.LauncherWaitTimeout, sc.InitTimeout, sc.ClientFeatures, sc.DependsOn, sc.OAuth, sc.Isolation,
	})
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

// decide records the verdict for the session initializing on ctx. It never
// fails: an initialize must not depend on it.
func (r *autoRouter) decide(ctx context.Context) {
	var in autoroute.Input
	defer func() {
		if rec := recover(); rec != nil {
			r.p.logger.Error("auto routing measurement panicked", zap.Any("panic", rec))
			if in.ScopeKey != "" {
				in.Fallback = autoroute.MeasurementError
				r.tracker.Bind(in)
			}
		}
	}()

	authCtx := auth.AuthContextFromContext(ctx)
	if authCtx.IsRemote() {
		return // the tunnel serves its own fixed surface
	}
	// Resolve the profile the way tools/list does, and record nothing on the
	// session. The box makes the direct filters answer as for a listing.
	ctx = withDirectRequestKindBox(listOnlyProfileResolution(ctx))
	setDirectRequestKind(ctx, directRequestKindList)

	r.observeConfig()
	cfg := r.p.currentConfig()
	caller := r.callerOf(ctx)
	in = autoroute.Input{ScopeKey: caller.key, Scope: caller.label, Budget: cfg.EffectiveContextBudgetTokens()}
	r.measure(ctx, cfg, caller, &in)

	rec := r.tracker.Bind(in)
	r.p.logger.Debug("auto routing verdict (preview, not applied)",
		zap.String("rung", string(rec.Rung)),
		zap.String("reason", string(rec.Reason)),
		zap.Int("budget_tokens", rec.BudgetTokens))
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
		Anonymous, ProfileScoped     bool
		Servers, Tiers, ProfileReach []string
	}{Profile: res.Name, ProfileScoped: res.Scope != nil, ProfileReach: sorted(res.Scope.AllowedServerNames())}
	if res.Policy != nil && res.Policy.AllServers {
		// Its reach is a rule, not today's server list: a new server is a
		// catalog change and must not drop the scope's history.
		identity.ProfileReach = []string{config.ProfileAllServers}
	}
	if a := c.auth; a != nil {
		identity.Type, identity.Kind, identity.User, identity.Anonymous = a.Type, a.TokenKind, a.UserID, a.Anonymous
		identity.Servers, identity.Tiers = sorted(a.AllowedServers), sorted(a.Permissions)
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
		result, err := r.list(ctx, rung, cat)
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
		if err := r.countTools(&in.Candidates[i], cfg, caller, cat, result.Tools); err != nil {
			r.p.logger.Warn("auto routing could not count tools", zap.String("rung", string(rung)), zap.Error(err))
			in.Fallback = autoroute.MeasurementError
			return
		}
	}
	in.Encoding = tokens.SafeGetDefaultEncoding(tokenizer)
	in.Revision = hashJSON([]any{hashes, in.Budget, in.Encoding, in.ScopeKey})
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

// list asks a private instance of the candidate surface for tools/list: the
// production filters and result hook, without the session and activity hooks.
func (r *autoRouter) list(ctx context.Context, rung autoroute.Rung, cat *directCatalog) (*mcp.ListToolsResult, error) {
	p := r.p
	hooks := &mcpserver.Hooks{}
	registerMaxResultSizeHook(hooks, r.maxResultSize())
	opts := append(cacheHintServerOptions(), mcpserver.WithToolCapabilities(true), mcpserver.WithHooks(hooks))
	opts = append(opts, p.sharedToolFilterOptions()...)

	var tools []mcpserver.ServerTool
	switch rung {
	case autoroute.DirectFull, autoroute.DirectDeferred:
		mode := config.DirectToolResponseModeFull
		if rung == autoroute.DirectDeferred {
			mode = config.DirectToolResponseModeDeferred
		}
		rendered, _ := p.renderDirectCatalog(cat.renderCopy(mode))
		tools = append(p.withDirectBuiltins(rendered), p.buildCodeExecutionTool()...)
		opts = append(opts, p.directToolFilterOptions()...)
	default:
		for _, st := range p.callToolServer.ListTools() {
			tools = append(tools, *st)
		}
	}

	srv := mcpserver.NewMCPServer("mcpproxy-go", mcpServerVersion(), opts...)
	srv.SetTools(tools...)
	switch resp := srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":"auto-routing","method":"tools/list"}`)).(type) {
	case mcp.JSONRPCResponse:
		switch result := resp.Result.(type) {
		case *mcp.ListToolsResult:
			return result, nil
		case mcp.ListToolsResult:
			return &result, nil
		default:
			return nil, fmt.Errorf("unexpected tools/list result %T", result)
		}
	case mcp.JSONRPCError:
		return nil, fmt.Errorf("tools/list refused: %s", resp.Error.Message)
	default:
		return nil, fmt.Errorf("unexpected tools/list response %T", resp)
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
// listed, and can find, on the candidate surface.
func (r *autoRouter) countTools(c *autoroute.Candidate, cfg *config.Config, caller autoCaller, cat *directCatalog, listed []mcp.Tool) error {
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
	c.DiscoverableTools, c.DiscoverableServers = autoroute.Int(tools), autoroute.Int(len(seen))
	return nil
}

func (r *autoRouter) snapshot() autoroute.Snapshot { return r.tracker.Snapshot() }

// AutoRouting returns the auto-routing verdicts, nil when auto is not served.
func (s *Server) AutoRouting() *autoroute.Status {
	if s.mcpProxy == nil || s.mcpProxy.autoRouting == nil {
		return nil
	}
	status := &autoroute.Status{
		BudgetTokens: s.mcpProxy.currentConfig().EffectiveContextBudgetTokens(),
		State:        autoroute.StateDecided,
		Snapshot:     s.mcpProxy.autoRouting.snapshot(),
	}
	if len(status.Latest) == 0 && len(status.Recent) == 0 {
		status.State = autoroute.StateNoSession
	}
	return status
}
