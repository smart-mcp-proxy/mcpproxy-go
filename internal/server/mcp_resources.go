package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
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

	mu sync.RWMutex
	// registered: resources were registered on the routing-mode servers at
	// least once, so switching the feature off must clear them.
	registered bool
	// withheld holds, per server, the original URIs the metadata scan
	// dropped. A template read of one of them is refused (FR-013).
	withheld map[string]map[string]struct{}
	// withheldTemplates holds, per server, the upstream templates the scan
	// dropped; an address one of them matches is refused even when another
	// template of the server also matches it.
	withheldTemplates map[string][]*mcp.URITemplate
	// inventoryAt is, per server, when the inventory of the published
	// generation was read (the skills gate compares the catalog with it).
	inventoryAt map[string]time.Time

	// pending/running make RequestResourcesRefresh single-flight: one worker
	// rebuilds, and any request that arrives meanwhile makes it rebuild once
	// more afterwards.
	flightMu sync.Mutex
	running  bool
	pending  bool

	// detector is the live secret detector of the output policy
	// (mcp_resources_output.go).
	detector resourceDetectorCache
}

// listedAt returns when the served inventory of a server was read.
func (a *resourceAggregation) listedAt(server string) (time.Time, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	t, ok := a.inventoryAt[server]
	return t, ok
}

func (a *resourceAggregation) isWithheld(server, uri string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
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
	p.resourceAgg.mu.Unlock()
}

// RequestResourcesRefresh runs RefreshResources in the background, so the
// event listener that calls it is never held by upstream listings. Requests
// that arrive while a rebuild runs are coalesced into one more rebuild.
func (p *MCPProxyServer) RequestResourcesRefresh() {
	agg := &p.resourceAgg
	agg.flightMu.Lock()
	if agg.running {
		agg.pending = true
		agg.flightMu.Unlock()
		return
	}
	agg.running = true
	agg.flightMu.Unlock()
	go func() {
		for {
			p.RefreshResources()
			agg.flightMu.Lock()
			if !agg.pending {
				agg.running = false
				agg.flightMu.Unlock()
				return
			}
			agg.pending = false
			agg.flightMu.Unlock()
		}
	}()
}

