package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// TestServiceWaitRefusalAudience is Spec 144 FR-043/FR-044a: the refusal names
// the service and its wait detail only for an administrator; a scoped caller
// reads that a service is in the way, nothing more.
func TestServiceWaitRefusalAudience(t *testing.T) {
	err := &upstream.WakeWaitingForServiceError{
		Server: "search",
		Wait:   &types.ServiceWait{Service: "searxng", Detail: "starting"},
	}

	admin := auth.WithAuthContext(context.Background(), auth.AdminContext())
	message, ok := serviceWaitRefusal(admin, err)
	require.True(t, ok)
	assert.Contains(t, message, "searxng")
	assert.Contains(t, message, "starting")
	assert.Contains(t, message, "retry")

	scopedCtx := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"search"}})
	require.True(t, auth.IsScopedCaller(scopedCtx))
	message, ok = serviceWaitRefusal(scopedCtx, err)
	require.True(t, ok)
	assert.Equal(t, "search is waiting for a service; retry", message)
	assert.NotContains(t, message, "searxng")
	assert.NotContains(t, message, "starting")

	_, ok = serviceWaitRefusal(admin, context.Canceled)
	assert.False(t, ok, "any other error is not a service refusal")
}
