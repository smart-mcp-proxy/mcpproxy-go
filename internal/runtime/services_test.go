package runtime

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestServicesService_DependsOnGatesServers(t *testing.T) {
	rt := newFunnelRuntime(t)
	ss := rt.ServicesService()
	ctx, a := context.Background(), funnelActor()
	off := false
	ch := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(ch)

	_, err := ss.Create(ctx, a, config.ServiceConfig{Name: "helper", Command: "x", Enabled: &off})
	require.NoError(t, err)

	var exists *ServiceExistsError
	_, err = ss.Create(ctx, a, config.ServiceConfig{Name: "helper", Command: "x"})
	assert.ErrorAs(t, err, &exists)
	var invalid *ValidationError
	_, err = ss.Create(ctx, a, config.ServiceConfig{Name: "other"})
	assert.ErrorAs(t, err, &invalid)
	_, err = ss.Update(ctx, a, "helper", config.ServiceConfig{Name: "renamed", Command: "x"})
	assert.ErrorAs(t, err, &invalid)
	var missing *ServiceNotFoundError
	_, err = ss.Update(ctx, a, "nope", config.ServiceConfig{Name: "nope", Command: "x"})
	assert.ErrorAs(t, err, &missing)

	// A depends_on edit on a server changes no service state, but the services
	// page must still hear of it, and the file holds it.
	drain(ch)
	_, _, err = rt.MutateConfig(ctx, a, func(d *config.Config) (ChangeHint, error) {
		d.Servers[0].DependsOn = []string{"helper"}
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)
	w := rt.services.WaitFor(rt.Config().Servers[0].DependsOn)
	require.NotNil(t, w, "a server depending on a disabled service waits")
	assert.True(t, w.Problem)
	assert.Nil(t, rt.services.WaitFor(rt.Config().Servers[1].DependsOn))
	waitServicesChanged(t, ch)
	v, err := ss.Get("helper")
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, v.UsedBy)
	file, err := os.ReadFile(rt.ConfigPath())
	require.NoError(t, err)
	assert.Contains(t, string(file), `"depends_on"`)
	assert.Contains(t, string(file), `"services"`)

	// Deleting the service keeps the dependency: the server waits for it to come back.
	require.NoError(t, ss.Delete(ctx, a, "helper"))
	w = rt.services.WaitFor(rt.Config().Servers[0].DependsOn)
	require.NotNil(t, w)
	assert.True(t, w.Problem)
	assert.Contains(t, w.Detail, "no service has this name")
	_, err = ss.Get("helper")
	assert.ErrorAs(t, err, &missing)
	assert.ErrorAs(t, ss.Delete(ctx, a, "helper"), &missing)
}

// Ensure adds what is missing, keeps an identical service as the user left
// it, and refuses a different one without writing anything.
func TestServicesService_Ensure(t *testing.T) {
	rt := newFunnelRuntime(t)
	ss := rt.ServicesService()
	ctx, a := context.Background(), funnelActor()
	off := false

	_, err := ss.Create(ctx, a, config.ServiceConfig{Name: "kept", Command: "x", Enabled: &off})
	require.NoError(t, err)
	require.NoError(t, ss.Ensure(ctx, a, []config.ServiceConfig{
		{Name: "kept", Command: "x"},
		{Name: "added", Command: "y", Args: []string{"--flag"}},
	}))
	kept, err := ss.Get("kept")
	require.NoError(t, err)
	assert.False(t, kept.Enabled, "an existing service keeps the user's enabled")
	added, err := ss.Get("added")
	require.NoError(t, err)
	assert.Equal(t, []string{"--flag"}, added.Args)

	var conflict *ServiceConflictError
	err = ss.Ensure(ctx, a, []config.ServiceConfig{
		{Name: "new", Command: "z"},
		{Name: "kept", Command: "other"},
	})
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, "kept", conflict.Name)
	_, err = ss.Get("new")
	var missing *ServiceNotFoundError
	assert.ErrorAs(t, err, &missing, "a refused Ensure writes nothing")

	err = ss.Ensure(ctx, a, []config.ServiceConfig{{Name: "KEPT", Command: "x"}})
	require.ErrorAs(t, err, &conflict, "names are unique ignoring case")
	assert.Equal(t, "KEPT", conflict.Name)
}

func drain(ch chan Event) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func waitServicesChanged(t *testing.T, ch chan Event) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Type == EventTypeServicesChanged {
				return
			}
		case <-deadline:
			t.Fatal("no services.changed event")
		}
	}
}

func TestServicesService_ServiceDependsOnService(t *testing.T) {
	rt := newFunnelRuntime(t)
	ss := rt.ServicesService()
	ctx, a := context.Background(), funnelActor()
	off := false

	_, err := ss.Create(ctx, a, config.ServiceConfig{Name: "db", Command: "x", Enabled: &off})
	require.NoError(t, err)
	_, err = ss.Create(ctx, a, config.ServiceConfig{Name: "api", Command: "x", DependsOn: []string{"db"}})
	require.NoError(t, err)
	var invalid *ValidationError
	_, err = ss.Create(ctx, a, config.ServiceConfig{Name: "web", Command: "x", DependsOn: []string{"cache"}})
	assert.ErrorAs(t, err, &invalid, "a dependency on no service is refused")

	v, err := ss.Get("db")
	require.NoError(t, err)
	assert.Equal(t, []string{"api"}, v.NeededBy)
	assert.Empty(t, v.UsedBy)

	var inUse *ServiceInUseError
	require.ErrorAs(t, ss.Delete(ctx, a, "db"), &inUse)
	assert.Equal(t, []string{"api"}, inUse.NeededBy)
	require.NoError(t, ss.Delete(ctx, a, "api"))
	require.NoError(t, ss.Delete(ctx, a, "db"))
}
