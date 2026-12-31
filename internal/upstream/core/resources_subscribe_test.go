package core

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func subscribeUpstream(t *testing.T) (*listenUpstream, string) {
	t.Helper()
	up := newListenUpstream(false, 0)
	up.resourcesSubscribe = true
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	return up, srv.URL
}

func updatedNotification(uri string) mcp.JSONRPCNotification {
	n := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationResourceUpdated}}
	n.Params.AdditionalFields = map[string]any{"uri": uri}
	return n
}

// Spec 139 PR-3: a subscription reaches the upstream with its own URI, and an
// update for it reaches the callback with the session it arrived on.
func TestSubscribeResource_RoundTrip(t *testing.T) {
	up, url := subscribeUpstream(t)
	type update struct {
		uri     string
		session uint64
	}
	updates := make(chan update, 8)
	c := connectListenClientWith(t, url, func(c *Client) {
		c.SetOnResourceUpdatedCallback(func(uri string, session uint64, current func() bool) {
			assert.True(t, current())
			updates <- update{uri, session}
		})
	})
	waitFor(t, "the GET stream", func() bool { return up.open.Load() == 1 })
	require.True(t, c.SupportsResourceSubscriptions())
	require.NoError(t, c.SubscribeResource(context.Background(), "file:///a.md", nil))

	// Two resources that change together are two updates.
	up.pushUpdated("file:///a.md")
	up.pushUpdated("file:///b.md")
	for _, want := range []string{"file:///a.md", "file:///b.md"} {
		select {
		case got := <-updates:
			assert.Equal(t, update{want, c.SessionGeneration()}, got)
		case <-time.After(3 * time.Second):
			t.Fatalf("no update for %s", want)
		}
	}
	require.NoError(t, c.UnsubscribeResource(context.Background(), "file:///a.md", nil))
	assert.Equal(t, []string{"sess-0001 resources/subscribe file:///a.md", "sess-0001 resources/unsubscribe file:///a.md"}, up.subRequests())
}

// Every refusal happens before anything is sent.
func TestSubscribeResource_RefusedBeforeSending(t *testing.T) {
	no := false
	cases := []struct {
		name  string
		setup func(*listenUpstream)
		act   func(context.Context, *Client) context.Context
		is    error
	}{
		{"no subscribe capability", func(u *listenUpstream) { u.resourcesSubscribe, u.resourcesListChanged = false, true }, nil, ErrResourceSubscriptionsUnsupported},
		{"opted out", nil, func(ctx context.Context, c *Client) context.Context { c.SetExposeResources(&no); return ctx }, nil},
		{"announced skills", nil, func(ctx context.Context, c *Client) context.Context { c.skillsSeen.Store(true); return ctx }, nil},
		{"send check", nil, func(ctx context.Context, _ *Client) context.Context {
			return WithResourceSendCheck(ctx, func() error { return errors.New("revoked") })
		}, nil},
		{"older session", nil, func(ctx context.Context, c *Client) context.Context {
			ctx = WithSessionGeneration(ctx, c.SessionGeneration())
			c.sessionGen.Add(1)
			return ctx
		}, ErrSessionChanged},
		{"cancelled", nil, func(ctx context.Context, _ *Client) context.Context {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx
		}, context.Canceled},
		{"retired", nil, func(ctx context.Context, c *Client) context.Context { c.Gate().Retire(); return ctx }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, url := subscribeUpstream(t)
			if tc.setup != nil {
				tc.setup(up)
			}
			c := connectListenClientWith(t, url, func(*Client) {})
			ctx := context.Background()
			if tc.act != nil {
				ctx = tc.act(ctx, c)
			}
			err := c.SubscribeResource(ctx, "file:///a.md", nil)
			require.ErrorIs(t, err, ErrResourceReadRefused)
			if tc.is != nil {
				require.ErrorIs(t, err, tc.is)
			}
			assert.Empty(t, up.subRequests())
		})
	}
}

