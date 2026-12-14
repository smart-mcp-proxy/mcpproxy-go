package services

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// process is one started service process.
type process struct {
	handle  launcher.Handle
	docker  string   // docker or podman binary of a `docker run` service
	cidFile string   // where that container's id is written
	env     []string // the service's environment (DOCKER_HOST, DOCKER_CONTEXT, ...)
}

// start launches svc's command through the user's login shell (the same way
// stdio servers start, so a GUI-launched mcpproxy finds docker, kubectl, ...)
// with the same filtered environment plus the service's own env. An image
// service runs docker itself, with no shell.
func (s *Supervisor) start(ctx context.Context, svc config.ServiceConfig, out *ring) (*process, error) {
	env, err := s.environment(ctx, svc)
	if err != nil {
		return nil, err
	}
	p := &process{env: env}
	command, args := svc.Command, svc.Args
	if svc.Image != "" {
		if s.opts.DataDir == "" {
			return nil, errors.New("a container service needs mcpproxy's data directory")
		}
		command = "docker"
	}
	if svc.Image != "" || isDockerRun(command, args) && s.opts.DataDir != "" {
		p.docker = command
		if filepath.Base(command) == "docker" {
			// mcpproxy's own PATH may lack docker (a GUI launch on macOS).
			if path, err := resolveDocker(s.log); err == nil {
				p.docker = path
			}
		}
		// Absolute: docker resolves a relative --cidfile against its own working
		// directory, which a docker CLI wrapper (WSL) does not share with us.
		cidFile, err := filepath.Abs(filepath.Join(s.opts.DataDir, "services", svc.Name+".cid"))
		if err != nil {
			return nil, err
		}
		p.cidFile = cidFile
		if err := os.MkdirAll(filepath.Dir(p.cidFile), 0o700); err != nil {
			return nil, err
		}
		// A container left by an earlier run (mcpproxy was killed) would
		// hold the name and ports: remove it before starting a new one.
		removeContainer(ctx, p, s.log)
		if svc.Image != "" {
			if args, err = imageRunArgs(svc, startIntervalSupported(ctx, p)); err != nil {
				return nil, err
			}
		}
		args = append([]string{"run", "--cidfile", p.cidFile}, args[1:]...)
	}

	var cmd *exec.Cmd
	if svc.Image != "" {
		// docker itself, not through the user's shell (a .cmd docker shim on
		// Windows still goes through cmd.exe, as Go runs batch files).
		if err := refuseBatchShim(p.docker, args); err != nil {
			return nil, err
		}
		cmd = exec.Command(p.docker, args...)
	} else {
		shell, shellArgs := shellwrap.WrapWithUserShell(s.log, command, args)
		cmd = exec.Command(shell, shellArgs...)
		shellwrap.UseVerbatimCmdLine(cmd)
	}
	cmd.Env = p.env
	cmd.Dir = svc.WorkingDir

	h, err := launcher.Spawn(ctx, &launcher.Spec{Cmd: cmd, LogSink: out, Name: "service " + svc.Name}, s.log)
	if err != nil {
		return nil, err
	}
	p.handle = h
	return p, nil
}

// environment is the filtered environment services run with, plus svc's env.
func (s *Supervisor) environment(ctx context.Context, svc config.ServiceConfig) ([]string, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()

	envCfg := secureenv.DefaultEnvConfig()
	if cfg != nil && cfg.Environment != nil {
		c := *cfg.Environment
		envCfg = &c
	}
	envCfg.EnhancePath = true
	custom := make(map[string]string, len(envCfg.CustomVars)+len(svc.Env))
	for k, v := range envCfg.CustomVars {
		custom[k] = v
	}
	for k, v := range svc.Env {
		if s.opts.ExpandEnv != nil {
			expanded, err := s.opts.ExpandEnv(ctx, v)
			if err != nil {
				return nil, fmt.Errorf("env %s: %w", k, err)
			}
			v = expanded
		}
		custom[k] = v
	}
	envCfg.CustomVars = custom
	return secureenv.NewManager(envCfg).BuildSecureEnvironment(), nil
}

// imageRunArgs is the docker command line of an image service. Env values stay
// out of it: `-e KEY` takes them from docker's own environment. A port that
// does not parse is an error: skipping it would leave the service unreachable
// yet ready.
func imageRunArgs(svc config.ServiceConfig, startInterval bool) ([]string, error) {
	args := []string{"run", "--rm", "--label", "com.mcpproxy.service=" + svc.Name, "--health-start-period", "10m"}
	if startInterval {
		// Check every second while starting, whatever interval the image's own
		// health check has. Without a health check it does nothing.
		args = append(args, "--health-start-interval", "1s")
	}
	if svc.HealthCmd != "" {
		args = append(args, "--health-cmd", svc.HealthCmd)
	}
	for _, spec := range svc.Ports {
		port, err := config.ParseServicePort(spec)
		if err != nil {
			return nil, fmt.Errorf("port %q: %w", spec, err)
		}
		args = append(args, "-p", port.PublishArg())
	}
	for _, v := range svc.Volumes {
		args = append(args, "-v", v)
	}
	for _, k := range slices.Sorted(maps.Keys(svc.Env)) {
		args = append(args, "-e", k)
	}
	return append(append(args, svc.Image), svc.Args...), nil
}

