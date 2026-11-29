package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

type resourceFixture struct {
	resources int
	templates int
	pageSize  int
	bigText   int // bytes of the text served by big://x
	bigName   int // bytes of the description of every listed resource
	listCalls atomic.Int32
	readCalls atomic.Int32
	noCap     bool
	skills    bool // announce the skills extension
	// skillsFromInit announces the skills extension from the n-th initialize
	// on (0: never), so a session re-initialize can start announcing it.
	skillsFromInit int32
	// skillsOnlyInit announces the skills extension on the n-th initialize
	// only (0: never), so a later re-initialize drops it again.
	skillsOnlyInit int32
	inits          atomic.Int32
	// onInit runs inside the upstream's answer to the n-th initialize.
	onInit func(n int32)
	// onRead runs inside the upstream's handling of every resources/read.
	onRead func()
}

func (f *resourceFixture) server(t *testing.T) *mcpserver.MCPServer {
	t.Helper()
	opts := []mcpserver.ServerOption{mcpserver.WithToolCapabilities(true)}
	if !f.noCap {
		opts = append(opts, mcpserver.WithResourceCapabilities(false, false))
	}
	if f.pageSize > 0 {
		opts = append(opts, mcpserver.WithPaginationLimit(f.pageSize))
	}
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeListResources(func(context.Context, any, *mcp.ListResourcesRequest) { f.listCalls.Add(1) })
	hooks.AddBeforeReadResource(func(context.Context, any, *mcp.ReadResourceRequest) {
		f.readCalls.Add(1)
		if f.onRead != nil {
			f.onRead()
		}
	})
	hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, res *mcp.InitializeResult) {
		n := f.inits.Add(1)
		if (f.skillsFromInit > 0 && n >= f.skillsFromInit) || (f.skillsOnlyInit > 0 && n == f.skillsOnlyInit) {
			res.Capabilities.Extensions = map[string]any{skills.ExtensionKey: map[string]any{}}
		}
		if f.onInit != nil {
			f.onInit(n)
		}
	})
	if f.skills {
		opts = append(opts, mcpserver.WithExtensions(map[string]any{skills.ExtensionKey: map[string]any{}}))
	}
	opts = append(opts, mcpserver.WithHooks(hooks))
	srv := mcpserver.NewMCPServer("res-upstream", "0.0.1", opts...)
	if f.noCap {
		return srv
	}
	for i := 0; i < f.resources; i++ {
		uri := fmt.Sprintf("file:///r%04d.txt", i)
		srv.AddResource(mcp.NewResource(uri, fmt.Sprintf("r%04d", i), mcp.WithMIMEType("text/plain"),
			mcp.WithResourceDescription(strings.Repeat("d", f.bigName))),
			func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, MIMEType: "text/plain", Text: "body of " + req.Params.URI}}, nil
			})
	}
	for i := 0; i < f.templates; i++ {
		srv.AddResourceTemplate(mcp.NewResourceTemplate(fmt.Sprintf("tmpl%d:///{name}", i), fmt.Sprintf("t%d", i)),
			func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "t"}}, nil
			})
	}
	if f.bigText > 0 {
		srv.AddResource(mcp.NewResource("big://x", "big"),
			func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: strings.Repeat("a", f.bigText)}}, nil
			})
	}
	return srv
}

func connectResourceClient(t *testing.T, f *resourceFixture, expose *bool) *Client {
	t.Helper()
	disableOAuthForTest(t)
	ts := servertest.NewTestStreamableHTTPServer(f.server(t))
	t.Cleanup(func() { closeHTTPFixture(ts) })
	cfg := &config.ServerConfig{Name: "res", Protocol: "streamable-http", URL: ts.URL, Enabled: true, ExposeResources: expose}
	c, err := NewClient("res-client", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { _ = c.Disconnect() })
	return c
}

func TestClient_ListResources_AllPages(t *testing.T) {
	f := &resourceFixture{resources: 25, templates: 3, pageSize: 10}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, res, 25)
	assert.True(t, complete.Complete)
	tmpl, complete, err := c.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Len(t, tmpl, 3)
	assert.True(t, complete.Complete)
}

func TestClient_ListResources_ItemCap(t *testing.T) {
	f := &resourceFixture{resources: MaxResourcesPerServer + 100, pageSize: 50}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, res, MaxResourcesPerServer)
	assert.False(t, complete.Complete, "a listing cut at the item cap is incomplete")
}

// A listing that stops at the page cap below the item cap is incomplete
// too: the next page may hold an entry the metadata scan never saw.
func TestClient_ListResources_PageCap(t *testing.T) {
	f := &resourceFixture{resources: maxListResourcePages + 10, pageSize: 1}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, res, maxListResourcePages)
	assert.False(t, complete.Complete)
	assert.EqualValues(t, maxListResourcePages, f.listCalls.Load())
}

