package stdiobridge

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stdin read failure seen after the first signal keeps the exit at 0
// (FR-015, AQ).
func TestRun_ReadErrorAfterSignalExitsZero(t *testing.T) {
	for i := 0; i < 20; i++ {
		b := New(defaultOptions())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.NoError(t, b.Run(ctx, failingReader{}, io.Discard))
	}
}

// Each queue entry is charged beyond its payload, and a drained queue
// releases its backing array (FR-007).
func TestWriter_ChargesEntryOverhead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	w := newWriter(pw, nil, time.Hour)
	require.True(t, w.enqueue(outFrame{data: []byte("x")}, nil)) // the writer blocks on it
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.busy
	}, 2*time.Second, 5*time.Millisecond)
	for i := 0; i < 10; i++ {
		require.True(t, w.enqueue(outFrame{data: []byte{}}, nil))
	}
	w.mu.Lock()
	assert.GreaterOrEqual(t, w.queued, 10*frameOverhead)
	w.mu.Unlock()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.queued == 0 && w.queue == nil && !w.busy
	}, 2*time.Second, 5*time.Millisecond)
}
