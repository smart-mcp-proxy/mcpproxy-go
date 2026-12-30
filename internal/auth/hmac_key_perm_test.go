package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A macOS PKG update once swept ~/.mcpproxy to 0755 (#2499). Nothing rewrites
// an existing key, so reading it must put the mode back.
func TestGetOrCreateHMACKey_TightensLooseExistingKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes only")
	}
	dir := t.TempDir()
	want, err := GetOrCreateHMACKey(dir)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	keyPath := filepath.Join(dir, hmacKeyFile)
	if err := os.Chmod(keyPath, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	got, err := GetOrCreateHMACKey(dir)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(want) {
		t.Fatal("key changed while tightening its mode")
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key mode after read = %o, want 600", perm)
	}
}