// The retained metadata of one listing is bounded across pages.
func TestClient_ListResources_RetainedByteBudget(t *testing.T) {
	per := MaxResourceListPageBytes / 4 // each page fits, the pages together do not
	f := &resourceFixture{resources: 8, pageSize: 2, bigName: per / 2}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.False(t, complete.Complete)
	assert.Less(t, len(res), 8)
}

func TestClient_ListResources_NoCapabilityOrOptedOut(t *testing.T) {
	f := &resourceFixture{noCap: true}
	c := connectResourceClient(t, f, nil)
	res, _, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Nil(t, res)
	assert.Zero(t, f.listCalls.Load())

	off := false
	f2 := &resourceFixture{resources: 2}
	c2 := connectResourceClient(t, f2, &off)
	res, _, err = c2.ListResources(context.Background())
	require.NoError(t, err)
	assert.Nil(t, res)
	tmpl, _, err := c2.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Nil(t, tmpl)
	assert.Zero(t, f2.listCalls.Load())
	_, err = c2.ReadResource(context.Background(), "file:///r0000.txt")
	require.ErrorIs(t, err, ErrResourceReadRefused)
}

// Spec 139 FR-017: a server that announces the skills extension offers no
// resources to the aggregation, whatever it lists.
func TestClient_SkillsServerOffersNoResources(t *testing.T) {
	f := &resourceFixture{resources: 2, templates: 1, skills: true}
	c := connectResourceClient(t, f, nil)
	assert.False(t, c.SupportsResources())
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Nil(t, res)
	assert.True(t, complete.Complete)
	_, err = c.ReadResource(context.Background(), "file:///r0000.txt")
	require.ErrorIs(t, err, ErrResourceReadRefused)
	assert.Zero(t, f.listCalls.Load())
	assert.Zero(t, f.readCalls.Load())
}

// The send check runs at the send boundary; a refusal sends nothing.
func TestClient_ReadResource_SendCheckRefuses(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	ctx := WithResourceSendCheck(context.Background(), func() error { return errors.New("revoked") })
	_, err := c.ReadResource(ctx, "file:///r0000.txt")
	require.ErrorIs(t, err, ErrResourceReadRefused)
	assert.Zero(t, f.readCalls.Load())

	ok := WithResourceSendCheck(context.Background(), func() error { return nil })
	_, err = c.ReadResource(ok, "file:///r0000.txt")
	require.NoError(t, err)
	assert.EqualValues(t, 1, f.readCalls.Load())
}

func TestClient_ReadResource(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	res, err := c.ReadResource(context.Background(), "file:///r0000.txt")
	require.NoError(t, err)
	require.Len(t, res.Contents, 1)
	txt, ok := res.Contents[0].(mcp.TextResourceContents)
	require.True(t, ok)
	assert.Equal(t, "body of file:///r0000.txt", txt.Text)
}

func TestClient_ReadResource_TooLarge(t *testing.T) {
	f := &resourceFixture{bigText: MaxResourceResponseBytes + 1024}
	c := connectResourceClient(t, f, nil)
	_, err := c.ReadResource(context.Background(), "big://x")
	require.Error(t, err)
	var tooLarge *ResourceTooLargeError
	assert.True(t, errors.As(err, &tooLarge), "got %v", err)
}

// Spec 139 FR-011: one oversized listing page is refused, not buffered.
func TestClient_ListResources_PageByteLimit(t *testing.T) {
	f := &resourceFixture{resources: 5, bigName: MaxResourceListPageBytes}
	c := connectResourceClient(t, f, nil)
	res, listing, err := c.ListResources(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, mptransport.ErrResponseTooLarge), "the page limit refused it: %v", err)
	assert.Empty(t, res)
	assert.False(t, listing.Complete)
	assert.Positive(t, f.listCalls.Load(), "the listing request reached the fixture")
}

