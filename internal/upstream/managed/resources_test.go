package managed

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Spec 139: a JSON-RPC error the server answered with is not evidence about
// the connection, whatever its message says; only a transport error is.
func TestClassifyResourceReadError_ApplicationErrorKeepsConnection(t *testing.T) {
	mc := newTestClientForHealth(t)
	appErr := fmt.Errorf("resources/read failed: %w", errors.New("storage backend connection reset"))
	mc.classifyResourceReadError(context.Background(), appErr, mc.connectionEpoch.Load())
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())

	transportErr := fmt.Errorf("resources/read failed: %w",
		transport.NewError(errors.New("dial tcp 127.0.0.1:1: connect: connection refused")))
	mc.classifyResourceReadError(context.Background(), transportErr, mc.connectionEpoch.Load())
	assert.Equal(t, types.StateError, mc.StateManager.GetState())
}
