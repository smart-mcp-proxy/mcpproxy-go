package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// Spec 139: upstream resources and resource templates on the aggregated
// surfaces (/mcp in every routing mode). The design follows the aggregated
// prompts path: RefreshResources builds one snapshot from the upstream
// manager and registers it on every routing-mode server, with handlers that
// know their server by construction; the after-list hooks
// (mcp_resources_scope.go) filter the list per caller; every handler re-checks
// reach at read time. Addresses are "mcpproxy://upstream/<server>/<uri>"
// (internal/resourceaddr), so ownership is part of the address.

// resourceAggregation is the state RefreshResources maintains.
type resourceAggregation struct {
	// refreshMu serialises refreshes, so two snapshots never interleave
	// their SDK registrations.
	refreshMu sync.Mutex
	// publishMu orders publications against list answers: a list holds it
	// shared while it computes its view and registers its listener, a
	// rebuild holds it while it publishes a generation. So a list answers
	// either the old generation (and its listener is then told about the
	// new one) or the new one, never old after its own notification.
	publishMu sync.RWMutex

	mu sync.RWMutex
	// registered: resources were registered on the routing-mode servers at
	// least once, so switching the feature off must clear them. everExposed
	// stays set once they were: such an instance keeps the capability after a
	// hot off, so a client that lists on it then is still a listener.
	registered  bool
	everExposed bool
	// exact holds, per server, the original URIs of the published generation's
	// exact resources; templates holds, per server, the upstream templates
	// it publishes (by their upstream pattern) and prefixedTemplates the
	// namespaced patterns of those, as listed. stamp is what each server's
	// listing was read from: nothing of the server (entry, template or the
	// whole-listing exception) is offered once it is on another connection or
	// session, until a refresh lists that one. complete names the servers
	// whose resource listing was whole. Every list and read is checked against
	// them when it runs, so a handler or list result the SDK took from an
	// earlier generation serves only what the current one still offers.
	exact             map[string]map[string]struct{}
	complete          map[string]bool
	templates         map[string]map[string]*mcp.URITemplate
	prefixedTemplates map[string]string
	stamp             map[string]upstream.ResourceStamp
	// entries and templateEntries are the generation's own list entries by
	// namespaced address / pattern: a list result is answered with these,
	// never with what the SDK registry held when the list was taken, so its
	// metadata always comes from the generation it was checked against.
	entries         map[string]mcp.Resource
	templateEntries map[string]mcp.ResourceTemplate
	// rawTemplateEntries holds, per server, the generation's template entries
	// by their upstream pattern, as the upstream listed them: what
	// /mcp/s/<server> lists (FR-008, FR-031).
	rawTemplateEntries map[string]map[string]mcp.ResourceTemplate
	// digests caches the digest of each list entry of the published
	// generation (viewFingerprints); replaced at every publication.
	digestMu sync.Mutex
	digests  map[string][32]byte
	// seq counts published generations (an off-clear included), so a list
	// that computed its view from an older one never overwrites what a
	// listener was last told about a newer one (mcp_resources_listeners.go).
	seq uint64
	// withheld holds, per server, the original URIs the metadata scan
	// dropped. A read of one of them is refused, through a template too
	// (FR-013).
	withheld map[string]map[string]struct{}
	// withheldTemplates holds, per server, the upstream templates the scan
	// dropped; an address one of them matches is refused even when another
	// template of the server also matches it.
	withheldTemplates map[string][]*mcp.URITemplate

	// pending/running make RequestResourcesRefresh single-flight: one worker
	// rebuilds, and any request that arrives meanwhile makes it rebuild once
	// more afterwards.
	flightMu sync.Mutex
	running  bool
	pending  bool
	// closed: the server is shutting down; no rebuild starts any more
	// (StopResourceRefreshes). workers tracks the running rebuild worker,
	// life bounds every listing a rebuild starts.
	closed   bool
	workers  sync.WaitGroup
	lifeOnce sync.Once
	life     context.Context
	lifeStop context.CancelFunc

	// detector is the live secret detector of the output policy
	// (mcp_resources_output.go).
	detector resourceDetectorCache
}

func (a *resourceAggregation) withheldLocked(server, uri string) bool {
	if _, ok := a.withheld[server][uri]; ok {
		return true
	}
	for _, t := range a.withheldTemplates[server] {
		if t != nil && t.Template != nil && t.Match(uri) != nil {
			return true
		}
	}
	return false
}

// currentLocked reports whether the published generation's listing of
// server was read from cur, the connection and session it is on now.
func (a *resourceAggregation) currentLocked(server string, cur upstream.ResourceStamp) bool {
	st, ok := a.stamp[server]
	return ok && st == cur
}

// stale reports whether the published generation listed server from another
// connection or session than cur.
func (a *resourceAggregation) stale(server string, cur upstream.ResourceStamp) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	st, ok := a.stamp[server]
	return ok && st != cur
}

// offers reports whether the published generation offers uri of server:
// through an exact registration (tmpl empty) or through the upstream template
// tmpl, which must still be published and match uri. A withheld address is
// never offered, and nothing is offered once the server is on another
// session than the one the generation listed (cur). Everything is read from
// one generation, under one lock.
func (a *resourceAggregation) offers(server, uri, tmpl string, cur upstream.ResourceStamp) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) || a.withheldLocked(server, uri) {
		return false
	}
	if tmpl != "" {
		t := a.templates[server][tmpl]
		return t != nil && t.Template != nil && t.Match(uri) != nil
	}
	_, ok := a.exact[server][uri]
	return ok
}

