//go:build !windows

package config

import (
	"os"
	"syscall"
	"testing"
)

func fileGIDForTest(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Gid)
}

func TestOwnedByProcessUser(t *testing.T) {
	link := t.TempDir() + "/link"
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByProcessUser(info) {
		t.Fatal("a link this user made must count as the user's")
	}
}
