package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// The test binary doubles as the service process: with SERVICES_TEST_HELPER
// set it listens on the address in its last argument ("listen") or exits 3
// ("exit") instead of running tests.
func TestMain(m *testing.M) {
	switch os.Getenv("SERVICES_TEST_HELPER") {
	case "listen":
		l, err := net.Listen("tcp", os.Args[len(os.Args)-1])
		if err != nil {
			fmt.Println("listen failed:", err)
			os.Exit(2)
		}
		fmt.Println("listening on", l.Addr())
		for {
			c, err := l.Accept()
			if err != nil {
				os.Exit(1)
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }() // held open, like a real server
		}
	case "exit":
		fmt.Println("going away")
		os.Exit(3)
	case "inspect": // a docker that answers `docker inspect` with SERVICES_TEST_INSPECT
		fmt.Println(os.Getenv("SERVICES_TEST_INSPECT"))
		os.Exit(0)
	case "argv": // a docker that appends its arguments, as a JSON line, to SERVICES_TEST_ARGV_FILE
		line, _ := json.Marshal(os.Args[1:])
		if f, err := os.OpenFile(os.Getenv("SERVICES_TEST_ARGV_FILE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestImageRunArgs(t *testing.T) {
	svc := config.ServiceConfig{
		Name: "qdrant", Image: "docker.io/qdrant/qdrant:latest", Args: []string{"./entrypoint.sh", "--debug"},
		Ports: []string{"6333", "0.0.0.0:6334:6334"}, Volumes: []string{"qdrant:/qdrant/storage"},
		Env: map[string]string{"TOKEN": "secret", "A": "1"}, HealthCmd: "curl -f localhost:6333",
	}
	got, err := imageRunArgs(svc, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"run", "--rm", "--label", "com.mcpproxy.service=qdrant",
		"--health-start-period", "10m", "--health-start-interval", "1s",
		"--health-cmd", "curl -f localhost:6333",
		"-p", "127.0.0.1:6333:6333/tcp", "-p", "0.0.0.0:6334:6334/tcp",
		"-v", "qdrant:/qdrant/storage",
		"-e", "A", "-e", "TOKEN", // values stay out of the command line
		"docker.io/qdrant/qdrant:latest", "./entrypoint.sh", "--debug",
	}
	if !slices.Equal(got, want) {
		t.Errorf("imageRunArgs =\n%q\nwant\n%q", got, want)
	}
	// Docker before 25 refuses the whole run with --health-start-interval.
	if got, _ := imageRunArgs(svc, false); slices.Contains(got, "--health-start-interval") || !slices.Contains(got, "--health-start-period") {
		t.Errorf("imageRunArgs without the start interval = %q", got)
	}
	// A port that does not parse is an error, not a port left unpublished
	// while the service counts as ready.
	svc.Ports = []string{"6333", "not-a-port"}
	if got, err := imageRunArgs(svc, true); err == nil || got != nil {
		t.Errorf("imageRunArgs with a bad port = %q, %v; want an error", got, err)
	}
}

// TestSameProcess: an edit of anything that starts the process restarts the
// service, and the recipe conflict check treats it as another service; an edit
// of when it runs does not.
func TestSameProcess(t *testing.T) {
	base := config.ServiceConfig{
		Name: "s", Command: "c", Args: []string{"a"}, Env: map[string]string{"K": "v"}, WorkingDir: "/w",
		ReadyURL: "tcp://127.0.0.1:1", Image: "img", Ports: []string{"80"}, Volumes: []string{"v:/v"}, HealthCmd: "true",
	}
	off := false
	for name, edit := range map[string]func(*config.ServiceConfig){
		"command":     func(s *config.ServiceConfig) { s.Command = "d" },
		"args":        func(s *config.ServiceConfig) { s.Args = []string{"b"} },
		"env":         func(s *config.ServiceConfig) { s.Env = map[string]string{"K": "w"} },
		"working_dir": func(s *config.ServiceConfig) { s.WorkingDir = "/x" },
		"ready_url":   func(s *config.ServiceConfig) { s.ReadyURL = "tcp://127.0.0.1:2" },
		"image":       func(s *config.ServiceConfig) { s.Image = "other" },
		"ports":       func(s *config.ServiceConfig) { s.Ports = []string{"81"} },
		"volumes":     func(s *config.ServiceConfig) { s.Volumes = []string{"w:/v"} },
		"health_cmd":  func(s *config.ServiceConfig) { s.HealthCmd = "false" },
	} {
		other := base
		edit(&other)
		if SameProcess(base, other) {
			t.Errorf("editing %s is not seen as another process", name)
		}
	}
	other := base
	other.Enabled, other.AlwaysOn, other.DependsOn = &off, true, []string{"x"}
	if !SameProcess(base, other) {
		t.Error("enabled, always_on and depends_on do not start another process")
	}
}

// TestReadyCheck: a command with no ready_url is ready once started; an image
// is ready when its container is; a ready_url wins over both.
func TestReadyCheck(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cidFile := filepath.Join(t.TempDir(), "x.cid")
	if err := os.WriteFile(cidFile, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proc := func(inspect string) *process {
		return &process{docker: exe, cidFile: cidFile, env: append(os.Environ(), "SERVICES_TEST_HELPER=inspect", "SERVICES_TEST_INSPECT="+inspect)}
	}
	ctx := context.Background()
	if readyCheck(config.ServiceConfig{Command: "c"}, proc("")) != nil {
		t.Error("a command with no ready_url should be ready once started")
	}
	img := config.ServiceConfig{Image: "img"}
	check := readyCheck(img, proc("true healthy"))
	if check == nil || !check(ctx) {
		t.Error("an image is ready when its container is healthy")
	}
	if check := readyCheck(img, proc("true starting")); check == nil || check(ctx) {
		t.Error("an image is not ready while its container is still starting")
	}
	img.ReadyURL = "tcp://" + freeAddr(t) // nothing listens there
	if check := readyCheck(img, proc("true healthy")); check == nil || check(ctx) {
		t.Error("a ready_url wins over the container's health")
	}
}

func TestAPIAtLeast(t *testing.T) {
	for v, want := range map[string]bool{"1.44": true, "1.51": true, "2.0": true, "1.43": false, "1.9": false, "": false, "1": false, "x.44": false} {
		if got := apiAtLeast(v, 1, 44); got != want {
			t.Errorf("apiAtLeast(%q, 1, 44) = %v, want %v", v, got, want)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The test binary stands in for docker: `version` prints "<client> <server>".
	for out, want := range map[string]bool{"1.44 1.51": true, "1.43 1.51": false, "1.51 1.43": false, "1.51": false} {
		p := &process{docker: exe, env: append(os.Environ(), "SERVICES_TEST_HELPER=inspect", "SERVICES_TEST_INSPECT="+out)}
		if got := startIntervalSupported(context.Background(), p); got != want {
			t.Errorf("startIntervalSupported with docker version %q = %v, want %v", out, got, want)
		}
	}
}

// TestReadyAddr: the first tcp port, reached on loopback when published on a wildcard.
func TestReadyAddr(t *testing.T) {
	for ports, want := range map[string]string{
		"":                    "",
		"53/udp":              "",
		"53/udp,8080:80":      "127.0.0.1:8080",
		"0.0.0.0:6333:6333":   "127.0.0.1:6333",
		"[::]:6333:6333,9000": "[::1]:6333",
	} {
		if got := readyAddr(config.ServiceConfig{Ports: strings.Split(ports, ",")}); got != want {
			t.Errorf("readyAddr(%q) = %q, want %q", ports, got, want)
		}
	}
}

// TestContainerReady: a container is ready once running and healthy; with no
// health check, once its port holds a connection (or at once without a port).
func TestContainerReady(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cidFile := filepath.Join(t.TempDir(), "x.cid")
	ctx := context.Background()
	check := func(inspect, addr string) bool {
		p := &process{docker: exe, cidFile: cidFile, env: append(os.Environ(), "SERVICES_TEST_HELPER=inspect", "SERVICES_TEST_INSPECT="+inspect)}
		return containerReady(ctx, p, addr)
	}
	if check("true healthy", "") {
		t.Fatal("ready before docker wrote the container id")
	}
	if err := os.WriteFile(cidFile, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	closed := freeAddr(t)
	open := freeAddr(t)
	l, err := net.Listen("tcp", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		}
	}()
	for _, c := range []struct {
		inspect, addr string
		want          bool
	}{
		{"true healthy", closed, true}, // the health check wins over the port
		{"true starting", open, false},
		{"true unhealthy", open, false},
		{"false ", open, false}, // not running yet
		{"true ", open, true},
		{"true ", closed, false},
		{"true ", "", true},
	} {
		if got := check(c.inspect, c.addr); got != c.want {
			t.Errorf("inspect %q, port %s: ready = %v, want %v", c.inspect, c.addr, got, c.want)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func helperService(t *testing.T, name, mode, addr string) config.ServiceConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	svc := config.ServiceConfig{
		Name:    name,
		Command: exe,
		Args:    []string{addr},
		Env:     map[string]string{"SERVICES_TEST_HELPER": mode},
	}
	if mode == "listen" {
		svc.ReadyURL = "tcp://" + addr
	}
	return svc
}

type transitions struct {
	mu  sync.Mutex
	got []string
}

func (tr *transitions) record(svc config.ServiceConfig, from, to State) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.got = append(tr.got, fmt.Sprintf("%s:%s->%s", svc.Name, from, to))
}

func (tr *transitions) list() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.got)
}

func waitState(t *testing.T, s *Supervisor, name string, want State) Status {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _ := s.Status(name)
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			logs, _ := s.Logs(name, 0)
			t.Fatalf("service %s: state %s, want %s (last error %q, logs %q)", name, st.State, want, st.LastError, logs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServiceRunsWhileItsServerIsEnabled(t *testing.T) {
	addr := freeAddr(t)
	tr := &transitions{}
	s := New(Options{OnChange: tr.record})
	t.Cleanup(func() { s.Close(context.Background()) })

	cfg := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}},
		Services: []config.ServiceConfig{helperService(t, "backend", "listen", addr)},
	}
	s.Apply(cfg)

	st := waitState(t, s, "backend", StateRunning)
	if st.PID == 0 || st.ReadyAt == nil {
		t.Fatalf("running status lacks pid or ready time: %+v", st)
	}
	if w := s.WaitFor([]string{"backend"}); w != nil {
		t.Fatalf("server still waits on a running service: %v", w)
	}
	if w := s.WaitFor(nil); w != nil {
		t.Fatalf("a server with no depends_on waits: %v", w)
	}
	logs, _ := s.Logs("backend", 0)
	if !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "listening on") }) {
		t.Fatalf("logs do not hold the process output: %q", logs)
	}

	// Disabling the only server that uses it stops the service.
	off := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "search", Enabled: false, DependsOn: []string{"backend"}}},
		Services: cfg.Services,
	}
	s.Apply(off)
	waitState(t, s, "backend", StateIdle)
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("service process still listens after it was stopped")
		}
		time.Sleep(100 * time.Millisecond)
	}

	deadline = time.Now().Add(5 * time.Second)
	for !slices.Contains(tr.list(), "backend:running->idle") {
		if time.Now().After(deadline) {
			t.Fatalf("transitions %q lack running->idle", tr.list())
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := tr.list()
	if !slices.Contains(got, "backend:idle->starting") || !slices.Contains(got, "backend:starting->running") {
		t.Fatalf("transitions %q lack the start", got)
	}
}

// An always-on service runs with no server depending on it, and turning
// always_on off neither restarts it while a server still needs it nor keeps it
// once none does.
func TestAlwaysOnServiceRunsWithoutServers(t *testing.T) {
	s := New(Options{})
	t.Cleanup(func() { s.Close(context.Background()) })

	svc := helperService(t, "backend", "listen", freeAddr(t))
	svc.AlwaysOn = true
	s.Apply(&config.Config{Services: []config.ServiceConfig{svc}})
	pid := waitState(t, s, "backend", StateRunning).PID

	svc.AlwaysOn = false
	s.Apply(&config.Config{
		Servers:  []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}},
		Services: []config.ServiceConfig{svc},
	})
	if st, _ := s.Status("backend"); st.State != StateRunning || st.PID != pid {
		t.Fatalf("turning always_on off restarted a needed service: %+v, want running with PID %d", st, pid)
	}

	s.Apply(&config.Config{Services: []config.ServiceConfig{svc}})
	waitState(t, s, "backend", StateIdle)
}

