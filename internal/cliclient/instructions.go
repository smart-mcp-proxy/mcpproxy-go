package cliclient

import (
	"context"
	"net/http"
	"net/url"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Spec 146: client calls of the administrator-only instructions doors. A
// 409 review_out_of_date comes back as *SkillsStaleReviewError (no names),
// every other refusal as *APIError carrying the daemon's message.

func instructionsPath(serverName, suffix string) string {
	return "/api/v1/servers/" + url.PathEscape(serverName) + "/instructions" + suffix
}

// GetServerInstructions reads GET /api/v1/servers/{id}/instructions.
func (c *Client) GetServerInstructions(ctx context.Context, serverName string) (*contracts.InstructionsResponse, error) {
	var out contracts.InstructionsResponse
	if err := c.skillsRequest(ctx, http.MethodGet, instructionsPath(serverName, ""), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ApproveServerInstructions runs POST …/instructions/approve.
func (c *Client) ApproveServerInstructions(ctx context.Context, serverName string, req contracts.InstructionsApproveRequest) (*contracts.InstructionsDecisionResponse, error) {
	var out contracts.InstructionsDecisionResponse
	if err := c.skillsRequest(ctx, http.MethodPost, instructionsPath(serverName, "/approve"), nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetServerInstructionsBlocked runs POST …/instructions/block or /unblock.
func (c *Client) SetServerInstructionsBlocked(ctx context.Context, serverName string, blocked bool, req contracts.InstructionsBlockRequest) (*contracts.InstructionsDecisionResponse, error) {
	route := "/unblock"
	if blocked {
		route = "/block"
	}
	var out contracts.InstructionsDecisionResponse
	if err := c.skillsRequest(ctx, http.MethodPost, instructionsPath(serverName, route), nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