// admitsResult reports, from one generation under one lock, whether a read
// of uri (through the upstream template tmpl, "" for exact) may answer with
// the given item URIs: the address is offered and every other item is
// admissible as an extra item (offersItemLocked), none a skill address, all
// while server is still on cur.
func (a *resourceAggregation) admitsResult(server, uri, tmpl string, items []string, cur upstream.ResourceStamp) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) || a.withheldLocked(server, uri) || resourceaddr.IsSkillAddress(uri) {
		return false
	}
	if tmpl != "" {
		t := a.templates[server][tmpl]
		if t == nil || t.Template == nil || t.Match(uri) == nil {
			return false
		}
	} else if _, ok := a.exact[server][uri]; !ok {
		return false
	}
	for _, item := range items {
		if item != uri && (resourceaddr.IsSkillAddress(item) || !a.offersItemLocked(server, item)) {
			return false
		}
	}
	return true
}

// offersItemLocked is offersItem without the stamp check; the caller holds
// a.mu and has checked the stamp.
func (a *resourceAggregation) offersItemLocked(server, uri string) bool {
	if a.withheldLocked(server, uri) {
		return false
	}
	if _, ok := a.exact[server][uri]; ok || a.complete[server] {
		return true
	}
	for _, t := range a.templates[server] {
		if t != nil && t.Template != nil && t.Match(uri) != nil {
			return true
		}
	}
	return false
}

// listedResource is the generation's list entry for the namespaced address
// prefixed (server's uri), when the generation still offers it exactly and
// server is still on cur.
func (a *resourceAggregation) listedResource(prefixed, server, uri string, cur upstream.ResourceStamp) (mcp.Resource, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) || a.withheldLocked(server, uri) {
		return mcp.Resource{}, false
	}
	if _, ok := a.exact[server][uri]; !ok {
		return mcp.Resource{}, false
	}
	e, ok := a.entries[prefixed]
	return e, ok
}

// listedTemplate is the generation's list entry for the namespaced pattern
// prefixed and the server that owns it, when that server is still on the
// session the generation listed (stampOf gives its current one).
func (a *resourceAggregation) listedTemplate(prefixed string, stampOf func(string) (upstream.ResourceStamp, bool)) (mcp.ResourceTemplate, string, bool) {
	a.mu.RLock()
	server, ok := a.prefixedTemplates[prefixed]
	st, stOK := a.stamp[server]
	e, eOK := a.templateEntries[prefixed]
	a.mu.RUnlock()
	if !ok || !stOK || !eOK {
		return mcp.ResourceTemplate{}, "", false
	}
	cur, ok := stampOf(server)
	return e, server, ok && cur == st
}

// currentResourceStamp is the connection and session server is on now.
func (p *MCPProxyServer) currentResourceStamp(server string) (upstream.ResourceStamp, bool) {
	if p.upstreamManager == nil {
		return upstream.ResourceStamp{}, false
	}
	return p.upstreamManager.CurrentResourceStamp(server)
}

// routingModeServers are the client-facing instances of the aggregated
// surfaces. /mcp/s/<server> is not one of them.
func (p *MCPProxyServer) routingModeServers() []*mcpserver.MCPServer {
	var out []*mcpserver.MCPServer
	for _, srv := range []*mcpserver.MCPServer{p.server, p.directServer, p.codeExecServer, p.callToolServer} {
		if srv != nil {
			out = append(out, srv)
		}
	}
	return out
}

// resourcesEnabled reads the LIVE switch.
func (p *MCPProxyServer) resourcesEnabled() bool {
	cfg := p.currentConfig()
	return cfg != nil && cfg.AggregateUpstreamResources
}

// announceResourcesCapability registers an empty resource set on every
// routing-mode server when the feature is on at construction, so the
// resources capability is in the handshake of the first client (the SDK
// registers it implicitly on the first SetResources). With the feature off
// nothing is registered and the handshake is unchanged (FR-004).
func (p *MCPProxyServer) announceResourcesCapability() {
	if !p.resourcesEnabled() {
		return
	}
	p.resourceAgg.refreshMu.Lock()
	defer p.resourceAgg.refreshMu.Unlock()
	for _, srv := range p.routingModeServers() {
		srv.SetResources()
		srv.SetResourceTemplates()
	}
	p.resourceAgg.mu.Lock()
	p.resourceAgg.registered = true
	p.resourceAgg.everExposed = true
	p.resourceAgg.mu.Unlock()
}

// RequestResourcesRefresh runs RefreshResources in the background, so the
// event listener that calls it is never held by upstream listings. Requests
// that arrive while a rebuild runs are coalesced into one more rebuild.
func (p *MCPProxyServer) RequestResourcesRefresh() {
	agg := &p.resourceAgg
	agg.flightMu.Lock()
	if agg.closed {
		agg.flightMu.Unlock()
		return
	}
	if agg.running {
		agg.pending = true
		agg.flightMu.Unlock()
		return
	}
	agg.running = true
	agg.workers.Add(1)
	agg.flightMu.Unlock()
	go func() {
		defer agg.workers.Done()
		for {
			p.RefreshResources()
			agg.flightMu.Lock()
			if !agg.pending || agg.closed {
				agg.running = false
				agg.flightMu.Unlock()
				return
			}
			agg.pending = false
			agg.flightMu.Unlock()
		}
	}()
}

// resetDigests drops the entry digests of the previous generation.
func (a *resourceAggregation) resetDigests() {
	a.digestMu.Lock()
	a.digests = nil
	a.digestMu.Unlock()
}

// lifeContext is the parent of every listing a rebuild starts; it ends when
// the server shuts down.
func (a *resourceAggregation) lifeContext() context.Context {
	a.lifeOnce.Do(func() { a.life, a.lifeStop = context.WithCancel(context.Background()) })
	return a.life
}