func TestServiceThatExitsIsRestartedAndHoldsItsServers(t *testing.T) {
	s := New(Options{})
	s.restartBackoff, s.maxBackoff = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { s.Close(context.Background()) })

	s.Apply(&config.Config{
		Servers:  []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"flaky"}}},
		Services: []config.ServiceConfig{helperService(t, "flaky", "exit", "unused")},
	})

	st := waitState(t, s, "flaky", StateRestarting)
	if !strings.Contains(st.LastError, "3") || st.NextStartAt == nil {
		t.Fatalf("restarting status should carry the exit status and next start: %+v", st)
	}
	w := s.WaitFor([]string{"flaky"})
	if w == nil || w.Service != "flaky" || !w.Problem {
		t.Fatalf("WaitFor = %+v, want a problem wait on flaky", w)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, _ := s.Status("flaky"); st.Restarts >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("service was not restarted")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDisabledServiceHoldsItsServers(t *testing.T) {
	s := New(Options{})
	off := false
	s.Apply(&config.Config{
		Servers: []*config.ServerConfig{
			{Name: "search", Enabled: true, DependsOn: []string{"backend"}},
			{Name: "typo", Enabled: true, DependsOn: []string{"bakend"}},
			{Name: "off", Enabled: false, DependsOn: []string{"idle"}},
		},
		Services: []config.ServiceConfig{{Name: "backend", Command: "x", Enabled: &off}, {Name: "idle", Command: "x"}},
	})
	if w := s.WaitFor([]string{"idle", "backend"}); w == nil || w.Service != "backend" {
		t.Fatalf("WaitFor = %+v, want the disabled service's problem ahead of a plain wait", w)
	}
	if st, _ := s.Status("backend"); st.State != StateDisabled {
		t.Fatalf("state = %s, want disabled", st.State)
	}
	if w := s.WaitFor([]string{"backend"}); w == nil || !w.Problem || !w.NeedsConfigChange {
		t.Fatalf("WaitFor = %+v, want a problem wait", w)
	}
	if w := s.WaitFor([]string{"", "bakend"}); w == nil || !w.Problem || !w.NeedsConfigChange || w.Service != "bakend" {
		t.Fatalf("WaitFor of a server naming no service = %+v, want a problem wait", w)
	}
	if err := s.Restart("backend"); err == nil {
		t.Fatal("Restart of a disabled service succeeded")
	}
	if err := s.Restart("nope"); err != ErrNotFound {
		t.Fatalf("Restart of an unknown service = %v, want ErrNotFound", err)
	}
}

func TestWanted(t *testing.T) {
	off := false
	cfg := &config.Config{
		Servers: []*config.ServerConfig{
			{Name: "on", Enabled: true, DependsOn: []string{"used", "used-off"}},
			{Name: "disabled", Enabled: false, DependsOn: []string{"used", "unused", "always"}},
			{Name: "quarantined", Enabled: true, Quarantined: true, DependsOn: []string{"quarantined"}},
		},
		Services: []config.ServiceConfig{
			{Name: "free"}, // no server depends on it: nothing needs it to run
			{Name: "always", AlwaysOn: true},
			{Name: "always-off", AlwaysOn: true, Enabled: &off},
			{Name: "off", Enabled: &off},
			{Name: "used"},
			{Name: "unused"},
			{Name: "quarantined"}, // a quarantined server never counts, whatever its inspection exemption
			{Name: "used-off", Enabled: &off},
		},
	}
	want := map[string]bool{"always": true, "used": true, "quarantined": false}
	got := wantedServices(cfg)
	for _, svc := range cfg.Services {
		if got[svc.Name] != want[svc.Name] {
			t.Errorf("wanted %s = %v, want %v", svc.Name, got[svc.Name], want[svc.Name])
		}
	}
}

func TestIsDockerRun(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		args []string
		want bool
	}{
		{"docker", []string{"run", "--rm", "img"}, true},
		{filepath.Join("Docker", "docker.exe"), []string{"run", "img"}, true},
		{"/usr/bin/podman", []string{"run", "img"}, true},
		{"docker", []string{"compose", "up"}, false},
		{"kubectl", []string{"run"}, false},
		{"docker", nil, false},
	} {
		if got := isDockerRun(c.cmd, c.args); got != c.want {
			t.Errorf("isDockerRun(%q, %q) = %v, want %v", c.cmd, c.args, got, c.want)
		}
	}
}

