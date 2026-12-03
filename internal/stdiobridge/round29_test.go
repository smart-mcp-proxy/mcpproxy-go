package stdiobridge

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A failed stdout or an exhausted error reserve stops new sends at once,
// before Run starts the shutdown.
func TestStopping_AfterStdoutDown(t *testing.T) {
	b := New(defaultOptions())
	b.w = newWriter(io.Discard, nil, time.Hour)
	assert.False(t, b.stopping())
	b.w.fail()
	assert.True(t, b.stopping())

	b = New(defaultOptions())
	b.w = newWriter(io.Discard, nil, time.Hour)
	b.w.enqueueReserve(make([]byte, errorReserve+1))
	assert.True(t, b.stopping())
}
