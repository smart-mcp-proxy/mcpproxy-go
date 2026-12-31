package core

import (
	"context"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Defensive pagination caps for ListPrompts (Finding F14). mcp-go's
// client.Client.ListPrompts follows NextCursor with only a ctx.Done() guard, so
// an upstream that returns a fresh cursor on every page could loop forever under
// a deadline-less aggregation context. We drive pagination ourselves via
// ListPromptsByPage and bound it with both a page and an item cap.
const (
	// maxListPromptsPages bounds how many prompts/list pages one upstream may be
	// paged through before ListPrompts gives up. Far above any legitimate server:
	// with any page size >= 4 the item cap below is reached first, so this only
	// bites the pathological "one item + endless cursor" server, stopping it
	// after 50 round-trips.
	maxListPromptsPages = 50

	// maxListPromptsItems bounds how many prompts ListPrompts accumulates for one
	// upstream before it stops following cursors. It mirrors the per-server cap in
	// manager_prompts.go (upstream.maxPromptsPerServer = 200, Finding F12), which
	// trims each server's contribution to that many, so fetching past it is pure
	// waste. Kept as a separate constant because core and upstream are different
	// packages; the two values MUST stay in sync.
	maxListPromptsItems = 200
)

// maxCompletionResponseBytes bounds one completion/complete response: 100
// suggestions of the 4 KiB the server package accepts, with room for JSON
// escaping. It applies to streamable HTTP; stdio and SSE answer on a stream
// every message shares, which cannot be cut per request.
const maxCompletionResponseBytes = 1 << 20

// lockSSERequest takes sseRequestMu like Lock, but gives up when ctx ends: a
// long tool call can hold the lock far past the point where a suggestion is of
// use.
func (c *Client) lockSSERequest(ctx context.Context) error {
	if c.sseRequestMu.TryLock() {
		return nil
	}
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the SSE connection: %w", ctx.Err())
		case <-retry.C:
			if c.sseRequestMu.TryLock() {
				return nil
			}
		}
	}
}

// ListPrompts returns the prompts advertised by the upstream server. It
// returns (nil, nil) — not an error — when the server doesn't advertise
// Capabilities.Prompts, or when this server's config has explicitly opted
// out via ExposePrompts: false.
func (c *Client) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	c.mu.RLock()
	upstreamClient := c.client
	serverInfo := c.serverInfo
	transportType := c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || upstreamClient == nil {
		return nil, fmt.Errorf("client not connected")
	}

	if serverInfo == nil {
		return nil, fmt.Errorf("server info not available")
	}

	if serverInfo.Capabilities.Prompts == nil {
		return nil, nil
	}

	if v := c.exposePrompts.Load(); v != nil && !*v {
		return nil, nil
	}

	// SSE transport requires request serialization to prevent concurrent request issues
	if transportType == "sse" {
		c.logger.Debug("SSE transport detected - serializing ListPrompts request",
			zap.String("server", c.config.Name))
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
	}

	// Follow prompts/list pagination with a defensive page + item cap.
	//
	// mcp-go's client.Client.ListPrompts already follows NextCursor, but its loop
	// is bounded only by ctx cancellation, so a hostile upstream that hands out a
	// fresh cursor on every page would spin forever under a deadline-less
	// aggregation context, accumulating prompts in memory. Drive pagination via
	// ListPromptsByPage instead and stop at maxListPromptsPages pages, at
	// maxListPromptsItems accumulated prompts (aligned with the per-server trim in
	// Manager.ListPrompts), or on ctx expiry — whichever comes first (Finding F14).
	release, err := c.beginRequest(ctx, string(mcp.MethodPromptsList))
	if err != nil {
		return nil, err
	}
	defer release()

	listReq := mcp.ListPromptsRequest{}
	var prompts []mcp.Prompt
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("failed to list prompts: %w", err)
		}

		result, err := upstreamClient.ListPromptsByPage(ctx, listReq)
		err = c.scrubSecretHeaders(err)
		if err != nil {
			return nil, fmt.Errorf("failed to list prompts: %w", err)
		}
		prompts = append(prompts, result.Prompts...)

		if result.NextCursor == "" {
			break // normal termination: no more pages
		}
		if len(prompts) >= maxListPromptsItems {
			c.logger.Warn("upstream prompt pagination reached item cap; stopping",
				zap.String("server", c.config.Name),
				zap.Int("items", len(prompts)),
				zap.Int("cap", maxListPromptsItems))
			break
		}
		if page >= maxListPromptsPages {
			c.logger.Warn("upstream prompt pagination reached page cap; stopping",
				zap.String("server", c.config.Name),
				zap.Int("pages", page),
				zap.Int("cap", maxListPromptsPages))
			break
		}
		listReq.Params.Cursor = result.NextCursor
	}

	return prompts, nil
}