func TestRingKeepsTheLastLines(t *testing.T) {
	r := newRing(3)
	for i := 1; i <= 5; i++ {
		_, _ = fmt.Fprintf(r, "[launcher stdout] line %d\n", i)
	}
	got := r.tail(0)
	if len(got) != 3 || !strings.HasSuffix(got[0], " line 3") || !strings.HasSuffix(got[2], " line 5") {
		t.Fatalf("tail = %q", got)
	}
	if got := r.tail(1); len(got) != 1 || !strings.HasSuffix(got[0], " line 5") {
		t.Fatalf("tail(1) = %q", got)
	}
}

func TestEditingARunningServiceRestartsItAndReleasesItsServers(t *testing.T) {
	addr := freeAddr(t)
	tr := &transitions{}
	s := New(Options{OnChange: tr.record})
	t.Cleanup(func() { s.Close(context.Background()) })

	svc := helperService(t, "backend", "listen", addr)
	servers := []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}}
	s.Apply(&config.Config{Servers: servers, Services: []config.ServiceConfig{svc}})
	first := waitState(t, s, "backend", StateRunning)

	svc.Env = map[string]string{"SERVICES_TEST_HELPER": "listen", "EDITED": "1"}
	s.Apply(&config.Config{Servers: servers, Services: []config.ServiceConfig{svc}})
	if st, _ := s.Status("backend"); st.State != StateStarting {
		t.Fatalf("state right after the edit = %s, want starting", st.State)
	}
	if w := s.WaitFor([]string{"backend"}); w == nil || w.Problem {
		t.Fatalf("WaitFor during the edit = %+v, want a plain wait", w)
	}
	second := waitState(t, s, "backend", StateRunning)
	if second.PID == first.PID {
		t.Fatal("the edit did not start a new process")
	}
	if !slices.Contains(tr.list(), "backend:running->starting") {
		t.Fatalf("transitions %q lack running->starting, so the servers would not let go of the old process", tr.list())
	}
}

