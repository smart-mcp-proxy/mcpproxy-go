package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills/skillstest"
)

// Spec 139 FR-017: a server whose handshake announced skills is remembered
// whatever the skills switch, by the handshake itself: the marker is there
// as soon as the connection is up, with no discovery callback run.
func TestHasSkillHistory_AnnouncedWithSkillsOff(t *testing.T) {
	g := newSkillsRig(t, skillsRigOpts{enable: false})
	has, err := g.rt.HasSkillHistory(skillsSrv)
	require.NoError(t, err)
	assert.True(t, has, "the marker is written by the handshake, with enable_skills off and no records")
	assert.Empty(t, g.records(t))
}

func TestHasSkillHistory_NotForAServerWithoutTheExtension(t *testing.T) {
	g := newSkillsRig(t, skillsRigOpts{enable: false, fixture: []skillstest.Option{skillstest.WithoutExtension()}})
	g.rt.onUpstreamSessionReinitialized(skillsSrv)
	has, err := g.rt.HasSkillHistory(skillsSrv)
	require.NoError(t, err)
	assert.False(t, has)
}

// An in-place session re-initialize asks for a resource rebuild.
func TestOnUpstreamSessionReinitialized_RequestsResourceRebuild(t *testing.T) {
	g := newSkillsRig(t, skillsRigOpts{enable: false})
	ch := g.rt.SubscribeEvents()
	defer g.rt.UnsubscribeEvents(ch)
	g.rt.onUpstreamSessionReinitialized(skillsSrv)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Type == EventTypeUpstreamResourcesChanged {
				return
			}
		case <-deadline:
			t.Fatal("no upstream.resources_changed event")
		}
	}
}

// Spec 139 FR-025: an upstream resources/list_changed asks for one debounced
// rebuild while the feature is on, and for nothing while it is off.
func TestOnUpstreamResourcesListChanged_DebouncedWhileOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		rt, _ := newSpec116Runtime(t, func(c *config.Config) { c.AggregateUpstreamResources = on })
		ch := rt.SubscribeEvents()
		rt.onUpstreamResourcesListChanged("a")
		rt.onUpstreamResourcesListChanged("b")
		got := 0
		deadline := time.After(resourcesRefreshDebounceWindow + 1500*time.Millisecond)
	loop:
		for {
			select {
			case evt := <-ch:
				if evt.Type == EventTypeUpstreamResourcesChanged {
					got++
				}
			case <-deadline:
				break loop
			}
		}
		rt.UnsubscribeEvents(ch)
		if on {
			assert.Equal(t, 1, got, "a burst is one rebuild request")
		} else {
			assert.Equal(t, 0, got, "nothing while the feature is off")
		}
	}
}
