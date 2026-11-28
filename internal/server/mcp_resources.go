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
}

func (a *resourceAggregation) isWithheld(server, uri string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.withheld[server][uri]
	return ok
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
		agg.mu.Unlock()
		if wasRegistered {
			for _, srv := range p.routingModeServers() {
				srv.SetResources()
				srv.SetResourceTemplates()
			}
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := p.upstreamManager.ListResources(ctx)
	if err != nil {
		p.logger.Error("failed to list upstream resources for refresh", zap.Error(err))
		return
	}
	listedTemplates, err := p.upstreamManager.ListResourceTemplates(ctx)
	if err != nil {
		p.logger.Error("failed to list upstream resource templates for refresh", zap.Error(err))
		return
	}

	withheld := map[string]map[string]struct{}{}
	skillAddrs := map[string]map[string]struct{}{}
	skillAddrsOf := func(server string) map[string]struct{} {
		if m, ok := skillAddrs[server]; ok {
			return m
		}
		m := p.skillAddressesOf(server)
		skillAddrs[server] = m
		return m
	}

	resources := make([]mcpserver.ServerResource, 0, len(listed))
	for _, sr := range listed {
		uri := sr.Resource.URI
		if uri == "" {
			continue
		}
		if resourceaddr.IsSkillAddress(uri) {
			continue
		}
		if _, isSkillFile := skillAddrsOf(sr.Server)[uri]; isSkillFile {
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
		if raw == "" || resourceaddr.IsSkillTemplate(raw) {
			continue
		}
		if p.resourceMetadataDangerous(st.Server, raw, st.Template.Name, st.Template.Title, st.Template.Description) {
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

	agg.mu.Lock()
	agg.withheld = withheld
	agg.registered = true
	agg.mu.Unlock()

	for _, srv := range p.routingModeServers() {
		srv.SetResources(resources...)
		srv.SetResourceTemplates(templates...)
	}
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

// skillAddressSource is the part of the skills catalog the exclusion needs.
type skillAddressSource interface {
	SkillAddresses(serverName string) (map[string]struct{}, error)
}

// skillAddressesOf returns every address a stored skill of server names (its
// own and its files', approved or not). A lookup failure yields an empty set;
// the skill:// rule still applies.
func (p *MCPProxyServer) skillAddressesOf(server string) map[string]struct{} {
	src, ok := p.skills().(skillAddressSource)
	if !ok || src == nil {
		return nil
	}
	addrs, err := src.SkillAddresses(server)
	if err != nil {
		p.logger.Warn("could not read skill addresses for resource exclusion",
			zap.String("server", server), zap.Error(err))
		return nil
	}
	return addrs
}

// isExcludedResource is FR-017 for one original URI.
func (p *MCPProxyServer) isExcludedResource(server, uri string) bool {
	if resourceaddr.IsSkillAddress(uri) {
		return true
	}
	_, isSkillFile := p.skillAddressesOf(server)[uri]
	return isSkillFile
}

func (p *MCPProxyServer) aggregatedResourceHandler(server, uri string) mcpserver.ResourceHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return p.readAggregatedResource(ctx, server, req.Params.URI, uri)
	}
}

func (p *MCPProxyServer) aggregatedTemplateHandler(server string) mcpserver.ResourceTemplateHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		owner, uri, ok := resourceaddr.Decode(req.Params.URI)
		if !ok || owner != server {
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
			act.Response = result
		}
		p.emitActivityResourceRead(ctx, act)
	}

	if !p.resourcesEnabled() || p.authorizeResourceServer(ctx, server) != nil ||
		p.isExcludedResource(server, uri) || p.resourceAgg.isWithheld(server, uri) {
		finish(storage.ActivityStatusError, "resource not found", nil)
		return nil, resourceNotFound(ctx, proxied)
	}

	result, err := p.upstreamManager.ReadResource(ctx, server, uri)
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

	rewriteResourceContentURIs(result, server, uri, proxied)
	finish(storage.ActivityStatusSuccess, "", result)
	return result.Contents, nil
}

var errResourceBlocked = errors.New("resource content blocked by output sanitisation policy")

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
