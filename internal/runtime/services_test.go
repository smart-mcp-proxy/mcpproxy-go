package runtime

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/services"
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
	names, err := ss.Ensure(ctx, a, []config.ServiceConfig{
		{Name: "kept", Command: "x"},
		{Name: "added", Command: "y", Args: []string{"--flag"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"added"}, names, "Ensure names only what it wrote")
	kept, err := ss.Get("kept")
	require.NoError(t, err)
	assert.False(t, kept.Enabled, "an existing service keeps the user's enabled")
	added, err := ss.Get("added")
	require.NoError(t, err)
	assert.Equal(t, []string{"--flag"}, added.Args)

	var conflict *ServiceConflictError
	names, err = ss.Ensure(ctx, a, []config.ServiceConfig{
		{Name: "new", Command: "z"},
		{Name: "kept", Command: "other"},
	})
	require.ErrorAs(t, err, &conflict)
	assert.Empty(t, names)
	assert.Equal(t, "kept", conflict.Name)
	_, err = ss.Get("new")
	var missing *ServiceNotFoundError
	assert.ErrorAs(t, err, &missing, "a refused Ensure writes nothing")

	_, err = ss.Ensure(ctx, a, []config.ServiceConfig{{Name: "KEPT", Command: "x"}})
	require.ErrorAs(t, err, &conflict, "names are unique ignoring case")
	assert.Equal(t, "KEPT", conflict.Name)
}

// Retract takes back only what nothing depends on: a server or another service
// that uses a service keeps it, and a name that is not listed is left alone.
func TestServicesService_Retract(t *testing.T) {
	rt := newFunnelRuntime(t)
	ss := rt.ServicesService()
	ctx, a := context.Background(), funnelActor()

	_, err := ss.Ensure(ctx, a, []config.ServiceConfig{
		{Name: "free", Command: "x"},
		{Name: "used-by-server", Command: "x"},
		{Name: "used-by-service", Command: "x"},
		{Name: "needs-it", Command: "x", DependsOn: []string{"used-by-service"}},
		{Name: "unlisted", Command: "x"},
	})
	require.NoError(t, err)
	_, _, err = rt.MutateConfig(ctx, a, func(d *config.Config) (ChangeHint, error) {
		d.Servers = append(d.Servers, &config.ServerConfig{Name: "srv", Command: "true", Protocol: "stdio", DependsOn: []string{"used-by-server"}})
		return ChangeHint{}, nil
	}, TokenRewrite{})
	require.NoError(t, err)

	require.NoError(t, ss.Retract(ctx, a, []string{"free", "used-by-server", "used-by-service"}))
	names := func() []string {
		var out []string
		for _, svc := range rt.Config().Services {
			out = append(out, svc.Name)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"used-by-server", "used-by-service", "needs-it", "unlisted"}, names())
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

// serviceHelperEnv makes the test binary a service process (see TestMain).
const serviceHelperEnv = "RUNTIME_TEST_SERVICE"

// A server that depends on a service connects once the service runs, is
// disconnected when the service stops, and connects again when it is back.
// serviceFixture starts a runtime with one server, dep, that depends on one
// service, helper, which "runs" while the server's upstream answers.
func serviceFixture(t *testing.T, quarantine bool) (*Runtime, func() bool, <-chan Event) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	mcpSrv := mcpserver.NewMCPServer("svc-dep", "0.0.1")
	mcpSrv.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	upstream := httptest.NewServer(mcpserver.NewStreamableHTTPServer(mcpSrv))
	t.Cleanup(upstream.Close)

	exe, err := os.Executable()
	require.NoError(t, err)
	svc := config.ServiceConfig{
		Name:     "helper",
		Command:  exe,
		Env:      map[string]string{serviceHelperEnv: "1"},
		ReadyURL: "tcp://" + strings.TrimPrefix(upstream.URL, "http://"),
	}
	srv := &config.ServerConfig{Name: "dep", URL: upstream.URL, Protocol: "streamable-http", Enabled: true, DependsOn: []string{"helper"}}
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir, cfg.Listen = dir, "127.0.0.1:0"
	cfg.QuarantineEnabled = &quarantine
	cfg.Servers, cfg.Services = []*config.ServerConfig{srv}, []config.ServiceConfig{svc}
	rt, err := New(cfg, filepath.Join(dir, "mcp_config.json"), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	rt.SetBindingGuard(stubGuard{})
	events := rt.SubscribeEvents() // before the first commit, which may start the service
	// New starts no service: the first config commit does, with the admitted
	// config, so a server the admission gate holds never starts one. (Status
	// answers false until a config has been applied, so this does not depend on
	// timing the way watching for a start would.)
	_, applied := rt.services.Status("helper")
	require.False(t, applied, "New applied the config to the service supervisor before the admission gate ran")
	rt.StartBackgroundInitialization()

	return rt, func() bool {
		c, ok := rt.UpstreamManager().GetClient("dep")
		return ok && c.IsConnected()
	}, events
}

func TestServices_ServerFollowsItsService(t *testing.T) {
	rt, connected, _ := serviceFixture(t, false) // quarantine has its own test below
	require.Eventually(t, connected, 20*time.Second, 50*time.Millisecond, "connects once the service runs")

	setEnabled := func(on bool) {
		_, _, err := rt.MutateConfig(context.Background(), funnelActor(), func(d *config.Config) (ChangeHint, error) {
			d.Services[0].Enabled = &on
			return ChangeHint{}, nil
		}, TokenRewrite{})
		require.NoError(t, err)
	}
	setEnabled(false)
	require.Eventually(t, func() bool { return !connected() }, 20*time.Second, 50*time.Millisecond, "disconnects when the service stops")
	setEnabled(true)
	require.Eventually(t, connected, 20*time.Second, 50*time.Millisecond, "connects again when the service is back")
}

// A hand-added server is held for review: its service stays idle (nothing runs
// for an unapproved server), it stays unconnected, and approving it starts the
// service and connects it.
func TestServices_QuarantinedServerConnectsWhenApproved(t *testing.T) {
	rt, connected, events := serviceFixture(t, true)
	// Polling the state would miss a service that starts and is stopped again
	// within one poll, so look at every report the supervisor made instead.
	deadline := time.After(1500 * time.Millisecond)
settle:
	for {
		select {
		case ev := <-events:
			if ev.Type == EventTypeServicesChanged && ev.Payload["service"] == "helper" {
				t.Fatalf("a server held for review touched its service: %v", ev.Payload)
			}
		case <-deadline:
			break settle
		}
	}
	st, _ := rt.services.Status("helper")
	require.Equal(t, services.StateIdle, st.State, "a server held for review starts its service")
	require.False(t, connected(), "a server held for review connects")

	require.NoError(t, rt.QuarantineServer("dep", false))
	require.Eventually(t, connected, 20*time.Second, 50*time.Millisecond, "connects once approved")
}