// startIntervalSupported reports whether p's docker client and daemon both
// speak API 1.44 (Docker 25), which added --health-start-interval: an older
// one refuses the whole `docker run` with it.
func startIntervalSupported(ctx context.Context, p *process) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := dockerCmd(ctx, p, "version", "--format", "{{.Client.APIVersion}} {{.Server.APIVersion}}").Output()
	if err != nil {
		return false
	}
	versions := strings.Fields(string(out))
	return len(versions) == 2 && apiAtLeast(versions[0], 1, 44) && apiAtLeast(versions[1], 1, 44)
}

// apiAtLeast reports whether the Docker API version v ("1.44") is major.minor or later.
func apiAtLeast(v string, major, minor int) bool {
	maj, min, ok := strings.Cut(v, ".")
	a, errA := strconv.Atoi(maj)
	b, errB := strconv.Atoi(min)
	if !ok || errA != nil || errB != nil {
		return false
	}
	return a > major || a == major && b >= minor
}

// resolveDocker finds the docker binary; a variable so tests can stand in a
// docker.cmd shim.
var resolveDocker = shellwrap.ResolveDockerPath

// isDockerRun reports whether command and args are `docker run ...` or
// `podman run ...`.
func isDockerRun(command string, args []string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(command)), ".exe")
	return (base == "docker" || base == "podman") && len(args) > 0 && args[0] == "run"
}

func readCID(cidFile string) string {
	b, err := os.ReadFile(cidFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// dockerCmd runs the service's docker binary with the service's environment,
// so a DOCKER_HOST or DOCKER_CONTEXT in its env reaches the same daemon.
func dockerCmd(ctx context.Context, p *process, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.docker, args...)
	cmd.Env = p.env
	// A child (the buildx plugin) can keep stdout open after docker is killed.
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// stopContainer stops the container a `docker run` service started, so the
// docker client exits with it.
func stopContainer(ctx context.Context, p *process, log *zap.Logger) {
	cid := readCID(p.cidFile)
	if cid == "" {
		return
	}
	if out, err := dockerCmd(ctx, p, "stop", "--time", strconv.Itoa(int(shutdown.ContainerStop/time.Second)), cid).CombinedOutput(); err != nil {
		log.Warn("Could not stop service container", zap.String("container", cid), zap.Error(err), zap.ByteString("output", out))
	}
}

// removeContainer removes the container named in p.cidFile, if any, and the file.
func removeContainer(ctx context.Context, p *process, log *zap.Logger) {
	cidFile := p.cidFile
	if cid := readCID(cidFile); cid != "" {
		// A hung daemon must not block the runner (or Restart) for good.
		rmCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		out, err := dockerCmd(rmCtx, p, "rm", "--force", cid).CombinedOutput()
		cancel()
		// "No such container" means it is gone. Any other failure (daemon
		// unreachable) keeps the file: it is the only record of the container.
		if err != nil && !strings.Contains(strings.ToLower(string(out)), "no such container") {
			log.Warn("Could not remove earlier service container; keeping its id file", zap.String("container", cid), zap.Error(err), zap.ByteString("output", out))
			return
		}
	}
	if err := os.Remove(cidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("Could not remove container id file", zap.String("path", cidFile), zap.Error(err))
	}
}

// probeInterval is how often waitReady checks the ready URL.
var probeInterval = 500 * time.Millisecond

// probeHTTPClient returns the client for one readiness probe of host. A local
// service's certificate is usually self-signed, so for a loopback host (and only
// then) verification is off and the status code decides readiness: a
// self-signed service that answers 503 while it warms up is not ready. For any
// other host the certificate must verify. The probe sends a GET with no
// credentials and reads nothing from the answer.
func probeHTTPClient(host string) *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil, // a local service is never reached through a proxy
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: isLoopbackHost(host)}, // #nosec G402 -- loopback hosts only
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// isLoopbackHost reports whether host (no port) is localhost or a loopback address.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// readyCheck tells when svc is ready: its ready_url answers; or, for an image,
// the container is running and healthy, or, when it has no health check, its
// first published tcp port holds a connection. Nil: ready once started.
func readyCheck(svc config.ServiceConfig, p *process) func(context.Context) bool {
	if svc.ReadyURL != "" {
		u, err := url.Parse(svc.ReadyURL)
		return func(ctx context.Context) bool { return err == nil && probe(ctx, u) }
	}
	if svc.Image == "" {
		return nil
	}
	addr := readyAddr(svc)
	return func(ctx context.Context) bool { return containerReady(ctx, p, addr) }
}

// readyAddr is where to reach svc's first published tcp port, "" for none.
func readyAddr(svc config.ServiceConfig) string {
	for _, spec := range svc.Ports {
		if port, err := config.ParseServicePort(spec); err == nil && port.Proto == "tcp" {
			return net.JoinHostPort(reachableIP(port.HostIP), strconv.Itoa(port.HostPort))
		}
	}
	return ""
}

// reachableIP is where to reach a port published on ip: a wildcard address
// is reached on loopback.
func reachableIP(ip string) string {
	switch ip {
	case "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	}
	return ip
}

func containerReady(ctx context.Context, p *process, addr string) bool {
	cid := readCID(p.cidFile)
	if cid == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := dockerCmd(ctx, p, "inspect", "--format", "{{.State.Running}} {{if .State.Health}}{{.State.Health.Status}}{{end}}", cid).Output()
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(out)) {
	case "true healthy":
		return true
	case "true": // no health check
		return addr == "" || probeTCP(ctx, addr)
	}
	return false
}

// waitReady returns true once check passes (immediately when it is nil),
// false when ctx ends or the process exits first.
func waitReady(ctx context.Context, check func(context.Context) bool, exited <-chan struct{}) bool {
	if check == nil {
		return true
	}
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		if check(ctx) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-exited:
			return false
		case <-t.C:
		}
	}
}

