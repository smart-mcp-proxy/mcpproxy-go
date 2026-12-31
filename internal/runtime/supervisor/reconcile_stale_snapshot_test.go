package supervisor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// pausedReconcileUpstream wraps MockUpstreamAdapter to deterministically hold:
//   - the initial ConnectServerAt call in flight while the server is still
//     connecting (Connected=false, State=StateConnecting, ConnectionEpoch=0), and
//   - a subsequent reconcile inside IsUserLoggedOut (after GetAllStates has
//     returned the pre-connect state, before stateMu.Lock is acquired).
type pausedReconcileUpstream struct {
	*MockUpstreamAdapter

	connectEnteredOnce sync.Once
	connectEntered     chan struct{}
	releaseConnect     chan struct{}
	connectDoneOnce    sync.Once
	connectDone        chan struct{}

	pauseLogout atomic.Bool
	logoutOnce  sync.Once
	logoutHit   chan struct{}
	releaseOut  chan struct{}
}

func newPausedReconcileUpstream() *pausedReconcileUpstream {
	return &pausedReconcileUpstream{
		MockUpstreamAdapter: NewMockUpstreamAdapter(),
		connectEntered:      make(chan struct{}),
		releaseConnect:      make(chan struct{}),
		connectDone:         make(chan struct{}),
		logoutHit:           make(chan struct{}),
		releaseOut:          make(chan struct{}),
	}
}

func (u *pausedReconcileUpstream) AddServerAt(name string, cfg *config.ServerConfig, _ int64) error {
	if err := u.MockUpstreamAdapter.AddServer(name, cfg); err != nil {
		return err
	}
	u.mu.Lock()
	if st, ok := u.states[name]; ok && !st.Connected {
		st.ConnectionInfo = &types.ConnectionInfo{State: types.StateConnecting}
	}
	u.mu.Unlock()
	return nil
}

func (u *pausedReconcileUpstream) RemoveServerAt(name string, _ int64) error {
	return u.MockUpstreamAdapter.RemoveServer(name)
}

func (u *pausedReconcileUpstream) ConnectServerAt(ctx context.Context, name string, _ int64) error {
	u.connectEnteredOnce.Do(func() { close(u.connectEntered) })
	<-u.releaseConnect
	if err := u.MockUpstreamAdapter.ConnectServer(ctx, name); err != nil {
		return err
	}
	u.mu.Lock()
	if st, ok := u.states[name]; ok {
		st.ConnectionInfo = &types.ConnectionInfo{State: types.StateReady}
	}
	u.mu.Unlock()
	u.connectDoneOnce.Do(func() { close(u.connectDone) })
	return nil
}

func (u *pausedReconcileUpstream) DisconnectServerAt(name string, _ int64, _ managed.InstanceID) error {
	return u.MockUpstreamAdapter.DisconnectServer(name)
}

func (u *pausedReconcileUpstream) IsUserLoggedOut(name string) bool {
	if u.pauseLogout.Load() {
		u.logoutOnce.Do(func() {
			close(u.logoutHit)
			<-u.releaseOut
		})
	}
	return u.MockUpstreamAdapter.IsUserLoggedOut(name)
}

