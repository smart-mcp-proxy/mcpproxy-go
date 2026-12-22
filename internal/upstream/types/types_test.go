package types

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type missingKeyringError struct{}

func (missingKeyringError) Error() string                     { return "missing keyring entry" }
func (missingKeyringError) RecoverableSecretDependency() bool { return true }

func TestSecretRecoveryBackoff(t *testing.T) {
	at := time.Unix(1_700_000_000, 1234)
	for _, count := range []int{1, 2, 5, 6, 1000} {
		info := ConnectionInfo{State: StateError, RetryCount: count, LastRetryTime: at,
			GaveUp: true, LastError: missingKeyringError{}}
		delay := SecretDependencyBackoff(count, at)
		base := min(90*time.Second, 5*RetryBackoffDuration(count))
		require.GreaterOrEqual(t, delay, base)
		require.LessOrEqual(t, delay, base+base/3)
		require.False(t, info.ShouldAutoReconnect(at.Add(delay-time.Nanosecond)))
		require.True(t, info.ShouldAutoReconnect(at.Add(delay)))
		info.LastError = errors.New(info.LastError.Error())
		require.False(t, info.ShouldAutoReconnect(at.Add(delay)), "matching text alone must not trigger recovery")
	}
}

// TestConnectionState_String tests the string representation of connection states
func TestConnectionState_String(t *testing.T) {
	tests := []struct {
		state    ConnectionState
		expected string
	}{
		{StateDisconnected, "Disconnected"},
		{StateConnecting, "Connecting"},
		{StatePendingAuth, "Pending Auth"},
		{StateAuthenticating, "Authenticating"},
		{StateDiscovering, "Discovering"},
		{StateReady, "Ready"},
		{StateError, "Error"},
		{ConnectionState(999), "Unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			got := tt.state.String()
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestStateManager_TransitionTo_PendingAuth tests transitioning to PendingAuth state
func TestStateManager_TransitionTo_PendingAuth(t *testing.T) {
	sm := NewStateManager()

	// Should start in Disconnected state
	assert.Equal(t, StateDisconnected, sm.GetState())

	// Transition to Connecting
	sm.TransitionTo(StateConnecting)
	assert.Equal(t, StateConnecting, sm.GetState())

	// Transition to PendingAuth
	sm.TransitionTo(StatePendingAuth)
	assert.Equal(t, StatePendingAuth, sm.GetState())

	// Can transition back to Connecting (for retry)
	sm.TransitionTo(StateConnecting)
	assert.Equal(t, StateConnecting, sm.GetState())
}

// TestStateManager_PendingAuth_WithCallback tests state change callbacks for PendingAuth
func TestStateManager_PendingAuth_WithCallback(t *testing.T) {
	sm := NewStateManager()

	var callbackInvoked bool
	var oldState, newState ConnectionState

	sm.SetStateChangeCallback(func(old, new ConnectionState, info *ConnectionInfo) {
		callbackInvoked = true
		oldState = old
		newState = new
		assert.Equal(t, StatePendingAuth, info.State)
	})

	sm.TransitionTo(StatePendingAuth)

	assert.True(t, callbackInvoked, "Callback should be invoked")
	assert.Equal(t, StateDisconnected, oldState)
	assert.Equal(t, StatePendingAuth, newState)
}

// TestStateManager_GetConnectionInfo_PendingAuth tests getting connection info for PendingAuth state
func TestStateManager_GetConnectionInfo_PendingAuth(t *testing.T) {
	sm := NewStateManager()
	sm.TransitionTo(StatePendingAuth)

	info := sm.GetConnectionInfo()
	assert.Equal(t, StatePendingAuth, info.State)
	assert.Equal(t, "Pending Auth", info.State.String())
}

// Ensure OAuth retries are blocked after an explicit logout
func TestStateManager_ShouldRetryOAuth_LoggedOut(t *testing.T) {
	sm := NewStateManager()

	// Simulate an OAuth error
	sm.SetOAuthError(errors.New("oauth failed"))
	sm.lastOAuthAttempt = time.Now().Add(-6 * time.Minute)
	sm.oauthRetryCount = 1

	assert.True(t, sm.ShouldRetryOAuth())

	// Mark user logged out and ensure retries are suppressed
	sm.SetUserLoggedOut(true)
	assert.False(t, sm.ShouldRetryOAuth())
}

func TestResetForReconnect_PreservesRetryCount(t *testing.T) {
	sm := NewStateManager()

	// Simulate several failed connection attempts
	for i := 0; i < 5; i++ {
		sm.SetError(errors.New("connection failed"))
	}

	info := sm.GetConnectionInfo()
	assert.Equal(t, 5, info.RetryCount)
	assert.Equal(t, StateError, info.State)

	// ResetForReconnect should keep retryCount but transition to Disconnected
	sm.ResetForReconnect()

	info = sm.GetConnectionInfo()
	assert.Equal(t, StateDisconnected, info.State)
	assert.Equal(t, 5, info.RetryCount, "retryCount must be preserved across reconnect")
	assert.Nil(t, info.LastError, "lastError should be cleared")
}

func TestReset_ClearsRetryCount(t *testing.T) {
	sm := NewStateManager()

	for i := 0; i < 5; i++ {
		sm.SetError(errors.New("connection failed"))
	}

	sm.Reset()

	info := sm.GetConnectionInfo()
	assert.Equal(t, StateDisconnected, info.State)
	assert.Equal(t, 0, info.RetryCount, "Reset should zero retryCount for manual reconnect")
}

func TestShouldRetry_MaxRetries(t *testing.T) {
	sm := NewStateManager()

	// Fill up to MaxConnectionRetries
	for i := 0; i < MaxConnectionRetries; i++ {
		sm.SetError(errors.New("connection failed"))
	}

	// At exactly MaxConnectionRetries, should stop
	assert.False(t, sm.ShouldRetry(), "should not retry after max retries")

	info := sm.GetConnectionInfo()
	assert.True(t, info.GaveUp, "GaveUp should be true when at max retries")
}

func TestShouldRetry_BelowMaxRetries(t *testing.T) {
	sm := NewStateManager()

	// Set a few errors, well below max
	for i := 0; i < 3; i++ {
		sm.SetError(errors.New("connection failed"))
	}
	// Backoff requires waiting, so set lastRetryTime in the past
	sm.mu.Lock()
	sm.lastRetryTime = time.Now().Add(-10 * time.Minute)
	sm.mu.Unlock()

	assert.True(t, sm.ShouldRetry(), "should retry when below max and backoff elapsed")
}

func TestShouldRetry_ResetAfterGaveUp(t *testing.T) {
	sm := NewStateManager()

	// Exhaust retries
	for i := 0; i < MaxConnectionRetries; i++ {
		sm.SetError(errors.New("connection failed"))
	}
	assert.False(t, sm.ShouldRetry())

	// Manual Reset should allow retrying again
	sm.Reset()
	sm.SetError(errors.New("fresh attempt"))
	sm.mu.Lock()
	sm.lastRetryTime = time.Now().Add(-10 * time.Minute)
	sm.mu.Unlock()

	assert.True(t, sm.ShouldRetry(), "should retry after manual Reset clears gave-up state")
}

// TestRetryBackoffDuration tests the exponential backoff schedule
func TestRetryBackoffDuration(t *testing.T) {
	tests := []struct {
		retryCount int
		expected   time.Duration
	}{
		{0, 1 * time.Second},
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{5, 16 * time.Second},
		{10, 5 * time.Minute},  // 512s capped at 5min
		{100, 5 * time.Minute}, // exponent capped, then duration capped
	}

	for _, tt := range tests {
		got := RetryBackoffDuration(tt.retryCount)
		assert.Equal(t, tt.expected, got, "retryCount=%d", tt.retryCount)
	}
}

// TestConnectionInfo_ShouldAutoReconnect tests the supervisor-facing retry policy
func TestConnectionInfo_ShouldAutoReconnect(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		info     *ConnectionInfo
		expected bool
	}{
		{"nil info", nil, true},
		{"disconnected fresh server", &ConnectionInfo{State: StateDisconnected}, true},
		{"ready server", &ConnectionInfo{State: StateReady}, true},
		{"pending auth is parked", &ConnectionInfo{State: StatePendingAuth}, false},
		// GH #1537: a speculative park (no oauth block, no token, no 401) is
		// probed at the give-up cadence; a confirmed one stays parked.
		{"speculative pending auth, just parked", &ConnectionInfo{State: StatePendingAuth, PendingAuthProbe: true, LastRetryTime: now.Add(-time.Minute)}, false},
		{"speculative pending auth, probe interval elapsed", &ConnectionInfo{State: StatePendingAuth, PendingAuthProbe: true, LastRetryTime: now.Add(-GaveUpProbeInterval - time.Second)}, true},
		{"speculative pending auth, no park time", &ConnectionInfo{State: StatePendingAuth, PendingAuthProbe: true}, false},
		{"confirmed pending auth stays parked a day later", &ConnectionInfo{State: StatePendingAuth, LastRetryTime: now.Add(-24 * time.Hour)}, false},
		{"error within backoff window", &ConnectionInfo{State: StateError, RetryCount: 5, LastRetryTime: now.Add(-1 * time.Second)}, false},
		{"error with backoff elapsed", &ConnectionInfo{State: StateError, RetryCount: 3, LastRetryTime: now.Add(-10 * time.Second)}, true},
		{"error no failures yet", &ConnectionInfo{State: StateError, RetryCount: 0}, true},
		{"gave up flag", &ConnectionInfo{State: StateError, GaveUp: true, LastRetryTime: now.Add(-time.Minute)}, false},
		{"retry count at max", &ConnectionInfo{State: StateError, RetryCount: MaxConnectionRetries, LastRetryTime: now.Add(-time.Minute)}, false},
		// Given up, but the probe interval has elapsed: one attempt is allowed so a
		// long outage (sleep, VPN, maintenance) still self-heals without a human.
		{"gave up, probe interval elapsed", &ConnectionInfo{State: StateError, GaveUp: true, LastRetryTime: now.Add(-GaveUpProbeInterval - time.Second)}, true},
		{"retry count at max, probe interval elapsed", &ConnectionInfo{State: StateError, RetryCount: MaxConnectionRetries, LastRetryTime: now.Add(-time.Hour)}, true},
		// OAuth failures are paced by the OAuth ladder, not RetryCount (which
		// SetOAuthError never bumps) — the 30s storm's remaining hole (#1013).
		{"oauth error, ladder window open", &ConnectionInfo{State: StateError, IsOAuthError: true, OAuthRetryCount: 1, LastOAuthAttempt: now.Add(-time.Minute)}, false},
		{"oauth error, ladder elapsed", &ConnectionInfo{State: StateError, IsOAuthError: true, OAuthRetryCount: 1, LastOAuthAttempt: now.Add(-6 * time.Minute)}, true},
		{"oauth error, long ladder still open", &ConnectionInfo{State: StateError, IsOAuthError: true, OAuthRetryCount: 5, LastOAuthAttempt: now.Add(-5 * time.Hour)}, false},
		{"oauth error, no oauth attempt recorded", &ConnectionInfo{State: StateError, IsOAuthError: true}, true},
		// Both ladders apply to an OAuth failure that also bumped RetryCount.
		{"oauth ladder elapsed but plain backoff open", &ConnectionInfo{State: StateError, IsOAuthError: true, OAuthRetryCount: 1, LastOAuthAttempt: now.Add(-time.Hour), RetryCount: 8, LastRetryTime: now}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.info.ShouldAutoReconnect(now))
		})
	}
}

