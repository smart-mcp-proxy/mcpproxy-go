package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

// ListPrompts returns the prompts advertised by the upstream server.
func (mc *Client) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}

	var prompts []mcp.Prompt
	err := mc.withSession(ctx, string(mcp.MethodPromptsList), func() (e error) {
		prompts, e = mc.coreClient.ListPrompts(ctx)
		return e
	})
	if err != nil {
		mc.logger.Error("Failed to list prompts",
			zap.String("server", mc.GetConfig().Name),
			zap.Error(err))
		return nil, err
	}

	return prompts, nil
}

// GetPrompt resolves a single prompt by its unqualified name on the
// upstream server.
func (mc *Client) GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}

	promptEpoch := mc.connectionEpoch.Load()
	var result *mcp.GetPromptResult
	err := mc.withSession(ctx, string(mcp.MethodPromptsGet), func() (e error) {
		result, e = mc.coreClient.GetPrompt(ctx, name, args)
		return e
	})
	if err != nil {
		mc.classifyPromptGetError(ctx, err, promptEpoch)
		mc.logger.Error("GetPrompt failed",
			zap.String("server", mc.GetConfig().Name),
			zap.String("prompt", name),
			zap.Error(err))
		return nil, err
	}

	return result, nil
}

// CompletePromptArgument asks the upstream for suggestions for one argument of
// a prompt. Failures are left to the caller to log: clients ask on every
// keystroke.
func (mc *Client) CompletePromptArgument(ctx context.Context, name string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}

	epoch := mc.connectionEpoch.Load()
	var completion *mcp.Completion
	err := mc.withSession(ctx, string(mcp.MethodCompletionComplete), func() (e error) {
		completion, e = mc.coreClient.CompletePromptArgument(ctx, name, arg, cc)
		return e
	})
	if err != nil {
		// A closed transport only: a request the client dropped by typing on,
		// or a slow answer, says nothing about the connection.
		if ctx.Err() == nil && isDeadTransportError(err) {
			mc.setErrorIfCurrentConnection(err, epoch)
		}
		return nil, err
	}
	return completion, nil
}

// classifyPromptGetError decides what a failed prompts/get says about the
// connection, as on the tool-call (GH #965) and resources/read paths: a
// caller that canceled or hit its own deadline is not a dead server, and an
// ambiguous cancellation is probed, not trusted. Only an error the
// transport itself raised can mark the server unhealthy: a JSON-RPC error
// the server answered with (whatever its message says, e.g. a "timeout"
// word) means the connection works.
func (mc *Client) classifyPromptGetError(ctx context.Context, err error, epoch int64) {
	var transportErr *transport.Error
	switch {
	case ctx.Err() != nil:
	case !errors.As(err, &transportErr) && !isDeadTransportError(err):
	case !mc.isConnectionError(err):
	case isAmbiguousCancellationError(err):
		mc.probeAfterAmbiguousCallError(err)
	default:
		// Guarded: concurrent failures on one dead transport mark it
		// once, and never a connection Disconnect already replaced.
		mc.setErrorIfCurrentConnection(err, epoch)
	}
}
