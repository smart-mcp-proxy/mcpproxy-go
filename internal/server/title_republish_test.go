package server

import (
	"context"
	"errors"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 137 FR-017a: a title whose registration already lost it comes back
// while the servers.changed event that would rebuild the listing is lost.

// loseTitle withholds the fixture's title and rebuilds, so the registered
// tools no longer carry it, and forgets the notifications so far.
func (f *divergenceFixture) loseTitle(t *testing.T) {
	t.Helper()
	f.setTitle("")
	f.p.RefreshDirectModeTools()
	for _, srv := range []*mcpserver.MCPServer{f.p.directServer, f.single.server} {
		require.NotContains(t, f.list(t, srv, nil), "Create issue")
		f.told(srv)
	}
}

func (f *divergenceFixture) discovery(fn func(context.Context) ([]*config.ToolMetadata, []string, error)) {
	f.p.directRefreshMu.Lock()
	defer f.p.directRefreshMu.Unlock()
	f.p.directDiscovery = fn
}

func TestTitleRepublish_LostEventStillPublishesAndNotifies(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleRepublish.base = 20 * time.Millisecond
	t.Cleanup(f.p.titleRepublish.close)
	f.loseTitle(t)

	f.setTitle("Create issue")
	f.p.RequestTitleRepublish("gh", true) // and no servers.changed

	for _, srv := range []*mcpserver.MCPServer{f.p.directServer, f.single.server} {
		require.Eventually(t, func() bool { return f.told(srv) == 1 }, 5*time.Second, 5*time.Millisecond)
		assert.Contains(t, f.list(t, srv, nil), "Create issue")
	}
	require.Eventually(t, func() bool { return f.p.titleRepublish.behind() == 0 }, 5*time.Second, 5*time.Millisecond)
}

// The usual case: the event arrives and its rebuild publishes the title, so
// the worker has nothing left to do.
func TestTitleRepublish_RebuiltByTheEventIsNotRebuiltAgain(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleRepublish.base = time.Hour
	t.Cleanup(f.p.titleRepublish.close)
	f.loseTitle(t)
	f.setTitle("Create issue")
	f.p.RequestTitleRepublish("gh", true)
	require.Equal(t, 1, f.p.titleRepublish.behind())
	f.p.RefreshDirectModeTools()
	require.Zero(t, f.p.titleRepublish.behind())

	f.discovery(func(context.Context) ([]*config.ToolMetadata, []string, error) {
		t.Error("rebuilt although the title is published")
		return nil, nil, nil
	})
	f.p.titleRepublish.mu.Lock()
	timer := f.p.titleRepublish.timer
	f.p.titleRepublish.mu.Unlock()
	f.p.republishTitles(timer)
}

// A rebuild that could not list the server, or anything at all, published
// nothing for it: the worker keeps trying.
func TestTitleRepublish_RetriesUntilTheServerWasListed(t *testing.T) {
	for name, fail := range map[string]func() ([]*config.ToolMetadata, []string, error){
		"server not listed": func() ([]*config.ToolMetadata, []string, error) { return nil, []string{"gh"}, nil },
		"discovery failed":  func() ([]*config.ToolMetadata, []string, error) { return nil, nil, errors.New("down") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDivergenceFixture(t)
			f.p.titleRepublish.base = 10 * time.Millisecond
			f.p.directRetryBase = time.Hour // not the discovery retry
			t.Cleanup(f.p.titleRepublish.close)
			t.Cleanup(f.p.stopDirectRebuildRetry)
			works := f.p.directDiscovery
			f.loseTitle(t)
			tries := 0
			f.discovery(func(ctx context.Context) ([]*config.ToolMetadata, []string, error) {
				if tries++; tries <= 3 {
					return fail()
				}
				return works(ctx)
			})
			f.setTitle("Create issue")
			f.p.RequestTitleRepublish("gh", true)
			require.Eventually(t, func() bool { return f.p.titleRepublish.behind() == 0 }, 5*time.Second, 5*time.Millisecond)
			assert.Contains(t, f.list(t, f.p.directServer, nil), "Create issue")
		})
	}
}

// Another server that cannot be listed does not keep this one pending.
func TestTitleRepublish_OtherServerUnlistedDoesNotMatter(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleRepublish.base = time.Hour
	t.Cleanup(f.p.titleRepublish.close)
	t.Cleanup(f.p.stopDirectRebuildRetry)
	works := f.p.directDiscovery
	f.discovery(func(ctx context.Context) ([]*config.ToolMetadata, []string, error) {
		tools, _, err := works(ctx)
		return tools, []string{"other"}, err
	})
	f.p.RequestTitleRepublish("gh", true)
	f.p.RequestTitleRepublish("other", true)
	f.p.RefreshDirectModeTools()
	assert.Equal(t, 1, f.p.titleRepublish.behind())
}

