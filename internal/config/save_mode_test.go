package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The deb/rpm package ships /etc/mcpproxy/mcp_config.json as 0640
// root:mcpproxy so members of the mcpproxy group can manage the service with
// `mcpproxy --system` (GH discussion #1678). A save (the service persisting
// its generated API key, or `sudo mcpproxy --system ...`) must keep that group
// read, or the group route stops working and a root-written file becomes
// unreadable to the service. Anything else keeps the 0600 default.
func TestSaveConfigKeepsDeliberateGroupRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	tests := []struct {
		name     string
		existing os.FileMode // 0 = no file yet
		want     os.FileMode
	}{
		{"new file", 0, 0o600},
		{"owner only", 0o600, 0o600},
		{"group read, nothing for others", 0o640, 0o640},
		{"group read+write is not widened to the save", 0o660, 0o600},
		{"world readable is tightened", 0o644, 0o600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			if tc.existing != 0 {
				if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, tc.existing); err != nil {
					t.Fatal(err)
				}
			}
			if err := SaveConfig(changedConfig(), path); err != nil {
				t.Fatalf("SaveConfig: %v", err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.want {
				t.Errorf("mode = %#o, want %#o", got, tc.want)
			}
		})
	}
}

// Keeping 0640 is only safe when the replacement lands in the same group: a
// rename-based save creates a new inode whose group comes from the directory
// (setgid, BSD) or the process, not from the file it replaces. A 0640 file in
// a group other than the one the user picked would expose the API keys to a
// new group, so the save falls back to 0600.
func TestSaveConfigDropsGroupReadWhenGroupWouldChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX groups")
	}
	dir := t.TempDir()
	dirGID := fileGIDForTest(t, dir)
	groups, err := os.Getgroups()
	if err != nil {
		t.Skip("cannot list groups:", err)
	}
	other := -1
	for _, g := range groups {
		if g != dirGID && g != os.Getegid() {
			other = g
			break
		}
	}
	if other < 0 {
		t.Skip("user belongs to no spare group")
	}
	path := filepath.Join(dir, "mcp_config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, -1, other); err != nil {
		t.Skip("cannot chgrp:", err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(changedConfig(), path); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("mode = %#o with the group changed from %d to %d, want 0600", got, other, fileGIDForTest(t, path))
	}
}

// The temp file must not be readable beyond its owner before the group check
// has run: an open() in that window keeps access after a later chmod.
func TestAtomicWriteExactModeCreatesOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_config.json")
	var seen os.FileMode
	saveConfigTempHook = func(tmp string) {
		if info, err := os.Stat(tmp); err == nil {
			seen = info.Mode().Perm()
		}
	}
	t.Cleanup(func() { saveConfigTempHook = nil })
	if err := atomicWriteFileMode(path, []byte(`{}`), 0o640, true, nil); err != nil {
		t.Fatal(err)
	}
	if seen&0o077 != 0 {
		t.Errorf("temp file mode while written = %#o, want owner-only", seen)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Errorf("final mode = %#o, want 0640", info.Mode().Perm())
	}
}

// changedConfig differs from the file these tests write, so the save rewrites
// it: a save that changes nothing leaves the file alone, mode and all.
func changedConfig() *Config {
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:1"
	return cfg
}