// Unsubscribing gives something up, so an opt-out does not block it; a
// session that is gone has no subscription left to give up.
func TestUnsubscribeResource_AfterOptOutAndSessionChange(t *testing.T) {
	up, url := subscribeUpstream(t)
	c := connectListenClientWith(t, url, func(*Client) {})
	ctx := WithSessionGeneration(context.Background(), c.SessionGeneration())
	no := false
	c.SetExposeResources(&no)
	require.NoError(t, c.UnsubscribeResource(ctx, "file:///a.md", nil))
	assert.Len(t, up.subRequests(), 1)

	c.sessionGen.Add(1)
	require.NoError(t, c.UnsubscribeResource(ctx, "file:///a.md", nil))
	assert.Len(t, up.subRequests(), 1, "nothing is sent to the new session")

	up.forget() // the upstream no longer knows the session
	require.NoError(t, c.UnsubscribeResource(context.Background(), "file:///a.md", nil))
}

// An update is admitted only while the session it arrived on is current.
func TestResourceUpdated_RetiredSessionDropped(t *testing.T) {
	_, url := subscribeUpstream(t)
	got := make(chan string, 8)
	c := connectListenClientWith(t, url, func(c *Client) {
		c.SetOnResourceUpdatedCallback(func(uri string, _ uint64, _ func() bool) { got <- uri })
	})
	old := c.currentNotificationStamp()
	c.sessionGen.Add(1)
	c.dispatchStampedNotification(updatedNotification("file:///old"), old)
	c.dispatchStampedNotification(updatedNotification("file:///none"), notificationStamp{gen: old.gen + 1})
	c.dispatchStampedNotification(updatedNotification(""), c.currentNotificationStamp())
	c.dispatchStampedNotification(updatedNotification("file:///new"), c.currentNotificationStamp())
	c.Gate().Retire()
	c.dispatchStampedNotification(updatedNotification("file:///retired"), c.currentNotificationStamp())
	require.Len(t, got, 1)
	assert.Equal(t, "file:///new", <-got)
}

// Updates are coalesced per URI only, are bounded, and never crowd out a
// list change.
func TestNotificationQueue_ResourceUpdates(t *testing.T) {
	q := newNotificationQueue()
	q.push(updatedNotification("file:///a"))
	q.push(updatedNotification("file:///a"))
	q.push(updatedNotification(""))
	q.push(updatedNotification("file:///" + strings.Repeat("x", maxResourceUpdateURIBytes)))
	assert.Len(t, q.take(), 1)

	for i := range maxQueuedResourceUpdates + 10 {
		q.push(updatedNotification(fmt.Sprintf("file:///%d", i)))
	}
	q.push(mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}})
	got := q.take()
	require.Len(t, got, maxQueuedResourceUpdates+1)
	assert.Equal(t, string(mcp.MethodNotificationResourcesListChanged), got[len(got)-1].Method)

	q.push(updatedNotification("file:///0"))
	assert.Len(t, q.take(), 1, "a taken URI can be queued again")

	big := updatedNotification("file:///big")
	big.JSONRPC = strings.Repeat("2", 1<<20)
	big.Params.Meta = map[string]any{"pad": strings.Repeat("x", 1<<20)}
	big.Params.AdditionalFields["pad"] = strings.Repeat("x", 1<<20)
	q.push(big)
	assert.Equal(t, []mcp.JSONRPCNotification{updatedNotification("file:///big")}, q.take(), "only the URI is kept")
}

// The caller's connection check decides on the connection the request would
// use: a refusal sends nothing, and there is nothing to give up there.
func TestSubscribeResource_OtherConnection(t *testing.T) {
	up, url := subscribeUpstream(t)
	c := connectListenClientWith(t, url, func(*Client) {})
	moved := func() error { return ErrSessionChanged }
	require.ErrorIs(t, c.SubscribeResource(context.Background(), "file:///a.md", moved), ErrSessionChanged)
	require.NoError(t, c.UnsubscribeResource(context.Background(), "file:///a.md", moved))
	assert.Empty(t, up.subRequests())
}

// A panicking admission check leaves neither the session gate nor the SSE
// lock held.
func TestResourceRequest_PanickingCheckReleases(t *testing.T) {
	_, url := subscribeUpstream(t)
	c := connectListenClientWith(t, url, func(*Client) {})
	ctx := WithResourceSendCheck(context.Background(), func() error { panic("check") })
	assert.Panics(t, func() { _, _ = c.ReadResource(ctx, "file:///a.md") })
	gctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := c.sessionGate.acquireExclusive(gctx)
	require.NoError(t, err)
	release()
}
