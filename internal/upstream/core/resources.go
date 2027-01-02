package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// Spec 139 safety ceilings for upstream resources. Constants, not
// configuration, like the prompt caps (F12/F14).
const (
	// maxListResourcePages bounds how many pages of one listing are followed,
	// so a server that returns a fresh cursor forever stops after 50 trips.
	maxListResourcePages = 50

	// MaxResourcesPerServer and MaxResourceTemplatesPerServer bound one
	// server's contribution. The manager trims to the same numbers.
	MaxResourcesPerServer         = 500
	MaxResourceTemplatesPerServer = 100

	// MaxResourceResponseBytes bounds one resources/read response (JSON as
	// received, so base64 blobs count at their encoded size). On streamable
	// HTTP the response body is cut at the limit before it is buffered; on
	// stdio and SSE, where the response shares one stream, the decoded
	// result is measured after the fact, the exposure any tool result of the
	// same server already has.
	MaxResourceResponseBytes = 8 << 20

	// MaxResourceListPageBytes bounds one page of resources/list or
	// resources/templates/list on streamable HTTP, so one huge page cannot
	// exhaust memory before the item caps apply.
	MaxResourceListPageBytes = 4 << 20

	// MaxResourceListRetainedBytes bounds the metadata one server's listing
	// keeps (each item measured as JSON), so 50 pages of a few huge entries
	// cannot add up to hundreds of MiB. A listing that reaches it stops and
	// is reported incomplete.
	MaxResourceListRetainedBytes = 4 << 20
)

// ErrResourceReadRefused is returned, with nothing sent, when the send check
// carried by the context (WithResourceSendCheck) refuses a read right before
// it would be sent.
var ErrResourceReadRefused = errors.New("resource read refused before sending")

type resourceSendCheckKey struct{}

// WithResourceSendCheck carries a check that ReadResource runs right before
// every send: after the SSE lock and the session gate were acquired, and
// again for a retry on a re-initialized session. A non-nil result refuses the
// read with ErrResourceReadRefused and nothing is sent. The proxy uses it to
// re-run its whole admission (switch, admin state, caller reach) at the send
// boundary, so a revocation that lands while the read waits is honoured.
//
// Checks compose: a check added to a context that already carries one runs
// after it, so the upstream manager's eligibility check and the proxy's
// admission both hold at every send. Listings run the same checks before
// every page.
func WithResourceSendCheck(ctx context.Context, check func() error) context.Context {
	if prev, _ := ctx.Value(resourceSendCheckKey{}).(func() error); prev != nil {
		inner := check
		check = func() error {
			if err := prev(); err != nil {
				return err
			}
			return inner()
		}
	}
	return context.WithValue(ctx, resourceSendCheckKey{}, check)
}

type resourceSentKey struct{}

// resourceSent is one recorder; a nested recorder also marks its parent.
type resourceSent struct {
	sent   atomic.Bool
	parent *resourceSent
}

// WithResourceSentRecorder returns a context on which ReadResource records
// that a resources/read was handed to the transport, and a function that
// reports whether one was. Session recovery can send a read, get an expired
// session, and then refuse the retry: the caller still learns that the
// first attempt reached the upstream. Recorders nest: a read marks every
// recorder of its context.
func WithResourceSentRecorder(ctx context.Context) (context.Context, func() bool) {
	parent, _ := ctx.Value(resourceSentKey{}).(*resourceSent)
	r := &resourceSent{parent: parent}
	return context.WithValue(ctx, resourceSentKey{}, r), r.sent.Load
}

func markResourceSent(ctx context.Context) {
	for r, _ := ctx.Value(resourceSentKey{}).(*resourceSent); r != nil; r = r.parent {
		r.sent.Store(true)
	}
}

// RunResourceSendCheck runs the checks ctx carries, if any.
func RunResourceSendCheck(ctx context.Context) error {
	check, _ := ctx.Value(resourceSendCheckKey{}).(func() error)
	if check == nil {
		return nil
	}
	if err := check(); err != nil {
		return fmt.Errorf("%w: %v", ErrResourceReadRefused, err)
	}
	return nil
}

// ResourceTooLargeError reports a resources/read response over
// MaxResourceResponseBytes.
type ResourceTooLargeError struct {
	URI   string
	Limit int
}

