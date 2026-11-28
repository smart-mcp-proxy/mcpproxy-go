package server

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
)

type logSession struct {
	progressSession
	level mcp.LoggingLevel
}

func (s *logSession) SetLogLevel(l mcp.LoggingLevel) { s.level = l }
func (s *logSession) GetLogLevel() mcp.LoggingLevel  { return s.level }

// GH #1968: a call without a session that keeps a log level gets no sink.
func TestWithLogRelay_NeedsALoggingSession(t *testing.T) {
	p := &MCPProxyServer{config: &config.Config{}}
	assert.Nil(t, logrelay.SinkFrom(p.withLogRelay(context.Background(), "srv")))
	plain := mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), &progressSession{notes: make(chan mcp.JSONRPCNotification, 1)})
	assert.Nil(t, logrelay.SinkFrom(p.withLogRelay(plain, "srv")))
	sess := &logSession{progressSession: progressSession{notes: make(chan mcp.JSONRPCNotification, 1)}, level: mcp.LoggingLevelDebug}
	assert.NotNil(t, logrelay.SinkFrom(p.withLogRelay(mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), sess), "srv")))
}

// logData sends data through one call's sink under cfg and returns the
// forwarded data, or "" when nothing was sent.
func logData(t *testing.T, cfg *config.OutputSanitisationConfig, data string) (string, bool) {
	t.Helper()
	p := &MCPProxyServer{config: &config.Config{OutputSanitisation: cfg}}
	p.sanitisationDetector = security.NewDetector(config.DefaultSensitiveDataDetectionConfig())
	sess := &logSession{progressSession: progressSession{notes: make(chan mcp.JSONRPCNotification, 4)}, level: mcp.LoggingLevelDebug}
	sctx := mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), sess)
	sink := logrelay.SinkFrom(p.withLogRelay(sctx, "srv"))
	require.NotNil(t, sink)
	if !sink.Send(mcp.LoggingLevelInfo, data, nil) {
		return "", false
	}
	f := (<-sess.notes).Params.AdditionalFields
	assert.Equal(t, "srv", f["logger"], "the logger is the upstream server's name")
	assert.Equal(t, mcp.LoggingLevelInfo, f["level"])
	d, _ := f["data"].(string)
	return d, true
}

// Log data is untrusted upstream text under the tool-result output policy.
func TestWithLogRelay_DataLikeUntrustedToolResult(t *testing.T) {
	secretMsg := "connecting with key " + progressTestSecret
	t.Run("spotlight default leaves it alone", func(t *testing.T) {
		got, ok := logData(t, policy("spotlight"), secretMsg)
		assert.True(t, ok)
		assert.Equal(t, secretMsg, got)
	})
	t.Run("redact", func(t *testing.T) {
		got, ok := logData(t, policy("redact"), secretMsg)
		assert.True(t, ok)
		assert.NotContains(t, got, progressTestSecret)
	})
	t.Run("block leaves the message out", func(t *testing.T) {
		_, ok := logData(t, policy("block"), secretMsg)
		assert.False(t, ok)
		got, ok := logData(t, policy("block"), "plain")
		assert.True(t, ok)
		assert.Equal(t, "plain", got)
	})
	t.Run("control characters stripped", func(t *testing.T) {
		got, _ := logData(t, policy("spotlight", func(c *config.OutputSanitisationConfig) { c.StripControlChars = true }), "\x1b[31mred\x1b[0m")
		assert.Equal(t, "red", got)
	})
	t.Run("spotlight frame after the cut", func(t *testing.T) {
		long := strings.Repeat("a", logrelay.MaxDataBytes+100)
		got, _ := logData(t, policy("spotlight", func(c *config.OutputSanitisationConfig) { c.SpotlightUntrusted = true }), long)
		assert.Equal(t, security.SpotlightUntrusted(long[:logrelay.MaxDataBytes], "srv", logSpotlightLabel), got)
	})
	t.Run("a secret across the cut is redacted first", func(t *testing.T) {
		msg := strings.Repeat("a", logrelay.MaxDataBytes-10) + " " + progressTestSecret
		got, _ := logData(t, policy("redact"), msg)
		assert.NotContains(t, got, progressTestSecret[:9], "the 9 bytes of the key inside the cut")
		assert.LessOrEqual(t, len(got), logrelay.MaxDataBytes)
	})
}
