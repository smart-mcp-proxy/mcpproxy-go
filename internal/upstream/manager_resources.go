package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 139 FR-011 totals across all servers (per-server caps live in core).
// Variables only so tests can lower them.
var (
	maxAggregatedResources         = 2000
	maxAggregatedResourceTemplates = 500
)

// ErrResourceServerUnavailable wraps the ReadResource refusals that depend on
// the server's admin state (unknown, disabled, quarantined), so the client
// surface can answer them as "resource not found" (Spec 139 FR-015).
var ErrResourceServerUnavailable = errors.New("resource server unavailable")

// MaxAggregatedResources and MaxAggregatedResourceTemplates report the
// total caps, so callers can tell a cut listing.
func MaxAggregatedResources() int         { return maxAggregatedResources }
func MaxAggregatedResourceTemplates() int { return maxAggregatedResourceTemplates }

// ServerResource is one upstream resource and the server that lists it. The
// URI is the server's own.
type ServerResource struct {
	Server   string
	Resource mcp.Resource
}

// ServerResourceTemplate is one upstream resource template and its server.
type ServerResourceTemplate struct {
	Server   string
	Template mcp.ResourceTemplate
}

// eligibleClient is one server that may contribute resources now.
type eligibleClient struct {
	name   string
	client *managed.Client
}

