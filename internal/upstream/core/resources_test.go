package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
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
	hooks.AddBeforeReadResource(func(context.Context, any, *mcp.ReadResourceRequest) { f.readCalls.Add(1) })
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
	assert.True(t, complete)
	tmpl, complete, err := c.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Len(t, tmpl, 3)
	assert.True(t, complete)
}

func TestClient_ListResources_ItemCap(t *testing.T) {
	f := &resourceFixture{resources: MaxResourcesPerServer + 100, pageSize: 50}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, res, MaxResourcesPerServer)
	assert.False(t, complete, "a listing cut at the item cap is incomplete")
}

// A listing that stops at the page cap below the item cap is incomplete
// too: the next page may hold an entry the metadata scan never saw.
func TestClient_ListResources_PageCap(t *testing.T) {
	f := &resourceFixture{resources: maxListResourcePages + 10, pageSize: 1}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, res, maxListResourcePages)
	assert.False(t, complete)
	assert.EqualValues(t, maxListResourcePages, f.listCalls.Load())
}

// The retained metadata of one listing is bounded across pages.
func TestClient_ListResources_RetainedByteBudget(t *testing.T) {
	per := MaxResourceListPageBytes / 4 // each page fits, the pages together do not
	f := &resourceFixture{resources: 8, pageSize: 2, bigName: per / 2}
	c := connectResourceClient(t, f, nil)
	res, complete, err := c.ListResources(context.Background())
	require.NoError(t, err)
	assert.False(t, complete)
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
	assert.True(t, complete)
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
	_, _, err := c.ListResources(context.Background())
	require.Error(t, err)
}
