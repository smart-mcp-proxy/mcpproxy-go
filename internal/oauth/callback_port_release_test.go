package oauth

import (
	"net"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestStopCallbackServer_FreesPortBeforeReturning: the next login asks for the
// same port, so stopping must not leave the close to the serving goroutine.
// http.Server.Shutdown closes only listeners Serve has already registered. One
// P makes it likely that the serving goroutine has not run before the stop;
// the repetitions make a pass without the wait practically impossible.
func TestStopCallbackServer_FreesPortBeforeReturning(t *testing.T) {
	old := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })

	m := GetGlobalCallbackManager()
	const name = "port-release"
	t.Cleanup(func() { _ = m.StopCallbackServer(name) })

	for range 20 {
		srv, err := m.StartCallbackServer(name, 0)
		require.NoError(t, err)
		require.NoError(t, m.StopCallbackServer(name))

		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(srv.Port)))
		require.NoError(t, err, "the port must be free once StopCallbackServer returned")
		require.NoError(t, ln.Close())
	}
}