// RefreshResources rebuilds the aggregated resource and template set from the
// connected upstream servers (FR-012). With the feature off it clears what an
// earlier refresh registered and otherwise does nothing.
func (p *MCPProxyServer) RefreshResources() {
	agg := &p.resourceAgg
	agg.refreshMu.Lock()
	defer agg.refreshMu.Unlock()

	if !p.resourcesEnabled() || p.upstreamManager == nil {
		agg.mu.Lock()
		wasRegistered := agg.registered
		agg.registered = false
		agg.withheld = nil
		agg.withheldTemplates = nil
		agg.inventoryAt = nil
		agg.mu.Unlock()
		if wasRegistered {
			for _, srv := range p.routingModeServers() {
				srv.SetResources()
				srv.SetResourceTemplates()
			}
		}
		return
	}

	// Each method has its own budget, so slow resource listings cannot leave
	// no time for the templates.
	listStarted := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	listed, err := p.upstreamManager.ListResources(ctx)
	cancel()
	if err != nil {
		p.logger.Error("failed to list upstream resources for refresh", zap.Error(err))
		return
	}
	tctx, tcancel := context.WithTimeout(context.Background(), 30*time.Second)
	listedTemplates, err := p.upstreamManager.ListResourceTemplates(tctx)
	tcancel()
	if err != nil {
		p.logger.Error("failed to list upstream resource templates for refresh", zap.Error(err))
		return
	}

	withheld := map[string]map[string]struct{}{}
	withheldTemplates := map[string][]*mcp.URITemplate{}
	inventoryAt := map[string]time.Time{}
	perServer := map[string]int{}
	for _, sr := range listed {
		perServer[sr.Server]++
		inventoryAt[sr.Server] = listStarted
	}
	perServerTemplates := map[string]int{}
	for _, st := range listedTemplates {
		perServerTemplates[st.Server]++
		inventoryAt[st.Server] = listStarted
	}
	// A server whose listing was cut at a cap may have a withheld entry past
	// the cut that the scan never saw; a template could then reach it. Such a
	// server gets no templates, nor does any server when the total was cut.
	totalCut := len(listed) >= upstream.MaxAggregatedResources() || len(listedTemplates) >= upstream.MaxAggregatedResourceTemplates()
	templatesAllowed := func(server string) bool {
		return !totalCut && perServer[server] < core.MaxResourcesPerServer &&
			perServerTemplates[server] < core.MaxResourceTemplatesPerServer && !p.serverAnnouncesSkills(server)
	}

	resources := make([]mcpserver.ServerResource, 0, len(listed))
	for _, sr := range listed {
		uri := sr.Resource.URI
		if uri == "" {
			continue
		}
		// The skills gate and the skill-file addresses are applied live, on
		// every list and read (mcp_resources_scope.go), so a catalog that
		// completes after this refresh needs no rebuild to take effect.
		if resourceaddr.IsSkillAddress(uri) {
			continue
		}
		if !resourceaddr.ValidOriginal(uri) {
			p.logger.Debug("dropping upstream resource whose URI cannot be namespaced", zap.String("server", sr.Server))
			continue
		}
		if p.resourceMetadataDangerous(sr.Server, uri, sr.Resource.Name, sr.Resource.Title, sr.Resource.Description) {
			if withheld[sr.Server] == nil {
				withheld[sr.Server] = map[string]struct{}{}
			}
			withheld[sr.Server][uri] = struct{}{}
			continue
		}
		res := sr.Resource
		res.URI = resourceaddr.Encode(sr.Server, uri)
		resources = append(resources, mcpserver.ServerResource{
			Resource: res,
			Handler:  p.aggregatedResourceHandler(sr.Server, uri),
		})
	}

	templates := make([]mcpserver.ServerResourceTemplate, 0, len(listedTemplates))
	for _, st := range listedTemplates {
		if st.Template.URITemplate == nil || st.Template.URITemplate.Template == nil {
			continue
		}
		raw := st.Template.URITemplate.Raw()
		if raw == "" || resourceaddr.IsSkillTemplate(raw) || !templatesAllowed(st.Server) {
			continue
		}
		if p.resourceMetadataDangerous(st.Server, raw, st.Template.Name, st.Template.Title, st.Template.Description) {
			// Withheld: its expansions are refused even when another
			// template of the server matches them (deny wins, FR-013).
			withheldTemplates[st.Server] = append(withheldTemplates[st.Server], st.Template.URITemplate)
			continue
		}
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
		tmpl := st.Template
		tmpl.URITemplate = prefixed
		templates = append(templates, mcpserver.ServerResourceTemplate{
			Template: tmpl,
			Handler:  p.aggregatedTemplateHandler(st.Server),
		})
	}

	// Deny wins across the swap: until the SDK registrations are replaced, a
	// handler of the previous generation can still dispatch, so the previous
	// denies stay in force together with the new ones; the new set alone is
	// published once nothing of the previous generation can dispatch.
	agg.mu.Lock()
	agg.withheld = unionWithheld(agg.withheld, withheld)
	agg.withheldTemplates = unionWithheldTemplates(agg.withheldTemplates, withheldTemplates)
	// The inventory time can only move forward with the new generation: an
	// older catalog keeps failing the gate for it.
	agg.inventoryAt = inventoryAt
	agg.registered = true
	agg.mu.Unlock()

	for _, srv := range p.routingModeServers() {
		srv.SetResources(resources...)
		srv.SetResourceTemplates(templates...)
	}

	agg.mu.Lock()
	agg.withheld = withheld
	agg.withheldTemplates = withheldTemplates
	agg.mu.Unlock()
	p.logger.Info("refreshed upstream resources",
		zap.Int("resources", len(resources)),
		zap.Int("templates", len(templates)))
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

// skillExclusionSource is the part of the skills catalog the exclusion needs.
type skillExclusionSource interface {
	SkillExclusion(serverName string) (runtime.SkillExclusionView, error)
}

// resourceSkillGate is FR-017/018 for one server: the addresses its stored
// skill records name (excluded from the plain path), and whether the plain
// path may serve the server at all. A server that announces the skills
// extension is served only while its skills catalog is complete and was
// refreshed after the resource inventory being served was read, because only
// then do the stored records name every skill file that inventory can
// contain. Any lookup error fails closed.
func (p *MCPProxyServer) resourceSkillGate(server string) (map[string]struct{}, bool) {
	var view runtime.SkillExclusionView
	if src, ok := p.skills().(skillExclusionSource); ok && src != nil {
		var err error
		view, err = src.SkillExclusion(server)
		if err != nil {
			p.logger.Warn("could not read skill records for resource exclusion; withholding the server's resources",
				zap.String("server", server), zap.Error(err))
			return nil, false
		}
	}
	if p.serverAnnouncesSkills(server) {
		listedAt, ok := p.resourceAgg.listedAt(server)
		if !view.Complete || !ok || view.RefreshedAt.Before(listedAt) {
			return view.Addrs, false
		}
	}
	return view.Addrs, true
}

// serverAnnouncesSkills reports whether a server announces the skills
// extension. On such a server only exact listed resources are offered: a
// template could be filled onto a skill file the catalog has not seen yet.
func (p *MCPProxyServer) serverAnnouncesSkills(server string) bool {
	return p.upstreamManager != nil && p.upstreamManager.ServerSupportsSkills(server)
}

// isExcludedResource is FR-017 for one original URI of a server the gate
// admits.
func (p *MCPProxyServer) isExcludedResource(server, uri string) bool {
	addrs, ok := p.resourceSkillGate(server)
	return !ok || p.excludedBy(server, addrs, uri)
}

// excludedBy reports a skill address: the skill:// namespace, an address the
// server's stored skill records name, and, on a server that announces the
// skills extension, any URI longer than a skill record can hold (such a
// file would have been left out of the records).
func (p *MCPProxyServer) excludedBy(server string, addrs map[string]struct{}, uri string) bool {
	if resourceaddr.IsSkillAddress(uri) {
		return true
	}
	if _, isSkillFile := addrs[uri]; isSkillFile {
		return true
	}
	return len(uri) > skills.MaxURIBytes && p.upstreamManager != nil && p.upstreamManager.ServerSupportsSkills(server)
}

func (p *MCPProxyServer) aggregatedResourceHandler(server, uri string) mcpserver.ResourceHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return p.readAggregatedResource(ctx, server, req.Params.URI, uri)
	}
}

