package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

var (
	measuredForTest    = runtime.MeasuredDuration(time.Millisecond)
	notMeasuredForTest = runtime.NotMeasured()
)

// TestDispatchedDuration: an upstream call that failed before any request
// reached the transport has no run time; one that sent a request (also a
// session recovery that sent one and was then refused) keeps it.
func TestDispatchedDuration(t *testing.T) {
	boom := errors.New("connection generation changed")
	d := 3 * time.Millisecond

	noSend, _ := transport.WithCallRecorder(context.Background())
	none := dispatchedDuration(noSend, d, boom)
	assert.False(t, none.Measured(), "failed with zero sends: not measured")
	assert.Equal(t, int64(3), none.ElapsedMilliseconds(), "the audit line keeps the elapsed time")

	sent, _ := transport.WithCallRecorder(context.Background())
	transport.MarkDispatched(sent)
	got := dispatchedDuration(sent, d, boom)
	assert.True(t, got.Measured(), "failed after one send: measured")
	assert.Equal(t, int64(3), got.Milliseconds())

	assert.True(t, dispatchedDuration(noSend, d, nil).Measured(), "a call without an error stays measured")
	assert.True(t, dispatchedDuration(context.Background(), d, boom).Measured(), "no recorder: measured, as before")
}

var (
	startForShedTest         = time.Now()
	notMeasuredAfterShedWait = runtime.NotMeasuredAfter(500 * time.Millisecond)
)