// StopResourceRefreshes is the shutdown boundary of the rebuild worker: no
// rebuild starts any more, a queued one is dropped, the listings of a running
// one are cancelled, and the worker is joined (bounded by timeout).
func (p *MCPProxyServer) StopResourceRefreshes(timeout time.Duration) {
	agg := &p.resourceAgg
	agg.flightMu.Lock()
	agg.closed = true
	agg.pending = false
	agg.flightMu.Unlock()
	agg.lifeContext()
	agg.lifeStop()
	done := make(chan struct{})
	go func() {
		agg.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		if p.logger != nil {
			p.logger.Warn("upstream resource rebuild did not stop in time")
		}
	}
}

// RefreshResources rebuilds the aggregated resource and template set from the
// connected upstream servers (FR-012). With the feature off it clears what an
// earlier refresh registered and otherwise does nothing.
func (p *MCPProxyServer) RefreshResources() {
	p.resourceAgg.refreshMu.Lock()
	defer p.resourceAgg.refreshMu.Unlock()
	p.refreshResourcesLocked()
}

// ensureResourceStampFresh rebuilds the aggregated generation only when the
// published listing of server still belongs to another connection or session
// than the current one, or was never published. The stale check and the
// rebuild run under refreshMu, so the owner and the joiners of one wake
// coalesce into a single rebuild.
func (p *MCPProxyServer) ensureResourceStampFresh(server string) {
	agg := &p.resourceAgg
	agg.refreshMu.Lock()
	defer agg.refreshMu.Unlock()
	if cur, ok := p.currentResourceStamp(server); ok && !agg.stale(server, cur) {
		return
	}
	p.refreshResourcesLocked()
}

