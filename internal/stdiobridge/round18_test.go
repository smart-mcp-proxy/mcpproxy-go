package stdiobridge

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A wait expiry recorded before the first signal is handled keeps exit 1,
// even when the signal and the cause are ready together.
func TestRun_SignalKeepsRecordedWaitExpiry(t *testing.T) {
	for i := 0; i < 20; i++ {
		b := New(defaultOptions())
		b.notRunning()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pr, pw := io.Pipe()
		err := b.Run(ctx, pr, io.Discard)
		_ = pw.Close()
		var ee *ExitError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, 1, ee.Code)
	}
}

// Uninterpreted notification params are opaque: a case variant of _meta
// does not make the frame invalid (FR-001); in a request it still does.
func TestValidParams_OpaqueNotificationMetaAlias(t *testing.T) {
	params := []byte(`{"_META":{"vendor":true}}`)
	assert.True(t, validParams("notifications/tools/list_changed", params, false))
	assert.False(t, validParams("tools/list", params, true))
}
