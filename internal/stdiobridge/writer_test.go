package stdiobridge

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Len()
}

func TestWriter_ReserveExhaustionStillDrains(t *testing.T) {
	out := &lockedBuf{}
	w := newWriter(out, nil, 10*time.Second)
	frame := bytes.Repeat([]byte("x"), 600<<10)
	w.enqueueReserve(frame)
	w.enqueueReserve(frame) // over the 1 MiB reserve
	select {
	case <-w.exhausted:
	case <-time.After(2 * time.Second):
		t.Fatal("reserve exhaustion was not signalled")
	}
	select {
	case <-w.failed:
		t.Fatal("reserve exhaustion must not mark stdout failed")
	default:
	}
	w.drain(2 * time.Second)
	assert.Equal(t, len(frame)+1, out.Len())
}
