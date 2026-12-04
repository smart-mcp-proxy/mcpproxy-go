//go:build !server

package runtime

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

// renameServerEditionReferences: the personal edition has no
// server_edition.access block.
func renameServerEditionReferences(*config.Config, string, string, func(string, ...any) error) error {
	return nil
}