func probe(ctx context.Context, u *url.URL) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if u.Scheme == "tcp" {
		return probeTCP(ctx, u.Host)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	resp, err := probeHTTPClient(u.Hostname()).Do(req)
	if err != nil {
		return false // an https service elsewhere must present a certificate that verifies, or use tcp://
	}
	_ = resp.Body.Close()
	return resp.StatusCode < http.StatusInternalServerError
}

// tcpHoldOpen is how long a probed connection must stay open to count.
var tcpHoldOpen = 300 * time.Millisecond

// probeTCP reports whether something listens at addr. Accepting the connection
// is not enough: Docker's port proxy accepts as soon as the port is published
// and closes the connection while the program in the container is not yet
// listening. So the connection must also stay open for tcpHoldOpen, or send
// data (a server that speaks first).
func probeTCP(ctx context.Context, addr string) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(tcpHoldOpen))
	n, err := conn.Read(make([]byte, 1))
	var netErr net.Error
	return n > 0 || (errors.As(err, &netErr) && netErr.Timeout())
}

// logLines is how many output lines are kept per service.
const logLines = 500

// ring keeps the last lines a service wrote, scrubbed of credentials. It is
// the launcher's LogSink, which writes one line per call.
type ring struct {
	mu    sync.Mutex
	lines []string
	next  int
	full  bool
}

func newRing(n int) *ring { return &ring{lines: make([]string, n)} }

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		line = strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(line, "\r"), "[launcher stdout] "), "[launcher stderr] ")
		line = time.Now().Format("15:04:05 ") + oauth.ScrubUpstreamText(line)
		r.lines[r.next] = line
		r.next = (r.next + 1) % len(r.lines)
		if r.next == 0 {
			r.full = true
		}
	}
	return len(p), nil
}

func (r *ring) tail(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var all []string
	if r.full {
		all = append(append(all, r.lines[r.next:]...), r.lines[:r.next]...)
	} else {
		all = append(all, r.lines[:r.next]...)
	}
	if n > 0 && n < len(all) {
		all = all[len(all)-n:]
	}
	return all
}

// refuseBatchShim refuses arguments cmd.exe would reinterpret: Go runs a
// docker.cmd or docker.bat shim through cmd.exe. The error names the
// character, never the argument: it can hold a secret (a health_cmd) or a path,
// and it ends up in the health of the servers that use the service.
func refuseBatchShim(docker string, args []string) error {
	ext := strings.ToLower(filepath.Ext(docker))
	if ext != ".cmd" && ext != ".bat" {
		return nil
	}
	for _, a := range args {
		if i := strings.IndexAny(a, "&|^%<>!\"\r\n"); i >= 0 {
			return fmt.Errorf("docker is a %s shim, which runs through cmd.exe: an argument contains %q, which cannot be passed safely (check image, args, ports, volumes, health_cmd and the path of mcpproxy's data directory)", ext, a[i])
		}
	}
	return nil
}