func (p *MCPProxyServer) aggregatedTemplateHandler(server string) mcpserver.ResourceTemplateHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		owner, uri, ok := resourceaddr.Decode(req.Params.URI)
		if !ok || owner != server || p.serverAnnouncesSkills(server) {
			return nil, resourceNotFound(ctx, req.Params.URI)
		}
		return p.readAggregatedResource(ctx, server, req.Params.URI, uri)
	}
}

// readAggregatedResource is the read path of every aggregated resource and
// template (FR-015/016, FR-019–022): gate, upstream read, output policy,
// content address rewrite, one activity row.
func (p *MCPProxyServer) readAggregatedResource(ctx context.Context, server, proxied, uri string) ([]mcp.ResourceContents, error) {
	start := time.Now()
	sessionID := ""
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}
	requestID := reqcontext.GetRequestID(ctx)
	if requestID == "" {
		requestID = mintCorrelationID("resources_read", server)
	}
	act := runtime.ResourceReadActivity{
		ServerName: server,
		URI:        uri,
		ProxiedURI: proxied,
		SessionID:  sessionID,
		RequestID:  requestID,
	}
	finish := func(status, errMsg string, result *mcp.ReadResourceResult) {
		act.Status, act.ErrorMessage = status, errMsg
		act.DurationMs = time.Since(start).Milliseconds()
		if result != nil {
			act.ContentBytes, act.ContentCount, act.MimeTypes = resourceContentStats(result.Contents)
			act.Response = resourceActivityView(result)
		}
		p.emitActivityResourceRead(ctx, act)
	}

	// A refusal by the gate records no row: it gets the answer of an address
	// that matches nothing, which records none either, so the activity log
	// cannot tell a scoped caller which addresses are registered.
	ctx, authErr := p.authorizeResourceServer(ctx, server)
	if authErr != nil || p.isExcludedResource(server, uri) || p.resourceAgg.isWithheld(server, uri) {
		return nil, resourceNotFound(ctx, proxied)
	}

	readCtx, cancel := context.WithTimeout(ctx, resourceReadTimeout)
	defer cancel()
	result, err := p.upstreamManager.ReadResource(readCtx, server, uri)
	if err != nil {
		if errors.Is(err, mcp.ErrResourceNotFound) || errors.Is(err, upstream.ErrResourceServerUnavailable) {
			finish(storage.ActivityStatusError, "resource not found", nil)
			return nil, resourceNotFound(ctx, proxied)
		}
		var tooLarge *core.ResourceTooLargeError
		if errors.As(err, &tooLarge) {
			finish(storage.ActivityStatusError, tooLarge.Error(), nil)
			return nil, tooLarge
		}
		finish(storage.ActivityStatusError, err.Error(), nil)
		return nil, fmt.Errorf("upstream %s: %w", server, err)
	}

	result, blocked := p.applyResourceResultSanitisation(ctx, server, uri, requestID, result)
	if blocked {
		finish(storage.ActivityStatusBlocked, errResourceBlocked.Error(), nil)
		return nil, errResourceBlocked
	}

	// Every item the upstream returned must be admissible on its own: a read
	// may not carry a skill file or a withheld resource along as an extra
	// item. One inadmissible item refuses the whole result.
	for _, item := range resourceItemURIs(result) {
		if item != uri && (p.isExcludedResource(server, item) || p.resourceAgg.isWithheld(server, item)) {
			finish(storage.ActivityStatusError, "result carried an item that is not available", nil)
			return nil, resourceNotFound(ctx, proxied)
		}
	}

	rewriteResourceContentURIs(result, server, uri, proxied)
	finish(storage.ActivityStatusSuccess, "", result)
	return result.Contents, nil
}