// resourceEligibleClients returns the clients that may contribute resources
// now: enabled, not quarantined, connected and offering resources (announcing
// the capability, not opted out, not announcing skills) (FR-003, FR-017).
// Sorted by name so the total cap drops the same entries on every refresh.
func (m *Manager) resourceEligibleClients() []eligibleClient {
	m.mu.RLock()
	out := make([]eligibleClient, 0, len(m.clients))
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		cfg := c.GetConfig()
		if cfg == nil || !cfg.Enabled || cfg.Quarantined || !c.SupportsResources() {
			continue
		}
		out = append(out, eligibleClient{name: cfg.Name, client: c})
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// resourceListTimeout bounds one server's listing in a refresh, so one slow
// server cannot use up the time of the others; resourceListParallel bounds
// how many servers are listed at once. maxAggregatedListingBytes bounds the
// listing metadata a refresh retains across all servers (each server's own
// listing is bounded by core.MaxResourceListRetainedBytes).
const (
	resourceListTimeout  = 10 * time.Second
	resourceListParallel = 4
)

var maxAggregatedListingBytes = 16 << 20

// listOutcome is one server's listing: the items kept and whether they are
// the server's whole listing.
type listOutcome[T any] struct {
	items    []T
	complete bool
	stamp    ResourceStamp
	ok       bool // the listing succeeded (possibly incomplete)
}

// ResourceStamp identifies what a listing was read from: the client, its
// connection epoch and its session generation. Two listings with equal stamps
// describe one session of one connection.
type ResourceStamp struct {
	client  *managed.Client
	epoch   int64
	session uint64
}

// listEach calls list for every eligible server, at most resourceListParallel
// at a time, each under its own deadline. A server that fails or times out is
// logged and left out. Each result reserves its size from the refresh-wide
// byte budget as it arrives, and a result that does not fit is dropped then
// (its server reported incomplete), so completed results cannot pile up past
// the budget. listEach returns when every listing has finished or ctx is
// done, whichever is first: a listing still running then (session recovery
// can outlast its deadline) is abandoned and its result discarded.
func listEach[T any](ctx context.Context, m *Manager, clients []eligibleClient, what string,
	list func(context.Context, *managed.Client) ([]T, managed.StampedListing, error), size func(T) int,
) []listOutcome[T] {
	out := make([]listOutcome[T], len(clients))
	var mu sync.Mutex
	closed := false
	budget := maxAggregatedListingBytes
	sem := make(chan struct{}, resourceListParallel)
	var wg sync.WaitGroup
	for i, e := range clients {
		wg.Add(1)
		go func(i int, name string, c *managed.Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			sctx, cancel := context.WithTimeout(ctx, resourceListTimeout)
			defer cancel()
			// The server may be disabled, quarantined, opted out or replaced
			// while its listing waits or pages: it is checked again before
			// session recovery and before every page.
			admit := resourceAdmissionFrom(ctx)
			live := func() error {
				if err := m.resourceListLive(name, c); err != nil {
					return err
				}
				if admit != nil {
					return admit(name)
				}
				return nil
			}
			// Nothing is sent to a server the caller's own admission refuses
			// (Spec 139 FR-003: a server with skill history is not asked).
			if err := live(); err != nil {
				return
			}
			sctx = core.WithResourceSendCheck(sctx, live)
			items, listing, err := list(sctx, c)
			if err != nil {
				m.logger.Warn("Failed to list "+what+" from server", zap.String("server", name), zap.Error(err))
				return
			}
			n := 0
			for _, it := range items {
				n += size(it)
			}
			mu.Lock()
			defer mu.Unlock()
			if closed {
				return
			}
			if n > budget {
				m.logger.Warn("aggregated upstream "+what+" exceeded the listing byte budget; server's listing dropped",
					zap.String("server", name), zap.Int("budget_bytes", maxAggregatedListingBytes))
				out[i] = listOutcome[T]{ok: true}
				return
			}
			budget -= n
			out[i] = listOutcome[T]{items: items, complete: listing.Complete, ok: true,
				stamp: ResourceStamp{client: c, epoch: listing.Epoch, session: listing.Session}}
		}(i, e.name, e.client)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	mu.Lock()
	closed = true
	res := append([]listOutcome[T](nil), out...)
	mu.Unlock()
	return res
}

// ResourceInventory is one refresh's listing of every eligible server.
// Complete names the servers whose whole listing is in Resources (or
// Templates): one that failed, stopped at a limit or was cut by the total
// cap or the byte budget is absent. Listed names every server whose listing
// succeeded, complete or not, and Stamp what each was read from.
type ResourceInventory struct {
	Resources []ServerResource
	Templates []ServerResourceTemplate
	Complete  map[string]bool
	Listed    map[string]bool
	Stamp     map[string]ResourceStamp
}

// resourceListLive is the check a listing runs before session recovery and
// before every page: the server is still registered with this client,
// enabled, not quarantined and not opted out.
func (m *Manager) resourceListLive(name string, c *managed.Client) error {
	cur, err := m.resourceClient(name)
	if err != nil {
		return err
	}
	if cur != c {
		return fmt.Errorf("server %s was replaced: %w", name, ErrResourceServerUnavailable)
	}
	return nil
}

func metadataSize(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// ListResources aggregates the resources of every eligible server. Entries
// past the total cap are not kept (only counted), and their server is then
// not complete. A sleeping server contributes its retained listing (Spec 144
// FR-014/FR-016).
func (m *Manager) ListResources(ctx context.Context) (ResourceInventory, error) {
	clients := m.resourceEligibleClients()
	per := listEach(ctx, m, clients, "resources", func(c context.Context, mc *managed.Client) ([]mcp.Resource, managed.StampedListing, error) {
		return mc.ListResources(c)
	}, func(r mcp.Resource) int { return metadataSize(r) })
	inv := ResourceInventory{Complete: map[string]bool{}, Listed: map[string]bool{}, Stamp: map[string]ResourceStamp{}}
	dropped := 0
	for i, o := range per {
		if !o.ok {
			continue
		}
		name := clients[i].name
		m.retainResourceListing(name, o.items, nil, o.stamp, o.complete)
		inv.Listed[name] = true
		inv.Stamp[name] = o.stamp
		complete := o.complete
		for _, r := range o.items {
			if len(inv.Resources) >= maxAggregatedResources {
				dropped++
				complete = false
				continue
			}
			inv.Resources = append(inv.Resources, ServerResource{Server: name, Resource: r})
		}
		if complete {
			inv.Complete[name] = true
		}
	}
	m.appendRetainedResources(&inv, false)
	if dropped > 0 {
		m.logger.Warn("aggregated upstream resource count exceeded cap; extra resources dropped",
			zap.Int("cap", maxAggregatedResources), zap.Int("dropped", dropped))
	}
	return inv, nil
}

// ListResourceTemplates aggregates the templates of every eligible server.
// A sleeping server contributes its retained templates (Spec 144 FR-014).
func (m *Manager) ListResourceTemplates(ctx context.Context) (ResourceInventory, error) {
	clients := m.resourceEligibleClients()
	per := listEach(ctx, m, clients, "resource templates", func(c context.Context, mc *managed.Client) ([]mcp.ResourceTemplate, managed.StampedListing, error) {
		return mc.ListResourceTemplates(c)
	}, func(t mcp.ResourceTemplate) int { return metadataSize(t) })
	inv := ResourceInventory{Complete: map[string]bool{}, Listed: map[string]bool{}, Stamp: map[string]ResourceStamp{}}
	dropped := 0
	for i, o := range per {
		if !o.ok {
			continue
		}
		name := clients[i].name
		m.retainResourceListing(name, nil, o.items, o.stamp, o.complete)
		inv.Listed[name] = true
		inv.Stamp[name] = o.stamp
		complete := o.complete
		for _, t := range o.items {
			if len(inv.Templates) >= maxAggregatedResourceTemplates {
				dropped++
				complete = false
				continue
			}
			inv.Templates = append(inv.Templates, ServerResourceTemplate{Server: name, Template: t})
		}
		if complete {
			inv.Complete[name] = true
		}
	}
	m.appendRetainedResources(&inv, true)
	if dropped > 0 {
		m.logger.Warn("aggregated upstream resource template count exceeded cap; extra templates dropped",
			zap.Int("cap", maxAggregatedResourceTemplates), zap.Int("dropped", dropped))
	}
	return inv, nil
}

// retainResourceListing stores one server's successful listing for its next
// sleep window. In memory only: a restart re-lists every server at its first
// start. The two halves keep their own completeness: a resources refresh does
// not erase the retained templates and the reverse, and each half's Complete
// stays truthful.
func (m *Manager) retainResourceListing(serverName string, resources []mcp.Resource, templates []mcp.ResourceTemplate, stamp ResourceStamp, complete bool) {
	m.retainedResourcesMu.Lock()
	defer m.retainedResourcesMu.Unlock()
	if m.retainedResourceStamps == nil {
		m.retainedResourceStamps = make(map[string]ResourceStamp)
		m.retainedResources = make(map[string][]mcp.Resource)
		m.retainedResourceTemplates = make(map[string][]mcp.ResourceTemplate)
		m.retainedResourceComplete = make(map[string]bool)
		m.retainedResourceTemplateComplete = make(map[string]bool)
	}
	if resources != nil {
		m.retainedResources[serverName] = append([]mcp.Resource(nil), resources...)
		m.retainedResourceComplete[serverName] = complete
	} else {
		m.retainedResourceTemplates[serverName] = append([]mcp.ResourceTemplate(nil), templates...)
		m.retainedResourceTemplateComplete[serverName] = complete
	}
	m.retainedResourceStamps[serverName] = stamp
}

// appendRetainedResources adds the retained listing of every sleeping server
// to inv, filtered by the current config (enabled, not quarantined,
// expose_resources), so a sleep does not make its entries disappear from the
// aggregate and a config change applies to them at once (Spec 144 FR-016).
func (m *Manager) appendRetainedResources(inv *ResourceInventory, templates bool) {
	isSleeping := m.sleepingCheckerSnapshot()
	if isSleeping == nil {
		return
	}
	m.mu.RLock()
	var names []string
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		cfg := c.GetConfig()
		if cfg == nil || !cfg.Enabled || cfg.Quarantined {
			continue
		}
		if cfg.ExposeResources != nil && !*cfg.ExposeResources {
			continue
		}
		// A connected client is awake whatever the retained marker still
		// says (it is cleared at the connect edge): its fresh listing owns
		// the stamp and must not be overwritten by the retained one.
		if c.IsConnected() {
			continue
		}
		if isSleeping(cfg.Name) {
			names = append(names, cfg.Name)
		}
	}
	m.mu.RUnlock()

	for _, name := range names {
		m.retainedResourcesMu.Lock()
		stamp, ok := m.retainedResourceStamps[name]
		complete := m.retainedResourceComplete[name]
		resources := append([]mcp.Resource(nil), m.retainedResources[name]...)
		tmpls := append([]mcp.ResourceTemplate(nil), m.retainedResourceTemplates[name]...)
		if templates {
			complete = m.retainedResourceTemplateComplete[name]
		}
		m.retainedResourcesMu.Unlock()
		if !ok {
			continue
		}
		inv.Listed[name] = true
		inv.Stamp[name] = stamp
		if templates {
			for _, t := range tmpls {
				if len(inv.Templates) >= maxAggregatedResourceTemplates {
					complete = false
					break
				}
				inv.Templates = append(inv.Templates, ServerResourceTemplate{Server: name, Template: t})
			}
		} else {
			for _, r := range resources {
				if len(inv.Resources) >= maxAggregatedResources {
					complete = false
					break
				}
				inv.Resources = append(inv.Resources, ServerResource{Server: name, Resource: r})
			}
		}
		if complete {
			inv.Complete[name] = true
		}
	}
}

// CurrentResourceStamp reports what a listing of the named server would be
// read from now. ok is false when the server has no eligible client. A
// sleeping server reports the stamp of its retained listing, which is what the
// aggregate publishes for it (Spec 144 FR-016) -- unless its client is already
// connected again: the retained marker is cleared at the connect edge, and a
// connected client is awake whatever the marker still says, so a wake that
// just completed reports its new connection, never the session it slept on.
func (m *Manager) CurrentResourceStamp(serverName string) (ResourceStamp, bool) {
	if m.serverIsSleeping(serverName) {
		if c, _ := m.clientByServerName(serverName); c != nil && c.IsConnected() {
			return ResourceStamp{client: c, epoch: c.ConnectionEpoch(), session: c.SessionGeneration()}, true
		}
		m.retainedResourcesMu.Lock()
		stamp, ok := m.retainedResourceStamps[serverName]
		m.retainedResourcesMu.Unlock()
		if ok {
			return stamp, true
		}
	}
	c, err := m.resourceClient(serverName)
	if err != nil || c == nil {
		return ResourceStamp{}, false
	}
	return ResourceStamp{client: c, epoch: c.ConnectionEpoch(), session: c.SessionGeneration()}, true
}

// ServerOffersResources reports whether the named server is enabled, not
// quarantined, not opted out with expose_resources:false, connected and
// announcing the resources capability. A sleeping server reports the
// capability of its retained listing: it stays addressable for listings and
// for the pre-wake check, while a read still wakes it (Spec 144 FR-016,
// FR-018).
func (m *Manager) ServerOffersResources(serverName string) bool {
	if m.serverIsSleeping(serverName) {
		m.retainedResourcesMu.Lock()
		_, ok := m.retainedResourceStamps[serverName]
		m.retainedResourcesMu.Unlock()
		return ok
	}
	c, _ := m.resourceClient(serverName)
	return c != nil && c.SupportsResources()
}

// resourceClient finds the named server's client and applies the admin-state
// and opt-out guards. Every refusal wraps ErrResourceServerUnavailable.
func (m *Manager) resourceClient(serverName string) (*managed.Client, error) {
	var target *managed.Client
	var targetCfg *config.ServerConfig
	m.mu.RLock()
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		if cfg := c.GetConfig(); cfg != nil && cfg.Name == serverName {
			target, targetCfg = c, cfg
			break
		}
	}
	m.mu.RUnlock()
	switch {
	case target == nil:
		return nil, fmt.Errorf("no client found for server: %s: %w", serverName, ErrResourceServerUnavailable)
	case !targetCfg.Enabled:
		return nil, fmt.Errorf("client for server %s is disabled: %w", serverName, ErrResourceServerUnavailable)
	case targetCfg.Quarantined:
		return nil, fmt.Errorf("server %s is quarantined: %w", serverName, ErrResourceServerUnavailable)
	case targetCfg.ExposeResources != nil && !*targetCfg.ExposeResources:
		return nil, fmt.Errorf("server %s does not expose resources: %w", serverName, ErrResourceServerUnavailable)
	case !target.IsConnected():
		return nil, fmt.Errorf("server %s is not connected: %w", serverName, ErrResourceServerUnavailable)
	}
	return target, nil
}

// ReadResource reads uri from the named server. The server must exist, be
// enabled, not quarantined, not opted out and connected; a sleeping server is
// woken first through the one wake flight (independent of reconnect_on_use),
// while a server down for any other reason is not reconnected for a resource
// read, because its announced capabilities (a skills server is never read) are
// unknown until it is. Every such refusal wraps ErrResourceServerUnavailable.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*mcp.ReadResourceResult, error) {
	if client, _ := m.clientByServerName(serverName); client != nil &&
		(m.serverIsSleeping(serverName) || client.IsWakeInFlight()) &&
		wakeEligible(client.GetConfig(), client.IsUserLoggedOut(), client.NeedsSignIn()) {
		lease, woke, wakeErr := m.WakeLeaseIfSleeping(ctx, serverName, uri)
		if woke && wakeErr == nil && client.IsConnected() {
			// Spec 144 FR-018/FR-020: after the wake the address must still
			// be offered by the fresh listing before anything is read. Every
			// caller runs its own re-check; only the initiating route releases
			// the flight (the lease is a no-op for a joiner).
			recheckErr := m.recheckResourceAfterWake(ctx, client, serverName, uri)
			lease.Complete()
			if recheckErr != nil {
				return nil, recheckErr
			}
		} else {
			// A failed wake falls through: resourceClient answers the
			// established unavailable refusal for a still-disconnected server.
			lease.Complete()
		}
	}
	target, err := m.resourceClient(serverName)
	if err != nil {
		return nil, err
	}
	return target.ReadResource(ctx, uri)
}

