package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// ServiceConfig is a long-running helper process that mcpproxy starts, keeps
// running and stops for the servers that need it: a SearXNG container behind
// a search MCP server, a `kubectl port-forward` in front of a remote one. It
// is not an MCP server itself.
//
// A service runs while it is enabled and, when UsedBy is set, while at least
// one of those servers is enabled (a quarantined one counts, so its tools can
// be inspected). Those servers connect
// only once the service is ready and disconnect when it stops.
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
	// UsedBy names the servers that need this service. Empty: the service runs
	// whenever it is enabled.
	UsedBy  []string `json:"used_by,omitempty" mapstructure:"used_by"`
	Enabled *bool    `json:"enabled,omitempty" mapstructure:"enabled"` // Default true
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
// validateDetailedCore, so it runs on boot, reload and every write.
func ValidateServices(services []ServiceConfig) []ValidationError {
	var errs []ValidationError
	add := func(i int, field, format string, a ...any) {
		errs = append(errs, ValidationError{Field: fmt.Sprintf("services[%d].%s", i, field), Message: fmt.Sprintf(format, a...)})
	}
	seen := map[string]bool{}
	for i, s := range services {
		if !serviceNamePattern.MatchString(s.Name) {
			add(i, "name", "must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
		} else if seen[strings.ToLower(s.Name)] {
			// Case-blind: the name is also a file name (services/<name>.cid).
			add(i, "name", "duplicate service name %q (names are compared ignoring case)", s.Name)
		}
		seen[strings.ToLower(s.Name)] = true
		if s.Command == "" {
			add(i, "command", "is required")
		}
		if s.ReadyURL != "" {
			if err := validateReadyURL(s.ReadyURL); err != nil {
				add(i, "ready_url", "%v", err)
			}
		}
		used := map[string]bool{}
		for _, srv := range s.UsedBy {
			if srv == "" {
				add(i, "used_by", "server names must not be empty")
			} else if used[srv] {
				add(i, "used_by", "lists %q twice", srv)
			}
			used[srv] = true
		}
	}
	return errs
}

func validateReadyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %v", err)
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