// refreshResourcesLocked is the rebuild body of RefreshResources; the caller
// holds resourceAgg.refreshMu.
func (p *MCPProxyServer) refreshResourcesLocked() {
	agg := &p.resourceAgg
	if !p.resourcesEnabled() || p.upstreamManager == nil {
		agg.publishMu.Lock()
		agg.mu.Lock()
		wasRegistered := agg.registered
		agg.registered = false
		agg.exact, agg.complete = nil, nil
		agg.templates, agg.prefixedTemplates, agg.stamp = nil, nil, nil
		agg.entries, agg.templateEntries, agg.rawTemplateEntries = nil, nil, nil
		agg.withheld, agg.withheldTemplates = nil, nil
		agg.resetDigests()
		agg.seq++
		agg.mu.Unlock()
		agg.publishMu.Unlock()
		if wasRegistered {
			for _, srv := range p.routingModeServers() {
				srv.SetResources()
				srv.SetResourceTemplates()
			}
		}
		// Every view is empty now: the listeners that saw resources are told
		// (FR-025; hot off keeps the capability, edge case "Feature switched
		// off at runtime").
		p.notifyResourceListeners()
		return
	}

	// A server with skill history stays out even when it no longer announces
	// the skills extension (FR-017): it is not asked for either listing (the
	// admission runs before the first request, before session recovery and
	// before every page), and anything it still contributes is dropped.
	// Only a positive answer is remembered for the rest of the refresh: a
	// server can announce skills while its listing runs (a recovery
	// re-initialize), so "no history" is asked again at every admission.
	var servedMu sync.Mutex
	servedSkills := map[string]bool{}
	excluded := func(server string) bool {
		servedMu.Lock()
		known := servedSkills[server]
		servedMu.Unlock()
		if known {
			return true
		}
		if !p.resourceServerServedSkills(server) {
			return false
		}
		servedMu.Lock()
		servedSkills[server] = true
		servedMu.Unlock()
		return true
	}
	admit := func(server string) error {
		if excluded(server) {
			return errResourceServerSkillHistory
		}
		return nil
	}

	// Each method has its own budget, so slow resource listings cannot leave
	// no time for the templates.
	ctx, cancel := context.WithTimeout(upstream.WithResourceAdmission(agg.lifeContext(), admit), 30*time.Second)
	inv, err := p.upstreamManager.ListResources(ctx)
	cancel()
	if err != nil {
		p.logger.Error("failed to list upstream resources for refresh", zap.Error(err))
		return
	}
	tctx, tcancel := context.WithTimeout(upstream.WithResourceAdmission(agg.lifeContext(), admit), 30*time.Second)
	tinv, err := p.upstreamManager.ListResourceTemplates(tctx)
	tcancel()
	if err != nil {
		p.logger.Error("failed to list upstream resource templates for refresh", zap.Error(err))
		return
	}
	// A shutdown that cancelled the listings leaves them cut short (the
	// manager returns what it had): such a rebuild publishes nothing.
	if agg.lifeContext().Err() != nil {
		return
	}

	keptResources := inv.Resources[:0:0]
	for _, sr := range inv.Resources {
		if !excluded(sr.Server) {
			keptResources = append(keptResources, sr)
		}
	}
	inv.Resources = keptResources
	keptTemplates := tinv.Templates[:0:0]
	for _, st := range tinv.Templates {
		if !excluded(st.Server) {
			keptTemplates = append(keptTemplates, st)
		}
	}
	tinv.Templates = keptTemplates

	// Every retained entry is scanned first, registered or not, so its deny
	// covers every other entry and template that reaches the same address
	// (deny wins, FR-013).
	withheld := map[string]map[string]struct{}{}
	withheldTemplates := map[string][]*mcp.URITemplate{}
	for _, sr := range inv.Resources {
		uri := sr.Resource.URI
		if uri == "" || resourceaddr.IsSkillAddress(uri) {
			continue
		}
		if p.resourceMetadataDangerous(sr.Server, uri, sr.Resource.Name, sr.Resource.Title, sr.Resource.Description) {
			if withheld[sr.Server] == nil {
				withheld[sr.Server] = map[string]struct{}{}
			}
			withheld[sr.Server][uri] = struct{}{}
		}
	}
	cleanTemplate := make([]bool, len(tinv.Templates))
	for i, st := range tinv.Templates {
		if st.Template.URITemplate == nil || st.Template.URITemplate.Template == nil {
			continue
		}
		raw := st.Template.URITemplate.Raw()
		if raw == "" {
			continue
		}
		// A pattern that can expand to a skill address is never published,
		// but it is scanned first: a dangerous one can also match ordinary
		// addresses, and its deny covers them (FR-013).
		if p.resourceMetadataDangerous(st.Server, raw, st.Template.Name, st.Template.Title, st.Template.Description) {
			withheldTemplates[st.Server] = append(withheldTemplates[st.Server], st.Template.URITemplate)
			continue
		}
		cleanTemplate[i] = !resourceaddr.IsSkillTemplate(raw)
	}
	isWithheld := func(server, uri string) bool {
		if _, ok := withheld[server][uri]; ok {
			return true
		}
		for _, t := range withheldTemplates[server] {
			if t.Match(uri) != nil {
				return true
			}
		}
		return false
	}
	// Deny wins only when every deny was seen: a dangerous duplicate or
	// template past a cut would otherwise leave the address it denies on
	// offer, and a template could reach an address nobody scanned. So a
	// server contributes anything (resources, templates, extra read items)
	// only when both of its listings are whole (no failure, no page, item or
	// byte limit, no total cap) and were read from the same session of the
	// same connection; otherwise it contributes nothing this generation.
	covered := func(server string) bool {
		rs, ok1 := inv.Stamp[server]
		ts, ok2 := tinv.Stamp[server]
		return !excluded(server) && inv.Complete[server] && tinv.Complete[server] && ok1 && ok2 && rs == ts
	}
	coveredMemo := map[string]bool{}
	for server := range inv.Listed {
		coveredMemo[server] = covered(server)
	}
	for server := range inv.Listed {
		if !coveredMemo[server] {
			p.logger.Warn("upstream resources left out: the server's listings are not whole or not from one session",
				zap.String("server", server))
		}
	}

	exact := map[string]map[string]struct{}{}
	entries := map[string]mcp.Resource{}
	resources := make([]mcpserver.ServerResource, 0, len(inv.Resources))
	for _, sr := range inv.Resources {
		uri := sr.Resource.URI
		if !coveredMemo[sr.Server] || uri == "" || resourceaddr.IsSkillAddress(uri) || isWithheld(sr.Server, uri) {
			continue
		}
		if !resourceaddr.ValidOriginal(uri) {
			p.logger.Debug("dropping upstream resource whose URI cannot be namespaced", zap.String("server", sr.Server))
			continue
		}
		if _, dup := exact[sr.Server][uri]; dup {
			continue
		}
		if exact[sr.Server] == nil {
			exact[sr.Server] = map[string]struct{}{}
		}
		exact[sr.Server][uri] = struct{}{}
		res := sr.Resource
		res.URI = resourceaddr.Encode(sr.Server, uri)
		entries[res.URI] = res
		resources = append(resources, mcpserver.ServerResource{
			Resource: res,
			Handler:  p.aggregatedResourceHandler(sr.Server, uri),
		})
	}

	published := map[string]map[string]*mcp.URITemplate{}
	prefixedSet := map[string]string{}
	templateEntries := map[string]mcp.ResourceTemplate{}
	rawTemplateEntries := map[string]map[string]mcp.ResourceTemplate{}
	templates := make([]mcpserver.ServerResourceTemplate, 0, len(tinv.Templates))
	for i, st := range tinv.Templates {
		if !cleanTemplate[i] || !coveredMemo[st.Server] {
			continue
		}
		raw := st.Template.URITemplate.Raw()
		if !resourceaddr.ValidTemplate(raw) {
			p.logger.Debug("dropping upstream resource template that cannot be namespaced", zap.String("server", st.Server))
			continue
		}
		prefixed, err := prefixedURITemplate(st.Server, raw)
		if err != nil {
			p.logger.Warn("dropping upstream resource template that is not a valid URI template",
				zap.String("server", st.Server), zap.Error(err))
			continue
		}
		if _, dup := published[st.Server][raw]; dup {
			continue
		}
		if published[st.Server] == nil {
			published[st.Server] = map[string]*mcp.URITemplate{}
		}
		published[st.Server][raw] = st.Template.URITemplate
		if rawTemplateEntries[st.Server] == nil {
			rawTemplateEntries[st.Server] = map[string]mcp.ResourceTemplate{}
		}
		rawTemplateEntries[st.Server][raw] = st.Template
		prefixedSet[prefixed.Raw()] = st.Server
		tmpl := st.Template
		tmpl.URITemplate = prefixed
		templateEntries[prefixed.Raw()] = tmpl
		templates = append(templates, mcpserver.ServerResourceTemplate{
			Template: tmpl,
			Handler:  p.aggregatedTemplateHandler(st.Server, raw),
		})
	}

	// The generation is published before the SDK registrations change: a
	// handler the SDK still holds from the previous generation is checked
	// against it when it runs (resourceAggregation.offers), so it serves
	// nothing the new generation withholds or no longer offers.
	complete := map[string]bool{}
	stamp := map[string]upstream.ResourceStamp{}
	// Every listed server keeps its stamp, covered or not, so a read finding
	// the server moved to another session asks for a rebuild. Built before
	// the publication lock: excluded() can read storage, and lists wait on
	// that lock.
	for server, ok := range coveredMemo {
		if ok {
			complete[server] = true
		}
		if !excluded(server) {
			stamp[server] = inv.Stamp[server]
		}
	}
	// The plain resource path of /mcp/s/<server> is installed before the
	// first enabled generation is published, so a list racing that
	// publication either records the old baseline or sees the new view.
	p.ensureSingleServerResourcesAll()
	agg.publishMu.Lock()
	if agg.lifeContext().Err() != nil {
		agg.publishMu.Unlock()
		return
	}
	agg.mu.Lock()
	agg.exact, agg.complete = exact, complete
	agg.templates, agg.prefixedTemplates, agg.stamp = published, prefixedSet, stamp
	agg.entries, agg.templateEntries, agg.rawTemplateEntries = entries, templateEntries, rawTemplateEntries
	agg.withheld, agg.withheldTemplates = withheld, withheldTemplates
	agg.registered = true
	agg.everExposed = true
	agg.resetDigests()
	agg.seq++
	agg.mu.Unlock()

	// The SDK registrations are only the read-dispatch table: mcp-go's own
	// listChanged flag stays off, so replacing them broadcasts nothing
	// (FR-025); list answers come from the generation (resourceViewFor).
	// They are replaced after the generation is published (a handler of the
	// previous one is checked against the new one) and before the
	// publication lock is released, so no list answers an address that
	// cannot be read yet.
	for _, srv := range p.routingModeServers() {
		srv.SetResources(resources...)
		srv.SetResourceTemplates(templates...)
	}
	agg.publishMu.Unlock()
	p.logger.Info("refreshed upstream resources",
		zap.Int("resources", len(resources)),
		zap.Int("templates", len(templates)))
	// Only now, with the new view listable, are the listeners whose view
	// changed told (SC-007: never before the next list returns it).
	p.notifyResourceListeners()
}

