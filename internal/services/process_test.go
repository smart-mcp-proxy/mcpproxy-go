package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// TestRemoveContainerKeepsTheIDFileWhenTheRemoveFails: the file is the only
// record of a stale container, so it goes only once docker says it is gone.
func TestRemoveContainerKeepsTheIDFileWhenTheRemoveFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as docker")
	}
	dir := t.TempDir()
	fake := func(name, out string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho '"+out+"'\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name, out string
		kept      bool
	}{
		{"daemon-down", "Cannot connect to the Docker daemon", true},
		{"gone", "Error: No such container: abc", false},
	} {
		cid := filepath.Join(dir, c.name+".cid")
		if err := os.WriteFile(cid, []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
		removeContainer(context.Background(), &process{docker: fake(c.name, c.out), cidFile: cid}, zap.NewNop())
		_, err := os.Stat(cid)
		if kept := err == nil; kept != c.kept {
			t.Errorf("%s: id file kept = %v (%v), want %v", c.name, kept, err, c.kept)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestRefuseBatchShim(t *testing.T) {
	if err := refuseBatchShim(`C:\bin\docker.cmd`, []string{"run", "-v", "a&b:/x"}); err == nil {
		t.Error("a & argument through a .cmd shim should be refused")
	}
	if err := refuseBatchShim(`C:\bin\docker.cmd`, []string{"image", "inspect", "a!b"}); err == nil {
		t.Error("a ! argument (delayed expansion) through a .cmd shim should be refused")
	}
	if err := refuseBatchShim(`C:\bin\docker.cmd`, []string{"run", "--rm", "img"}); err != nil {
		t.Errorf("plain arguments refused: %v", err)
	}
	if err := refuseBatchShim("/usr/bin/docker", []string{"run", "a&b"}); err != nil {
		t.Errorf("a real binary takes any argument: %v", err)
	}
}

// Starting an image service through a docker.cmd shim (resolved by a fake
// resolver) is refused when an argument cmd.exe would reinterpret, and the
// refusal comes before any process is spawned.
func TestStartRefusesShellMetacharactersThroughABatchShim(t *testing.T) {
	old := resolveDocker
	resolveDocker = func(*zap.Logger) (string, error) { return filepath.Join(t.TempDir(), "docker.cmd"), nil }
	t.Cleanup(func() { resolveDocker = old })

	s := New(Options{DataDir: t.TempDir()})
	t.Cleanup(func() { s.Close(context.Background()) })
	svc := config.ServiceConfig{Name: "db", Image: "docker.io/library/postgres:16", Volumes: []string{"a&calc:/data"}}
	if _, err := s.start(context.Background(), svc, newRing(10)); err == nil || !strings.Contains(err.Error(), "cmd.exe") {
		t.Fatalf("start with a metacharacter volume through docker.cmd = %v, want a cmd.exe refusal", err)
	}
	svc.Volumes = []string{"data:/data"}
	if _, err := s.start(context.Background(), svc, newRing(10)); err != nil && strings.Contains(err.Error(), "cmd.exe") {
		t.Fatalf("plain arguments refused: %v", err)
	}
}

// Read image goes through the same refusal: the image name is the one argument
// the caller chooses, and a docker.cmd shim runs it through cmd.exe.
func TestInspectImageRefusesShellMetacharactersThroughABatchShim(t *testing.T) {
	old := resolveDocker
	resolveDocker = func(*zap.Logger) (string, error) { return filepath.Join(t.TempDir(), "docker.cmd"), nil }
	t.Cleanup(func() { resolveDocker = old })

	s := New(Options{DataDir: t.TempDir()})
	t.Cleanup(func() { s.Close(context.Background()) })
	if _, err := s.InspectImage(context.Background(), "img&calc"); err == nil || !strings.Contains(err.Error(), "cmd.exe") {
		t.Fatalf("InspectImage with a & in the name through docker.cmd = %v, want a cmd.exe refusal", err)
	}
}