// TestSupervisor_ReconcileDoesNotOverwriteNewerConnectEvent reproduces #2550:
// reconcile pre-fetches GetAllStates() outside stateMu to avoid a lock-order
// deadlock with Manager.mu. If the server finishes connecting and its connect
// event updates StateView and the snapshot between GetAllStates() and
// stateMu.Lock(), the subsequent updateSnapshot must not overwrite the newer
// connected/ready view with the stale pre-connect state.
func TestSupervisor_ReconcileDoesNotOverwriteNewerConnectEvent(t *testing.T) {
	cfg := &config.Config{
		Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{
			{Name: "s", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true},
		},
	}
	configSvc := configsvc.NewService(cfg, "/tmp/config.json", zap.NewNop())
	defer configSvc.Close()

	upstream := newPausedReconcileUpstream()
	sup := New(configSvc, upstream, zap.NewNop())

	var releaseConnectOnce sync.Once
	releaseConnect := func() { releaseConnectOnce.Do(func() { close(upstream.releaseConnect) }) }
	var releaseOutOnce sync.Once
	releaseOut := func() { releaseOutOnce.Do(func() { close(upstream.releaseOut) }) }

	defer sup.Stop()
	defer releaseOut()
	defer releaseConnect()

	status := func(name string) *stateview.ServerStatus {
		t.Helper()
		st, ok := sup.StateView().Snapshot().Servers[name]
		require.True(t, ok, "server %q missing from StateView", name)
		return st
	}

	// First reconcile registers the server in the snapshot and starts an
	// async ConnectServerAt that stays in flight (StateConnecting).
	require.NoError(t, sup.reconcile(configSvc.Current()))
	select {
	case <-upstream.connectEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("initial reconcile did not reach ConnectServerAt")
	}

	// Hold a second reconcile between GetAllStates() and stateMu.Lock() while
	// it observes the pre-connect state (Connected=false, StateConnecting).
	upstream.pauseLogout.Store(true)
	reconcileErr := make(chan error, 1)
	go func() {
		reconcileErr <- sup.reconcile(configSvc.Current())
	}()

	select {
	case <-upstream.logoutHit:
	case <-time.After(5 * time.Second):
		t.Fatal("second reconcile did not pause between GetAllStates and stateMu.Lock")
	}

	// Let the initial connection complete and apply its connect event before
	// the held reconcile acquires stateMu.
	releaseConnect()
	select {
	case <-upstream.connectDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ConnectServerAt did not complete")
	}
	sup.actionWg.Wait()

	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	pre := status("s")
	require.True(t, pre.Connected, "precondition: connect event marked server connected")
	require.Equal(t, "ready", pre.State, "precondition: connect event marked server ready")

	// Resume the held reconcile and wait for it (and any action it planned)
	// to finish.
	releaseOut()
	select {
	case err := <-reconcileErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("held reconcile did not finish")
	}
	sup.actionWg.Wait()

	after := status("s")
	assert.True(t, after.Connected, "reconcile with stale pre-connect observation must not mark connected server as disconnected")
	assert.Equal(t, "ready", after.State, "reconcile with stale pre-connect observation must not revert ready state")

	snap := sup.CurrentSnapshot().Servers["s"]
	require.NotNil(t, snap)
	assert.True(t, snap.Connected, "supervisor snapshot must stay connected")
}

// TestSupervisor_ReconcileFallbackPreservesNewerStateWhenRefreshExhausted verifies
// the fallback path when every reconcile refresh attempt still observes an
// advanced connObsSeq: neither computeReconcilePlanWithStale nor
// updateSnapshotWithStale overwrites the newer snapshot state with stale
// actualStates.
func TestSupervisor_ReconcileFallbackPreservesNewerStateWhenRefreshExhausted(t *testing.T) {
	cfg := &config.Config{
		Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{
			{Name: "s", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true},
		},
	}
	configSvc := configsvc.NewService(cfg, "/tmp/config.json", zap.NewNop())
	defer configSvc.Close()

	mockUpstream := NewMockUpstreamAdapter()
	require.NoError(t, mockUpstream.AddServer("s", cfg.Servers[0]))

	sup := New(configSvc, mockUpstream, zap.NewNop())
	defer sup.Stop()

	// Seed snapshot with a connected/ready server and an advanced connObsSeq.
	require.NoError(t, mockUpstream.ConnectServer(context.Background(), "s"))
	mockUpstream.mu.Lock()
	mockUpstream.states["s"].ConnectionInfo = &types.ConnectionInfo{State: types.StateReady}
	mockUpstream.mu.Unlock()
	require.NoError(t, sup.reconcile(configSvc.Current()))
	sup.actionWg.Wait()

	staleActual := map[string]*ServerState{
		"s": {
			Name:           "s",
			Config:         cfg.Servers[0],
			Enabled:        true,
			Connected:      false,
			ConnectionInfo: &types.ConnectionInfo{State: types.StateConnecting},
		},
	}
	staleSet := map[string]bool{"s": true}

	sup.stateMu.Lock()
	plan := sup.computeReconcilePlanWithStale(configSvc.Current(), staleActual, map[string]bool{}, staleSet)
	assert.Equal(t, ActionNone, plan.Actions["s"], "stale actual state must not schedule ActionConnect for a connected server")

	sup.updateSnapshotWithStale(configSvc.Current(), staleActual, staleSet)
	sup.stateMu.Unlock()

	st := sup.StateView().Snapshot().Servers["s"]
	require.NotNil(t, st)
	assert.True(t, st.Connected)
	assert.Equal(t, "ready", st.State)
	assert.True(t, sup.CurrentSnapshot().Servers["s"].Connected)
}

