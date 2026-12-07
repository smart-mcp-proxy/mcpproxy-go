package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// closeLogTransport is an MCP transport that records its Close, which for stdio is what closes the
// server's stdin, after delay. The embedded nil interface panics on anything else.
//
// The disconnect drops the error Close returns, so a record that could not be written is kept in
// err for the test to check: otherwise it reads as a close that never happened (#2159).
type closeLogTransport struct {
	transport.Interface
	log   string
	delay time.Duration
	err   chan error // receives the outcome of the one Close
}

func (t closeLogTransport) Close() error {
	time.Sleep(t.delay)
	err := appendLine(t.log, "close-stdin")
	t.err <- err
	return err
}

// appendLine appends line to the log the fake docker also writes. On Windows, opening the file
// can fail for a moment while another process (cmd.exe running the fake docker, or a virus
// scanner looking at the new file) holds it, so the open is retried for a while. A retry only
// records the close later, so it cannot hide a stop that came before it; it stays under
// stdinCloseGrace, after which the disconnect may stop the container without the close.
func appendLine(log, line string) error {
	deadline := time.Now().Add(stdinCloseGrace / 2)
	for {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.WriteString(line + "\n")
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return err
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// installDockerLogging puts a docker on PATH that logs the command it got, answers `ps` with row
// and makes `wait` succeed (the container exited), outlast its caller or fail at once.
func installDockerLogging(t *testing.T, log, row, wait string) {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == osWindows {
		onWait := map[string]string{
			waitExits: "exit /b 0",
			waitStays: `"` + filepath.Join(os.Getenv("SystemRoot"), "System32", "ping.exe") + `" -n 4 127.0.0.1 >nul`,
			waitFails: "exit /b 1",
		}[wait]
		// No retry here, unlike appendLine: a retried append would record the call late, and a stop
		// recorded after the close would hide a stop that came first. A lost record fails the test.
		script := fmt.Sprintf("@echo off\r\necho %%1>>\"%s\"\r\nif %%1==ps echo %s\r\nif %%1==wait %s\r\n", log, row, onWait)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "docker.cmd"), []byte(script), 0o600))
	} else {
		onWait := map[string]string{waitExits: "exit 0", waitStays: "exec /bin/sleep 3", waitFails: "exit 1"}[wait]
		script := fmt.Sprintf("#!/bin/sh\necho \"$1\" >> '%s'\n[ \"$1\" = ps ] && printf '%%s\\n' '%s'\n[ \"$1\" = wait ] && %s\nexit 0\n", log, row, onWait)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	}
	t.Setenv("PATH", dir)
	useRealDockerResolver(t)
}

// What `docker wait` does in installDockerLogging.
const (
	waitExits = "exits"
	waitStays = "stays"
	waitFails = "fails"
)

// The MCP lifecycle for stdio is: close stdin, wait, then signal. `docker stop` is the signal.
func TestDisconnectDocker_ClosesStdinBeforeStopping(t *testing.T) {
	const (
		id         = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		closeDelay = 300 * time.Millisecond // a stop that does not wait for the close comes first
	)
	for _, tt := range []struct {
		name string
		wait string
	}{
		{"container that exits when its stdin closes", waitExits},
		{"container that stays", waitStays},
		{"docker wait that fails at once", waitFails},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _ := newOwnershipClient("smoke", nil)
			log := filepath.Join(t.TempDir(), "calls.log")
			row := strings.Join([]string{id, "mcpproxy-smoke-ab12", "smoke", GetInstanceID(), "Up 5 minutes"}, "\t")
			installDockerLogging(t, log, row, tt.wait)

			proc, err := dialgate.New().TrackProcess(func() {})
			require.NoError(t, err)
			c.stdioProc = proc
			c.isDockerCommand = true
			c.containerID, c.containerOwner = id, "smoke"
			closed := make(chan error, 1)
			c.client = mcpclient.NewClient(closeLogTransport{log: log, delay: closeDelay, err: closed})

			begin := time.Now()
			require.NoError(t, c.DisconnectWithContext(context.Background()))
			elapsed := time.Since(begin)
			// The disconnect returns only after the close: a stop that does not wait for it is
			// caught by the order below, a close that was never made by this receive.
			select {
			case err := <-closed:
				require.NoError(t, err, "recording the stdin close")
			default:
				t.Fatal("the disconnect returned before closing the stdin")
			}

			raw, err := os.ReadFile(log)
			require.NoError(t, err)
			calls := strings.Fields(string(raw))
			// The close runs beside `docker wait`, so only close-before-stop is ordered.
			closeAt := slices.Index(calls, "close-stdin")
			require.GreaterOrEqual(t, closeAt, 0, calls)
			require.Contains(t, calls, "wait")
			require.Empty(t, c.containerID)
			if tt.wait == waitExits {
				require.NotContains(t, calls, "stop", "a container that already exited is not stopped")
				return
			}
			require.Equal(t, "stop", calls[len(calls)-1])
			require.Less(t, closeAt, len(calls)-1, calls)
			if tt.wait == waitStays {
				require.GreaterOrEqual(t, elapsed, stdinCloseGrace, "the container gets time to exit on its own first")
			}
		})
	}
}

// #2159: on Windows the close's record went missing while the fake docker held the log. A log
// that cannot be opened for a moment stands in for that here: the record is still written.
func TestAppendLine_RetriesWhileTheLogCannotBeOpened(t *testing.T) {
	if runtime.GOOS == osWindows || os.Geteuid() == 0 {
		t.Skip("needs a file mode that refuses this user's writes")
	}
	log := filepath.Join(t.TempDir(), "calls.log")
	require.NoError(t, os.WriteFile(log, []byte("wait\n"), 0o400))
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = os.Chmod(log, 0o600)
	}()
	require.NoError(t, appendLine(log, "close-stdin"))
	raw, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, []string{"wait", "close-stdin"}, strings.Fields(string(raw)))
}
