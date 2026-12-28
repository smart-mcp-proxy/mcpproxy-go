package oauth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
)

// Issue #2434 PR2: an OAuth refresh failure carries the security taxonomy and
// the structural RefreshErrorClass as reason. The class comes from the typed
// failure, OAuth code, status, network sentinels and a fixed-pattern text
// fallback; the upstream text itself is never copied into the field.

func TestRefreshFailureLog_StructuredSecurityFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{
			name:   "invalid_grant from typed HTTP error",
			err:    &RefreshHTTPError{Status: 400, OAuthCode: "invalid_grant"},
			reason: string(RefreshClassInvalidGrant),
		},
		{
			name:   "wrapped oauth error code",
			err:    fmt.Errorf("refresh: %w", &RefreshHTTPError{Status: 401, OAuthCode: "invalid_client"}),
			reason: string(RefreshClassInvalidClient),
		},
		{
			name:   "network failure keeps existing class",
			err:    errors.New("dial tcp: connection refused"),
			reason: string(RefreshClassNetwork),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, observed := observer.New(zapcore.DebugLevel)
			store := newMockTokenStore()
			manager := NewRefreshManager(store, nil,
				&RefreshManagerConfig{Threshold: 0.1}, zap.New(core))
			em := &mockEventEmitter{}
			manager.SetEventEmitter(em)
			ctx, cancel := context.WithCancel(context.Background())
			require.NoError(t, manager.Start(ctx))
			t.Cleanup(func() {
				manager.Stop()
				cancel()
			})
			manager.OnTokenSaved("srv", time.Now().Add(time.Hour))

			manager.handleRefreshFailure("srv", tc.err)

			entries := observed.FilterMessage("OAuth token refresh failed").AllUntimed()
			require.Len(t, entries, 1)
			e := entries[0]
			assertNoDuplicateFieldKeys(t, e)
			assert.Equal(t, zapcore.WarnLevel, e.Level)
			assert.Equal(t, logs.EventOAuthRefreshFailed, fieldStringOAuth(e, logs.FieldEvent))
			assert.Equal(t, logs.CategorySecurityAuth, fieldStringOAuth(e, logs.FieldCategory))
			assert.Equal(t, logs.OutcomeRefreshRejected, fieldStringOAuth(e, logs.FieldOutcome))
			assert.Equal(t, tc.reason, fieldStringOAuth(e, logs.FieldReason))
			// The existing metric label and counters stay in place.
			assert.NotEmpty(t, fieldStringOAuth(e, "error_type"))
		})
	}
}

func fieldStringOAuth(e observer.LoggedEntry, key string) string {
	v, ok := e.ContextMap()[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// assertNoDuplicateFieldKeys inspects the field slice rather than ContextMap,
// which keeps only the last value and would hide a duplicated structured key.
func assertNoDuplicateFieldKeys(t *testing.T, e observer.LoggedEntry) {
	t.Helper()
	seen := make(map[string]struct{}, len(e.Context))
	for _, f := range e.Context {
		if _, ok := seen[f.Key]; ok {
			t.Fatalf("duplicate zap field key %q on %q", f.Key, e.Message)
		}
		seen[f.Key] = struct{}{}
	}
}