// TestOAuthRetryBackoffDuration pins the coarse OAuth ladder shared by
// StateManager.ShouldRetryOAuth and the supervisor's reconnect gate.
func TestOAuthRetryBackoffDuration(t *testing.T) {
	tests := []struct {
		oauthRetryCount int
		expected        time.Duration
	}{
		{0, 5 * time.Minute},
		{1, 5 * time.Minute},
		{2, 15 * time.Minute},
		{3, 1 * time.Hour},
		{4, 4 * time.Hour},
		{5, 24 * time.Hour},
		{50, 24 * time.Hour},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, OAuthRetryBackoffDuration(tt.oauthRetryCount), "oauthRetryCount=%d", tt.oauthRetryCount)
	}
}

// TestSetPendingAuth verifies that parking a connection in PendingAuth sticks:
// the pre-existing spelling (TransitionTo + SetError) silently forced StateError,
// so every consumer saw a plain error and kept redialing (#1013).
func TestSetPendingAuth(t *testing.T) {
	sm := NewStateManager()
	sm.TransitionTo(StateConnecting)

	stateChanges := make(chan ConnectionState, 4)
	sm.SetStateChangeCallback(func(_, newState ConnectionState, _ *ConnectionInfo) {
		stateChanges <- newState
	})

	pendingErr := errors.New("OAuth authentication required for test-server: login available via Web UI")
	sm.SetPendingAuth(pendingErr)

	info := sm.GetConnectionInfo()
	assert.Equal(t, StatePendingAuth, info.State, "PendingAuth must survive - it is the parked state")
	assert.Equal(t, pendingErr, info.LastError, "the deferred-OAuth error must stay attached")
	assert.Equal(t, 0, info.RetryCount, "a parked server is not retrying, so no ladder is advanced")
	assert.False(t, info.ShouldAutoReconnect(time.Now()), "a parked server must not be auto-redialed")
	assert.False(t, sm.ShouldRetry(), "ConnectAll must not redial a parked server either")

	select {
	case got := <-stateChanges:
		assert.Equal(t, StatePendingAuth, got, "consumers must be told about the park")
	case <-time.After(2 * time.Second):
		t.Fatal("no state-change callback fired for SetPendingAuth")
	}

	// The wake path (user login / manual reconnect) must be a legal transition.
	assert.NoError(t, sm.ValidateTransition(StatePendingAuth, StateConnecting))
	assert.NoError(t, sm.ValidateTransition(StateConnecting, StatePendingAuth))
}