// Spec 139 FR-017: a read queued behind a session re-initialize sees the new
// session's capabilities before it is sent. Here the new session announces
// the skills extension, so the queued read is refused and never sent.
func TestClient_ReadResource_QueuedBehindReinitSeesNewCapabilities(t *testing.T) {
	f := &resourceFixture{resources: 1, skillsFromInit: 2}
	c := connectResourceClient(t, f, nil)
	require.True(t, c.SupportsResources())

	inflight, err := c.sessionGate.acquireShared(context.Background())
	require.NoError(t, err)
	reinitDone := make(chan error, 1)
	go func() { reinitDone <- c.ReinitializeSession(context.Background()) }()
	time.Sleep(50 * time.Millisecond) // the re-initialize waits for the in-flight request

	readDone := make(chan error, 1)
	go func() {
		_, err := c.ReadResource(context.Background(), "file:///r0000.txt")
		readDone <- err
	}()
	time.Sleep(50 * time.Millisecond) // the read passed its first check and queues behind the re-initialize
	inflight()

	require.NoError(t, <-reinitDone)
	err = <-readDone
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrResourceReadRefused), "got %v", err)
	assert.Zero(t, f.readCalls.Load(), "nothing is sent to a session that announces skills")
	assert.False(t, c.SupportsResources())
}

// A session whose capabilities are unknown (a re-initialize failed after it
// changed the session) offers no resources.
func TestClient_ResourcesRefusedWhileCapabilitiesUnknown(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	c.capsUnknown.Store(true)
	assert.False(t, c.SupportsResources())
	_, err := c.ReadResource(context.Background(), "file:///r0000.txt")
	assert.True(t, errors.Is(err, ErrResourceReadRefused), "got %v", err)
	assert.Zero(t, f.readCalls.Load())
}

// The send checks a listing's context carries run before every page, so a
// server that became ineligible mid-listing is not asked for the next page.
func TestClient_ListResources_SendCheckBeforeEveryPage(t *testing.T) {
	f := &resourceFixture{resources: 25, pageSize: 10}
	c := connectResourceClient(t, f, nil)
	var checks atomic.Int32
	ctx := WithResourceSendCheck(context.Background(), func() error {
		if checks.Add(1) > 1 {
			return errors.New("quarantined")
		}
		return nil
	})
	_, _, err := c.ListResources(ctx)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrResourceReadRefused), "got %v", err)
	assert.EqualValues(t, 1, f.listCalls.Load(), "only the first page was requested")
}

// Send checks compose, and the sent recorder tells a sent read from a
// refused one.
func TestClient_ReadResource_SentRecorder(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)

	ctx, sent := WithResourceSentRecorder(context.Background())
	_, err := c.ReadResource(ctx, "file:///r0000.txt")
	require.NoError(t, err)
	assert.True(t, sent())

	var order []string
	ctx = WithResourceSendCheck(context.Background(), func() error { order = append(order, "outer"); return nil })
	ctx = WithResourceSendCheck(ctx, func() error { order = append(order, "inner"); return errors.New("no") })
	ctx, sent = WithResourceSentRecorder(ctx)
	_, err = c.ReadResource(ctx, "file:///r0000.txt")
	assert.True(t, errors.Is(err, ErrResourceReadRefused))
	assert.False(t, sent())
	assert.Equal(t, []string{"outer", "inner"}, order)
	assert.EqualValues(t, 1, f.readCalls.Load())
}

// A re-initialize whose connection was replaced while it waited for the
// gate sends nothing; one whose connection was replaced while the upstream
// answered publishes nothing over the replacement's handshake, success or
// failure.
func TestClient_ReinitializeSession_RetiredConnectionPublishesNothing(t *testing.T) {
	t.Run("replaced while waiting for the gate", func(t *testing.T) {
		f := &resourceFixture{resources: 1}
		c := connectResourceClient(t, f, nil)
		inflight, err := c.sessionGate.acquireShared(context.Background())
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- c.ReinitializeSession(context.Background()) }()
		time.Sleep(50 * time.Millisecond)
		c.mu.Lock()
		orig := c.client
		c.client = &client.Client{}
		c.mu.Unlock()
		inflight()
		err = <-done
		c.mu.Lock()
		c.client = orig
		c.mu.Unlock()
		assert.ErrorIs(t, err, ErrSessionChanged)
		assert.EqualValues(t, 1, f.inits.Load(), "the retired client sent no initialize")
	})
	t.Run("replaced while the upstream answered", func(t *testing.T) {
		f := &resourceFixture{resources: 1, skillsFromInit: 2}
		c := connectResourceClient(t, f, nil)
		var orig *client.Client
		f.onInit = func(n int32) {
			if n != 2 {
				return
			}
			c.mu.Lock()
			orig = c.client
			c.client = &client.Client{}
			c.mu.Unlock()
		}
		before := c.serverInfo
		_ = c.ReinitializeSession(context.Background())
		c.mu.Lock()
		after := c.serverInfo
		c.client = orig
		c.mu.Unlock()
		assert.Same(t, before, after, "the late answer did not overwrite the replacement's capabilities")
		assert.False(t, c.capsUnknown.Load())
	})
}

