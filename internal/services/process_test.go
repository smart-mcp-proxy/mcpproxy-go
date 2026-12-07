package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.uber.org/zap"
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
	if err := refuseBatchShim(`C:\bin\docker.cmd`, []string{"run", "--rm", "img"}); err != nil {
		t.Errorf("plain arguments refused: %v", err)
	}
	if err := refuseBatchShim("/usr/bin/docker", []string{"run", "a&b"}); err != nil {
		t.Errorf("a real binary takes any argument: %v", err)
	}
}