// prefixedURITemplate parses the namespaced form of an upstream template. It
// goes through the SDK's own decoder so the template is parsed exactly as the
// SDK parses templates it receives.
func prefixedURITemplate(server, raw string) (*mcp.URITemplate, error) {
	b, err := json.Marshal(resourceaddr.PrefixTemplate(server, raw))
	if err != nil {
		return nil, err
	}
	var ut mcp.URITemplate
	if err := ut.UnmarshalJSON(b); err != nil {
		return nil, err
	}
	return &ut, nil
}

// resourceMetadataDangerous runs the deterministic TPA scanner over a
// resource's client-visible metadata and reports a "dangerous" verdict
// (FR-013), the prompt analogue in scanAggregatedPrompts.
func (p *MCPProxyServer) resourceMetadataDangerous(server, uri, name, title, description string) bool {
	text := name
	for _, part := range []string{title, description} {
		if part != "" {
			text += "\n" + part
		}
	}
	if text == "" {
		return false
	}
	meta := &config.ToolMetadata{ServerName: server, Name: name, Description: text}
	verdict, findings, _ := scanner.ScanToolMetadataVerdict(server, []*config.ToolMetadata{meta}, nil)
	if verdict != "dangerous" {
		return false
	}
	signals := make([]string, 0, len(findings))
	for _, f := range findings {
		signals = append(signals, f.RuleID)
	}
	p.logger.Warn("withholding upstream resource: poisoned metadata (TPA scan)",
		zap.String("server", server), zap.Strings("tpa_signals", signals))
	return true
}

func (p *MCPProxyServer) aggregatedResourceHandler(server, uri string) mcpserver.ResourceHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return p.readAggregatedResource(ctx, server, req.Params.URI, uri, "", true)
	}
}

// aggregatedTemplateHandler serves the addresses of one upstream template
// (its upstream pattern tmpl): a read is offered only while that template is
// still published and matches the address.
func (p *MCPProxyServer) aggregatedTemplateHandler(server, tmpl string) mcpserver.ResourceTemplateHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		owner, uri, ok := resourceaddr.Decode(req.Params.URI)
		if !ok || owner != server {
			return nil, resourceNotFound(ctx, req.Params.URI)
		}
		return p.readAggregatedResource(ctx, server, req.Params.URI, uri, tmpl, true)
	}
}

