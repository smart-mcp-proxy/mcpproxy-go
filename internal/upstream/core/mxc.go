package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/sandbox"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
)

const mxcDocs = "https://docs.mcpproxy.app/features/sandbox-isolation/#windows-with-mxc"

// usesMXC reports whether the user chose MXC for this server. It does not
// depend on isolationManager, which is nil without a docker_isolation block.
func (c *Client) usesMXC() bool {
	var global *config.DockerIsolationConfig
	if c.launchConfig != nil {
		global = c.launchConfig.DockerIsolation
	}
	return config.ResolveIsolation(global, c.config).Mode == config.IsolationModeMXC
}

// RunsInMXC reports whether the last process started for this server runs in
// MXC. Ask it only about a connected server.
func (c *Client) RunsInMXC() bool { return c.runsInMXC.Load() }

// wrapWithMXC returns the command that starts this server in MXC. Unlike
// wrapWithSandbox it never falls back: on an error the server must not start.
// listens is true for a server that mcpproxy reaches over a local port.
func (c *Client) wrapWithMXC(ctx context.Context, env []string, listens bool) (*sandbox.MXCCommand, error) {
	wrapped, err := c.mxcCommand(ctx, env, listens)
	if err != nil {
		return nil, fmt.Errorf("the server was not started, because isolation mode \"mxc\" cannot protect it: %w. See %s", err, mxcDocs)
	}
	c.logger.Info("MXC isolation enabled for server",
		zap.String("server", c.config.Name),
		zap.String("wxc_exec", wrapped.Path))
	return wrapped, nil
}

func (c *Client) mxcCommand(ctx context.Context, env []string, listens bool) (*sandbox.MXCCommand, error) {
	if isDockerRunCommand(c.config.Command, c.config.Args) {
		return nil, errors.New("a docker command cannot run in MXC; set isolation.mode to \"none\" for this server, which already has its own container")
	}
	if c.launchConfig == nil {
		return nil, errors.New("mcpproxy's own folders are not known")
	}
	network, err := mxcNetworkMode(c.launchConfig.DockerIsolation, c.config)
	if err != nil {
		return nil, err
	}
	if listens && network != sandbox.MXCNetworkHost {
		return nil, errors.New("mcpproxy reaches this server over a local port; set isolation.network_mode to \"host\" for it")
	}

	hidden, err := mxcHidden(c.launchConfig)
	if err != nil {
		return nil, err
	}
	return sandbox.WrapMXC(ctx, sandbox.MXCSpec{
		Name:         c.config.Name,
		DataDir:      c.launchConfig.DataDir,
		Command:      c.config.Command,
		Args:         c.config.Args,
		ShellCommand: shellwrap.CmdString(c.config.Command, c.config.Args),
		Env:          env,
		WorkingDir:   c.config.WorkingDir,
		Hidden:       hidden,
		Network:      network,
	})
}

// mxcHidden returns mcpproxy's own folders and files, which hold its keys,
// settings and logs.
func mxcHidden(cfg *config.Config) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	// http.log stays in the default folder when log_dir names another one.
	logDir, err := logs.GetLogDir()
	if err != nil {
		return nil, err
	}
	// The default data directory can belong to another mcpproxy.
	hidden := []string{cfg.DataDir, filepath.Join(home, config.DefaultDataDir), logDir}
	// After a change of log_dir, loggers that already run still write to the
	// old folder. This server's own log is only one of them.
	hidden = append(hidden, logs.UsedDirs()...)
	if cfg.Logging != nil && cfg.Logging.LogDir != "" {
		if logDir, err = logs.ExpandLogDir(cfg.Logging.LogDir); err != nil {
			return nil, err
		}
		hidden = append(hidden, logDir)
	}
	if cfg.TLS != nil && cfg.TLS.CertsDir != "" {
		hidden = append(hidden, cfg.TLS.CertsDir)
	}

	// Backups of these files lie next to them, and next to the file that a
	// link leads to.
	files := []string{cfg.ConfigFilePathForPolicy()}
	if cfg.AuditLog != nil && cfg.AuditLog.Path != "" {
		files = append(files, cfg.AuditLog.Path)
	}
	for _, file := range files {
		hidden = append(hidden, filepath.Dir(file))
		target, err := filepath.EvalSymlinks(file)
		if err == nil {
			hidden = append(hidden, filepath.Dir(target))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return append(hidden, config.PrivateFiles(cfg)...), nil
}

// mxcNetworkMode gives network_mode the meaning it has for a container: with
// "bridge" a server reaches other machines, but not programs on this one.
func mxcNetworkMode(global *config.DockerIsolationConfig, server *config.ServerConfig) (sandbox.MXCNetwork, error) {
	mode := ""
	if global != nil {
		mode = global.NetworkMode
	}
	if server.Isolation != nil && server.Isolation.NetworkMode != "" {
		mode = server.Isolation.NetworkMode
	}
	switch mode {
	case "", "bridge":
		return sandbox.MXCNetworkNoLoopback, nil
	case "host":
		return sandbox.MXCNetworkHost, nil
	case "none":
		return sandbox.MXCNetworkNone, nil
	default:
		return 0, fmt.Errorf("network_mode %q is not supported; use \"none\", \"bridge\" or \"host\"", mode)
	}
}

// explainMXCFailure tells a failure of MXC from a failure of the server.
func (c *Client) explainMXCFailure(err error) error {
	lines := c.RecentStderrSnapshot()
	if len(lines) == 0 {
		return err
	}
	if message := sandbox.MXCStartError(lines[len(lines)-1]); message != "" {
		return fmt.Errorf("MXC reported that it could not start the server (%s): %w", message, err)
	}
	return err
}
