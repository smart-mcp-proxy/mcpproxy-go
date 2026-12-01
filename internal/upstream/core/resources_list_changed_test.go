package core

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 139 PR-2 (FR-025): an upstream that announces resources.listChanged
// but not tools.listChanged still gets the standalone GET stream, and its
// notifications/resources/list_changed reaches the resources callback.
func TestResourcesListChanged_ResourceOnlyUpstreamOpensStream(t *testing.T) {
	up := newListenUpstream(false, 0)
	up.resourcesListChanged = true
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)

	c, _ := connectListenClient(t, srv.URL)
	changed := make(chan string, 8)
	c.SetOnResourcesChangedCallback(func(name string) { changed <- name })
	waitFor(t, "the GET stream", func() bool { return up.open.Load() == 1 })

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
	up.resourcesListChanged = true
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