// readAggregatedResource is the read path of every aggregated resource and
// template (FR-015/016, FR-019–022): gate, upstream read with the gate run
// again at the send boundary, the gate once more when the answer is back
// (result or error), admission of the result's items, output policy, content
// address rewrite, one activity row. tmpl is the upstream template the
// address was dispatched through ("" for an exact resource). namespaced is
// false on /mcp/s/<server>, where the client uses original URIs (FR-008):
// proxied is then the original URI and the result's items keep theirs.
func (p *MCPProxyServer) readAggregatedResource(ctx context.Context, server, proxied, uri, tmpl string, namespaced bool) ([]mcp.ResourceContents, error) {
	start := time.Now()
	sessionID := ""
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}
	requestID := reqcontext.GetRequestID(ctx)
	if requestID == "" {
		requestID = mintCorrelationID("resources_read", server)
	}
	// The activity copies of the addresses are scrubbed (a signed URL's
	// ?sig= is a credential); the addresses used for the read are not.
	// On /mcp/s/<server> the client's address is the upstream's own URI,
	// which may also look like a namespaced one: it is scrubbed as a URI and
	// then, should it decode, as an address too, so neither reading leaves a
	// credential in place.
	audit := auditResourceAddress
	if !namespaced {
		audit = auditPlainResourceURI
	}
	act := runtime.ResourceReadActivity{
		ServerName: server,
		URI:        auditPlainResourceURI(uri),
		ProxiedURI: audit(proxied),
		SessionID:  sessionID,
		RequestID:  requestID,
	}
	finish := func(status, errMsg string, result *mcp.ReadResourceResult) {
		act.Status, act.ErrorMessage = status, errMsg
		act.Duration = measuredSince(start)
		if result != nil {
			act.ContentBytes, act.ContentCount, act.MimeTypes = resourceContentStats(result.Contents)
			act.Response = resourceActivityView(result, resourceActivityBudget(p.currentConfig()), audit)
		}
		p.emitActivityResourceRead(ctx, act)
	}
	// gate is the whole admission: caller reach (the URL profile re-resolved
	// against the live configuration, so a profile edited while the read
	// waits is honoured), live eligibility and the published generation.
	// The first pass pins the connection and session the generation was
	// listed from; every later pass (send boundary, answer, final) requires
	// the server to be on that same one. Stamps only move forward, so an
	// answer checked this way was produced on the pinned session, never on
	// an older one a fresh generation happens to offer the same address on.
	var pinned upstream.ResourceStamp
	pinnedSet := false
	gate := func() (context.Context, error) {
		gctx, err := p.resourceReach(ctx, server)
		if err != nil {
			return gctx, err
		}
		// A /mcp/s/<server> instance retired while the read runs serves
		// nothing more (its lists already stopped).
		if resourceInstanceRetired(ctx) {
			return gctx, errResourceDenied
		}
		st, ok := p.resourceAdmissible(server, uri, tmpl)
		if !ok || (pinnedSet && st != pinned) {
			return gctx, errResourceDenied
		}
		if !pinnedSet {
			pinned, pinnedSet = st, true
		}
		return gctx, nil
	}

	// Reach FIRST: a caller that cannot reach the server must not start it
	// (FR-018), so the profile and eligibility checks run before anything
	// wakes or refreshes. gate() repeats them on every pass.
	ctx, reachErr := p.resourceReach(ctx, server)
	if reachErr != nil {
		return nil, resourceNotFound(ctx, proxied)
	}

	// A sleeping server is woken BEFORE the first gate pins a stamp. The pin
	// binds every later check to one connection session; for a sleeper the
	// first gate would pin the retained stamp of the session it slept on, and
	// the send-time gate would then see the epoch the wake opened as a
	// different session and answer not-found for the first read. The read
	// below would wake the server anyway, just after the pin. The wake is the
	// server's one wake flight: a caller arriving during the wake (a second
	// reader, or a reader behind a tool wake) joins it instead of duplicating
	// it, waits for the initiating route to publish the rebuilt aggregation,
	// and then pins its gate against that published generation. Only a stale
	// or missing generation is rebuilt, so owner and joiners coalesce.
	if c, ok := p.upstreamManager.GetClient(server); ok && c != nil && (!c.IsConnected() || c.IsWakeInFlight()) {
		joinedFlight := c.IsWakeInFlight()
		if !c.IsConnected() && !joinedFlight && (c.IsConnecting() || c.IsReconnecting()) {
			joinCtx, joinCancel := context.WithTimeout(ctx, resourceWakeJoinTimeout)
			_ = c.AwaitConnect(joinCtx)
			joinCancel()
			joinedFlight = c.IsWakeInFlight()
		}
		var lease *upstream.WakeLease
		if !c.IsConnected() || joinedFlight {
			var woke bool
			var wakeErr error
			lease, woke, wakeErr = p.upstreamManager.WakeLeaseIfSleeping(ctx, server, uri)
			if woke && wakeErr != nil {
				// Spec 144 FR-043: a service in the way is a refusal the caller
				// retries, worded for its audience (FR-044a), not a not-found.
				// Another wake failure falls through to the manager's
				// established unavailable refusal.
				lease.Complete()
				if message, refused := serviceWaitRefusal(ctx, wakeErr); refused {
					return nil, errors.New(message)
				}
			}
		}
		if joinedFlight {
			// A joiner waits for the initiating route's post-wake checks and
			// publication before it pins a stamp.
			waitCtx, waitCancel := context.WithTimeout(ctx, resourceWakeJoinTimeout)
			_, _, _ = c.JoinWakeFlight(waitCtx)
			waitCancel()
		}
		if c.IsConnected() {
			// Rebuild only when the published generation still belongs to the
			// session the server slept on or was never published (a background
			// refresh, or the wake's initiating route, may have run already);
			// the rebuild lists every eligible server.
			p.ensureResourceStampFresh(server)
		}
		lease.Complete()
	}

	// A refusal by the gate records no row: it gets the answer of an address
	// that matches nothing, which records none either, so the activity log
	// cannot tell a scoped caller which addresses are registered.
	ctx, authErr := gate()
	if authErr != nil {
		return nil, resourceNotFound(ctx, proxied)
	}

	// The same gate runs again right before the read is sent (after any wait
	// for the SSE lock or a session re-initialize, and for a retry on a new
	// session), so a revocation that lands meanwhile sends nothing.
	readCtx, cancel := context.WithTimeout(core.WithResourceSendCheck(ctx, func() error {
		_, err := gate()
		return err
	}), resourceReadTimeout)
	defer cancel()
	readCtx, sent := core.WithResourceSentRecorder(readCtx)
	result, err := p.upstreamManager.ReadResource(readCtx, server, uri)
	if testHookResourceAnswered != nil {
		testHookResourceAnswered()
	}

	// Nothing reached the upstream: no row, the unknown-address answer.
	if err != nil && !sent() {
		return nil, resourceNotFound(ctx, proxied)
	}
	// Something was sent. A caller who lost reach (or an address the current
	// generation no longer offers) learns nothing of the answer, error or
	// result: one body-free row, the unknown-address answer. A retry refused
	// at its send boundary after a first attempt was sent lands here too.
	if _, gerr := gate(); gerr != nil || errors.Is(err, core.ErrResourceReadRefused) || errors.Is(err, upstream.ErrResourceServerUnavailable) {
		finish(storage.ActivityStatusError, "resource is no longer available", nil)
		return nil, resourceNotFound(ctx, proxied)
	}
	if err != nil {
		if errors.Is(err, mcp.ErrResourceNotFound) {
			finish(storage.ActivityStatusError, "resource not found", nil)
			return nil, resourceNotFound(ctx, proxied)
		}
		var tooLarge *core.ResourceTooLargeError
		if errors.As(err, &tooLarge) {
			finish(storage.ActivityStatusError, tooLarge.Error(), nil)
			return nil, tooLarge
		}
		// Upstream error text can carry document content or credentials: it
		// is scrubbed and bounded, as on the tool path.
		msg := boundResourceErrorText(scrubUpstreamText(err.Error()))
		finish(storage.ActivityStatusError, msg, nil)
		return nil, fmt.Errorf("upstream %s: %s", server, msg)
	}

	// Every item other than the requested one must be admissible on its own:
	// not a skill address, not withheld, and offered by the generation unless
	// the server's listing was whole (offersItemLocked). One inadmissible item
	// refuses the whole result, before anything is derived from its content.
	itemURIs := resourceItemURIs(result)
	if !p.resourceAgg.admitsResult(server, uri, tmpl, itemURIs, pinned) {
		finish(storage.ActivityStatusError, "result carried an item that is not available", nil)
		return nil, resourceNotFound(ctx, proxied)
	}

	var decisions []func()
	result, blocked, perr := p.applyResourceResultSanitisationDeferred(ctx, server, uri, requestID, result,
		func(emit func()) { decisions = append(decisions, emit) })
	if perr == nil && !blocked && namespaced {
		rewriteResourceContentURIs(result, server, uri, proxied)
	}
	// Scanning and rewriting can take a while: reach and the offer are
	// checked once more right before anything derived from the answer
	// (content, a block, a policy error) is recorded or returned (FR-014/015). A refusal here records only the
	// body-free row, and the policy's decision rows are dropped with it.
	if testHookResourceBeforeFinalGate != nil {
		testHookResourceBeforeFinalGate()
	}
	// The requested address and every item are admitted again, together
	// against the one generation current now: a rebuild on the same session
	// may have withheld one meanwhile.
	if _, gerr := gate(); gerr != nil || !p.resourceAgg.admitsResult(server, uri, tmpl, itemURIs, pinned) {
		finish(storage.ActivityStatusError, "resource is no longer available", nil)
		return nil, resourceNotFound(ctx, proxied)
	}
	for _, emit := range decisions {
		emit()
	}
	if perr != nil {
		finish(storage.ActivityStatusError, perr.Error(), nil)
		return nil, perr
	}
	if blocked {
		finish(storage.ActivityStatusBlocked, errResourceBlocked.Error(), nil)
		return nil, errResourceBlocked
	}
	finish(storage.ActivityStatusSuccess, "", result)
	return result.Contents, nil
}