func unionWithheld(a, b map[string]map[string]struct{}) map[string]map[string]struct{} {
	out := map[string]map[string]struct{}{}
	for _, m := range []map[string]map[string]struct{}{a, b} {
		for server, uris := range m {
			if out[server] == nil {
				out[server] = map[string]struct{}{}
			}
			for u := range uris {
				out[server][u] = struct{}{}
			}
		}
	}
	return out
}

func unionWithheldTemplates(a, b map[string][]*mcp.URITemplate) map[string][]*mcp.URITemplate {
	out := map[string][]*mcp.URITemplate{}
	for _, m := range []map[string][]*mcp.URITemplate{a, b} {
		for server, ts := range m {
			out[server] = append(out[server], ts...)
		}
	}
	return out
}

var errResourceBlocked = errors.New("resource content blocked by output sanitisation policy")

// resourceReadTimeout bounds one upstream read, so a server that accepts a
// read and never answers cannot hold the caller (or, on SSE, the shared
// request lock) forever.
const resourceReadTimeout = 60 * time.Second

// resourceActivityView is what the activity event carries for a read's
// response: decoded JSON values (maps, slices, strings), never the typed
// result, because the SSE masker walks only those. A blob that is text is
// carried as its decoded text, so sensitive-data detection and SSE masking
// see the text and not its base64; a binary blob is carried as its size only.
func resourceActivityView(r *mcp.ReadResourceResult) any {
	items := make([]any, 0, len(r.Contents))
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			items = append(items, map[string]any{"uri": item.URI, "mimeType": item.MIMEType, "text": item.Text})
		case mcp.BlobResourceContents:
			if txt, ok := blobText(item); ok {
				items = append(items, map[string]any{"uri": item.URI, "mimeType": item.MIMEType, "text": txt, "encoding": "base64"})
			} else {
				items = append(items, map[string]any{"uri": item.URI, "mimeType": item.MIMEType, "blob_bytes": len(item.Blob)})
			}
		}
	}
	return map[string]any{"contents": items}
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
