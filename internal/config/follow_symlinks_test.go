package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFollowOwnedSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	mid := filepath.Join(dir, "mid.json")
	top := filepath.Join(dir, "top.json")
	if err := os.Symlink("real.json", mid); err != nil { // relative hop
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(mid, top))

	assert.Equal(t, target, followOwnedSymlinks(top), "every hop is followed")
	assert.Equal(t, target, followOwnedSymlinks(target), "a plain file is itself")

	loopA, loopB := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	require.NoError(t, os.Symlink(loopB, loopA))
	require.NoError(t, os.Symlink(loopA, loopB))
	assert.Equal(t, loopA, followOwnedSymlinks(loopA), "a loop stays put")

	dangling := filepath.Join(dir, "dangling.json")
	require.NoError(t, os.Symlink(filepath.Join(dir, "nope.json"), dangling))
	assert.Equal(t, dangling, followOwnedSymlinks(dangling), "a dangling link is replaced, not followed")
}
