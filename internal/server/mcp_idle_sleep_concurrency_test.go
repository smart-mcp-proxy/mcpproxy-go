package server

// mcp_idle_sleep_concurrency_test.go - SC-003 for a sleeping server: many
// concurrent calls start exactly ONE upstream process and ALL return results.
// A caller that arrives after the wake's connect edge but before its tool
// discovery has published must wait for that discovery, not be refused with
// the discovery-window permission error.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// TestIdleSleep_ConcurrentCallersAllSucceedDuringWakeDiscovery runs both
// orderings a concurrent caller can meet after the wake's connect: the
// StateView already published the connect edge (Connected, no discovery stamp
// for the new generation), and the StateView still reads the server as not
// connected while the live client is already connected (the connect event is
// in flight). In both, every caller must end with a result.
func TestIdleSleep_ConcurrentCallersAllSucceedDuringWakeDiscovery(t *testing.T) {
	t.Run("connect edge published, discovery still pending", func(t *testing.T) {
		runConcurrentWakeWindow(t, true)
	})
	t.Run("connect event still in flight, live client connected", func(t *testing.T) {
		runConcurrentWakeWindow(t, false)
	})
}

// runConcurrentWakeWindow wakes one sleeping server with a first caller, then
// releases a second wave of callers into the post-connect, pre-discovery
// window and proves they all succeed on the one connection.
func runConcurrentWakeWindow(t *testing.T, connectEdgePublished bool) {
	const callers = 20

	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up, handshakeEntered, release, initializes := startJoinableUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	seedWakeContract(t, proxy, "sleepy", "echo", nil)
	sleepTestServer(t, proxy, rt, "sleepy")

	type answer struct {
		text string
		err  error
	}
	// The first caller is the wake: it starts the one connect attempt.
	first := make(chan answer, 1)
	go func() {
		text, err := callToolRead(proxy, adminCtx(), "sleepy:echo")
		first <- answer{text, err}
	}()
	select {
	case <-handshakeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	close(release)
	require.Eventually(t, client.IsConnected, 10*time.Second, 10*time.Millisecond, "the wake must connect")
	select {
	case got := <-first:
		require.NoError(t, got.err)
		require.NotContains(t, got.text, "Permission denied", "the wake caller must dispatch, got: %q", got.text)
	case <-time.After(15 * time.Second):
		t.Fatal("the wake caller did not return")
	}

	// The connect edge clears the retained sleep marker; the StateView half is
	// the window under test.
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", false)
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = connectEdgePublished
		if connectEdgePublished {
			s.ToolsDiscovered = false
			s.DiscoveryEpoch = 0
		}
	})

	// Park the second wave right before the identity gate, so every caller
	// meets the same window.
	pause := make(chan struct{})
	entered := make(chan struct{}, callers-1)
	proxy.dispatchGatePause = func(string, string) {
		entered <- struct{}{}
		<-pause
	}
	t.Cleanup(func() { proxy.dispatchGatePause = nil })

	results := make(chan answer, callers-1)
	for i := 0; i < callers-1; i++ {
		go func() {
			text, err := callToolRead(proxy, adminCtx(), "sleepy:echo")
			results <- answer{text, err}
		}()
	}
	for i := 0; i < callers-1; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("a concurrent caller never reached the dispatch gate")
		}
	}
	close(pause)

	// While the wake's discovery has not published, no caller may return:
	// they join the wake and wait for it, they are not refused.
	select {
	case got := <-results:
		t.Fatalf("a caller returned before the wake's discovery completed: text=%q err=%v", got.text, got.err)
	case <-time.After(300 * time.Millisecond):
	}

	// The wake's discovery publishes the new generation.
	stampDiscoveredOnLiveConnection(t, proxy, rt, "sleepy", up.Tools)

	for i := 0; i < callers-1; i++ {
		select {
		case got := <-results:
			require.NoError(t, got.err)
			assert.NotContains(t, got.text, "Permission denied", "every caller must dispatch after the wake, got: %q", got.text)
			assert.NotContains(t, got.text, "is not connected", "every caller must dispatch after the wake, got: %q", got.text)
		case <-time.After(15 * time.Second):
			t.Fatal("a caller did not return after the wake's discovery published")
		}
	}
	assert.Equal(t, int64(callers), up.count.Load(), "every caller dispatches on the one woken connection")
	assert.Equal(t, int32(2), initializes.Load(), "exactly one wake connects the server")
}