type pausedGetStateUpstream struct {
	*MockUpstreamAdapter
	pauseOnce sync.Once
	hit       chan struct{}
	release   chan struct{}
	armed     atomic.Bool
}

func (u *pausedGetStateUpstream) GetServerState(name string) (*ServerState, error) {
	st, err := u.MockUpstreamAdapter.GetServerState(name)
	if u.armed.Load() {
		u.pauseOnce.Do(func() {
			close(u.hit)
			<-u.release
		})
	}
	return st, err
}

// TestSupervisor_UpdateSnapshotFromEventDoesNotOverwriteNewerReconcile verifies
// that an updateSnapshotFromEvent call holding a pre-connect GetServerState()
// snapshot cannot overwrite a newer Connected=true/Ready state applied by
// reconcile before stateMu.Lock() is acquired.
func TestSupervisor_UpdateSnapshotFromEventDoesNotOverwriteNewerReconcile(t *testing.T) {
	cfg := &config.Config{
		Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{
			{Name: "s", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true},
		},
	}
	configSvc := configsvc.NewService(cfg, "/tmp/config.json", zap.NewNop())
	defer configSvc.Close()

	up := &pausedGetStateUpstream{
		MockUpstreamAdapter: NewMockUpstreamAdapter(),
		hit:                 make(chan struct{}),
		release:             make(chan struct{}),
	}
	require.NoError(t, up.AddServer("s", cfg.Servers[0]))
	up.mu.Lock()
	up.states["s"].ConnectionInfo = &types.ConnectionInfo{State: types.StateConnecting}
	up.mu.Unlock()

	sup := New(configSvc, up, zap.NewNop())
	defer sup.Stop()
	require.NoError(t, sup.reconcile(configSvc.Current()))
	sup.actionWg.Wait()

	// Arm GetServerState pause: updateSnapshotFromEvent reads the pre-connect
	// Connecting state, then pauses before taking stateMu.Lock().
	up.armed.Store(true)
	done := make(chan struct{})
	go func() {
		sup.updateSnapshotFromEvent(Event{
			Type:       EventServerStateChanged,
			ServerName: "s",
			Timestamp:  time.Now(),
			Payload:    map[string]interface{}{"connected": false},
		})
		close(done)
	}()

	select {
	case <-up.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("updateSnapshotFromEvent did not reach GetServerState")
	}

	// Meanwhile, server becomes Connected=true/Ready and reconcile updates snapshot.
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	up.mu.Lock()
	up.states["s"].ConnectionInfo = &types.ConnectionInfo{State: types.StateReady}
	up.mu.Unlock()
	require.NoError(t, sup.reconcile(configSvc.Current()))
	sup.actionWg.Wait()

	close(up.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("updateSnapshotFromEvent did not finish")
	}

	st := sup.StateView().Snapshot().Servers["s"]
	require.NotNil(t, st)
	assert.True(t, st.Connected, "stale event observation must not overwrite reconcile's connected state")
	assert.Equal(t, "ready", st.State)
	assert.True(t, sup.CurrentSnapshot().Servers["s"].Connected)
}