// GetPrompt resolves a single prompt by its unqualified name on the
// upstream server.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	c.mu.RLock()
	upstreamClient := c.client
	serverInfo := c.serverInfo
	transportType := c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || upstreamClient == nil {
		return nil, fmt.Errorf("client not connected")
	}

	// Mirror the ListPrompts gates (PR #973 review, finding F3): expose_prompts
	// was enforced only at list time, so a client that cached a prompt name (or
	// guesses it) could still fetch content from an opted-out server via
	// prompts/get. Enforce the same capability + expose_prompts checks here.
	// Unlike ListPrompts these return errors, not (nil, nil): a GetPrompt caller
	// must get either a result or an error, never a nil result.
	if serverInfo == nil {
		return nil, fmt.Errorf("server info not available")
	}
	if serverInfo.Capabilities.Prompts == nil {
		return nil, fmt.Errorf("server %s does not advertise prompts capability", c.config.Name)
	}
	if v := c.exposePrompts.Load(); v != nil && !*v {
		return nil, fmt.Errorf("prompts not exposed for server %s", c.config.Name)
	}

	// SSE transport requires request serialization to prevent concurrent request issues
	if transportType == "sse" {
		c.logger.Debug("SSE transport detected - serializing GetPrompt request",
			zap.String("server", c.config.Name),
			zap.String("prompt", name))
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
	}

	request := mcp.GetPromptRequest{}
	request.Params.Name = name
	request.Params.Arguments = args

	release, err := c.beginRequest(ctx, string(mcp.MethodPromptsGet))
	if err != nil {
		return nil, err
	}
	result, err := upstreamClient.GetPrompt(ctx, request)
	release()
	err = c.scrubSecretHeaders(err)
	if err != nil {
		return nil, fmt.Errorf("GetPrompt failed for '%s': %w", name, err)
	}

	return result, nil
}

// CompletePromptArgument asks the upstream for suggestions for one argument of
// a prompt, by its unqualified name. It returns (nil, nil) when the upstream
// does not advertise completions.
func (c *Client) CompletePromptArgument(ctx context.Context, name string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	c.mu.RLock()
	upstreamClient := c.client
	serverInfo := c.serverInfo
	transportType := c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || upstreamClient == nil {
		return nil, fmt.Errorf("client not connected")
	}
	if serverInfo == nil {
		return nil, fmt.Errorf("server info not available")
	}
	if serverInfo.Capabilities.Prompts == nil || serverInfo.Capabilities.Completions == nil {
		return nil, nil
	}

	// SSE transport requires request serialization to prevent concurrent request issues
	if transportType == "sse" {
		if err := c.lockSSERequest(ctx); err != nil {
			return nil, err
		}
		defer c.sseRequestMu.Unlock()
	}

	request := mcp.CompleteRequest{Params: mcp.CompleteParams{
		Ref:      mcp.PromptReference{Type: "ref/prompt", Name: name},
		Argument: arg,
		Context:  cc,
	}}
	release, err := c.beginRequest(ctx, string(mcp.MethodCompletionComplete))
	if err != nil {
		return nil, err
	}
	defer release()
	// Asked after the waits above, so an opt-out made meanwhile is honoured.
	if v := c.exposePrompts.Load(); v != nil && !*v {
		return nil, fmt.Errorf("prompts not exposed for server %s", c.config.Name)
	}
	result, err := upstreamClient.Complete(mptransport.WithResponseLimit(ctx, maxCompletionResponseBytes), request)
	if err = c.scrubSecretHeaders(err); err != nil {
		return nil, fmt.Errorf("completion failed for prompt '%s': %w", name, err)
	}
	return &result.Completion, nil
}
