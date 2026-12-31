package configimport

import (
	"encoding/json"
	"fmt"
)

// ClaudeDesktopConfig represents the Claude Desktop configuration file structure.
type ClaudeDesktopConfig struct {
	GlobalShortcut string                               `json:"globalShortcut,omitempty"`
	MCPServers     map[string]ClaudeDesktopServerConfig `json:"mcpServers"`
}

// ClaudeDesktopServerConfig represents a single server in Claude Desktop config.
type ClaudeDesktopServerConfig struct {
	onOff

	Command string     `json:"command"`
	Args    []string   `json:"args"`
	Env     lenientMap `json:"env,omitempty"`
	// Not a Claude Desktop key, but any file with only stdio servers is detected
	// as Claude Desktop, and Cursor and Gemini CLI both have it.
	Cwd lenientString `json:"cwd,omitempty"`
}

// ClaudeDesktopParser parses Claude Desktop configuration files.
type ClaudeDesktopParser struct{}

// Format returns the configuration format this parser handles.
func (p *ClaudeDesktopParser) Format() ConfigFormat {
	return FormatClaudeDesktop
}

// Parse parses Claude Desktop configuration content.
func (p *ClaudeDesktopParser) Parse(content []byte) ([]*ParsedServer, error) {
	var cfg ClaudeDesktopConfig
	if err := json.Unmarshal(content, &cfg); err != nil {
		return nil, &ImportError{
			Type:    "parse_error",
			Message: fmt.Sprintf("invalid JSON: %v", err),
		}
	}

	if len(cfg.MCPServers) == 0 {
		return nil, &ImportError{
			Type:    ErrTypeNoServers,
			Message: "no MCP servers found in Claude Desktop config",
		}
	}

	servers := make([]*ParsedServer, 0, len(cfg.MCPServers))
	for name, serverCfg := range cfg.MCPServers {
		parsed := &ParsedServer{
			Name:         name,
			SourceFormat: FormatClaudeDesktop,
			Fields: map[string]interface{}{
				"command":  serverCfg.Command,
				"args":     serverCfg.Args,
				"env":      serverCfg.Env.values,
				"cwd":      string(serverCfg.Cwd),
				"enabled":  serverCfg.on(),
				"protocol": "stdio", // Claude Desktop only supports stdio
			},
			Warnings: []string{},
		}
		parsed.Warnings = append(parsed.Warnings, serverCfg.Env.warnings("env")...)

		// Validate required fields
		if serverCfg.Command == "" {
			parsed.Warnings = append(parsed.Warnings, "missing command field")
		}

		servers = append(servers, parsed)
	}

	return servers, nil
}
