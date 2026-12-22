package managed

// wake_join_test.go - a second caller during a wake joins the one connect
// attempt instead of being refused with "connection already in progress"
// (Spec 144 A4/FR-021).

import (
	"context"
	"sync"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// TestTryReconnectSync_SecondCallerJoinsWake holds the first reconnect inside
// the handshake and proves a second TryReconnectSync waits for it and shares
// its successful result, rather than failing at once.
func TestTryReconnectSync_SecondCallerJoinsWake(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	upstream := mcpserver.NewMCPServer("join-upstream", "0.0.1", mcpserver.WithToolCapabilities(true))
	ts := servertest.NewTestStreamableHTTPServer(upstream)
	t.Cleanup(func() { closeHTTPFixture(ts) })

	cfg := &config.ServerConfig{Name: "join-server", Protocol: "streamable-http", URL: ts.URL, Enabled: true}
	mc, err := NewClient("join-server", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })

	// Hold the first connect after the transport dial, inside the handshake,
	// so the second caller really arrives while the wake is in flight.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	mc.connectAfterDial.Store(&hook)
	t.Cleanup(func() { mc.connectAfterDial.Store(nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first := make(chan error, 1)
	go func() { first <- mc.TryReconnectSync(ctx) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first reconnect never reached the handshake")
	}
	require.True(t, mc.IsConnecting(), "fixture: the first wake is inside the handshake")

	second := make(chan error, 1)
	go func() { second <- mc.TryReconnectSync(ctx) }()

	// Join means wait: neither an immediate error nor a return before the one
	// attempt settles.
	select {
	case err := <-second:
		t.Fatalf("the second caller returned before the wake finished: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	take := func(ch chan error, who string) error {
		select {
		case err := <-ch:
			return err
		case <-time.After(15 * time.Second):
			t.Fatalf("%s did not return after the wake was released", who)
			return nil
		}
	}
	require.NoError(t, take(first, "the first caller"))
	require.NoError(t, take(second, "the joining caller"), "the joining caller shares the wake's success")
	require.True(t, mc.IsConnected())
}
