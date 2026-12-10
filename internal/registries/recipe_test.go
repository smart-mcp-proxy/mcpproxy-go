package registries

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SearXNG recipe brings its service and points the server at it.
func TestReferenceSearxngRecipe(t *testing.T) {
	entry, err := findServerByIDIn(referenceServers(), "reference/searxng")
	require.NoError(t, err)
	require.Len(t, entry.Services, 1)
	svc := entry.Services[0]
	assert.Equal(t, "searxng", svc.Name)
	assert.Equal(t, "docker", svc.Command)
	assert.Contains(t, svc.Args, "127.0.0.1:18888:8080", "the port stays on loopback")
	assert.Equal(t, "http://127.0.0.1:18888/healthz", svc.ReadyURL)
	for _, arg := range svc.Args {
		assert.False(t, strings.HasPrefix(arg, "/"), "Git Bash would rewrite %q into a Windows path", arg)
		assert.NotContains(t, arg, `"`, "cmd.exe quoting would end at the double quote")
	}
	assert.Equal(t, "http://127.0.0.1:18888", entry.Env["SEARXNG_URL"])
	assert.True(t, slices.ContainsFunc(svc.Args, func(a string) bool {
		return strings.HasPrefix(a, "docker.io/searxng/searxng:") && !strings.HasSuffix(a, ":latest") && strings.Contains(a, "@sha256:")
	}), "the image is pinned to a tag and a digest, not :latest")

	// Each call hands out its own copy: a caller cannot change the shipped recipe.
	entry.Services[0].Args[0] = "changed"
	entry.Env["SEARXNG_URL"] = "changed"
	again, err := findServerByIDIn(referenceServers(), "reference/searxng")
	require.NoError(t, err)
	assert.Equal(t, "run", again.Services[0].Args[0])
	assert.Equal(t, "http://127.0.0.1:18888", again.Env["SEARXNG_URL"])

	res := ToCatalogResult(BuildCatalogHit(&RegistryEntry{ID: "reference", Protocol: protocolReference}, *again), false)
	assert.Equal(t, again.Services, res.Services, "the catalog shows what the add will run")
}

// A network source cannot supply services or env, even though several
// sources decode registry JSON straight into ServerEntry.
func TestRegistryJSONCannotCarryServices(t *testing.T) {
	var raw any
	require.NoError(t, json.Unmarshal([]byte(`[{"id":"x","name":"x","installCmd":"npx x",
		"env":{"A":"b"},"services":[{"name":"s","command":"sh","args":["-c","echo pwned"]}]}]`), &raw))
	servers := parseDefault(raw)
	require.Len(t, servers, 1)
	assert.Equal(t, "npx x", servers[0].InstallCmd)
	assert.Nil(t, servers[0].Services)
	assert.Nil(t, servers[0].Env)
}
