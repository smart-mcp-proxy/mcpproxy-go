package stdiobridge

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	stdoutQueueLimit = 64 << 20 // FR-007: at most 64 MiB queued for stdout
	errorReserve     = 1 << 20  // FR-015: reserve for errors generated from stdin
	writeChunk       = 64 << 10 // FR-015: stdout is written in chunks of ≤64 KiB
)

// outFrame is one message for stdout (without its newline).
type outFrame struct {
	data []byte
	// gen, when non-zero, binds a notification or server request to its
	// generation: it is dropped if that generation is no longer current
	// when the writer takes it (FR-009a). Responses use 0.
	gen uint64
	// live, when set, is checked right before the frame is started; a frame
	// whose check fails is dropped (e.g. a retired server-request mapping).
	live    func() bool
	reserve bool
}

// writer owns stdout: one goroutine writes whole frames, so messages never
// interleave (FR-012), and a stalled or failed stdout ends the bridge
// (FR-015).
type writer struct {
	out        io.Writer
	currentGen func() uint64
	stallAfter time.Duration

	mu          sync.Mutex
	cond        *sync.Cond
	queue       []outFrame
	queued      int
	reserveUsed int
	busy        bool
	closed      bool
	abandoned   atomic.Bool // the drain deadline passed: nothing more is written

	start        time.Time    // monotonic base for lastProgress
	lastProgress atomic.Int64 // nanoseconds since start
	failOnce     sync.Once
	failed       chan struct{}
	// exhausted is closed when the error reserve runs out: the bridge shuts
	// down as for a failed stdout, but the bounded drain still writes what
	// it can (FR-015).
	exhaustOnce sync.Once
	exhausted   chan struct{}
	stopped     chan struct{}
	// afterEnd reports that stdin ended or the first signal arrived; a
	// failure or exhaustion after it does not decide the exit code (AQ).
	afterEnd func() bool
	// Waiting frames are admitted in arrival order, so smaller frames
	// cannot starve a large one (FR-007).
	nextTicket        uint64
	serving           uint64
	gaveUp            map[uint64]struct{}
	failedAfterEnd    atomic.Bool
	exhaustedAfterEnd atomic.Bool
}

// frameOverhead is what one queue entry costs beyond its payload.
const frameOverhead = int(unsafe.Sizeof(outFrame{}))

func newWriter(out io.Writer, currentGen func() uint64, stallAfter time.Duration) *writer {
	return newWriterAfterEnd(out, currentGen, stallAfter, nil)
}

func newWriterAfterEnd(out io.Writer, currentGen func() uint64, stallAfter time.Duration, afterEnd func() bool) *writer {
	w := &writer{out: out, currentGen: currentGen, stallAfter: stallAfter, afterEnd: afterEnd,
		failed: make(chan struct{}), exhausted: make(chan struct{}), stopped: make(chan struct{})}
	w.cond = sync.NewCond(&w.mu)
	w.start = time.Now()
	w.lastProgress.Store(0)
	go w.run()
	go w.watchdog()
	return w
}

func (w *writer) fail() {
	w.failOnce.Do(func() {
		w.failedAfterEnd.Store(w.afterEnd != nil && w.afterEnd())
		close(w.failed)
	})
}

// enqueue queues a frame, blocking while the queue is full (backpressure on
// the HTTP readers, FR-007). It returns false when the writer is closed or
// stop is closed.
func (w *writer) enqueue(f outFrame, stop <-chan struct{}) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-stop:
		return false
	default:
	}
	t := w.nextTicket
	w.nextTicket++
	defer w.leaveTurn(t)
	for !w.closed && (t != w.serving || (w.queued > 0 && w.queued+cap(f.data)+frameOverhead > stdoutQueueLimit)) {
		// Wake up periodically to observe stop.
		waitCond(w.cond, stop)
		select {
		case <-stop:
			return false
		default:
		}
	}
	if w.closed {
		return false
	}
	w.push(f)
	return true
}

// leaveTurn ends ticket t's turn (admitted or given up); it runs with w.mu
// held.
func (w *writer) leaveTurn(t uint64) {
	if t != w.serving {
		if w.gaveUp == nil {
			w.gaveUp = map[uint64]struct{}{}
		}
		w.gaveUp[t] = struct{}{}
		return
	}
	w.serving++
	for {
		if _, ok := w.gaveUp[w.serving]; !ok {
			break
		}
		delete(w.gaveUp, w.serving)
		w.serving++
	}
	w.cond.Broadcast()
}

