package cliclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
)

// ErrUnauthorized indicates that the daemon rejected the request with HTTP 401.
var ErrUnauthorized = errors.New("unauthorized")

// RoutingInfo is the part of GET /api/v1/routing the CLI renders.
type RoutingInfo struct {
	RoutingMode            string `json:"routing_mode"`
	ToolResponseMode       string `json:"tool_response_mode"`
	DirectToolResponseMode string `json:"direct_tool_response_mode"`
	// AutoRouting is nil in the fixed modes and from a daemon older than it.
	AutoRouting *autoroute.Status `json:"auto_routing"`
}

// GetRouting reads the served routing mode and, under auto, its decision.
func (c *Client) GetRouting(ctx context.Context) (*RoutingInfo, error) {
	resp, err := c.get(ctx, "/api/v1/routing")
	if err != nil {
		return nil, fmt.Errorf("failed to call routing API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: routing API returned status %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("routing API returned status %d", resp.StatusCode)
	}
	var body struct {
		Success bool         `json:"success"`
		Data    *RoutingInfo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("failed to parse routing response: %w", err)
	}
	if !body.Success || body.Data == nil || body.Data.RoutingMode == "" {
		return nil, fmt.Errorf("the routing response names no mode")
	}
	return body.Data, nil
}

// Probe asks for GET /api/v1/status and returns the HTTP status. isDaemon
// tells an answer of MCPProxy, which labels every answer with a request id,
// from one of another program on the same port.
func (c *Client) Probe(ctx context.Context) (status int, isDaemon bool, err error) {
	resp, err := c.get(ctx, "/api/v1/status")
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get(reqcontext.RequestIDHeader) != "", nil
}

func (c *Client) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, http.NoBody)
	if err != nil {
		return nil, err
	}
	return c.httpClient.Do(req)
}
