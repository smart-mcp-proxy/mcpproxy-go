//go:build windows

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A config save must survive a reader that has the file open for a moment.
func TestRenameReplacing_WaitsForAReader(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(from, []byte("new"), 0o600))
	require.NoError(t, os.WriteFile(to, []byte("old"), 0o600))
	reader, err := os.Open(to)
	require.NoError(t, err)
	require.Error(t, os.Rename(from, to), "an open file must block a plain rename, or this test proves nothing")

	closed := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		closed <- reader.Close()
	}()
	require.NoError(t, renameReplacing(from, to))
	require.NoError(t, <-closed)
	b, err := os.ReadFile(to)
	require.NoError(t, err)
	require.Equal(t, "new", string(b))
}

// When the open handle turns out to be an editor saving the file, the save is
// refused rather than written over that edit.
func TestRenameReplacing_DoesNotOverwriteAnEditMadeWhileWaiting(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(from, []byte("new"), 0o600))
	require.NoError(t, os.WriteFile(to, []byte("old"), 0o600))
	editor, err := os.OpenFile(to, os.O_RDWR, 0)
	require.NoError(t, err)

	edited := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := editor.WriteAt([]byte("edited by hand"), 0)
		if err == nil {
			err = editor.Sync()
		}
		time.Sleep(300 * time.Millisecond) // longer than one retry delay
		if cerr := editor.Close(); err == nil {
			err = cerr
		}
		edited <- err
	}()
	require.Error(t, renameReplacing(from, to))
	require.NoError(t, <-edited)
	b, err := os.ReadFile(to)
	require.NoError(t, err)
	require.Equal(t, "edited by hand", string(b))
}