func (e *ResourceTooLargeError) Error() string {
	return fmt.Sprintf("resource response exceeds the %d MiB limit", e.Limit>>20)
}

// resourcesClient returns the upstream client when the server may be asked
// for resources: connected, announcing the resources capability, not opted
// out with expose_resources:false and not announcing the skills extension.
// ok is false (and err nil) when the server has no resources to offer.
//
// A server that announces the skills extension (Spec 125) is left out of
// resource aggregation entirely (Spec 139 FR-017): its skill files are
// resources too, and only the skills doors may serve them. The check reads
// the current session's capabilities, so a session re-initialize that starts
// announcing skills takes the server out at once.
func (c *Client) resourcesClient() (cl *client.Client, transportType string, ok bool, err error) {
	c.mu.RLock()
	cl = c.client
	serverInfo := c.serverInfo
	transportType = c.transportType
	capsUnknown := c.capsUnknown.Load()
	c.mu.RUnlock()

	if !c.IsConnected() || cl == nil {
		return nil, "", false, fmt.Errorf("client not connected")
	}
	if serverInfo == nil {
		return nil, "", false, fmt.Errorf("server info not available")
	}
	if capsUnknown || serverInfo.Capabilities.Resources == nil || c.skillsSeen.Load() {
		return nil, "", false, nil
	}
	if v := c.exposeResources.Load(); v != nil && !*v {
		return nil, "", false, nil
	}
	if _, announcesSkills := serverInfo.Capabilities.Extensions[skills.ExtensionKey]; announcesSkills {
		return nil, "", false, nil
	}
	return cl, transportType, true, nil
}

// SupportsResources reports whether the connected server announces the
// resources capability and is not opted out.
func (c *Client) SupportsResources() bool {
	_, _, ok, err := c.resourcesClient()
	return ok && err == nil
}

// ResourceListing describes one listing: Complete is false when a limit
// stopped it before the server's last page, and Session is the session
// generation it was read from (the session gate is held for the whole
// listing, so every page comes from that one session).
type ResourceListing struct {
	Complete bool
	Session  uint64
}

// ListResources returns the server's resources, following pagination up to
// maxListResourcePages pages, MaxResourcesPerServer items and
// MaxResourceListRetainedBytes of metadata. complete is false when a limit
// stopped the listing before the server's last page. A server that offers no
// resources (FR-003) returns no items and a complete listing.
func (c *Client) ListResources(ctx context.Context) ([]mcp.Resource, ResourceListing, error) {
	return listResourcePages(ctx, c, string(mcp.MethodResourcesList), "resources", MaxResourcesPerServer,
		func(ctx context.Context, cl *client.Client, cursor mcp.Cursor) ([]mcp.Resource, mcp.Cursor, error) {
			req := mcp.ListResourcesRequest{}
			req.Params.Cursor = cursor
			res, err := cl.ListResourcesByPage(ctx, req)
			if err != nil {
				return nil, "", err
			}
			return res.Resources, res.NextCursor, nil
		})
}

// ListResourceTemplates is ListResources for resources/templates/list, capped
// at MaxResourceTemplatesPerServer.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]mcp.ResourceTemplate, ResourceListing, error) {
	return listResourcePages(ctx, c, string(mcp.MethodResourcesTemplatesList), "resource templates", MaxResourceTemplatesPerServer,
		func(ctx context.Context, cl *client.Client, cursor mcp.Cursor) ([]mcp.ResourceTemplate, mcp.Cursor, error) {
			req := mcp.ListResourceTemplatesRequest{}
			req.Params.Cursor = cursor
			res, err := cl.ListResourceTemplatesByPage(ctx, req)
			if templatesUnsupported(cursor, err) {
				return nil, "", nil
			}
			if err != nil {
				return nil, "", err
			}
			return res.ResourceTemplates, res.NextCursor, nil
		})
}

// templatesUnsupported reports a server that answered the first page of
// resources/templates/list with "method not found": it has no templates, so
// its template listing is whole and empty (a server contributes resources
// only when both of its listings are whole, Spec 139 FR-009).
func templatesUnsupported(cursor mcp.Cursor, err error) bool {
	return cursor == "" && err != nil && errors.Is(err, mcp.ErrMethodNotFound)
}