func TestSlowReadinessIsReportedAsAProblem(t *testing.T) {
	s := New(Options{})
	s.slowStart = 200 * time.Millisecond
	t.Cleanup(func() { s.Close(context.Background()) })
	svc := helperService(t, "slow", "listen", freeAddr(t))
	svc.ReadyURL = "tcp://" + freeAddr(t) // nothing ever listens there
	s.Apply(&config.Config{Servers: []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"slow"}}}, Services: []config.ServiceConfig{svc}})
	waitState(t, s, "slow", StateStarting)
	if w := s.WaitFor([]string{"slow"}); w == nil || w.Problem {
		t.Fatalf("WaitFor right after start = %+v, want a plain wait", w)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if w := s.WaitFor([]string{"slow"}); w != nil && w.Problem && strings.Contains(w.Detail, "(for ") {
			if w.NeedsConfigChange {
				t.Fatalf("a slow start can still end on its own: %+v", w)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("WaitFor = %+v, want a problem after slowStart", s.WaitFor([]string{"slow"}))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDeletedServiceLosesItsOutput(t *testing.T) {
	s := New(Options{})
	off := false
	svc := config.ServiceConfig{Name: "gone", Command: "x", Enabled: &off}
	s.Apply(&config.Config{Services: []config.ServiceConfig{svc}})
	s.logs["gone"] = newRing(3)
	_, _ = s.logs["gone"].Write([]byte("old line\n"))
	s.Apply(&config.Config{})
	s.Apply(&config.Config{Services: []config.ServiceConfig{svc}})
	if got, _ := s.Logs("gone", 0); len(got) != 0 {
		t.Fatalf("a re-added service shows the old output: %q", got)
	}
}

func TestReEnabledServiceWaitsForTheStoppingOne(t *testing.T) {
	addr := freeAddr(t)
	s := New(Options{})
	t.Cleanup(func() { s.Close(context.Background()) })
	svc := helperService(t, "backend", "listen", addr)

	// A runner Apply removed whose process is still stopping (a disable just
	// before this re-enable).
	stopping := make(chan struct{})
	s.mu.Lock()
	s.stopping["backend"] = &runner{spec: svc, cancel: func() {}, done: stopping, status: Status{Name: "backend", State: StateIdle}}
	s.mu.Unlock()

	s.Apply(&config.Config{Servers: []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}}, Services: []config.ServiceConfig{svc}})
	time.Sleep(500 * time.Millisecond)
	if st, _ := s.Status("backend"); st.PID != 0 {
		t.Fatalf("the new process started (pid %d) while the old one was still stopping", st.PID)
	}
	close(stopping)
	waitState(t, s, "backend", StateRunning)
}

// A disable and re-enable faster than the old process stops must still tell
// the runtime the service left running, so its servers drop the connection.
// Restart leaves running before the old process stops, so its servers let go
// of a process that is going away.
func TestRestartLeavesRunningBeforeTheStop(t *testing.T) {
	addr := freeAddr(t)
	var s *Supervisor
	type atLeave struct {
		pid     int
		started bool
	}
	pidAtLeave := make(chan atLeave, 1)
	s = New(Options{OnChange: func(svc config.ServiceConfig, from, to State) {
		if from == StateRunning && to == StateStarting {
			st, _ := s.Status(svc.Name) // OnChange runs before the stop
			if s.WaitFor([]string{svc.Name}) == nil {
				st.PID = -1 // the gate is still open while the old process drains
			}
			select {
			case pidAtLeave <- atLeave{st.PID, st.StartedAt != nil}:
			default:
			}
		}
	}})
	t.Cleanup(func() { s.Close(context.Background()) })

	cfg := &config.Config{Servers: []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}}, Services: []config.ServiceConfig{helperService(t, "backend", "listen", addr)}}
	s.Apply(cfg)
	first := waitState(t, s, "backend", StateRunning)
	if err := s.Restart("backend"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-pidAtLeave:
		if got.pid != first.PID {
			t.Fatalf("left running with pid %d, want the old process %d still up", got.pid, first.PID)
		}
		if got.started {
			t.Fatal("the old process's start time is still shown while the new one is waited for")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Restart never left running")
	}
	waitState(t, s, "backend", StateRunning)
}

