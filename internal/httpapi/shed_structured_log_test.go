package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/limiter"
)

// Issue #2434 PR2: limiter sheds are classified security_rate_limit with the
// existing closed-set reason; generic call failures stay proxy_operation.

func observedLogger(t *testing.T) (*observer.ObservedLogs, *zap.Logger) {
	t.Helper()
	core, observed := observer.New(zapcore.DebugLevel)
	return observed, zap.New(core)
}

func serveReplay(t *testing.T, srv *Server, apiKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tool-calls/call-1/replay", strings.NewReader(`{}`))
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestToolCallShedLog_HasRateLimitCategory(t *testing.T) {
	t.Setenv("CI", "")
	cases := []struct {
		name   string
		reason limiter.Reason
	}{
		{"queue_full", limiter.ReasonQueueFull},
		{"queue_timeout", limiter.ReasonQueueTimeout},
		{"rate_limited", limiter.ReasonRateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observed, logger := observedLogger(t)
			ctrl := &shedController{
				apiKey: "shed-key",
				err: fmt.Errorf("tool call failed: %w", &limiter.LimitError{
					Scope: limiter.ScopeServer, Reason: tc.reason,
					Server: "db", Limit: 2, RetryAfter: time.Second,
				}),
			}
			srv := NewServer(ctrl, logger.Sugar(), nil)

			w := postToolCall(t, srv, "shed-key")
			require.Equal(t, http.StatusTooManyRequests, w.Code)

			entries := observed.FilterMessage("Tool call shed by concurrency limiter").AllUntimed()
			require.Len(t, entries, 1)
			assertNoDuplicateFieldKeys(t, entries[0])
			assert.Equal(t, logs.CategorySecurityRateLimit, sugarField(entries[0], logs.FieldCategory))
			assert.Equal(t, string(tc.reason), sugarField(entries[0], logs.FieldReason))
		})
	}
}

func TestReplayToolCallShedLog_HasRateLimitCategory(t *testing.T) {
	t.Setenv("CI", "")
	observed, logger := observedLogger(t)
	ctrl := &replayShedController{shedController{
		apiKey: "shed-key",
		err: fmt.Errorf("tool call failed: %w", &limiter.LimitError{
			Scope: limiter.ScopeGlobal, Reason: limiter.ReasonQueueTimeout,
			Limit: 2, RetryAfter: time.Second,
		}),
	}}
	srv := NewServer(ctrl, logger.Sugar(), nil)

	w := serveReplay(t, srv, "shed-key")
	require.Equal(t, http.StatusTooManyRequests, w.Code)

	entries := observed.FilterMessage("Tool call replay shed by concurrency limiter").AllUntimed()
	require.Len(t, entries, 1)
	assertNoDuplicateFieldKeys(t, entries[0])
	assert.Equal(t, logs.CategorySecurityRateLimit, sugarField(entries[0], logs.FieldCategory))
	assert.Equal(t, string(limiter.ReasonQueueTimeout), sugarField(entries[0], logs.FieldReason))
}

func TestToolCallGenericFailureLog_HasProxyOperationCategory(t *testing.T) {
	t.Setenv("CI", "")
	observed, logger := observedLogger(t)
	ctrl := &shedController{apiKey: "err-key", err: errors.New("upstream exploded")}
	srv := NewServer(ctrl, logger.Sugar(), nil)

	w := postToolCall(t, srv, "err-key")
	require.Equal(t, http.StatusInternalServerError, w.Code)

	entries := observed.FilterMessage("Failed to call tool").AllUntimed()
	require.Len(t, entries, 1)
	assertNoDuplicateFieldKeys(t, entries[0])
	assert.Equal(t, logs.CategoryProxyOperation, sugarField(entries[0], logs.FieldCategory))
}

type plainReplayController struct{ shedController }

func (m *plainReplayController) ReplayToolCall(context.Context, string, map[string]interface{}) (*contracts.ToolCallRecord, error) {
	return nil, errors.New("replay exploded")
}

func TestReplayGenericFailureLog_HasProxyOperationCategory(t *testing.T) {
	t.Setenv("CI", "")
	observed, logger := observedLogger(t)
	ctrl := &plainReplayController{shedController{apiKey: "err-key", err: errors.New("replay exploded")}}
	srv := NewServer(ctrl, logger.Sugar(), nil)

	w := serveReplay(t, srv, "err-key")
	require.Equal(t, http.StatusInternalServerError, w.Code)

	entries := observed.FilterMessage("Failed to replay tool call").AllUntimed()
	require.Len(t, entries, 1)
	assertNoDuplicateFieldKeys(t, entries[0])
	assert.Equal(t, logs.CategoryProxyOperation, sugarField(entries[0], logs.FieldCategory))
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

func sugarField(e observer.LoggedEntry, key string) string {
	v, ok := e.ContextMap()[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}
