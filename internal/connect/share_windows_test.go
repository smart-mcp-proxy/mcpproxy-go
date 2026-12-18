//go:build windows

package connect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdExclusively opens path with no sharing, as a virus scanner or an
// indexer may for a moment: every other open and every replacing rename fails
// until release is called.
func holdExclusively(t *testing.T, path string) (release func()) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = windows.CloseHandle(h) }
}

// A program that has the client's config open for a moment must delay a
// connect, not fail it as "access denied" (#2164): the read and the replacing
// rename wait for a transient sharing refusal.
func TestConnect_WaitsForAProgramHoldingTheConfig(t *testing.T) {
	svc, home := testService(t)
	withFakeMinter(svc)
	cfg := ConfigPath("claude-code", home)
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	release := holdExclusively(t, cfg)
	go func() {
		time.Sleep(150 * time.Millisecond)
		release()
	}()
	if _, err := svc.ConnectWithOptions("claude-code", "", ConnectOptions{Force: true}); err != nil {
		t.Fatalf("connect while the config is briefly held: %v", err)
	}
}