// recheckResourceAfterWake re-lists the woken connection and confirms uri is
// still offered, exactly or through a template, before the read is sent. The
// retained listing is listing-only and never certifies a dispatch (Spec 144
// FR-016, FR-020).
func (m *Manager) recheckResourceAfterWake(ctx context.Context, client *managed.Client, serverName, uri string) error {
	recheckCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resources, _, err := client.ListResources(recheckCtx)
	if err != nil {
		return fmt.Errorf("server '%s' woke but its resource list could not be re-read; refusing the retained address: %w", serverName, err)
	}
	for _, r := range resources {
		if r.URI == uri {
			return nil
		}
	}
	templates, _, err := client.ListResourceTemplates(recheckCtx)
	if err != nil {
		return fmt.Errorf("server '%s' woke but its resource template list could not be re-read; refusing the retained address: %w", serverName, err)
	}
	for _, t := range templates {
		if t.URITemplate != nil && t.URITemplate.Template != nil && t.URITemplate.Match(uri) != nil {
			return nil
		}
	}
	return fmt.Errorf("resource '%s' is no longer offered by server '%s' after the wake; refusing to read it", uri, serverName)
}

// joinWakeConnect awaits the wake in flight (returning its stored failure, if
// any) and joins a connect still in progress, returning the connection epoch
// the wake or connect opened.
func (m *Manager) joinWakeConnect(ctx context.Context, client *managed.Client, serverName string) (int64, error) {
	var epoch int64
	if flightEpoch, joined, ferr := client.JoinWakeFlight(ctx); joined {
		if ferr != nil {
			return 0, ferr
		}
		epoch = flightEpoch
	}
	if client.IsConnected() {
		if epoch == 0 {
			epoch = client.ObservedConnectionEpoch()
		}
		return epoch, nil
	}
	// TryReconnectSyncEpoch waits for a live connect instead of refusing
	// "currently connecting", and shares its epoch.
	e, err := client.TryReconnectSyncEpoch(ctx)
	if err != nil {
		return 0, err
	}
	if epoch == 0 {
		epoch = e
	}
	if !client.IsConnected() {
		return 0, fmt.Errorf("server '%s' did not connect", serverName)
	}
	if epoch == 0 {
		epoch = client.ObservedConnectionEpoch()
	}
	return epoch, nil
}

