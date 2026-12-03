package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestServicesService_WritesGateServers(t *testing.T) {
	rt := newFunnelRuntime(t)
	ss := rt.ServicesService()
	ctx, a := context.Background(), funnelActor()
	off := false
	ch := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(ch)

	_, err := ss.Create(ctx, a, config.ServiceConfig{Name: "helper", Command: "x", UsedBy: []string{"a"}, Enabled: &off})
	require.NoError(t, err)
	assert.NotNil(t, rt.services.WaitFor("a"), "a disabled service holds its server")
	assert.Nil(t, rt.services.WaitFor("b"))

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

	// A used_by edit changes no service state, but the services page must still hear of it.
	drain(ch)
	_, err = ss.Update(ctx, a, "helper", config.ServiceConfig{Name: "helper", Command: "x", UsedBy: []string{"b"}, Enabled: &off})
	require.NoError(t, err)
	assert.Nil(t, rt.services.WaitFor("a"), "a server dropped from used_by is released")
	assert.NotNil(t, rt.services.WaitFor("b"))
	waitServicesChanged(t, ch)

	require.NoError(t, ss.Delete(ctx, a, "helper"))
	assert.Nil(t, rt.services.WaitFor("b"))
	_, err = ss.Get("helper")
	assert.ErrorAs(t, err, &missing)
	assert.ErrorAs(t, ss.Delete(ctx, a, "helper"), &missing)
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
