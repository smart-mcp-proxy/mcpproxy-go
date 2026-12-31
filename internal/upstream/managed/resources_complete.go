package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// CompleteResourceArgument asks the upstream for suggestions for one argument
// of a resource template. As in ReadResource, the send check the context
// carries runs before session recovery starts and before each send. Failures
// are left to the caller to log: clients ask on every keystroke.
func (mc *Client) CompleteResourceArgument(ctx context.Context, pattern string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	if !mc.SupportsResources() {
		return nil, fmt.Errorf("%w: server offers no resources", core.ErrResourceReadRefused)
	}
	if err := core.RunResourceSendCheck(ctx); err != nil {
		return nil, err
	}
	epoch := mc.connectionEpoch.Load()
	var completion *mcp.Completion
	err := mc.withSession(ctx, string(mcp.MethodCompletionComplete), func() (e error) {
		completion, e = mc.coreClient.CompleteResourceArgument(ctx, pattern, arg, cc)
		return e
	})
	if err != nil {
		// A closed transport only, as for a prompt argument: a refused or an
		// abandoned request says nothing about the connection.
		if ctx.Err() == nil && !errors.Is(err, core.ErrResourceReadRefused) && isDeadTransportError(err) {
			mc.setErrorIfCurrentConnection(err, epoch)
		}
		return nil, err
	}
	return completion, nil
}