// listResourcePages is the pager of both listings. Every page is sent under
// the per-page response limit, after the send checks the context carries
// (WithResourceSendCheck) have passed, so a server disabled, quarantined or
// opted out while its listing runs is not asked for the next page; every item
// is measured against the retained-metadata budget before it is kept.
func listResourcePages[T any](
	ctx context.Context, c *Client, method, what string, maxItems int,
	page func(context.Context, *client.Client, mcp.Cursor) ([]T, mcp.Cursor, error),
) ([]T, ResourceListing, error) {
	none := ResourceListing{Complete: true, Session: c.SessionGeneration()}
	cl, transportType, ok, err := c.resourcesClient()
	if err != nil {
		return nil, ResourceListing{}, err
	}
	if !ok {
		return nil, none, nil
	}
	// Gives up at the listing's own deadline: a long tool call can hold the
	// SSE lock past it.
	release, err := c.acquireResourceSend(ctx, transportType, method)
	if err != nil {
		return nil, ResourceListing{}, err
	}
	defer release()
	listing := ResourceListing{Session: c.SessionGeneration()}
	// Waiting for the SSE lock or the session gate can take a while: a server
	// that stopped offering resources meanwhile (opt-out, or a re-initialized
	// session that now announces skills) is not asked.
	if _, _, ok, err := c.resourcesClient(); err != nil || !ok {
		if err != nil {
			return nil, ResourceListing{}, err
		}
		listing.Complete = true
		return nil, listing, nil
	}

	stop := func(reason string) {
		c.logger.Warn("upstream resource listing stopped at a limit; the listing is incomplete",
			zap.String("server", c.config.Name), zap.String("method", method), zap.String("limit", reason))
	}
	var out []T
	retained := 0
	var cursor mcp.Cursor
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return nil, ResourceListing{}, fmt.Errorf("failed to list %s: %w", what, err)
		}
		if err := RunResourceSendCheck(ctx); err != nil {
			return nil, ResourceListing{}, fmt.Errorf("failed to list %s: %w", what, err)
		}
		items, next, err := page(mptransport.WithResponseLimit(ctx, MaxResourceListPageBytes), cl, cursor)
		err = c.scrubSecretHeaders(err)
		if err != nil {
			return nil, ResourceListing{}, fmt.Errorf("failed to list %s: %w", what, err)
		}
		for _, item := range items {
			if len(out) >= maxItems {
				stop("items")
				return out, listing, nil
			}
			b, err := json.Marshal(item)
			if err != nil || retained+len(b) > MaxResourceListRetainedBytes {
				stop("bytes")
				return out, listing, nil
			}
			retained += len(b)
			out = append(out, item)
		}
		if next == "" {
			listing.Complete = true
			return out, listing, nil
		}
		if len(out) >= maxItems {
			stop("items")
			return out, listing, nil
		}
		if n >= maxListResourcePages {
			stop("pages")
			return out, listing, nil
		}
		cursor = next
	}
}

// acquireResourceSend takes the SSE serialisation lock (on that transport)
// and the session gate, and returns the function that releases both.
func (c *Client) acquireResourceSend(ctx context.Context, transportType, method string) (release func(), err error) {
	unlock := func() {}
	if transportType == "sse" {
		if err := c.lockSSERequest(ctx); err != nil {
			return nil, err
		}
		unlock = c.sseRequestMu.Unlock
	}
	done, err := c.beginRequest(ctx, method)
	if err != nil {
		unlock()
		return nil, err
	}
	return func() { done(); unlock() }, nil
}