// GH #1537: SetPendingAuthProbe records the park's provenance, and a later
// confirmed park (plain SetPendingAuth) clears it.
func TestSetPendingAuthProbe(t *testing.T) {
	sm := NewStateManager()
	sm.TransitionTo(StateConnecting)

	var cbInfo *ConnectionInfo
	sm.SetStateChangeCallback(func(_, _ ConnectionState, info *ConnectionInfo) { cbInfo = info })

	sm.SetPendingAuthProbe(errors.New("OAuth authentication required for s"), true)
	info := sm.GetConnectionInfo()
	assert.Equal(t, StatePendingAuth, info.State)
	assert.True(t, info.PendingAuthProbe)
	require.NotNil(t, cbInfo)
	assert.True(t, cbInfo.PendingAuthProbe, "consumers see the flag on the park callback")
	assert.Equal(t, 0, info.RetryCount, "a park never advances the retry ladder")
	assert.False(t, info.ShouldAutoReconnect(time.Now()), "no probe before the interval")
	assert.True(t, info.ShouldAutoReconnect(time.Now().Add(GaveUpProbeInterval+time.Second)))

	sm.TransitionTo(StateConnecting)
	sm.SetPendingAuth(errors.New("OAuth authentication required for s"))
	info = sm.GetConnectionInfo()
	assert.False(t, info.PendingAuthProbe, "a confirmed park clears the probe flag")
	assert.False(t, info.ShouldAutoReconnect(time.Now().Add(24*time.Hour)))
}
