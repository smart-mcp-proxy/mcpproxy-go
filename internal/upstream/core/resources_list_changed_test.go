package core

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	proxytransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Spec 139 PR-2 (FR-025): an upstream that announces resources.listChanged
// but not tools.listChanged still gets the standalone GET stream, and its
// notifications/resources/list_changed reaches the resources callback.
func TestResourcesListChanged_ResourceOnlyUpstreamOpensStream(t *testing.T) {
	up := newListenUpstream(false, 0)
	up.resourcesListChanged = true
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)

	changed := make(chan string, 8)
	connectListenClientWith(t, srv.URL, func(c *Client) {
		c.SetOnResourcesChangedCallback(func(name string) { changed <- name })
	})
	waitFor(t, "the GET stream", func() bool { return up.open.Load() == 1 })
	select { // the open itself asks for one rebuild
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("the opened stream asked for no rebuild")
	}

	up.push(string(mcp.MethodNotificationResourcesListChanged))
	select {
	case name := <-changed:
		assert.Equal(t, "listen", name)
	case <-time.After(3 * time.Second):
		t.Fatal("resources/list_changed from the GET stream did not reach the callback")
	}
}

// A resources notification is admitted only while the connection and the
// upstream session it arrived on are still current (FR-025): one stamped
// with a retired session generation, or a replaced connection, is dropped.
func TestResourcesListChanged_RetiredSessionDropped(t *testing.T) {
	up := newListenUpstream(false, 0)
	// no GET stream: the dispatch is driven directly
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)

	c, _ := connectListenClient(t, srv.URL)
	changed := make(chan string, 8)
	c.SetOnResourcesChangedCallback(func(name string) { changed <- name })

	n := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}}
	old := c.currentNotificationStamp()
	require.NotNil(t, old.cl)

	c.sessionGen.Add(1) // an in-place re-initialize moved the session
	c.dispatchStampedNotification(n, old)
	select {
	case <-changed:
		t.Fatal("a notification from a retired session must be dropped")
	case <-time.After(200 * time.Millisecond):
	}

	c.dispatchStampedNotification(n, notificationStamp{cl: old.cl, gen: old.gen + 1})
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("a notification from the current session must be dispatched")
	}

	c.dispatchStampedNotification(n, notificationStamp{cl: nil, gen: old.gen + 1})
	select {
	case <-changed:
		t.Fatal("a notification from another connection must be dropped")
	case <-time.After(200 * time.Millisecond):
	}
}

// The dispatch queue admits resources/list_changed and coalesces it like the
// other list changes.
func TestNotificationQueue_AdmitsResourcesListChanged(t *testing.T) {
	q := newNotificationQueue()
	n := mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}}
	q.push(n)
	q.push(n)
	got := q.take()
	require.Len(t, got, 1)
	assert.Equal(t, string(mcp.MethodNotificationResourcesListChanged), got[0].Method)
}

func TestAdvertisesListenCapabilities(t *testing.T) {
	assert.False(t, wantsListenStream(nil))
	info := &mcp.InitializeResult{}
	assert.False(t, wantsListenStream(info))
	info.Capabilities.Resources = &struct {
		Subscribe   bool `json:"subscribe,omitempty"`
		ListChanged bool `json:"listChanged,omitempty"`
	}{Subscribe: true}
	assert.True(t, wantsListenStream(info))
}

// A re-initialize of a connection that is no longer current never advances
// the session generation the replacement's notifications are stamped with.
func TestAdvanceSessionGenIfCurrent(t *testing.T) {
	up := newListenUpstream(false, 0)
	// no GET stream: the dispatch is driven directly
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	c, _ := connectListenClient(t, srv.URL)
	cur := c.currentNotificationStamp()
	assert.False(t, c.advanceSessionGenIfCurrent(nil))
	assert.Equal(t, cur.gen, c.sessionGen.Load())
	assert.True(t, c.advanceSessionGenIfCurrent(cur.cl))
	assert.Equal(t, cur.gen+1, c.sessionGen.Load())
}

// When the reader of a GET stream ends on its own (not a teardown), what it
// already queued from the current session is still dispatched, even when the
// dispatcher was busy with an earlier notification at that moment.
func TestListChangedStream_NaturalEndDrainsTheQueue(t *testing.T) {
	up := newListenUpstream(false, 0)
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	c, _ := connectListenClient(t, srv.URL)

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	c.SetOnToolsChangedCallback(func(string) {
		entered <- struct{}{}
		<-release
	})
	resources := make(chan string, 4)
	c.SetOnResourcesChangedCallback(func(name string) { resources <- name })

	s := naturallyEndingStream(c, entered)
	c.runListChangedStream(s)
	<-s.done
	close(release)
	select {
	case <-resources:
	case <-time.After(3 * time.Second):
		t.Fatal("a queued resources/list_changed was lost when the reader ended")
	}
}

