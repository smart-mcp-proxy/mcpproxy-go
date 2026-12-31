package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Spec 139 PR-3 (FR-027, FR-030): the client-facing resources/subscribe and
// resources/unsubscribe.
//
// mcp-go cannot serve them for mcpproxy: with its own subscribe flag off it
// answers "method not found", and with it on it acknowledges every request,
// whoever asks. So they are answered in front of the transport, by the gate
// the native skills surface uses (nativeProbeGate): the request goes through
// the transport as a ping first, so every check of the transport and its
// session applies, and its refusal is the client's answer. The ping's
// dispatch also yields the context (instance, session, caller) that a
// request on that session runs under.
//
// Only the 2025-11-25 era has these methods. mcpproxy pins its client-facing
// endpoints to that era (clientFacingProtocolVersions); lifting the pin needs
// subscriptions/listen here.

// maxSubscribeURIBytes bounds the address a client may subscribe to. It is
// the length of upstream URI whose updates are delivered.
const maxSubscribeURIBytes = 8 << 10

type resourceDispatchKey struct{}

// resourceDispatch marks a request that came through the gate and carries
// the context it was dispatched under.
type resourceDispatch struct{ ctx atomic.Value }

type dispatchContext struct{ context.Context }

// recordResourceDispatch is the before-any hook that fills it in.
func recordResourceDispatch(ctx context.Context) {
	if d, _ := ctx.Value(resourceDispatchKey{}).(*resourceDispatch); d != nil {
		d.ctx.Store(dispatchContext{ctx})
	}
}

// resourceSubscriptionsServed reports whether the request in ctx arrived
// where subscriptions are answered: not on stdio, nor on the remote address.
func resourceSubscriptionsServed(ctx context.Context) bool {
	d, _ := ctx.Value(resourceDispatchKey{}).(*resourceDispatch)
	return d != nil
}

// withResourceSubscriptions puts the subscription methods of an aggregated
// surface in front of its transport.
func (s *Server) withResourceSubscriptions(transport http.Handler) http.Handler {
	p := s.mcpProxy
	if p == nil {
		return transport
	}
	return p.resourceSubscriptions(transport, func() bool { return p.resourceEverExposed(p.server) })
}

// resourceSubscriptions answers the subscription methods in front of next
// while exposed says the instance behind it carries this feature. Everything
// else, and these methods on an instance without it, is next's.
func (p *MCPProxyServer) resourceSubscriptions(next http.Handler, exposed func() bool) http.Handler {
	gate := probeGate(next, isResourceSubscriptionMethod, func(req *nativeSkillsRequest) bool {
		return probeMethod(req) == mcp.MethodPing && exposed()
	}, p.answerResourceSubscription)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Whoever sends a request with a session's id reads what is queued on
		// that session, and updates name its owner's resources: another
		// credential is answered as if the session did not exist. A client
		// that changed its credential initializes again.
		if id := r.Header.Get(mcpserver.HeaderKeySessionID); id != "" && exposed() && p.resourceSessionOfAnother(r.Context(), id) {
			http.Error(w, "Session not found", http.StatusNotFound)
			return
		}
		gate.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), resourceDispatchKey{}, &resourceDispatch{})))
	})
}

func isResourceSubscriptionMethod(method string) bool {
	return method == string(mcp.MethodResourcesSubscribe) || method == string(mcp.MethodResourcesUnsubscribe)
}

func (p *MCPProxyServer) answerResourceSubscription(w http.ResponseWriter, r *http.Request, req *nativeSkillsRequest) {
	writeNativeAnswer(w, req.ID, false, p.resourceSubscriptionAnswer(r.Context(), req))
}

func (p *MCPProxyServer) resourceSubscriptionAnswer(rctx context.Context, req *nativeSkillsRequest) nativeAnswer {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.URI == "" || len(params.URI) > maxSubscribeURIBytes {
		return nativeAnswer{code: mcp.INVALID_PARAMS, msg: "invalid params: uri is missing, malformed or too long"}
	}
	d, _ := rctx.Value(resourceDispatchKey{}).(*resourceDispatch)
	var srv *mcpserver.MCPServer
	dc, ok := d.ctx.Load().(dispatchContext)
	if ok {
		srv = mcpserver.ServerFromContext(dc)
	}
	if srv == nil {
		return nativeAnswer{code: mcp.INTERNAL_ERROR, msg: "the request was not dispatched"}
	}
	// The ping is over and its context may be with it; the client's request
	// is what bounds this one.
	ctx, cancel := context.WithCancel(context.WithoutCancel(dc))
	defer cancel()
	defer context.AfterFunc(rctx, cancel)()

	ok2xx := nativeAnswer{result: map[string]any{}}
	if req.Method == string(mcp.MethodResourcesUnsubscribe) {
		p.unsubscribeResource(ctx, srv, params.URI)
		return ok2xx
	}
	err := p.subscribeResource(ctx, srv, params.URI)
	var notFound *resourceNotFoundError
	switch {
	case err == nil:
		return ok2xx
	case errors.As(err, &notFound):
		return nativeAnswer{code: notFound.code, msg: notFound.msg}
	case errors.Is(err, errSubscriptionUnsupported), errors.Is(err, errSubscriptionLimit), errors.Is(err, errSubscriptionSession):
		return nativeAnswer{code: mcp.INVALID_REQUEST, msg: err.Error()}
	default:
		return nativeAnswer{code: mcp.INTERNAL_ERROR, msg: err.Error()}
	}
}
