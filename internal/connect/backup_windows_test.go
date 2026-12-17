//go:build windows

package connect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Windows refuses to replace a file that is open. A virus scanner or the client
// itself reading its config for a moment must not fail a connect as "denied".
func TestAtomicWriteFile_WaitsForAReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	reader, err := os.Open(path)
	require.NoError(t, err)
	closed := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		closed <- reader.Close()
	}()
	require.NoError(t, atomicWriteFile(path, []byte("new"), 0o600, nil))
	require.NoError(t, <-closed)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(b))
}
