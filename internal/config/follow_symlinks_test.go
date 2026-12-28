package config

import (
	"os"
	"path/filepath"
	"runtime"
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

func TestOwnedSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.yaml")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o600))
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink("real.yaml", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	at := func(path string) string {
		t.Helper()
		got, err := OwnedSymlinkTarget(path)
		require.NoError(t, err)
		return got
	}
	assert.Equal(t, target, at(link))
	assert.Equal(t, target, at(target))
	absent := filepath.Join(dir, "absent.yaml")
	assert.Equal(t, absent, at(absent), "a path with nothing there is itself")
	assert.Equal(t, []string{link, target}, SymlinkHops(link))

	dangling := filepath.Join(dir, "dangling.yaml")
	require.NoError(t, os.Symlink("absent.yaml", dangling))
	assert.Equal(t, absent, at(dangling), "the missing target is the file to create")

	noDir := filepath.Join(dir, "nodir.yaml")
	require.NoError(t, os.Symlink(filepath.Join(dir, "gone", "p.yaml"), noDir))
	_, err := OwnedSymlinkTarget(noDir)
	require.ErrorContains(t, err, filepath.Join(dir, "gone"))

	loopA, loopB := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")
	require.NoError(t, os.Symlink(loopB, loopA))
	require.NoError(t, os.Symlink(loopA, loopB))
	_, err = OwnedSymlinkTarget(loopA)
	require.Error(t, err, "the user's own loop is reported, not replaced")
	assert.Len(t, SymlinkHops(loopA), maxSymlinkHops+1, "a loop ends")
}

// A data directory that is itself a link (stow and similar tools): a relative
// link in it is relative to the real directory.
func TestOwnedSymlinkTarget_RelativeLinkInALinkedDirectory(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "dotfiles", "mcpproxy")
	require.NoError(t, os.MkdirAll(real, 0o700))
	target := filepath.Join(root, "dotfiles", "policy.yaml")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o600))
	if err := os.Symlink("../policy.yaml", filepath.Join(real, "policy.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	home := filepath.Join(root, "home")
	require.NoError(t, os.Symlink(real, home))

	got, err := OwnedSymlinkTarget(filepath.Join(home, "policy.yaml"))
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, want, followOwnedSymlinks(filepath.Join(home, "policy.yaml")), "the main config follows the same rule")
}

// A link of another user is not followed: the path itself is written, which
// replaces the link and leaves the other file alone.
func TestOwnedSymlinkTarget_ForeignLink(t *testing.T) {
	foreign := ""
	for _, p := range []string{"/tmp", "/var", "/etc", "/bin", "/lib"} { // root's links on macOS or Linux
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 && !ownedByProcessUser(fi) {
			foreign = p
			break
		}
	}
	if foreign == "" {
		t.Skip("no link of another user here")
	}
	got, err := OwnedSymlinkTarget(foreign)
	require.NoError(t, err)
	assert.Equal(t, foreign, got)

	mine := filepath.Join(t.TempDir(), "mine")
	require.NoError(t, os.Symlink(foreign, mine))
	got, err = OwnedSymlinkTarget(mine)
	require.NoError(t, err)
	assert.Equal(t, mine, got, "one foreign link anywhere on the chain is enough")
}

// "current/.." where current is a link names the parent of what it points to.
func TestOwnedSymlinkTarget_DotDotAfterALinkedDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "releases", "v2"), 0o700))
	want := filepath.Join(root, "releases", "policy.yaml")
	require.NoError(t, os.WriteFile(want, []byte("read by the OS"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "policy.yaml"), []byte("another file"), 0o600))
	if err := os.Symlink(filepath.Join("releases", "v2"), filepath.Join(root, "current")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. on the text of the path")
	}
	for name, to := range map[string]string{
		"relative": "current/../policy.yaml",
		"absolute": root + "/current/../policy.yaml",
	} {
		link := filepath.Join(root, name+".yaml")
		require.NoError(t, os.Symlink(to, link))
		read, err := os.ReadFile(link)
		require.NoError(t, err)
		require.Equal(t, "read by the OS", string(read))
		got, err := OwnedSymlinkTarget(link)
		require.NoError(t, err)
		assert.Equal(t, want, got, name)

		// The directory is gone: no other file may take its place.
		require.NoError(t, os.Rename(filepath.Join(root, "releases"), filepath.Join(root, "gone")))
		_, err = OwnedSymlinkTarget(link)
		require.Error(t, err, name)
		assert.Equal(t, link, followOwnedSymlinks(link), "the main config keeps its rule for a dangling link")
		assert.Equal(t, []string{link}, SymlinkHops(link))
		require.NoError(t, os.Rename(filepath.Join(root, "gone"), filepath.Join(root, "releases")))
	}
}
