package server

import (
	"context"
	"fmt"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

type resourceTemplateCompleter struct{ p *MCPProxyServer }

// CompleteResourceArgument answers for a namespaced template the caller could
// read through (#1970). The gate is the one of readAggregatedResource, run
// before the request, at its send boundary and once more on the answer; every
// refusal, whatever its reason, is the answer of a template that does not
// exist.
func (c resourceTemplateCompleter) CompleteResourceArgument(ctx context.Context, pattern string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	p := c.p
	notFound := fmt.Errorf("resource template '%s' not found", pattern)
	server, raw, ok := resourceaddr.Decode(pattern)
	if !ok {
		return nil, notFound
	}

	var pinned *upstream.ResourceStamp
	gate := func() (context.Context, mcp.ResourceTemplate, error) {
		gctx, err := p.freshResourceContext(ctx)
		if err != nil {
			return ctx, mcp.ResourceTemplate{}, err
		}
		if gctx, err = p.authorizeResourceServer(gctx, server); err != nil {
			return ctx, mcp.ResourceTemplate{}, err
		}
		cur, ok := p.currentResourceStamp(server)
		if !ok || (pinned != nil && *pinned != cur) {
			return ctx, mcp.ResourceTemplate{}, errResourceDenied
		}
		if p.resourceAgg.stale(server, cur) {
			p.RequestResourcesRefresh()
			return ctx, mcp.ResourceTemplate{}, errResourceDenied
		}
		entry, owner, ok := p.resourceAgg.listedTemplate(pattern, func(string) (upstream.ResourceStamp, bool) { return cur, true })
		if !ok || owner != server {
			return ctx, mcp.ResourceTemplate{}, errResourceDenied
		}
		if pinned == nil {
			pinned = &cur
		}
		return gctx, entry, nil
	}

	ctx, entry, err := gate()
	if err != nil {
		return nil, notFound
	}
	if !slices.Contains(entry.URITemplate.Varnames(), arg.Name) {
		return &mcp.Completion{}, nil
	}

	upstreamCtx, cancel := context.WithTimeout(core.WithResourceSendCheck(ctx, func() error {
		_, _, err := gate()
		return err
	}), completionTimeout)
	defer cancel()
	answer, err := p.upstreamManager.CompleteResourceArgument(upstreamCtx, server, raw, arg, cc)

	audit := auditPlainResourceURI(raw)
	var out *mcp.Completion
	record := func() {}
	switch {
	case err != nil:
		p.logger.Debug("resource template argument completion failed",
			zap.String("server", server), zap.String("template", audit), zap.String("error", scrubUpstreamText(err.Error())))
		err = errCompletionFailed
	case answer == nil:
		out = &mcp.Completion{}
	default:
		out, record, err = p.applyCompletionPolicy(ctx, server, audit, "resource template", boundCompletion(answer))
	}
	// Reach can be lost while the server answers or the policy runs: then
	// neither the answer, its error nor a policy decision is derived from it.
	if _, _, gerr := gate(); gerr != nil {
		return nil, notFound
	}
	record()
	return out, err
}