// Test seams of the read path: run right after the upstream answered and
// right before the final reach check. Nil outside tests.
var (
	testHookResourceAnswered        func()
	testHookResourceBeforeFinalGate func()
)

// maxResourceErrorText bounds the upstream error text a read passes on.
const maxResourceErrorText = 1024

func boundResourceErrorText(s string) string {
	if len(s) <= maxResourceErrorText {
		return s
	}
	cut := maxResourceErrorText
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// resourceReach is the caller-reach half of the read gate: the URL profile
// re-resolved against the live configuration and the full profile precedence
// plus live eligibility. It runs before anything wakes the server (FR-018: a
// caller that cannot reach the server must not start it), and again inside
// every gate pass.
func (p *MCPProxyServer) resourceReach(ctx context.Context, server string) (context.Context, error) {
	fctx, err := p.freshResourceContext(ctx)
	if err != nil {
		return ctx, err
	}
	return p.authorizeResourceServer(fctx, server)
}

// resourceAdmissible is the address half of the gate: not a skill address,
// and offered by the published generation (withheld never is) while the
// server is still on the connection and session that generation listed. It
// returns that stamp. A generation found listed from an older session asks
// for a rebuild (coalesced), so a lost rebuild signal cannot leave the server
// unavailable for good (FR-012).
func (p *MCPProxyServer) resourceAdmissible(server, uri, tmpl string) (upstream.ResourceStamp, bool) {
	if resourceaddr.IsSkillAddress(uri) {
		return upstream.ResourceStamp{}, false
	}
	cur, ok := p.currentResourceStamp(server)
	if !ok {
		return upstream.ResourceStamp{}, false
	}
	if p.resourceAgg.stale(server, cur) {
		p.RequestResourcesRefresh()
		return upstream.ResourceStamp{}, false
	}
	return cur, p.resourceAgg.offers(server, uri, tmpl, cur)
}

var errResourceBlocked = errors.New("resource content blocked by output sanitisation policy")

// resourceReadTimeout bounds one upstream read, so a server that accepts a
// read and never answers cannot hold the caller (or, on SSE, the shared
// request lock) forever.
const resourceReadTimeout = 60 * time.Second

// resourceWakeJoinTimeout bounds how long a read waits for an in-flight wake
// to settle before the gates answer. It matches the wake's own budget
// (upstream dispatchReconnectTimeout).
const resourceWakeJoinTimeout = 15 * time.Second

// resourceActivityView is what the activity event carries for a read's
// response: decoded JSON values (maps, slices, strings), never the typed
// result, because the SSE masker walks only those. A blob that is text is
// carried as its decoded text, so sensitive-data detection and SSE masking
// see the text and not its base64; a binary blob is carried as its size only.
func resourceActivityView(r *mcp.ReadResourceResult, budget int, audit func(string) string) any {
	items := make([]any, 0, len(r.Contents))
	truncated := false
	// text keeps at most the remaining budget of a text, so the event every
	// subscriber queues holds no more than the activity log could store or
	// the detector could scan, whatever the size of the read.
	text := func(s string) string {
		if len(s) > budget {
			truncated = true
			cut := budget
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut]
		}
		budget -= len(s)
		return s
	}
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			items = append(items, map[string]any{"uri": audit(item.URI), "mimeType": item.MIMEType, "text": text(item.Text)})
		case mcp.BlobResourceContents:
			if txt, ok := blobText(item); ok {
				items = append(items, map[string]any{"uri": audit(item.URI), "mimeType": item.MIMEType, "text": text(txt), "encoding": "base64"})
			} else {
				items = append(items, map[string]any{"uri": audit(item.URI), "mimeType": item.MIMEType, "blob_bytes": len(item.Blob)})
			}
		}
	}
	view := map[string]any{"contents": items}
	if truncated {
		view["truncated"] = true
	}
	return view
}