func TestQuickDisableAndEnableReportsTheServiceLeavingRunning(t *testing.T) {
	addr := freeAddr(t)
	tr := &transitions{}
	s := New(Options{OnChange: tr.record})
	t.Cleanup(func() { s.Close(context.Background()) })

	svc := helperService(t, "backend", "listen", addr)
	on := &config.Config{Servers: []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"backend"}}}, Services: []config.ServiceConfig{svc}}
	s.Apply(on)
	waitState(t, s, "backend", StateRunning)

	s.Apply(&config.Config{Services: []config.ServiceConfig{svc}})
	s.Apply(on)
	waitState(t, s, "backend", StateRunning)
	got := tr.list()
	if !slices.ContainsFunc(got[2:], func(t string) bool { return strings.HasPrefix(t, "backend:running->") }) {
		t.Fatalf("transitions %q never leave running after the first start", got)
	}
}

// A self-signed service on this machine is judged by its status code, not by
// its certificate.
func TestProbeLoopbackSelfSignedDecidedByStatus(t *testing.T) {
	status := http.StatusServiceUnavailable
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if probe(context.Background(), u) {
		t.Fatal("a self-signed service answering 503 counted as ready")
	}
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	if !probe(context.Background(), u) {
		t.Fatal("a self-signed service answering 200 did not count as ready")
	}
	srv.Close()
	if probe(context.Background(), u) {
		t.Fatal("a closed port counted as ready")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true, "LOCALHOST": true,
		"10.0.0.5": false, "example.com": false, "127.0.0.1.evil.com": false, "": false} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestServiceStartsAfterItsDependencies(t *testing.T) {
	s := New(Options{})
	t.Cleanup(func() { s.Close(context.Background()) })
	off := false
	db := helperService(t, "db", "listen", freeAddr(t))
	db.Enabled = &off
	api := helperService(t, "api", "listen", freeAddr(t))
	api.DependsOn = []string{"db"}
	cfg := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"api"}}},
		Services: []config.ServiceConfig{db, api},
	}
	s.Apply(cfg)

	// api waits for db, which is disabled: nothing of api runs.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := s.Status("api")
		if st.WaitingFor == "db" {
			if st.State != StateStarting || st.PID != 0 {
				t.Fatalf("api waiting for db: %+v, want starting with no process", st)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("api status %+v, want waiting_for db", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	w := s.WaitFor([]string{"api"})
	if w == nil || !w.Problem || w.Service != "api" || !strings.Contains(w.Detail, "db") || !strings.Contains(w.Detail, "disabled") {
		t.Fatalf("WaitFor(api) = %+v, want a problem naming the disabled db", w)
	}
	if err := s.Restart("api"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Restart(api) while it waits = %v, want ErrNotRunning", err)
	}

	// Enabling db starts it, then api.
	db.Enabled = nil
	s.Apply(&config.Config{Servers: cfg.Servers, Services: []config.ServiceConfig{db, api}})
	dbUp := waitState(t, s, "db", StateRunning)
	apiUp := waitState(t, s, "api", StateRunning)
	if apiUp.WaitingFor != "" || apiUp.StartedAt == nil || apiUp.StartedAt.Before(*dbUp.ReadyAt) {
		t.Fatalf("api %+v started before db was ready (%v)", apiUp, dbUp.ReadyAt)
	}
	if w := s.WaitFor([]string{"api"}); w != nil {
		t.Fatalf("WaitFor(api) = %+v once both run", w)
	}
}

func TestWantedFollowsServiceDependencies(t *testing.T) {
	off := false
	cfg := &config.Config{
		Servers: []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"api"}}},
		Services: []config.ServiceConfig{
			{Name: "api", DependsOn: []string{"cache", "db"}},
			{Name: "cache"},
			{Name: "db", Enabled: &off, DependsOn: []string{"disk"}},
			{Name: "disk"}, // needed only through the disabled db
			{Name: "spare", DependsOn: []string{"api"}},
		},
	}
	want := map[string]bool{"api": true, "cache": true, "db": false, "disk": false, "spare": false}
	got := wantedServices(cfg)
	for _, svc := range cfg.Services {
		if got[svc.Name] != want[svc.Name] {
			t.Errorf("wanted %s = %v, want %v", svc.Name, got[svc.Name], want[svc.Name])
		}
	}
}