// naturallyEndingStream is a stream whose reader queues a tools change, waits
// until the dispatcher is busy with it (entered), queues a resources change
// and ends on its own.
func naturallyEndingStream(c *Client, entered chan struct{}) *listChangedStream {
	s := &listChangedStream{done: make(chan struct{}), readerDone: make(chan struct{}),
		queue: newNotificationQueue(), stamp: c.currentNotificationStamp()}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.drainCtx, s.drainCancel = context.WithCancel(context.Background())
	tools := mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationToolsListChanged)}}
	res := mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}}
	s.run = func(context.Context) proxytransport.ListenEnd {
		s.queue.push(tools)
		<-entered // the dispatcher is now busy in the tools callback
		s.queue.push(res)
		return proxytransport.ListenEnd{Reason: proxytransport.ListenUnsupported}
	}
	return s
}

// A teardown after the reader ended on its own still ends the drain: what was
// queued is not dispatched after a disconnect.
func TestListChangedStream_TeardownEndsTheDrain(t *testing.T) {
	up := newListenUpstream(false, 0)
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	c, _ := connectListenClient(t, srv.URL)

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	c.SetOnToolsChangedCallback(func(string) {
		entered <- struct{}{}
		<-release
	})
	resources := make(chan string, 4)
	c.SetOnResourcesChangedCallback(func(name string) { resources <- name })

	s := naturallyEndingStream(c, entered)
	c.listenMu.Lock()
	c.listen = s
	c.listenMu.Unlock()
	c.runListChangedStream(s)
	<-s.done
	assert.True(t, c.listChangedStreamRunning(), "the stream stays registered while its drain runs")
	c.stopListChangedStream(false)
	close(release)
	select {
	case <-resources:
		t.Fatal("dispatched after the teardown")
	case <-time.After(300 * time.Millisecond):
	}
}

// A retired instance asks for no rebuild, even with its connection in place.
func TestResourcesListChanged_RetiredInstanceDropped(t *testing.T) {
	up := newListenUpstream(false, 0)
	// no GET stream: the dispatch is driven directly
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	c, _ := connectListenClient(t, srv.URL)
	changed := make(chan string, 4)
	c.SetOnResourcesChangedCallback(func(name string) { changed <- name })
	stamp := c.currentNotificationStamp()
	c.Gate().Retire()
	n := mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}}
	c.dispatchStampedNotification(n, stamp)
	select {
	case <-changed:
		t.Fatal("a retired instance's notification must be dropped")
	case <-time.After(200 * time.Millisecond):
	}
}

// A resource change sent while the GET stream was down is not replayed: a
// re-opened stream asks for one rebuild itself.
func TestResourcesListChanged_OpenedStreamAsksForARebuild(t *testing.T) {
	old := listChangedStreamOptions
	listChangedStreamOptions.MinBackoff = 20 * time.Millisecond
	listChangedStreamOptions.MaxBackoff = 50 * time.Millisecond
	t.Cleanup(func() { listChangedStreamOptions = old })
	up := newListenUpstream(false, 0)
	up.resourcesListChanged = true
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	changed := make(chan string, 8)
	connectListenClientWith(t, srv.URL, func(c *Client) {
		c.SetOnResourcesChangedCallback(func(name string) { changed <- name })
	})
	waitFor(t, "the GET stream", func() bool { return up.open.Load() == 1 })
	select {
	case <-changed: // the first open asks for one rebuild too
	case <-time.After(3 * time.Second):
		t.Fatal("an opened stream must ask for a rebuild")
	}
	up.push("") // the upstream ends the stream
	waitFor(t, "a second GET", func() bool { return up.gets.Load() >= 2 && up.open.Load() == 1 })
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("a re-opened stream must ask for a rebuild")
	}
}

// connectListenClientWith is connectListenClient with setup run on the
// client before it connects (callbacks the first stream open already uses).
func connectListenClientWith(t *testing.T, url string, setup func(*Client)) *Client {
	t.Helper()
	disableOAuthForTest(t)
	cfg := &config.ServerConfig{Name: "listen", Protocol: "streamable-http", URL: url, Enabled: true}
	c, err := NewClient("listen", cfg, zap.NewNop(), nil, nil, nil, secret.NewResolver())
	require.NoError(t, err)
	setup(c)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { _ = c.Disconnect() })
	return c
}