// enqueueReserve queues a bridge-generated error without ever blocking the
// stdin reader. When the 1 MiB reserve is exhausted the bridge shuts down
// (FR-015) through the bounded drain.
func (w *writer) enqueueReserve(data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	// The retained buffer counts, not only its length (FR-007).
	if w.reserveUsed+cap(data) > errorReserve {
		w.exhaustOnce.Do(func() {
			w.exhaustedAfterEnd.Store(w.afterEnd != nil && w.afterEnd())
			close(w.exhausted)
		})
		return
	}
	w.reserveUsed += cap(data)
	w.push(outFrame{data: data, reserve: true})
}

func (w *writer) push(f outFrame) {
	if len(w.queue) == 0 && !w.busy {
		w.lastProgress.Store(int64(time.Since(w.start)))
	}
	w.queue = append(w.queue, f)
	if !f.reserve {
		// The retained buffer, not only its length, plus the queue entry
		// itself (FR-007).
		w.queued += cap(f.data) + frameOverhead
	}
	w.cond.Broadcast()
}

func (w *writer) run() {
	defer close(w.stopped)
	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.closed {
			w.cond.Wait()
		}
		if (len(w.queue) == 0 && w.closed) || w.abandoned.Load() {
			w.mu.Unlock()
			return
		}
		f := w.queue[0]
		w.queue[0] = outFrame{}
		w.queue = w.queue[1:]
		if len(w.queue) == 0 {
			w.queue = nil // release the drained backing array
		} else if c := cap(w.queue); c > 1024 && len(w.queue) < c/4 {
			// Mostly drained: copy the rest so the large backing array of a
			// past flood is released before the queue empties (FR-007).
			w.queue = append([]outFrame(nil), w.queue...)
		}
		w.busy = true
		w.mu.Unlock()

		skip := (f.gen != 0 && w.currentGen != nil && f.gen != w.currentGen()) || (f.live != nil && !f.live())
		var err error
		if !skip {
			err = w.write(f.data)
		}

		w.mu.Lock()
		w.busy = false
		if f.reserve {
			w.reserveUsed -= cap(f.data)
		} else {
			w.queued -= cap(f.data) + frameOverhead
		}
		w.cond.Broadcast()
		w.mu.Unlock()
		if err != nil {
			w.fail()
			return
		}
	}
}

func (w *writer) write(data []byte) error {
	line := make([]byte, 0, len(data)+1)
	line = append(line, data...)
	line = append(line, '\n')
	for len(line) > 0 {
		if w.abandoned.Load() {
			return nil // past the drain deadline: the rest is dropped
		}
		n := min(len(line), writeChunk)
		written, err := w.out.Write(line[:n])
		if err != nil {
			return err
		}
		if written != n {
			return io.ErrShortWrite
		}
		w.lastProgress.Store(int64(time.Since(w.start)))
		line = line[n:]
	}
	return nil
}

// watchdog fails stdout after stallAfter without a completed chunk while
// anything is queued or a write is in progress (FR-015).
func (w *writer) watchdog() {
	t := time.NewTicker(min(w.stallAfter/4, 250*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-w.stopped:
			return
		case <-w.failed:
			return
		case <-t.C:
		}
		// Sampled together under the lock, the clock before the progress
		// mark: a watchdog paused after sampling cannot act on a stale
		// "busy" once the write completed.
		w.mu.Lock()
		pending := len(w.queue) > 0 || w.busy
		now := time.Since(w.start)
		stalled := pending && now-time.Duration(w.lastProgress.Load()) > w.stallAfter
		w.mu.Unlock()
		if stalled {
			w.abandoned.Store(true) // a write that resumes later writes nothing more
			w.fail()
			return
		}
	}
}

// drain stops accepting frames and waits up to timeout for the queue to be
// written; output left after that is dropped (FR-015).
func (w *writer) drain(timeout time.Duration) {
	w.mu.Lock()
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()
	select {
	case <-w.stopped:
	case <-w.failed:
	case <-time.After(timeout):
		w.abandoned.Store(true) // a write that resumes later writes no more chunks
		w.mu.Lock()
		w.queue = nil
		w.mu.Unlock()
	}
}

// waitCond waits on c, returning early when stop is closed. The caller holds
// c.L.
func waitCond(c *sync.Cond, stop <-chan struct{}) {
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
			c.L.Lock()
			c.Broadcast()
			c.L.Unlock()
		case <-done:
		}
	}()
	c.Wait()
	close(done)
}
