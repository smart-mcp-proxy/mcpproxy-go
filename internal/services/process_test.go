package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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
	// Each of these is reinterpreted by cmd.exe: a second command, a pipe, an
	// escape, a variable, a redirect, delayed expansion, a quote, a line break.
	for _, c := range "&|^%<>!\"\r\n" {
		for _, shim := range []string{`C:\bin\docker.cmd`, `C:\bin\DOCKER.BAT`} {
			arg := "hunter2-secret" + string(c) + "x"
			err := refuseBatchShim(shim, []string{"run", arg})
			if err == nil {
				t.Errorf("%q through %s should be refused", arg, shim)
				continue
			}
			// The error reaches the health of the servers that use the service:
			// it names the character, not the argument (a health_cmd can hold a password).
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the refusal repeats the argument: %v", err)
			}
		}
	}
	if err := refuseBatchShim(`C:\bin\docker.cmd`, []string{"run", "--rm", "img"}); err != nil {
		t.Errorf("plain arguments refused: %v", err)
	}
	if err := refuseBatchShim("/usr/bin/docker", []string{"run", "a&b"}); err != nil {
		t.Errorf("a real binary takes any argument: %v", err)
	}
}

// Starting an image service through a docker.cmd shim (resolved by a fake
// resolver) is refused when an argument cmd.exe would reinterpret, before the
// container is started.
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

// An image service's arguments, shell metacharacters included, reach docker
// each as one argument of its own: they are what the config says, so none can
// become a docker flag or a second command.
func TestStartPassesImageArgumentsToDockerVerbatim(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := resolveDocker
	resolveDocker = func(*zap.Logger) (string, error) { return exe, nil } // the test binary records its arguments
	t.Cleanup(func() { resolveDocker = old })

	argvFile := filepath.Join(t.TempDir(), "argv.jsonl")
	dataDir := t.TempDir()
	// A container an earlier run left behind (mcpproxy was killed) holds the
	// name and ports: it goes before the new one starts.
	if err := os.MkdirAll(filepath.Join(dataDir, "services"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "services", "db.cid"), []byte("oldcid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Options{DataDir: dataDir})
	t.Cleanup(func() { s.Close(context.Background()) })
	args := []string{"a b; c", "$(touch x)", "`id`", "x && y | z > w", "'q' \"d\"", "%PATH%", "--flag=${HOME}"}
	svc := config.ServiceConfig{
		Name: "db", Image: "docker.io/library/postgres:16", Args: args,
		Volumes: []string{"a;b:/data"}, HealthCmd: "pg_isready -h 127.0.0.1 && true | cat",
		Env: map[string]string{"SERVICES_TEST_HELPER": "argv", "SERVICES_TEST_ARGV_FILE": argvFile},
	}
	if _, err := s.start(context.Background(), svc, newRing(10)); err != nil {
		t.Fatal(err)
	}
	var run []string
	var calls []string // the first word of each docker call, in order
	deadline := time.Now().Add(10 * time.Second)
	for run == nil && time.Now().Before(deadline) {
		calls = calls[:0]
		b, _ := os.ReadFile(argvFile)
		for _, line := range strings.Split(string(b), "\n") {
			var got []string
			if json.Unmarshal([]byte(line), &got) == nil && len(got) > 0 {
				calls = append(calls, got[0])
				if got[0] == "run" {
					run = got
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run == nil {
		t.Fatal("docker was not run")
	}
	if rm, runAt := slices.Index(calls, "rm"), slices.Index(calls, "run"); rm < 0 || rm > runAt {
		t.Errorf("docker calls = %q, want the old container removed before the new one runs", calls)
	}
	// The image is followed by the args, each as it was written.
	i := slices.Index(run, svc.Image)
	if i < 0 || !slices.Equal(run[i+1:], args) {
		t.Errorf("arguments after the image = %q, want %q", run[i+1:], args)
	}
	for _, flag := range [][2]string{{"-v", svc.Volumes[0]}, {"--health-cmd", svc.HealthCmd}} {
		if j := slices.Index(run, flag[0]); j < 0 || run[j+1] != flag[1] {
			t.Errorf("%s argument = %q, want %q", flag[0], run, flag[1])
		}
	}
}
