package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
)

// Issue #2434 PR2: child stderr is classified as child output on both sinks;
// proxy monitoring failures (scanner errors) are proxy_operation, so the
// literal ERROR text inside a child line can never be mistaken for a proxy
// error.

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestMonitorStderr_ClassifiesChildOutput(t *testing.T) {
	mainCore, mainLogs := observer.New(zapcore.DebugLevel)
	perCore, perLogs := observer.New(zapcore.DebugLevel)
	c := &Client{
		config:         &config.ServerConfig{Name: "alpha"},
		logger:         zap.New(mainCore),
		upstreamLogger: zap.New(perCore),
	}

	c.monitorStderr(context.Background(),
		strings.NewReader("ERROR child startup warning\n"))

	main := mainLogs.FilterMessage("stderr output").AllUntimed()
	require.Len(t, main, 1)
	assertNoDuplicateFieldKeys(t, main[0])
	assert.Equal(t, zapcore.InfoLevel, main[0].Level)
	assert.Equal(t, logs.EventUpstreamStderr, coreField(main[0], logs.FieldEvent))
	assert.Equal(t, logs.CategoryUpstreamChildOutput, coreField(main[0], logs.FieldCategory))
	assert.Equal(t, logs.OutcomeStderr, coreField(main[0], logs.FieldOutcome))

	perServer := perLogs.FilterMessage("stderr").AllUntimed()
	require.Len(t, perServer, 1)
	assertNoDuplicateFieldKeys(t, perServer[0])
	assert.Equal(t, zapcore.InfoLevel, perServer[0].Level)
	assert.Equal(t, logs.EventUpstreamStderr, coreField(perServer[0], logs.FieldEvent))
	assert.Equal(t, logs.CategoryUpstreamChildOutput, coreField(perServer[0], logs.FieldCategory))
	assert.Equal(t, logs.OutcomeStderr, coreField(perServer[0], logs.FieldOutcome))
}

func TestMonitorStderr_ScannerFailureIsProxyOperation(t *testing.T) {
	mainCore, mainLogs := observer.New(zapcore.DebugLevel)
	perCore, perLogs := observer.New(zapcore.DebugLevel)
	c := &Client{
		config:         &config.ServerConfig{Name: "alpha"},
		logger:         zap.New(mainCore),
		upstreamLogger: zap.New(perCore),
	}

	c.monitorStderr(context.Background(), failingReader{err: errors.New("read failed")})

	warn := mainLogs.FilterMessage("Error reading stderr").AllUntimed()
	require.Len(t, warn, 1)
	assertNoDuplicateFieldKeys(t, warn[0])
	assert.Equal(t, zapcore.WarnLevel, warn[0].Level)
	assert.Equal(t, logs.CategoryProxyOperation, coreField(warn[0], logs.FieldCategory))

	perWarn := perLogs.FilterMessage("stderr read error").AllUntimed()
	require.Len(t, perWarn, 1)
	assertNoDuplicateFieldKeys(t, perWarn[0])
	assert.Equal(t, logs.CategoryProxyOperation, coreField(perWarn[0], logs.FieldCategory))

	// No child-output classification is emitted for the scanner failure.
	assert.Empty(t, mainLogs.FilterField(zap.String(logs.FieldCategory, logs.CategoryUpstreamChildOutput)).AllUntimed())
}

func coreField(e observer.LoggedEntry, key string) string {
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
