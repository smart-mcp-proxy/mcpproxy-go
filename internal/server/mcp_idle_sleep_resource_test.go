package server

// mcp_idle_sleep_resource_test.go - resources/read on a
// sleeping server: the read wakes the server, and the FIRST read must succeed
// instead of answering not-found for the connection the wake opened
// (Spec 144 FR-014/FR-018/FR-020).

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIdleSleep_FirstResourceReadAfterWakeSucceeds reads one aggregated
// resource of a sleeping server. The wake is held inside its initialize
// handshake and the post-wake listings are held too, so the test can clear the
// retained sleep marker at the connect edge (what the supervisor's connect
// handler does) before any send-time gate runs -- the exact ordering that used
// to make the first read answer not-found for the new connection epoch.
func TestIdleSleep_FirstResourceReadAfterWakeSucceeds(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	installSleepChecker(t, env)
	exact := "mcpproxy://upstream/alpha/file:///alpha.md"

	up := env.upstreams["alpha"]
	up.initializeEntered = make(chan struct{}, 1)
	up.initializeGate = make(chan struct{})
	up.listGate = make(chan struct{}) // holds every post-wake listing
	sleepTestServer(t, env.proxy, env.rt, "alpha")

	// Goroutine-safe read (resRPC uses testing.T helpers).
	read := func() map[string]any {
		out := env.proxy.server.HandleMessage(adminCtx(), []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":%s}`, readParams(exact))))
		raw, err := json.Marshal(out)
		if err != nil {
			return map[string]any{"marshal_error": err.Error()}
		}
		var envelope map[string]any
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return map[string]any{"unmarshal_error": err.Error()}
		}
		return envelope
	}

	done := make(chan map[string]any, 1)
	go func() { done <- read() }()

	select {
	case <-up.initializeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the read never started the wake handshake")
	}
	close(up.initializeGate)

	client, ok := env.proxy.upstreamManager.GetClient("alpha")
	require.True(t, ok)
	require.Eventually(t, client.IsConnected, 10*time.Second, 10*time.Millisecond,
		"the wake must connect")
	// The connect edge: the supervisor's connect handler clears the retained
	// sleep marker when the connection is established.
	env.rt.Supervisor().SetSleepingMarkerForTest("alpha", false)
	// Let the post-wake listings run; no gate can run before them.
	close(up.listGate)

	got := <-done
	require.Nil(t, got["error"], "the first read after the wake must succeed, got error: %v (upstream reads: %d)", got["error"], up.reads.Load())
	assert.EqualValues(t, 1, up.reads.Load(), "the read must reach the woken upstream")
}

// TestIdleSleep_SecondReaderJoinsWake is Spec 144 FR-021 applied to
// resources/read: a read arriving while another caller's wake is in flight
// joins the flight and re-pins against the published listing instead of
// answering spurious not-found. Both reads reach the woken upstream through
// the one connect.
func TestIdleSleep_SecondReaderJoinsWake(t *testing.T) {
	env := newResourceTestEnv(t, nil, "alpha")
	installSleepChecker(t, env)
	exact := "mcpproxy://upstream/alpha/file:///alpha.md"

	up := env.upstreams["alpha"]
	up.initializeEntered = make(chan struct{}, 1)
	up.initializeGate = make(chan struct{})
	up.listGate = make(chan struct{})
	sleepTestServer(t, env.proxy, env.rt, "alpha")

	read := func() map[string]any {
		out := env.proxy.server.HandleMessage(adminCtx(), []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":%s}`, readParams(exact))))
		raw, err := json.Marshal(out)
		if err != nil {
			return map[string]any{"marshal_error": err.Error()}
		}
		var envelope map[string]any
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return map[string]any{"unmarshal_error": err.Error()}
		}
		return envelope
	}

	first := make(chan map[string]any, 1)
	go func() { first <- read() }()
	select {
	case <-up.initializeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first read never started the wake handshake")
	}

	second := make(chan map[string]any, 1)
	go func() { second <- read() }()

	// Join means wait: the second read must not answer not-found while the
	// wake is in flight.
	select {
	case got := <-second:
		t.Fatalf("the second read returned during the wake: %v", got["error"])
	case <-time.After(500 * time.Millisecond):
	}

	// Release the wake's initialize handshake (held by initializeGate) before
	// waiting for the connect — same ordering as the first-read baseline.
	close(up.initializeGate)
	client, ok := env.proxy.upstreamManager.GetClient("alpha")
	require.True(t, ok)
	require.Eventually(t, client.IsConnected, 10*time.Second, 10*time.Millisecond,
		"the wake must connect")
	env.rt.Supervisor().SetSleepingMarkerForTest("alpha", false)
	close(up.listGate)

	gotFirst, gotSecond := <-first, <-second
	require.Nil(t, gotFirst["error"], "the first read must succeed, got error: %v", gotFirst["error"])
	require.Nil(t, gotSecond["error"], "the joining read must succeed, got error: %v", gotSecond["error"])
	assert.GreaterOrEqual(t, up.reads.Load(), int32(1), "the woken upstream must be read")
	require.NoError(t, client.Disconnect(), "release the upstream so the fixture can shut down")
}
