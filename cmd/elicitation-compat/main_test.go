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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = c.Close() })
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
	require.Contains(t, log, `"call_id":1`)
	require.Contains(t, log, `"session_id":"`)
	// confirm: empty schema; form: required boolean approve
	require.Equal(t, map[string]any{"type": "object", "properties": map[string]any{}}, schemas[0])
	form, ok := schemas[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"approve"}, toAny(form["required"]))
	props, _ := form["properties"].(map[string]any)
	appr, _ := props["approve"].(map[string]any)
	require.Equal(t, "boolean", appr["type"])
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

func toAny(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = e
		}
		return out
	}
	return nil
}

func TestLogWriteFailureFailsCall(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "log")
	require.NoError(t, err)
	require.NoError(t, f.Close()) // writes now fail
	c, err := client.NewInProcessClientWithOptions(newServer(f, time.Second, true),
		client.WithElicitationHandler(answer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": true})))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(ctx))
	_, err = c.Initialize(ctx, mcp.InitializeRequest{})
	require.NoError(t, err)
	res, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: toolName}})
	require.NoError(t, err)
	require.True(t, res.IsError)
}