// A read cancelled while its final admission ran is not sent and does not
// count as sent.
func TestClient_ReadResource_CancelledDuringSendCheck(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithResourceSendCheck(ctx, func() error { cancel(); return nil })
	ctx, sent := WithResourceSentRecorder(ctx)
	_, err := c.ReadResource(ctx, "file:///r0000.txt")
	assert.True(t, errors.Is(err, ErrResourceReadRefused), "got %v", err)
	assert.False(t, sent())
	assert.Zero(t, f.readCalls.Load())
}

// The re-initialized callback runs after a successful re-initialize of the
// current connection only.
func TestClient_ReinitializeSession_Callback(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	var calls atomic.Int32
	c.SetOnSessionReinitializedCallback(func(string) { calls.Add(1) })
	require.NoError(t, c.ReinitializeSession(context.Background()))
	assert.EqualValues(t, 1, calls.Load())

	var orig *client.Client
	f.onInit = func(n int32) {
		c.mu.Lock()
		orig = c.client
		c.client = &client.Client{}
		c.mu.Unlock()
	}
	_ = c.ReinitializeSession(context.Background())
	c.mu.Lock()
	c.client = orig
	c.mu.Unlock()
	assert.EqualValues(t, 1, calls.Load(), "a retired connection's re-initialize reports nothing")
}

// Spec 139 FR-017: a handshake that announces skills is recorded by the
// handshake itself, before it is published, and the server's plain resources
// stay out for the client's lifetime even after a later session drops the
// extension again. A handshake whose history cannot be recorded fails, so
// its session is never published.
func TestClient_SkillsAnnouncedLatch(t *testing.T) {
	for _, hookErr := range []error{nil, errors.New("disk full")} {
		f := &resourceFixture{resources: 1, skillsOnlyInit: 2}
		c := connectResourceClient(t, f, nil)
		var calls atomic.Int32
		c.SetOnSkillsAnnouncedHook(func(string) error { calls.Add(1); return hookErr })
		require.True(t, c.SupportsResources())

		err := c.ReinitializeSession(context.Background())
		assert.EqualValues(t, 1, calls.Load(), "the announcing handshake ran the hook")
		if hookErr != nil {
			require.ErrorIs(t, err, hookErr)
			assert.True(t, c.capsUnknown.Load(), "the unrecorded session is not published")
			// The next handshake no longer announces skills, but the write
			// is still owed: it is retried, and the handshake fails again.
			err = c.ReinitializeSession(context.Background())
			require.ErrorIs(t, err, hookErr)
			assert.EqualValues(t, 2, calls.Load())
			hookErr = nil // the store recovers
		} else {
			require.NoError(t, err)
		}
		require.NoError(t, c.ReinitializeSession(context.Background()))
		assert.False(t, c.SupportsSkills(), "the third session dropped the extension")
		assert.False(t, c.SupportsResources(), "a server that announced skills stays out")
		_, listing, err := c.ListResources(context.Background())
		require.NoError(t, err)
		assert.True(t, listing.Complete)
		assert.Zero(t, f.listCalls.Load(), "nothing was asked of it")
	}
}

// A read the connection's retirement gate refuses before anything reached the
// network does not count as sent; one interrupted by retirement while the
// upstream was answering does.
func TestClient_ReadResource_RetiredAtTransportIsNotSent(t *testing.T) {
	f := &resourceFixture{resources: 1}
	c := connectResourceClient(t, f, nil)
	ctx := WithResourceSendCheck(context.Background(), func() error { c.Gate().Retire(); return nil })
	ctx, sent := WithResourceSentRecorder(ctx)
	_, err := c.ReadResource(ctx, "file:///r0000.txt")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrResourceReadRefused), "got %v", err)
	assert.False(t, sent())
	assert.Zero(t, f.readCalls.Load())
}

func TestClient_ReadResource_RetiredMidResponseIsSent(t *testing.T) {
	f := &resourceFixture{resources: 1}
	var c *Client
	f.onRead = func() { c.Gate().Retire() }
	c = connectResourceClient(t, f, nil)
	ctx, sent := WithResourceSentRecorder(context.Background())
	_, err := c.ReadResource(ctx, "file:///r0000.txt")
	require.Error(t, err)
	assert.EqualValues(t, 1, f.readCalls.Load())
	assert.True(t, sent(), "the upstream had the read: it counts as sent")
}

func TestTemplatesUnsupported(t *testing.T) {
	notFound := fmt.Errorf("wrapped: %w", mcp.ErrMethodNotFound)
	assert.True(t, templatesUnsupported("", notFound))
	assert.False(t, templatesUnsupported("next", notFound), "only the first page")
	assert.False(t, templatesUnsupported("", errors.New("boom")))
	assert.False(t, templatesUnsupported("", nil))
}