// A title that changes while a rebuild is running may have been read too
// early by it: that rebuild does not count.
func TestTitleRepublish_ChangeDuringARebuildStaysPending(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleRepublish.base = time.Hour
	t.Cleanup(f.p.titleRepublish.close)
	f.p.RequestTitleRepublish("gh", true)
	f.p.directRebuildPause = func() { f.p.RequestTitleRepublish("gh", true) }
	f.setTitle("")
	f.p.RefreshDirectModeTools()
	f.p.directRebuildPause = nil
	require.Equal(t, 1, f.p.titleRepublish.behind())
	f.p.RefreshDirectModeTools()
	assert.Zero(t, f.p.titleRepublish.behind())
}

func TestTitleRepublish_ClosedStartsNothing(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleRepublish.base = time.Millisecond
	f.p.RequestTitleRepublish("gh", true)
	require.NoError(t, f.p.Close())
	f.p.RequestTitleRepublish("gh", true)
	f.p.titleRepublish.mu.Lock()
	defer f.p.titleRepublish.mu.Unlock()
	assert.Nil(t, f.p.titleRepublish.timer)
}

func TestTitleRepublish_BackoffIsCapped(t *testing.T) {
	r := titleRepublish{base: time.Second}
	var got []time.Duration
	for range 12 {
		got = append(got, r.nextDelayLocked())
	}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, got[:3])
	assert.Equal(t, maxTitleRepublishDelay, got[11])
}

// A server stuck in a long backoff does not hold up a change of another one.
func TestTitleRepublish_NewChangeDoesNotWaitOutTheBackoff(t *testing.T) {
	f := newDivergenceFixture(t)
	r := &f.p.titleRepublish
	t.Cleanup(r.close)
	r.mu.Lock()
	r.base, r.delay = 20*time.Millisecond, time.Hour
	r.armLocked(r.delay, f.p.republishTitles)
	r.mu.Unlock()
	f.p.RequestTitleRepublish("gh", true)
	require.Eventually(t, func() bool { return r.behind() == 0 }, 5*time.Second, 5*time.Millisecond)
}

// An expired run that was still waiting for the rebuild lock leaves a newer
// timer alone: clearing it would start a second retry chain.
func TestTitleRepublish_ExpiredRunKeepsTheNewerTimer(t *testing.T) {
	f := newDivergenceFixture(t)
	r := &f.p.titleRepublish
	r.base = time.Hour
	t.Cleanup(r.close)
	f.p.RequestTitleRepublish("gh", true)
	r.mu.Lock()
	old := r.timer
	r.mu.Unlock()
	f.p.RefreshDirectModeTools()
	f.p.RequestTitleRepublish("gh", true)
	f.p.republishTitles(old)
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotNil(t, r.timer)
	assert.NotSame(t, old, r.timer)
	assert.Len(t, r.pending, 1)
}

// A server that never lists is given up on, and its next capture starts the
// retries again.
func TestTitleRepublish_GivesUpOnAServerThatNeverLists(t *testing.T) {
	f := newDivergenceFixture(t)
	r := &f.p.titleRepublish
	r.base = time.Millisecond
	f.p.directRetryBase = time.Hour
	t.Cleanup(r.close)
	t.Cleanup(f.p.stopDirectRebuildRetry)
	works := f.p.directDiscovery
	f.discovery(func(context.Context) ([]*config.ToolMetadata, []string, error) { return nil, []string{"gh"}, nil })
	f.p.RequestTitleRepublish("gh", true)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.tries == titleRepublishLimit && r.timer == nil
	}, 20*time.Second, 5*time.Millisecond)
	f.p.RefreshDirectModeTools()
	r.mu.Lock()
	assert.Nil(t, r.timer, "no further retry")
	r.mu.Unlock()
	require.Equal(t, 1, r.behind())

	// It lists again with unchanged tools: no event, only a capture.
	f.discovery(works)
	f.p.RequestTitleRepublish("other", false)
	r.mu.Lock()
	assert.Nil(t, r.timer, "a server that is not behind starts nothing")
	r.mu.Unlock()
	f.p.RequestTitleRepublish("gh", false)
	require.Eventually(t, func() bool { return r.behind() == 0 }, 5*time.Second, 5*time.Millisecond)
}
