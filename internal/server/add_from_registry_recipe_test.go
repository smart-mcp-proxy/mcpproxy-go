package server

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// A recipe's fixed env and services shape the derived server; the user's env
// can add keys but not override the recipe's own.
func TestAddFromRegistry_BuildFromRecipe(t *testing.T) {
	entry := &registries.ServerEntry{
		ID: "r", Name: "r", InstallCmd: "npx r",
		Env:      map[string]string{"URL": "http://127.0.0.1:1", "MODE": "a"},
		Services: []config.ServiceConfig{{Name: "one", Command: "x"}, {Name: "two", Command: "y"}},
	}
	_, err := buildServerConfigFromEntry(entry, &AddFromRegistryRequest{Env: map[string]string{"MODE": "b"}}, true)
	assert.Equal(t, "recipe_env_fixed", RegistryAddErrorCode(err))
	_, err = buildServerConfigFromEntry(entry, &AddFromRegistryRequest{Env: map[string]string{"mode": "b"}}, true)
	assert.Equal(t, "recipe_env_fixed", RegistryAddErrorCode(err), "a different case names the same variable on Windows")
	cfg, err := buildServerConfigFromEntry(entry, &AddFromRegistryRequest{Env: map[string]string{"EXTRA": "b"}}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"one", "two"}, cfg.DependsOn)
	assert.Equal(t, map[string]string{"URL": "http://127.0.0.1:1", "MODE": "a", "EXTRA": "b"}, cfg.Env)
	assert.Equal(t, "a", entry.Env["MODE"], "the entry is not changed")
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
	assert.Equal(t, "http://127.0.0.1:18888", sc.Env["SEARXNG_URL"])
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
	assert.NotContains(t, err.Error(), "failed to save server", "the message names the service, not the server")
	assert.False(t, slices.ContainsFunc(srv.runtime.Config().Servers, func(sc *config.ServerConfig) bool {
		return sc.Name == "search-3"
	}), "a refused add writes no server")
}

// An agent on the MCP door cannot add a recipe: that would start a service.
func TestAddServerFromRegistry_RecipeRefusedOnMCP(t *testing.T) {
	registries.SetRegistriesFromConfig(nil)
	t.Cleanup(func() { registries.SetRegistriesFromConfig(nil) })
	srv := newConsistencyServer(t)
	ctx := runtime.ContextWithActor(context.Background(), runtime.Actor{Surface: profile.SurfaceMCP})
	_, err := srv.AddServerFromRegistry(ctx, &AddFromRegistryRequest{RegistryID: "reference", ServerID: "reference/searxng"})
	assert.Equal(t, "recipe_not_allowed", RegistryAddErrorCode(err))
	assert.Empty(t, srv.runtime.Config().Services)
	assert.Empty(t, srv.runtime.Config().Servers)
}

// A quarantined recipe add leaves its service idle until the server is approved.
func TestAddServerFromRegistry_QuarantinedRecipeLeavesServiceIdle(t *testing.T) {
	registries.SetRegistriesFromConfig(nil)
	t.Cleanup(func() { registries.SetRegistriesFromConfig(nil) })
	srv := newConsistencyServer(t)
	sc, err := srv.AddServerFromRegistry(context.Background(), &AddFromRegistryRequest{RegistryID: "reference", ServerID: "reference/searxng"})
	require.NoError(t, err)
	require.True(t, sc.Quarantined && sc.Enabled)
	assert.Never(t, func() bool {
		svc, err := srv.runtime.ServicesService().Get("searxng")
		return err != nil || svc.Status.State != "idle"
	}, 1500*time.Millisecond, 50*time.Millisecond, "a quarantined server's service starts before approval")
}

// A recipe add writes its services and its server in one commit: when the
// server cannot be saved (another add took the name while this one was in flight), no
// service is written either. A second add of the same recipe that lands in
// between keeps its service, since the failed one never wrote or removed it.
func TestAddServerFromRegistry_RecipeIsAtomic(t *testing.T) {
	registries.SetRegistriesFromConfig(nil)
	t.Cleanup(func() { registries.SetRegistriesFromConfig(nil) })
	off := false
	add := func(srv *Server, name string) error {
		_, err := srv.AddServerFromRegistry(context.Background(), &AddFromRegistryRequest{
			RegistryID: "reference", ServerID: "reference/searxng", Name: name, Enabled: &off,
		})
		return err
	}

	t.Run("a failed add writes no service", func(t *testing.T) {
		srv := newConsistencyServer(t)
		// The name is free when the add starts and taken by the time the commit runs.
		srv.createAfterConfigRead = func(name string) {
			srv.createAfterConfigRead = nil
			require.NoError(t, srv.createServer(&config.ServerConfig{Name: name, Command: "true", Protocol: "stdio"}))
		}
		assert.Equal(t, "duplicate_name", RegistryAddErrorCode(add(srv, "racer")))
		assert.Empty(t, srv.runtime.Config().Services, "a failed add left a service behind")
	})

	t.Run("a failed add leaves the service another add of the recipe uses", func(t *testing.T) {
		srv := newConsistencyServer(t)
		srv.createAfterConfigRead = func(name string) {
			srv.createAfterConfigRead = nil
			require.NoError(t, add(srv, "other")) // a second add of the recipe lands first
			require.NoError(t, srv.createServer(&config.ServerConfig{Name: name, Command: "true", Protocol: "stdio"}))
		}
		assert.Equal(t, "duplicate_name", RegistryAddErrorCode(add(srv, "racer")))
		svc, err := srv.runtime.ServicesService().Get("searxng")
		require.NoError(t, err, "the other add's service was lost")
		assert.Equal(t, []string{"other"}, svc.UsedBy)
	})
}