// admitResourceRequest is everything between a resource request and its send.
// Everything up to the send is admission: a disconnect, a missing session or
// a wait that ends before the request is sent refuses it with
// ErrResourceReadRefused (nothing was sent), so the caller answers it like an
// address that matches nothing. extra, when set, is the request's own check.
// On success the caller sends on cl and then calls release.
func (c *Client) admitResourceRequest(ctx context.Context, method string, extra func() error) (*client.Client, string, func(), error) {
	// Released on every way out but success, a panicking check included.
	var release func()
	admitted := false
	defer func() {
		if !admitted && release != nil {
			release()
		}
	}()
	refuse := func(err error) (*client.Client, string, func(), error) {
		if !errors.Is(err, ErrResourceReadRefused) {
			err = fmt.Errorf("%w: %w", ErrResourceReadRefused, err)
		}
		return nil, "", nil, err
	}
	cl, transportType, ok, err := c.resourcesClient()
	if err != nil {
		return refuse(err)
	}
	if !ok {
		return refuse(fmt.Errorf("server %s offers no resources", c.config.Name))
	}
	if release, err = c.acquireResourceSend(ctx, transportType, method); err != nil {
		return refuse(err)
	}
	// Waiting for the SSE lock or for admission can take a while: ask again
	// right before sending, so an opt-out, a lost capability or a session
	// that now announces skills is honoured, and run the caller's own
	// admission (WithResourceSendCheck) at the same boundary.
	now, _, ok, err := c.resourcesClient()
	if err != nil {
		return refuse(err)
	}
	if !ok || now != cl {
		return refuse(fmt.Errorf("server %s offers no resources on this connection", c.config.Name))
	}
	if extra != nil {
		if err := extra(); err != nil {
			return refuse(err)
		}
	}
	if err := RunResourceSendCheck(ctx); err != nil {
		return refuse(err)
	}
	// A request cancelled while its admission ran is not sent: the SDK would
	// give up before writing it, and it must not count as sent.
	if err := ctx.Err(); err != nil {
		return refuse(err)
	}
	// A connection retired while the admission ran is not used: the request
	// is refused before anything is handed to the transport.
	if c.retiredNow() {
		return refuse(dialgate.ErrRetired)
	}
	admitted = true
	return cl, transportType, release, nil
}

// ReadResource reads one upstream URI, bounded by MaxResourceResponseBytes.
func (c *Client) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	cl, transportType, release, err := c.admitResourceRequest(ctx, string(mcp.MethodResourcesRead), nil)
	if err != nil {
		return nil, err
	}
	defer release()
	req := mcp.ReadResourceRequest{}
	req.Params.URI = uri
	res, err := cl.ReadResource(mptransport.WithResponseLimit(ctx, MaxResourceResponseBytes), req)
	err = c.scrubSecretHeaders(err)
	// The read counts as sent once it was handed to the SDK, unless a gated
	// transport refused it before handing it on (dialgate.ErrNotSent): that
	// read reached nobody. Every other outcome, retirement mid-flight and a
	// dial refused for an HTTP retry included, counts as sent, since it
	// cannot be told whether anything went out.
	if errors.Is(err, dialgate.ErrNotSent) {
		return nil, fmt.Errorf("%w: %w", ErrResourceReadRefused, err)
	}
	markResourceSent(ctx)
	if err != nil {
		if errors.Is(err, mptransport.ErrResponseTooLarge) {
			return nil, &ResourceTooLargeError{URI: uri, Limit: MaxResourceResponseBytes}
		}
		return nil, fmt.Errorf("resources/read failed: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("resources/read returned no result")
	}
	// On streamable HTTP the wire limit above is authoritative. stdio and SSE
	// deliver the response on a stream every message shares, which cannot be
	// cut per request: measure the decoded result there instead.
	if transportType == "stdio" || transportType == "sse" {
		if b, err := json.Marshal(res); err == nil && len(b) > MaxResourceResponseBytes {
			return nil, &ResourceTooLargeError{URI: uri, Limit: MaxResourceResponseBytes}
		}
	}
	return res, nil
}

// CompleteResourceArgument asks the upstream for suggestions for one argument
// of a resource template, by its own pattern. It is admitted like a read
// (admitResourceRequest) and returns (nil, nil) when the upstream does not
// advertise completions.
func (c *Client) CompleteResourceArgument(ctx context.Context, pattern string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	c.mu.RLock()
	supported := c.serverInfo != nil && c.serverInfo.Capabilities.Completions != nil
	c.mu.RUnlock()
	if !supported {
		return nil, nil
	}
	cl, _, release, err := c.admitResourceRequest(ctx, string(mcp.MethodCompletionComplete), nil)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := cl.Complete(mptransport.WithResponseLimit(ctx, maxCompletionResponseBytes), mcp.CompleteRequest{Params: mcp.CompleteParams{
		Ref:      mcp.ResourceReference{Type: "ref/resource", URI: pattern},
		Argument: arg,
		Context:  cc,
	}})
	if err = c.scrubSecretHeaders(err); err != nil {
		return nil, fmt.Errorf("completion failed for a resource template: %w", err)
	}
	return &res.Completion, nil
}
