//go:build windows

package logs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A log folder reached through a Windows junction must remember both the
// junction spelling and the resolved target (#2612).
func TestRememberDirResolvesJunction(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "real")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := filepath.Join(root, "link")
	out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput()
	require.NoError(t, err, string(out))
	want := resolveDir(target)
	require.NotEmpty(t, want)

	usedDirs.Lock()
	saved := append([]string(nil), usedDirs.paths...)
	usedDirs.paths = nil
	usedDirs.Unlock()
	t.Cleanup(func() {
		usedDirs.Lock()
		usedDirs.paths = saved
		usedDirs.Unlock()
	})

	rememberDir(link)
	rememberDir(want)
	assert.Equal(t, []string{link, want}, UsedDirs())
}
