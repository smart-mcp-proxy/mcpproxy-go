package server

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// A recipe's fixed env and services shape the derived server; the user's env
// still wins.
func TestAddFromRegistry_BuildFromRecipe(t *testing.T) {
	entry := &registries.ServerEntry{
		ID: "r", Name: "r", InstallCmd: "npx r",
		Env:      map[string]string{"URL": "http://127.0.0.1:1", "MODE": "a"},
		Services: []config.ServiceConfig{{Name: "one", Command: "x"}, {Name: "two", Command: "y"}},
	}
	cfg, err := buildServerConfigFromEntry(entry, &AddFromRegistryRequest{Env: map[string]string{"MODE": "b"}}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"one", "two"}, cfg.DependsOn)
	assert.Equal(t, map[string]string{"URL": "http://127.0.0.1:1", "MODE": "b"}, cfg.Env)
	assert.Equal(t, "http://127.0.0.1:1", entry.Env["URL"], "the entry is not changed")
	assert.Equal(t, "a", entry.Env["MODE"])
}

// Adding the SearXNG recipe adds its service and a server that depends on it;
// a second add reuses the service, and a different service of that name, or a
// taken server name, is refused without writing anything.
func TestAddServerFromRegistry_Recipe(t *testing.T) {
	registries.SetRegistriesFromConfig(nil) // the built-in sources only
	t.Cleanup(func() { registries.SetRegistriesFromConfig(nil) })
	srv := newConsistencyServer(t)
	ctx := context.Background()
	off := false // a disabled server needs no service, so no container starts here
	add := func(name string) (*config.ServerConfig, error) {
		return srv.AddServerFromRegistry(ctx, &AddFromRegistryRequest{
			RegistryID: "reference", ServerID: "reference/searxng", Name: name, Enabled: &off,
		})
	}

	// A taken server name is refused before the service is written.
	_, err := srv.AddServerFromRegistry(ctx, &AddFromRegistryRequest{
		RegistryID: "reference", ServerID: "reference/time", Name: "taken", Enabled: &off,
	})
	require.NoError(t, err)
	_, err = add("taken")
	assert.Equal(t, "duplicate_name", RegistryAddErrorCode(err))
	assert.Empty(t, srv.runtime.Config().Services, "a refused add writes no service")

	sc, err := add("")
	require.NoError(t, err)
	assert.Equal(t, "searxng", sc.Name)
	assert.Equal(t, []string{"searxng"}, sc.DependsOn)
	assert.Equal(t, "http://127.0.0.1:8888", sc.Env["SEARXNG_URL"])
	svc, err := srv.runtime.ServicesService().Get("searxng")
	require.NoError(t, err)
	assert.Equal(t, "docker", svc.Command)
	assert.Equal(t, []string{"searxng"}, svc.UsedBy)

	_, err = add("search-2")
	require.NoError(t, err, "an identical service is reused")
	assert.Len(t, srv.runtime.Config().Services, 1)

	_, err = add("search-2")
	assert.Equal(t, "duplicate_name", RegistryAddErrorCode(err))

	_, err = srv.runtime.ServicesService().Update(ctx, runtime.Actor{}, "searxng", config.ServiceConfig{Name: "searxng", Command: "mine"})
	require.NoError(t, err)
	_, err = add("search-3")
	assert.Equal(t, "service_conflict", RegistryAddErrorCode(err))
	assert.False(t, slices.ContainsFunc(srv.runtime.Config().Servers, func(sc *config.ServerConfig) bool {
		return sc.Name == "search-3"
	}), "a refused add writes no server")
}
