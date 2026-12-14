package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type handler func(mcp.ElicitationRequest) *mcp.ElicitationResult

func (h handler) Elicit(_ context.Context, r mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	return h(r), nil
}

func run(t *testing.T, h client.ElicitationHandler) (string, string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "log")
	require.NoError(t, err)
	defer f.Close()
	var opts []client.ClientOption
	if h != nil {
		opts = append(opts, client.WithElicitationHandler(h))
	}
	c, err := client.NewInProcessClientWithOptions(newServer(f, 5*time.Second, true), opts...)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, c.Start(ctx))
	_, err = c.Initialize(ctx, mcp.InitializeRequest{})
	require.NoError(t, err)
	res, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: toolName}})
	require.NoError(t, err)
	txt := ""
	for _, ct := range res.Content {
		if tc, ok := ct.(mcp.TextContent); ok {
			txt += tc.Text
		}
	}
	b, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return txt, string(b)
}

func answer(action mcp.ElicitationResponseAction, content any) handler {
	return func(mcp.ElicitationRequest) *mcp.ElicitationResult {
		return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: action, Content: content}}
	}
}

func TestAccept(t *testing.T) {
	var msgs []string
	var schemas []any
	h := handler(func(r mcp.ElicitationRequest) *mcp.ElicitationResult {
		msgs = append(msgs, r.Params.Message)
		schemas = append(schemas, r.Params.RequestedSchema)
		return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept, Content: map[string]any{"approve": true}}}
	})
	txt, log := run(t, h)
	require.Len(t, msgs, 2)
	require.Contains(t, msgs[1], "approve this call")
	require.Contains(t, txt, "form: action=accept")
	require.Contains(t, log, `"action":"accept"`)
	require.Contains(t, log, `"elicitation_set":true`)
}

func TestDeclineAndCancel(t *testing.T) {
	for _, a := range []mcp.ElicitationResponseAction{mcp.ElicitationResponseActionDecline, mcp.ElicitationResponseActionCancel} {
		txt, log := run(t, answer(a, nil))
		require.Contains(t, txt, "action="+string(a))
		require.Equal(t, 2, strings.Count(log, `"action":"`+string(a)+`"`))
	}
}

func TestNoCapability(t *testing.T) {
	txt, log := run(t, nil)
	require.Contains(t, txt, "error")
	require.Contains(t, log, `"elicitation_set":false`)
	require.Contains(t, log, `"outcome":"error"`)
}
