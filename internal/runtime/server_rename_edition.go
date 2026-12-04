//go:build server

package runtime

import (
	"fmt"
	"slices"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// renameServerEditionReferences rewrites from to to in server_edition.access
// (group_servers, default_servers), refusing a list that already names to.
func renameServerEditionReferences(cfg *config.Config, from, to string, conflict func(string, ...any) error) error {
	se := cfg.ServerEdition
	if se == nil || se.Access == nil {
		return nil
	}
	a := *se.Access
	rename := func(where string, list []string) ([]string, error) {
		if slices.Contains(list, to) {
			return nil, conflict("server_edition.access.%s already lists %q", where, to)
		}
		out := slices.Clone(list)
		if idx := slices.Index(out, from); idx >= 0 {
			out[idx] = to
		}
		return out, nil
	}
	var err error
	if a.DefaultServers, err = rename("default_servers", a.DefaultServers); err != nil {
		return err
	}
	if a.GroupServers != nil {
		groups := make(map[string][]string, len(a.GroupServers))
		for g, list := range a.GroupServers {
			if groups[g], err = rename(fmt.Sprintf("group_servers[%q]", g), list); err != nil {
				return err
			}
		}
		a.GroupServers = groups
	}
	seCopy := *se
	seCopy.Access = &a
	cfg.ServerEdition = &seCopy
	return nil
}
