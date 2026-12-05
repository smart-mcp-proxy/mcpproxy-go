package server

import (
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// acceptStep is one scripted result of stepListener.Accept.
type acceptStep struct {
	conn net.Conn
	err  error
}

// stepListener returns the scripted steps in order. Once they run out it
// either keeps returning repeatErr (when set) or blocks until closed.
type stepListener struct {
	steps     chan acceptStep
	repeatErr error
	calls     atomic.Int64
	closed    chan struct{}
	once      sync.Once
}

func newStepListener(steps ...acceptStep) *stepListener {
	l := &stepListener{
		steps:  make(chan acceptStep, len(steps)),
		closed: make(chan struct{}),
	}
	for _, s := range steps {
		l.steps <- s
	}
	return l
}

func (l *stepListener) Accept() (net.Conn, error) {
	l.calls.Add(1)
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
	}
	select {
	case s := <-l.steps:
		return s.conn, s.err
	default:
	}
	if l.repeatErr != nil {
		return nil, l.repeatErr
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *stepListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *stepListener) Addr() net.Addr { return &net.TCPAddr{} }

// tempAcceptErr is what accept(2) yields when the process is briefly out of
// file descriptors: net.Error.Temporary() reports true for it.
func tempAcceptErr() error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
}

func newStepMux(t *testing.T, ln net.Listener) *multiplexListener {
	t.Helper()
	mux := &multiplexListener{
		listeners: []*Listener{{Listener: ln, Source: ConnectionSourceTCP, Address: "scripted"}},
		logger:    zap.NewNop(),
	}
	t.Cleanup(func() { _ = mux.Close() })
	return mux
}

// acceptWithin runs mux.Accept and fails the test if it does not return in d.
func acceptWithin(t *testing.T, mux *multiplexListener, d time.Duration) (net.Conn, error) {
	t.Helper()
	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := mux.Accept()
		ch <- result{c, err}
	}()
	select {
	case r := <-ch:
		return r.c, r.err
	case <-time.After(d):
		t.Fatal("mux.Accept did not return")
		return nil, nil
	}
}

// TestMultiplexListener_RetriesTemporaryAcceptError: a transient accept error
// (EMFILE while the process is briefly at its descriptor limit) used to end
// that listener's accept loop for good, leaving the TCP listener or the tray
// socket dead until restart. The loop must back off, retry, and keep serving.
func TestMultiplexListener_RetriesTemporaryAcceptError(t *testing.T) {
	first, firstPeer := net.Pipe()
	second, secondPeer := net.Pipe()
	t.Cleanup(func() {
		for _, c := range []net.Conn{first, firstPeer, second, secondPeer} {
			_ = c.Close()
		}
	})

	ln := newStepListener(
		acceptStep{err: tempAcceptErr()},
		acceptStep{conn: first},
		acceptStep{err: tempAcceptErr()},
		acceptStep{conn: second},
	)
	mux := newStepMux(t, ln)

	c, err := acceptWithin(t, mux, 5*time.Second)
	require.NoError(t, err, "a temporary accept error must not reach the server")
	require.Same(t, first, c.(*taggedConn).Conn)

	// The loop is still running: a later temporary error is retried too and
	// the next connection still arrives.
	c, err = acceptWithin(t, mux, 5*time.Second)
	require.NoError(t, err)
	require.Same(t, second, c.(*taggedConn).Conn)
}

// TestMultiplexListener_PermanentAcceptErrorSurfaces: a non-temporary error is
// still handed to the server, which stops serving on it as before.
func TestMultiplexListener_PermanentAcceptErrorSurfaces(t *testing.T) {
	permanent := errors.New("listener broken")
	ln := newStepListener(acceptStep{err: permanent})
	mux := newStepMux(t, ln)

	_, err := acceptWithin(t, mux, 5*time.Second)
	require.ErrorIs(t, err, permanent)
}

// TestMultiplexListener_CloseDuringAcceptBackoff: Close must not wait out the
// retry delay of a listener that keeps failing temporarily. The delay is an
// hour and Close runs only once the loop is past its shutdown check and about
// to wait, so an uninterruptible sleep hangs Close in every schedule.
func TestMultiplexListener_CloseDuringAcceptBackoff(t *testing.T) {
	ln := newStepListener()
	ln.repeatErr = tempAcceptErr()
	waiting := make(chan struct{}, 1)
	// No Close cleanup: if the regression returns, Close hangs, and a cleanup
	// Close would hang the package until its timeout instead of failing here.
	mux := &multiplexListener{
		listeners:     []*Listener{{Listener: ln, Source: ConnectionSourceTCP, Address: "scripted"}},
		logger:        zap.NewNop(),
		retryMinDelay: time.Hour,
		retryMaxDelay: time.Hour,
		retryWaitHook: func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		},
	}

	acceptErr := make(chan error, 1)
	go func() {
		_, err := mux.Accept()
		acceptErr <- err
	}()

	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("accept loop never backed off")
	}

	closed := make(chan error, 1)
	go func() { closed <- mux.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited out the accept backoff")
	}
	require.EqualValues(t, 1, ln.calls.Load(), "the loop retried instead of backing off")

	select {
	case err := <-acceptErr:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("mux.Accept did not return after Close")
	}
}

// TestIsTemporaryAcceptError classifies the errors an accept loop sees.
func TestIsTemporaryAcceptError(t *testing.T) {
	require.True(t, isTemporaryAcceptError(tempAcceptErr()))
	require.False(t, isTemporaryAcceptError(net.ErrClosed))
	require.False(t, isTemporaryAcceptError(errors.New("listener broken")))
}