// TestSupervisor_OutOfOrderConnectingEventDoesNotRevertReadyState verifies that
// an out-of-order "Server Connecting" event (connected=false) arriving after
// the client already reached StateReady neither flips Connected to false nor
// clears the current connection's discovery marker.
func TestSupervisor_OutOfOrderConnectingEventDoesNotRevertReadyState(t *testing.T) {
	cfg := &config.Config{
		Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{
			{Name: "s", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true},
		},
	}
	configSvc := configsvc.NewService(cfg, "/tmp/config.json", zap.NewNop())
	defer configSvc.Close()

	up := NewMockUpstreamAdapter()
	require.NoError(t, up.AddServer("s", cfg.Servers[0]))
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	up.mu.Lock()
	up.states["s"].ConnectionInfo = &types.ConnectionInfo{State: types.StateReady}
	up.mu.Unlock()

	sup := New(configSvc, up, zap.NewNop())
	defer sup.Stop()
	require.NoError(t, sup.reconcile(configSvc.Current()))
	sup.actionWg.Wait()

	tools := []*config.ToolMetadata{{Name: "ping", ServerName: "s"}}
	published, err := sup.RefreshServerToolsFromDiscovery("s", tools, sup.DiscoveryGeneration("s"))
	require.NoError(t, err)
	require.True(t, published)

	// Delayed "Server Connecting" notification arrives after StateReady.
	sup.updateSnapshotFromEvent(Event{
		Type:       EventServerStateChanged,
		ServerName: "s",
		Timestamp:  time.Now(),
		Payload:    map[string]interface{}{"connected": false, "title": "Server Connecting"},
	})

	st := sup.StateView().Snapshot().Servers["s"]
	require.NotNil(t, st)
	assert.True(t, st.Connected)
	assert.Equal(t, "ready", st.State)
	assert.True(t, st.ToolsDiscovered, "out-of-order connecting event must not clear discovery stamp")
}

// TestSupervisor_ConnectEventAfterDisconnectReflectsLiveDisconnectedState
// verifies that a stale "Server Connected" event processed after the client has
// already disconnected does not mark the server Connected=true.
func TestSupervisor_ConnectEventAfterDisconnectReflectsLiveDisconnectedState(t *testing.T) {
	cfg := &config.Config{
		Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{
			{Name: "s", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: true},
		},
	}
	configSvc := configsvc.NewService(cfg, "/tmp/config.json", zap.NewNop())
	defer configSvc.Close()

	up := NewMockUpstreamAdapter()
	require.NoError(t, up.AddServer("s", cfg.Servers[0]))

	sup := New(configSvc, up, zap.NewNop())
	defer sup.Stop()
	require.NoError(t, sup.reconcile(configSvc.Current()))
	sup.actionWg.Wait()

	require.NoError(t, up.DisconnectServer("s"))
	up.mu.Lock()
	up.states["s"].ConnectionInfo = &types.ConnectionInfo{State: types.StateDisconnected}
	up.mu.Unlock()

	sup.updateSnapshotFromEvent(connectionEvent("s", true))

	st := sup.StateView().Snapshot().Servers["s"]
	require.NotNil(t, st)
	assert.False(t, st.Connected, "stale connect event must not mark a disconnected server connected")
	assert.Equal(t, "disconnected", st.State)
	assert.False(t, sup.CurrentSnapshot().Servers["s"].Connected)
}

// TestSnapshotClientState_ConsistentAcrossTransitions verifies that
// snapshotClientState never returns a torn Connected vs ConnectionInfo.State
// pair under concurrent StateManager transitions.
func TestSnapshotClientState_ConsistentAcrossTransitions(t *testing.T) {
	mc := &managed.Client{StateManager: types.NewStateManager()}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				mc.StateManager.TransitionTo(types.StateConnecting)
				mc.StateManager.TransitionTo(types.StateReady)
				mc.StateManager.ResetOnRequest()
			}
		}
	}()

	for range 1000 {
		st := snapshotClientState("s", mc)
		require.NotNil(t, st.ConnectionInfo)
		assert.Equal(t, st.ConnectionInfo.State == types.StateReady, st.Connected,
			"Connected (%v) must match ConnectionInfo.State (%s)", st.Connected, st.ConnectionInfo.State)
	}
	close(done)
	wg.Wait()
}
