package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Spec 139: a JSON-RPC error the server answered with is not evidence about
// the connection, whatever its message says; only a transport error is.
func TestApplyRequestFailure_ApplicationErrorKeepsConnection(t *testing.T) {
	mc := newTestClientForHealth(t)
	appErr := fmt.Errorf("resources/read failed: %w", errors.New("storage backend connection reset"))
	mc.applyRequestFailure(context.Background(), appErr, mc.connectionEpoch.Load())
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())

	transportErr := fmt.Errorf("resources/read failed: %w",
		transport.NewError(errors.New("dial tcp 127.0.0.1:1: connect: connection refused")))
	mc.applyRequestFailure(context.Background(), transportErr, mc.connectionEpoch.Load())
	assert.Equal(t, types.StateError, mc.StateManager.GetState())
}

// countedResourceUpstream is a fixture server that counts the resource
// requests reaching it, over HTTP: the SDK's hooks miss a method the server
// does not support.
func countedResourceUpstream(t *testing.T, opts ...mcpserver.ServerOption) (url string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	h := mcpserver.NewStreamableHTTPServer(mcpserver.NewMCPServer("up", "0", opts...))
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		if strings.HasPrefix(msg.Method, "resources/") || msg.Method == string(mcp.MethodCompletionComplete) {
			requests.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { closeHTTPFixture(fixture) })
	return fixture.URL, requests
}

// Spec 139 FR-003/FR-016: a server that offers no resources is asked nothing,
// and neither is one that is not connected.
func TestManagedClient_ResourceRequestsNotSent(t *testing.T) {
	url, requests := countedResourceUpstream(t, mcpserver.WithToolCapabilities(true))
	c := connectedManagedTestClient(t, url)
	ctx := context.Background()
	calls := func(c *Client) map[string]error {
		_, readErr := c.ReadResource(ctx, "file:///a")
		_, completeErr := c.CompleteResourceArgument(ctx, "file:///{p}", mcp.CompleteArgument{Name: "p"}, mcp.CompleteContext{})
		return map[string]error{"read": readErr, "complete": completeErr}
	}

	for name, err := range calls(c) {
		assert.ErrorIs(t, err, core.ErrResourceReadRefused, name)
	}
	assert.ErrorIs(t, c.SubscribeResource(ctx, "file:///a", c.connectionEpoch.Load(), c.SessionGeneration()), core.ErrResourceReadRefused)
	rs, listing, err := c.ListResources(ctx)
	require.NoError(t, err)
	assert.Empty(t, rs)
	assert.True(t, listing.Complete, "nothing to list is a whole listing")
	ts, listing, err := c.ListResourceTemplates(ctx)
	require.NoError(t, err)
	assert.Empty(t, ts)
	assert.True(t, listing.Complete)
	assert.Zero(t, requests.Load())
	assert.True(t, c.IsConnected())

	off := newTestDisconnectedClient(t)
	for name, err := range calls(off) {
		assert.ErrorIs(t, err, core.ErrResourceReadRefused, name)
	}
	_, _, err = off.ListResources(ctx)
	assert.Error(t, err)
	assert.ErrorIs(t, off.SubscribeResource(ctx, "file:///a", 0, 0), core.ErrSessionChanged)
	assert.NoError(t, off.UnsubscribeResource(ctx, "file:///a", 0, 0), "the subscription went with the connection")
}

// Spec 139 FR-015: the send check of the caller stops every request before
// anything is sent, and does not count against the connection.
func TestManagedClient_ResourceSendCheckRefuses(t *testing.T) {
	url, requests := countedResourceUpstream(t, mcpserver.WithResourceCapabilities(true, false), mcpserver.WithCompletions())
	c := connectedManagedTestClient(t, url)
	ctx := core.WithResourceSendCheck(context.Background(), func() error { return errors.New("not admitted") })

	_, err := c.ReadResource(ctx, "file:///a")
	assert.ErrorIs(t, err, core.ErrResourceReadRefused)
	_, err = c.CompleteResourceArgument(ctx, "file:///{p}", mcp.CompleteArgument{Name: "p"}, mcp.CompleteContext{})
	assert.ErrorIs(t, err, core.ErrResourceReadRefused)
	assert.ErrorIs(t, c.SubscribeResource(ctx, "file:///a", c.connectionEpoch.Load(), c.SessionGeneration()), core.ErrResourceReadRefused)
	_, _, err = c.ListResources(ctx)
	assert.ErrorIs(t, err, core.ErrResourceReadRefused)
	_, _, err = c.ListResourceTemplates(ctx)
	assert.ErrorIs(t, err, core.ErrResourceReadRefused)
	assert.Zero(t, requests.Load())
	assert.True(t, c.IsConnected())
}

// Spec 139 FR-028: a subscription is made and given up only on the connection
// and session the caller checked.
func TestManagedClient_SubscriptionIsPinned(t *testing.T) {
	url, requests := countedResourceUpstream(t, mcpserver.WithResourceCapabilities(true, false))
	c := connectedManagedTestClient(t, url)
	ctx := context.Background()
	epoch, session := c.connectionEpoch.Load(), c.SessionGeneration()

	assert.ErrorIs(t, c.SubscribeResource(ctx, "file:///a", epoch-1, session), core.ErrSessionChanged)
	assert.ErrorIs(t, c.SubscribeResource(ctx, "file:///a", epoch, session+1), core.ErrSessionChanged)
	assert.NoError(t, c.UnsubscribeResource(ctx, "file:///a", epoch-1, session))
	assert.NoError(t, c.UnsubscribeResource(ctx, "file:///a", epoch, session+1))
	assert.Zero(t, requests.Load())

	require.NoError(t, c.SubscribeResource(ctx, "file:///a", epoch, session))
	require.NoError(t, c.UnsubscribeResource(ctx, "file:///a", epoch, session))
	assert.EqualValues(t, 2, requests.Load())
	assert.True(t, c.IsConnected())
}
