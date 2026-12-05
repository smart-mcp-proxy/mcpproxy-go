package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// instructionsUpstream serves one read-only tool and, when instructions is
// not empty, those instructions in its initialize result.
func instructionsUpstream(t *testing.T, name, tool, instructions string) string {
	t.Helper()
	opts := []mcpserver.ServerOption{mcpserver.WithToolCapabilities(true)}
	if instructions != "" {
		opts = append(opts, mcpserver.WithInstructions(instructions))
	}
	s := mcpserver.NewMCPServer(name, "1.0.0-test", opts...)
	s.AddTool(mcp.NewTool(tool, mcp.WithDescription("Looks up weather forecast data"), mcp.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
	t.Cleanup(hs.Close)
	return hs.URL
}

// On /mcp the client only gets mcpproxy's own initialize instructions, so
// retrieve_tools and describe_tool carry the upstreams' instructions next to
// their tools.
func TestE2E_UpstreamInstructionsInRetrieveAndDescribe(t *testing.T) {
	const guidance = "Pages load at a person's pace. Use forecast before alerts."
	servers := []*config.ServerConfig{
		fwdServerCfg("guided", instructionsUpstream(t, "guided", "forecast", guidance)),
		fwdServerCfg("plain", instructionsUpstream(t, "plain", "weather_now", "")),
	}
	env := startFwdEnv(t, servers, nil)
	c := env.fwdClient("/mcp", nil)
	ctx := context.Background()

	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = tool
		req.Params.Arguments = args
		res, err := c.CallTool(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, fwdText(res))
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(fwdText(res)), &out), fwdText(res))
		return out
	}

	got := call("retrieve_tools", map[string]any{"query": "weather forecast"})
	require.Len(t, got["tools"], 2, "both servers' tools match")
	assert.Equal(t, map[string]any{"guided": guidance}, got["server_instructions"],
		"only the server that sent instructions is listed")
	assert.Contains(t, got["usage_instructions"], "SERVER INSTRUCTIONS")

	got = call("retrieve_tools", map[string]any{"query": "weather forecast", "server": "plain"})
	assert.NotContains(t, got, "server_instructions", "no tool from a server with instructions")
	assert.NotContains(t, got["usage_instructions"], "SERVER INSTRUCTIONS")

	got = call("describe_tool", map[string]any{"tool_ids": []any{"guided:forecast", "plain:weather_now"}})
	assert.Equal(t, map[string]any{"guided": guidance}, got["server_instructions"])
}

// Truncation keeps the start of the response, where server_instructions sorts:
// over tool_response_limit the instructions are dropped so the tools fit.
func TestE2E_UpstreamInstructionsGiveWayToTheResponseLimit(t *testing.T) {
	const guidance = "Forecasts come from a regional weather service that updates every hour, so a second call within the hour returns the same data. " +
		"Ask for one city at a time; a request for several cities is answered for the first one only. " +
		"Temperatures are in Celsius and wind speeds in kilometres per hour unless the request names other units. " +
		"When the service is down the tool says so in its result instead of failing, and the agent should tell the user and try again later. " +
		"Alerts cover storms, floods and heat waves for the next two days and are empty when there are none."
	servers := []*config.ServerConfig{fwdServerCfg("guided", instructionsUpstream(t, "guided", "forecast", guidance))}
	env := startFwdEnv(t, servers, func(cfg *config.Config, _ string) { cfg.ToolResponseLimit = 1500 })
	c := env.fwdClient("/mcp", nil)

	req := mcp.CallToolRequest{}
	req.Params.Name = "retrieve_tools"
	req.Params.Arguments = map[string]any{"query": "weather forecast"}
	res, err := c.CallTool(context.Background(), req)
	require.NoError(t, err)
	text := fwdText(res)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &got), "the response fits without truncation: %s", text)
	require.Len(t, got["tools"], 1)
	assert.NotContains(t, got, "server_instructions")
	assert.NotContains(t, got["usage_instructions"], "SERVER INSTRUCTIONS")
}
