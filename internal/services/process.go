package services

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
// with the same filtered environment plus the service's own env.
func (s *Supervisor) start(ctx context.Context, svc config.ServiceConfig, out *ring) (*process, error) {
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

	p := &process{env: secureenv.NewManager(envCfg).BuildSecureEnvironment()}
	args := svc.Args
	if isDockerRun(svc.Command, svc.Args) && s.opts.DataDir != "" {
		p.docker = svc.Command
		if filepath.Base(svc.Command) == "docker" {
			// mcpproxy's own PATH may lack docker (a GUI launch on macOS).
			if path, err := shellwrap.ResolveDockerPath(s.log); err == nil {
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
		args = append([]string{"run", "--cidfile", p.cidFile}, svc.Args[1:]...)
	}

	shell, shellArgs := shellwrap.WrapWithUserShell(s.log, svc.Command, args)
	cmd := exec.Command(shell, shellArgs...)
	shellwrap.UseVerbatimCmdLine(cmd)
	cmd.Env = p.env
	cmd.Dir = svc.WorkingDir

	h, err := launcher.Spawn(ctx, &launcher.Spec{Cmd: cmd, LogSink: out, Name: "service " + svc.Name}, s.log)
	if err != nil {
		return nil, err
	}
	p.handle = h
	return p, nil
}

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

var probeClient = &http.Client{
	Timeout: 2 * time.Second,
	Transport: &http.Transport{
		Proxy: nil, // a local service is never reached through a proxy
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// loopbackProbeClient is probeClient for a service on this machine, whose
// certificate is usually self-signed. Verification is off so the status code
// decides readiness (a self-signed service that answers 503 while it warms up
// is not ready). It is used only for loopback hosts (isLoopbackHost), sends
// nothing but a GET with no credentials, and reads nothing from the answer.
var loopbackProbeClient = &http.Client{
	Timeout: 2 * time.Second,
	Transport: &http.Transport{
		Proxy: nil,
		// #nosec G402 -- readiness probe of a loopback address only; see above.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // codeql[go/disabled-certificate-check]
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// isLoopbackHost reports whether host (no port) is localhost or a loopback address.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// waitReady returns true once readyURL answers (immediately when it is
// empty), false when ctx ends or the process exits first.
func waitReady(ctx context.Context, readyURL string, exited <-chan struct{}) bool {
	if readyURL == "" {
		return true
	}
	u, err := url.Parse(readyURL)
	if err != nil {
		return false
	}
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		if probe(ctx, u) {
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
	client := probeClient
	if u.Scheme == "https" && isLoopbackHost(u.Hostname()) {
		client = loopbackProbeClient
	}
	resp, err := client.Do(req)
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
