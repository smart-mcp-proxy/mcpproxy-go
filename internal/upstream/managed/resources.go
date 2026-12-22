package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// ListResources returns the upstream server's resources (Spec 139) and how
// they were listed. A server that offers no resources (no capability, opted
// out, announcing skills) is not asked at all, so a refresh never starts
// session recovery on it. The send checks the context carries run before
// session recovery starts and before every page. Listing.Session names the
// connection and session the listing was read from (StampedListing).
func (mc *Client) ListResources(ctx context.Context) ([]mcp.Resource, StampedListing, error) {
	return listStamped(ctx, mc, string(mcp.MethodResourcesList), "resources", mc.coreClient.ListResources)
}

// ListResourceTemplates returns the upstream server's resource templates.
func (mc *Client) ListResourceTemplates(ctx context.Context) ([]mcp.ResourceTemplate, StampedListing, error) {
	return listStamped(ctx, mc, string(mcp.MethodResourcesTemplatesList), "resource templates", mc.coreClient.ListResourceTemplates)
}

// StampedListing is core.ResourceListing plus the connection epoch it was
// read on. Two listings with equal stamps come from one session of one
// connection.
type StampedListing struct {
	Complete bool
	Epoch    int64
	Session  uint64
}

func listStamped[T any](ctx context.Context, mc *Client, method, what string,
	list func(context.Context) ([]T, core.ResourceListing, error),
) ([]T, StampedListing, error) {
	if !mc.IsConnected() {
		return nil, StampedListing{}, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	epoch := mc.connectionEpoch.Load()
	if !mc.SupportsResources() {
		return nil, StampedListing{Complete: true, Epoch: epoch, Session: mc.coreClient.SessionGeneration()}, nil
	}
	if err := core.RunResourceSendCheck(ctx); err != nil {
		return nil, StampedListing{}, err
	}
	var out []T
	var listing core.ResourceListing
	err := mc.withSession(ctx, method, func() (e error) {
		out, listing, e = list(ctx)
		return e
	})
	if err != nil {
		mc.logger.Warn("Failed to list "+what, zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, StampedListing{}, err
	}
	stamp := StampedListing{Complete: listing.Complete, Epoch: epoch, Session: listing.Session}
	// A reconnect while the listing ran: the items may come from either
	// connection, so the listing is not whole for any one of them.
	if mc.connectionEpoch.Load() != epoch {
		stamp.Complete = false
	}
	return out, stamp, nil
}

// SupportsResources reports whether the connected server offers resources.
func (mc *Client) SupportsResources() bool {
	return mc.IsConnected() && mc.coreClient != nil && mc.coreClient.SupportsResources()
}

// ReadResource reads one upstream URI (Spec 139). The send check the context
// carries (core.WithResourceSendCheck) runs before session recovery starts
// and again in core right before each send, the retry on a re-initialized
// session included, so nothing reaches a session the proxy has not admitted.
func (mc *Client) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	// Idle-sleep bookkeeping in the client's own dispatch (see callTool): the
	// in-flight count brackets the whole read request, and the activity edge is
	// stamped at the END of an admitted one (FR-007); a read refused before the
	// transport is not activity. Both deferred ends run on every return path.
	mc.BeginCall()
	defer mc.EndCall()
	admitted := false
	defer func() {
		if admitted {
			mc.NoteActivity()
		}
	}()

	if !mc.IsConnected() {
		return nil, fmt.Errorf("%w: client not connected (state: %s)", core.ErrResourceReadRefused, mc.StateManager.GetState().String())
	}
	if !mc.SupportsResources() {
		return nil, fmt.Errorf("%w: server offers no resources", core.ErrResourceReadRefused)
	}
	if err := core.RunResourceSendCheck(ctx); err != nil {
		return nil, err
	}
	ctx, sent := core.WithResourceSentRecorder(ctx)
	epoch := mc.connectionEpoch.Load()
	admitted = true
	var res *mcp.ReadResourceResult
	err := mc.withSession(ctx, string(mcp.MethodResourcesRead), func() (e error) {
		res, e = mc.coreClient.ReadResource(ctx, uri)
		return e
	})
	if err != nil {
		// Nothing reached the upstream (recovery failed before any send, or
		// every attempt was refused at its send boundary): the error says
		// nothing about the connection the read would have used.
		if !sent() {
			if !errors.Is(err, core.ErrResourceReadRefused) {
				err = fmt.Errorf("%w: %w", core.ErrResourceReadRefused, err)
			}
			return nil, err
		}
		mc.classifyResourceReadError(ctx, err, epoch)
		mc.logger.Warn("ReadResource failed", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, err
	}
	return res, nil
}

// classifyResourceReadError decides what a failed read says about the
// connection. GH #965, as on the tool path: a canceled or timed-out read is
// not a dead server, and an ambiguous cancellation is probed, not trusted.
// Only an error the transport itself raised can mark the server unhealthy: a
// JSON-RPC error the server answered with (whatever its message says, e.g.
// "storage backend connection reset") means the connection works.
func (mc *Client) classifyResourceReadError(ctx context.Context, err error, epoch int64) {
	var tooLarge *core.ResourceTooLargeError
	var transportErr *transport.Error
	switch {
	case errors.As(err, &tooLarge), errors.Is(err, core.ErrResourceReadRefused), ctx.Err() != nil:
	case !errors.As(err, &transportErr) && !isDeadTransportError(err):
	case !mc.isConnectionError(err):
	case isAmbiguousCancellationError(err):
		mc.probeAfterAmbiguousCallError(err)
	default:
		mc.setErrorIfCurrentConnection(err, epoch)
	}
}

// SessionGeneration is the core client's session generation (0 without one).
func (mc *Client) SessionGeneration() uint64 {
	if mc.coreClient == nil {
		return 0
	}
	return mc.coreClient.SessionGeneration()
}