// TestProbeTCPNeedsAHeldConnection: a port that accepts and closes at once
// (Docker's port proxy while the program in the container isn't listening)
// is not ready; one that keeps the connection open, or speaks first, is.
func TestProbeTCPNeedsAHeldConnection(t *testing.T) {
	serve := func(t *testing.T, handle func(net.Conn)) string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go handle(c)
			}
		}()
		return l.Addr().String()
	}
	closes := serve(t, func(c net.Conn) { _ = c.Close() })
	holds := serve(t, func(c net.Conn) { time.Sleep(2 * time.Second); _ = c.Close() })
	speaks := serve(t, func(c net.Conn) { _, _ = c.Write([]byte("hello\n")); _ = c.Close() })

	ctx := context.Background()
	if probeTCP(ctx, closes) {
		t.Error("a port that closes the connection at once counted as ready")
	}
	if !probeTCP(ctx, holds) {
		t.Error("a port that keeps the connection open did not count as ready")
	}
	if !probeTCP(ctx, speaks) {
		t.Error("a port that sends a greeting did not count as ready")
	}
	if probeTCP(ctx, freeAddr(t)) {
		t.Error("a closed port counted as ready")
	}
}

// TestDependsOnEditReleasesAWaitingService: an edit that drops the dependency a
// service waits for starts it, with nothing else changing state.
func TestDependsOnEditReleasesAWaitingService(t *testing.T) {
	s := New(Options{})
	t.Cleanup(func() { s.Close(context.Background()) })
	off := false
	db := helperService(t, "db", "listen", freeAddr(t))
	db.Enabled = &off
	api := helperService(t, "api", "listen", freeAddr(t))
	api.DependsOn = []string{"db"}
	servers := []*config.ServerConfig{{Name: "search", Enabled: true, DependsOn: []string{"api"}}}
	s.Apply(&config.Config{Servers: servers, Services: []config.ServiceConfig{db, api}})
	deadline := time.Now().Add(5 * time.Second)
	for st, _ := s.Status("api"); st.WaitingFor != "db"; st, _ = s.Status("api") {
		if time.Now().After(deadline) {
			t.Fatalf("api status %+v, want waiting_for db", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	api.DependsOn = nil
	s.Apply(&config.Config{Servers: servers, Services: []config.ServiceConfig{db, api}})
	waitState(t, s, "api", StateRunning)
}

// TestQuarantinedServerNeverStartsItsService: an unapproved server must not
// cause a command to run; approving it starts the service.
func TestQuarantinedServerNeverStartsItsService(t *testing.T) {
	addr := freeAddr(t)
	s := New(Options{})
	t.Cleanup(func() { s.Close(context.Background()) })
	srv := &config.ServerConfig{Name: "search", Enabled: true, Quarantined: true, DependsOn: []string{"backend"}}
	cfg := &config.Config{Servers: []*config.ServerConfig{srv}, Services: []config.ServiceConfig{helperService(t, "backend", "listen", addr)}}
	s.Apply(cfg)
	time.Sleep(300 * time.Millisecond)
	if st, _ := s.Status("backend"); st.State != StateIdle {
		t.Fatalf("service of a quarantined server is %s, want idle", st.State)
	}
	if s.WaitFor([]string{"backend"}) == nil {
		t.Fatal("the quarantined server's gate is open")
	}
	approved := *srv
	approved.Quarantined = false
	s.Apply(&config.Config{Servers: []*config.ServerConfig{&approved}, Services: cfg.Services})
	waitState(t, s, "backend", StateRunning)
}