// resourceActivityBudget is how much item text one resource_read event
// carries: the larger of the stored response cap and the sensitive-data
// scan limit, so neither the row nor the scan loses anything to the bound.
func resourceActivityBudget(cfg *config.Config) int {
	n := storage.DefaultMaxResponseSize
	if cfg != nil {
		if cfg.ActivityMaxResponseSize > n {
			n = cfg.ActivityMaxResponseSize
		}
		if m := cfg.SensitiveDataDetection.GetMaxPayloadSize(); m > n {
			n = m
		}
	} else if m := (*config.SensitiveDataDetectionConfig)(nil).GetMaxPayloadSize(); m > n {
		n = m
	}
	return n
}

// auditResourceURI is an upstream URI as the activity log records it: query
// parameters with credential names and the userinfo password masked, and the
// value-shaped secret detector run over the rest (the rule every door uses
// for upstream URLs).
func auditResourceURI(uri string) string {
	return liveRedaction.URLValue(uri)
}

// auditPlainResourceURI scrubs an original URI used as the address on
// /mcp/s/<server>: should it have the shape of a namespaced address, the URI
// inside is scrubbed first (decoded from the untouched original, since the
// outer scrub may rewrite the prefix so it no longer decodes); then the whole
// is scrubbed as an upstream URI.
func auditPlainResourceURI(uri string) string {
	if server, inner, ok := resourceaddr.Decode(uri); ok {
		uri = resourceaddr.Encode(server, auditResourceURI(inner))
	}
	return auditResourceURI(uri)
}

// auditResourceAddress is auditResourceURI for a namespaced address: the
// upstream URI inside it is scrubbed and the address encoded again.
func auditResourceAddress(addr string) string {
	if server, uri, ok := resourceaddr.Decode(addr); ok {
		return resourceaddr.Encode(server, auditResourceURI(uri))
	}
	return auditResourceURI(addr)
}

// resourceItemURIs returns the non-empty URIs of a result's items, as the
// upstream sent them.
func resourceItemURIs(r *mcp.ReadResourceResult) []string {
	var out []string
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			if item.URI != "" {
				out = append(out, item.URI)
			}
		case mcp.BlobResourceContents:
			if item.URI != "" {
				out = append(out, item.URI)
			}
		}
	}
	return out
}

// rewriteResourceContentURIs puts each content item under the namespace
// (FR-009): the item for the requested URI carries the address the client
// used; any other item URI is encoded for the same server.
func rewriteResourceContentURIs(result *mcp.ReadResourceResult, server, uri, proxied string) {
	mapURI := func(u string) string {
		switch u {
		case "":
			return u
		case uri:
			return proxied
		}
		return resourceaddr.Encode(server, u)
	}
	for i, c := range result.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			item.URI = mapURI(item.URI)
			result.Contents[i] = item
		case mcp.BlobResourceContents:
			item.URI = mapURI(item.URI)
			result.Contents[i] = item
		}
	}
}

// resourceContentStats returns the activity facts of a read's contents.
func resourceContentStats(contents []mcp.ResourceContents) (bytes int64, count int, mimeTypes []string) {
	seen := map[string]struct{}{}
	for _, c := range contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			bytes += int64(len(item.Text))
			if item.MIMEType != "" {
				seen[item.MIMEType] = struct{}{}
			}
		case mcp.BlobResourceContents:
			bytes += int64(len(item.Blob))
			if item.MIMEType != "" {
				seen[item.MIMEType] = struct{}{}
			}
		}
	}
	for m := range seen {
		mimeTypes = append(mimeTypes, m)
	}
	sort.Strings(mimeTypes)
	return bytes, len(contents), mimeTypes
}

// emitActivityResourceRead records one resource_read row with the caller's
// attribution.
func (p *MCPProxyServer) emitActivityResourceRead(ctx context.Context, act runtime.ResourceReadActivity) {
	if p.mainServer != nil && p.mainServer.runtime != nil {
		p.mainServer.runtime.EmitActivityResourceReadAttributed(act, p.activityAttribution(ctx, act.SessionID))
	}
}