// JoinWakeTool joins an in-flight wake of serverName and applies the same
// post-wake release rule as WakeToolIfSleeping: the wake flight is awaited
// (its stored failure returned), a connect still in progress is joined, and
// the called tool is re-listed and compared with the approval record captured
// before the wake. The front door uses it when the retained sleep marker no
// longer admits a wake (a concurrent wake owns the connect, or the connect
// edge cleared the marker) but the caller still shares that wake instead of
// being refused: a joiner must never dispatch a tool that changed while the
// server slept under its old approval. It returns the connection epoch the
// wake opened.
func (m *Manager) JoinWakeTool(ctx context.Context, serverName, toolName string, approval *storage.ToolApprovalRecord) (int64, error) {
	client, _ := m.clientByServerName(serverName)
	if client == nil {
		return 0, fmt.Errorf("server '%s' has no client to join", serverName)
	}
	epoch, err := m.joinWakeConnect(ctx, client, serverName)
	if err != nil {
		return 0, err
	}
	if err := m.recheckToolAfterWake(ctx, serverName, toolName, approval); err != nil {
		return 0, err
	}
	return epoch, nil
}

// SetSessionReinitializedCallback sets the callback invoked after an
// upstream's session was re-initialized in place (Spec 139: the resource
// inventory of the old session no longer applies). It is applied to existing
// clients and to all clients created later.
func (m *Manager) SetSessionReinitializedCallback(callback func(serverName string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionReinitializedCallback = callback
	for _, client := range m.clients {
		if client != nil {
			client.SetSessionReinitializedCallback(callback)
		}
	}
}

// SetResourcesChangedCallback sets the callback for an upstream
// notifications/resources/list_changed (Spec 139 FR-025). It is applied to
// existing clients and to all clients created later.
func (m *Manager) SetResourcesChangedCallback(callback func(serverName string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resourcesChangedCallback = callback
	for _, client := range m.clients {
		if client != nil {
			client.SetResourcesChangedCallback(callback)
		}
	}
}

// SetSkillsAnnouncedHook sets the hook every client runs synchronously on a
// handshake that announces the skills extension, before that handshake is
// published (Spec 139 FR-017). It is applied to existing clients and to all
// clients created later; it must not call back into the manager.
func (m *Manager) SetSkillsAnnouncedHook(hook func(serverName string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.skillsAnnouncedHook = hook
	for _, client := range m.clients {
		if client != nil {
			client.SetSkillsAnnouncedHook(hook)
		}
	}
}

// SetInstructionsHook sets the hook every client runs on a successful
// handshake with its instructions and itself as the source (Spec 146 FR-001).
// It is applied to existing clients and to all clients created later; it
// must not block or call back into the manager.
func (m *Manager) SetInstructionsHook(hook func(serverName, instructions string, source *managed.Client)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instructionsHook = hook
	for _, client := range m.clients {
		if client != nil {
			client.SetInstructionsHook(hook)
		}
	}
}

type resourceAdmissionKey struct{}

// WithResourceAdmission adds the caller's own per-server admission to the
// listings run under ctx: a server it refuses is not asked at all, and it
// runs again with the manager's own checks before session recovery and
// before every page.
func WithResourceAdmission(ctx context.Context, admit func(server string) error) context.Context {
	return context.WithValue(ctx, resourceAdmissionKey{}, admit)
}

func resourceAdmissionFrom(ctx context.Context) func(string) error {
	f, _ := ctx.Value(resourceAdmissionKey{}).(func(string) error)
	return f
}
