package target

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A relative data dir is resolved from the physical working directory, as
// the OS resolves the core's own relative path, not from a symlinked $PWD.
func TestAbsAgainstSymlinkedCwd(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	work := filepath.Join(root, "real", "work")
	require.NoError(t, os.MkdirAll(work, 0o700))
	link := filepath.Join(root, "link")
	if err := os.Symlink(work, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	assert.Equal(t, filepath.Join(root, "real", "state"), absAgainst(filepath.Join("..", "state"), link))
}

// Go's listeners accept a signed positive port: the fallback finds them.
func TestListenURLSignedPort(t *testing.T) {
	u, ok := listenURL("127.0.0.1:+8080", false)
	assert.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:8080", u)
	_, ok = listenURL("127.0.0.1:+", false)
	assert.False(t, ok)
	_, ok = listenURL("127.0.0.1:-8080", false)
	assert.False(t, ok)
}
