package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
)

// Issue #2434 PR2: the #2247 refusal log lines carry the structured security
// taxonomy while keeping their existing message text and WARN severity.

func newStructuredRefusalLog(t *testing.T) (*remoteRefusalLog, *observer.ObservedLogs, *fakeClock, func()) {
	t.Helper()
	core, observed := observer.New(zapcore.DebugLevel)
	clk := &fakeClock{t: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)}
	l := newRemoteRefusalLog(zap.New(core), clk.now)
	var flush func()
	l.afterFunc = func(_ time.Duration, f func()) func() bool {
		flush = f
		return func() bool { return true }
	}
	return l, observed, clk, func() {
		if flush != nil {
			flush()
		}
	}
}

func TestRemoteRefusalLog_StructuredRefusedFields(t *testing.T) {
	l, observed, _, _ := newStructuredRefusalLog(t)

	l.log(remoteRefusalEvent{
		reason: "unauthorized", signal: "header", status: 401,
		method: "POST", path: "/mcp/oauth/client", clientIP: "203.0.113.7", peer: "127.0.0.1",
	})

	entries := observed.FilterMessage(remoteRefusalMessage).AllUntimed()
	require.Len(t, entries, 1)
	e := entries[0]
	assertNoDuplicateFieldKeys(t, e)
	assert.Equal(t, zapcore.WarnLevel, e.Level)
	assert.Equal(t, logs.EventRemoteRequestRefused, fieldString(e, logs.FieldEvent))
	assert.Equal(t, logs.CategorySecurityAuth, fieldString(e, logs.FieldCategory))
	assert.Equal(t, logs.OutcomeRefused, fieldString(e, logs.FieldOutcome))
	assert.Equal(t, "unauthorized", fieldString(e, "reason"))
	assert.Equal(t, "header", fieldString(e, "signal"))
}

func TestRemoteRefusalLog_StructuredSummaryFields(t *testing.T) {
	l, observed, clk, flush := newStructuredRefusalLog(t)

	ev := remoteRefusalEvent{
		reason: "busy", signal: "header", status: 429,
		method: "GET", path: "/", clientIP: "203.0.113.7", peer: "127.0.0.1",
	}
	for range remoteRefusalBurst {
		l.log(ev)
	}
	l.log(ev) // suppressed

	clk.advance(remoteRefusalWindow + time.Second)
	flush()

	sums := observed.FilterMessage(remoteRefusalSuppressedMessage).AllUntimed()
	require.Len(t, sums, 1)
	e := sums[0]
	assertNoDuplicateFieldKeys(t, e)
	assert.Equal(t, zapcore.WarnLevel, e.Level)
	assert.Equal(t, logs.EventRemoteRequestSummary, fieldString(e, logs.FieldEvent))
	assert.Equal(t, logs.CategorySecurityAuth, fieldString(e, logs.FieldCategory))
	assert.Equal(t, logs.OutcomeSuppressedSummary, fieldString(e, logs.FieldOutcome))
	assert.Equal(t, "busy", fieldString(e, "reason"))
	assert.EqualValues(t, 1, fieldInt(e, "suppressed"))
}

func TestRemoteRefusalLog_StructuredOverflowFields(t *testing.T) {
	l, observed, clk, _ := newStructuredRefusalLog(t)
	base := clk.t
	l.windowStart = base
	l.overflow = 3
	l.overflowFrom = base

	l.mu.Lock()
	l.rollWindowLocked(base.Add(remoteRefusalWindow))
	l.unlockAndWrite()

	entries := observed.FilterMessage(remoteRefusalOverflowMessage).AllUntimed()
	require.Len(t, entries, 1)
	e := entries[0]
	assertNoDuplicateFieldKeys(t, e)
	assert.Equal(t, zapcore.WarnLevel, e.Level)
	assert.Equal(t, logs.EventRemoteRequestSummary, fieldString(e, logs.FieldEvent))
	assert.Equal(t, logs.CategorySecurityAuth, fieldString(e, logs.FieldCategory))
	assert.Equal(t, logs.OutcomeSuppressedSummary, fieldString(e, logs.FieldOutcome))
	assert.EqualValues(t, 3, fieldInt(e, "suppressed"))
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
