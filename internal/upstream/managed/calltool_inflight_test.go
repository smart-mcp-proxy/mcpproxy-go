package managed

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingToolCaller blocks CallTool until release is closed, so tests can
// observe the managed client's state while a call is genuinely in flight.
type blockingToolCaller struct {
	release  chan struct{}
	started  chan struct{}
	startOne chan struct{} // sends a token each time CallTool is entered
}

func newBlockingToolCaller() *blockingToolCaller {
	return &blockingToolCaller{
		release:  make(chan struct{}),
		started:  make(chan struct{}, 8),
		startOne: make(chan struct{}, 8),
	}
}

func (b *blockingToolCaller) CallTool(ctx context.Context, _ string, _ map[string]interface{}) (*mcp.CallToolResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return &mcp.CallToolResult{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestCallTool_InFlightCounterTracksRealCall is the end-to-end wiring proof
// for the #1317 fix: mc.hasInFlightToolCall() must reflect a REAL call
// dispatched through the public CallTool() entry point (not just a
// hand-set counter), for the whole duration it is blocked on the transport,
// and drop back to false the moment it returns.
func TestCallTool_InFlightCounterTracksRealCall(t *testing.T) {
	mc := newTestClientForHealth(t)
	fake := newBlockingToolCaller()
	mc.toolInvoker = fake

	assert.False(t, mc.hasInFlightToolCall(), "no call has started yet")

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mc.CallTool(context.Background(), "navigate_page", map[string]interface{}{"url": "https://example.com"})
	}()

	select {
	case <-fake.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the fake tool call to start")
	}

	require.Eventually(t, mc.hasInFlightToolCall, time.Second, 5*time.Millisecond,
		"the in-flight counter must be set while the call is blocked on the transport")

	close(fake.release) // let the call return, as if consent were finally granted

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CallTool to return")
	}

	require.Eventually(t, func() bool { return !mc.hasInFlightToolCall() }, time.Second, 5*time.Millisecond,
		"the in-flight counter must clear once the call returns")
}

// TestIdleSleepBookkeeping_BracketsToolDispatch proves the idle-sleep activity
// stamp and in-flight count live inside the managed client's own dispatch, for
// both entry points (unpinned CallTool and pinned CallToolOnEpoch). The count
// must be non-zero for the whole blocked dispatch and drop on return; the
// activity edge must move before the transport is entered.
func TestIdleSleepBookkeeping_BracketsToolDispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*Client) (*mcp.CallToolResult, error)
	}{
		{"CallTool", func(mc *Client) (*mcp.CallToolResult, error) {
			return mc.CallTool(context.Background(), "t", nil)
		}},
		{"CallToolOnEpoch", func(mc *Client) (*mcp.CallToolResult, error) {
			return mc.CallToolOnEpoch(context.Background(), "t", nil, mc.connectionEpoch.Load())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := newTestClientForHealth(t)
			fake := newBlockingToolCaller()
			mc.toolInvoker = fake
			require.True(t, mc.LastActivity().IsZero(), "fixture: no stamp before the dispatch")

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = tc.call(mc)
			}()

			select {
			case <-fake.started:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for the fake tool call to start")
			}
			require.Eventually(t, func() bool { return mc.InFlightCalls() == 1 }, time.Second, 5*time.Millisecond,
				"the idle-sleep in-flight count must be set for the whole blocked dispatch")
			assert.True(t, mc.LastActivity().IsZero(),
				"the activity edge is stamped at the end of the call, not when the transport is entered")

			close(fake.release)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for the call to return")
			}
			assert.Zero(t, mc.InFlightCalls(), "the deferred EndCall must clear the count")
			assert.False(t, mc.LastActivity().IsZero(), "an admitted call stamps activity at its end")
		})
	}
}

// TestIdleSleepBookkeeping_RefusedToolDispatchDoesNotStamp is the other half of
// FR-007: a call the client refuses before the transport (here: not connected)
// is not activity, so the idle clock must not move and the in-flight count must
// still be balanced.
func TestIdleSleepBookkeeping_RefusedToolDispatchDoesNotStamp(t *testing.T) {
	mc := newTestClientForHealth(t)
	mc.StateManager.Reset() // disconnected: the call is refused before the transport
	require.False(t, mc.IsConnected())

	res, err := mc.CallTool(context.Background(), "t", nil)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.True(t, mc.LastActivity().IsZero(), "a refused call must not stamp the idle clock")
	assert.Zero(t, mc.InFlightCalls(), "the deferred EndCall must clear the count on the refusal path too")
}
