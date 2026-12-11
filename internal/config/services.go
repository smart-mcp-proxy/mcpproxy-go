package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpx"
)

// ServiceConfig is a long-running helper process that mcpproxy starts, keeps
// running and stops for the servers that need it: a SearXNG container behind
// a search MCP server, a `kubectl port-forward` in front of a remote one. It
// is not an MCP server itself.
//
// A server names the services it needs in its depends_on. A service runs while
// it is enabled and at least one enabled, admitted server depends on it (a
// quarantined server starts nothing: nothing runs for a server nobody has
// approved), or a service that runs depends on it, or always while enabled when
// AlwaysOn is set.
type ServiceConfig struct {
	Name       string            `json:"name" mapstructure:"name"`                         // Unique service name
	Command    string            `json:"command" mapstructure:"command"`                   // Program to run; it must stay in the foreground
	Args       []string          `json:"args,omitempty" mapstructure:"args"`               // Arguments for command
	Env        map[string]string `json:"env,omitempty" mapstructure:"env"`                 // Extra environment; values may be ${env:NAME} or ${keyring:NAME} references
	WorkingDir string            `json:"working_dir,omitempty" mapstructure:"working_dir"` // Working directory for command
	// ReadyURL tells when the service is ready: an http(s):// URL is ready once
	// it answers with a status below 500, a tcp://host:port once the port
	// accepts a connection. Empty: ready as soon as the process started.
	ReadyURL string `json:"ready_url,omitempty" mapstructure:"ready_url"`
	Enabled  *bool  `json:"enabled,omitempty" mapstructure:"enabled"` // Default true
	// AlwaysOn keeps the service running while it is enabled, even when no
	// enabled server depends on it.
	AlwaysOn bool `json:"always_on,omitempty" mapstructure:"always_on"`
	// DependsOn names the services that must be running (ready) before this
	// one starts. A service a needed service depends on is needed too.
	DependsOn []string `json:"depends_on,omitempty" mapstructure:"depends_on"`
}

// IsEnabled reports whether the service may run (Enabled unset means true).
func (s *ServiceConfig) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// FindService returns the named service, or nil.
func (c *Config) FindService(name string) *ServiceConfig {
	for i := range c.Services {
		if c.Services[i].Name == name {
			return &c.Services[i]
		}
	}
	return nil
}

// serviceNamePattern keeps a name safe as a log file name and a URL path element.
var serviceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateServices checks every services entry. It is part of
// validateDetailedCore, so it runs on boot, reload and every write. A server's
// depends_on is not checked: a name no service has makes the server wait, and
// says so in its health.
func (c *Config) ValidateServices() []ValidationError {
	var errs []ValidationError
	add := func(field, format string, a ...any) {
		errs = append(errs, ValidationError{Field: field, Message: fmt.Sprintf(format, a...)})
	}
	seen := map[string]bool{}
	for i, s := range c.Services {
		field := func(f string) string { return fmt.Sprintf("services[%d].%s", i, f) }
		if !serviceNamePattern.MatchString(s.Name) {
			add(field("name"), "must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
		} else if seen[strings.ToLower(s.Name)] {
			// Case-blind: the name is also a file name (services/<name>.cid).
			add(field("name"), "duplicate service name %q (names are compared ignoring case)", s.Name)
		}
		seen[strings.ToLower(s.Name)] = true
		if s.Command == "" {
			add(field("command"), "is required")
		}
		if s.ReadyURL != "" {
			if err := validateReadyURL(s.ReadyURL); err != nil {
				add(field("ready_url"), "%v", err)
			}
		}
		for _, dep := range s.DependsOn {
			switch {
			case dep == s.Name:
				add(field("depends_on"), "a service cannot depend on itself")
			case c.FindService(dep) == nil:
				add(field("depends_on"), "no service is named %q", dep)
			}
		}
	}
	if cycle := c.serviceCycle(); cycle != nil {
		add("services", "depends_on forms a cycle: %s", strings.Join(cycle, " -> "))
	}
	return errs
}

// serviceCycle returns a cycle in the services' depends_on (first name
// repeated at the end), or nil. A service naming itself is reported apart.
func (c *Config) serviceCycle() []string {
	const (
		visiting = 1
		done     = 2
	)
	mark := map[string]int{}
	var path []string
	var visit func(name string) []string
	visit = func(name string) []string {
		switch mark[name] {
		case visiting:
			i := slices.Index(path, name)
			return append(slices.Clone(path[i:]), name)
		case done:
			return nil
		}
		svc := c.FindService(name)
		if svc == nil {
			return nil
		}
		mark[name] = visiting
		path = append(path, name)
		for _, dep := range svc.DependsOn {
			if dep != name {
				if cycle := visit(dep); cycle != nil {
					return cycle
				}
			}
		}
		path = path[:len(path)-1]
		mark[name] = done
		return nil
	}
	for _, s := range c.Services {
		if cycle := visit(s.Name); cycle != nil {
			return cycle
		}
	}
	return nil
}

func validateReadyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		// Never the parse error itself: it quotes the URL (issue #2222).
		return fmt.Errorf("invalid URL: %s", httpx.URLParseReason(err))
	}
	// The address shows in server health, which scoped callers can read.
	if u.User != nil {
		return fmt.Errorf("must not contain a user name or password")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("must not contain a query string (it would show in server health and the services list)")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("must not contain a fragment (it would show in server health and the services list)")
	}
	switch u.Scheme {
	case "http", "https":
		if u.Host == "" {
			return fmt.Errorf("must include a host")
		}
	case "tcp":
		if _, port, err := net.SplitHostPort(u.Host); err != nil || port == "" {
			return fmt.Errorf("tcp:// URL must be tcp://host:port")
		}
	default:
		return fmt.Errorf("must start with http://, https:// or tcp://")
	}
	return nil
}
