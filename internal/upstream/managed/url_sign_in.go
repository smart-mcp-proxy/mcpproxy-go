package managed

import (
	"context"
	"errors"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// urlSignIn is a sign-in an upstream asked for with the MCP 2025-11-25
// URLElicitationRequiredError (-32042): its request cannot be processed until
// the user opens url. It is how a server, stdio included, says "the user must
// sign in" while it keeps running (MCP authorization does not apply to stdio).
type urlSignIn struct {
	id, url, message string
	// fromList: tools/list was refused, so a tools/list can tell when the
	// sign-in is done. A tools/call refusal is lifted only by a call.
	fromList bool
}

// signInRecheck is how often, and for how long, tools are listed again after
// the user opened a sign-in that tools/list was refused for.
var (
	signInRecheckEvery = 5 * time.Second
	signInRecheckFor   = 10 * time.Minute
)

// signInFrom returns the first URL-mode elicitation with an http(s) URL in a
// URLElicitationRequiredError, or nil.
func signInFrom(err error, fromList bool) *urlSignIn {
	var e mcp.URLElicitationRequiredError
	if !errors.As(err, &e) {
		return nil
	}
	for _, el := range e.Elicitations {
		if el.Mode == mcp.ElicitationModeURL && core.IsSignInURL(el.URL) {
			return &urlSignIn{id: el.ElicitationID, url: el.URL, message: el.Message, fromList: fromList}
		}
	}
	return nil
}

// recordURLSignIn remembers the sign-in a refused tools/list or tools/call
// asked for. Other errors leave the record alone.
func (mc *Client) recordURLSignIn(err error, fromList bool) {
	s := signInFrom(err, fromList)
	if s == nil {
		return
	}
	if prev := mc.urlSignIn.Swap(s); prev == nil || prev.url != s.url {
		mc.logger.Info("Upstream requires the user to sign in (URL elicitation)",
			zap.String("server", mc.GetConfig().Name),
			zap.Bool("tools_list", fromList))
	}
}

// clearURLSignIn forgets the sign-in after a request it blocked succeeded: a
// tool call lifts any, a tools/list only one tools/list was refused for.
func (mc *Client) clearURLSignIn(byList bool) {
	if s := mc.urlSignIn.Load(); s != nil && (!byList || s.fromList) && mc.urlSignIn.CompareAndSwap(s, nil) {
		mc.logger.Info("Upstream sign-in completed", zap.String("server", mc.GetConfig().Name))
	}
}

// elicitationCompleted handles notifications/elicitation/complete: when it
// names the pending sign-in, the sign-in is done and the tools are listed
// again (a tools/list refused before the sign-in left none).
func (mc *Client) elicitationCompleted(id string) {
	s := mc.urlSignIn.Load()
	if s == nil || s.id != id || !mc.urlSignIn.CompareAndSwap(s, nil) {
		return
	}
	mc.logger.Info("Upstream reported its sign-in complete", zap.String("server", mc.GetConfig().Name))
	if s.fromList {
		mc.scheduleToolRefresh()
	}
}

// PendingURLSignIn returns the sign-in URL and message of a pending upstream
// sign-in; url is "" when there is none.
func (mc *Client) PendingURLSignIn() (url, message string) {
	if s := mc.urlSignIn.Load(); s != nil {
		return s.url, s.message
	}
	return "", ""
}

// StartURLSignIn opens the pending sign-in URL in the browser. ok is false
// when no sign-in is pending. When tools/list was refused, the tools are
// listed again every few seconds until it succeeds, for a while, so the
// server comes up once the user has signed in.
func (mc *Client) StartURLSignIn() (result *core.OAuthStartResult, ok bool) {
	s := mc.urlSignIn.Load()
	if s == nil {
		return nil, false
	}
	result = &core.OAuthStartResult{AuthURL: s.url, BrowserOpened: true}
	if err := mc.coreClient.OpenSignInURL(s.url); err != nil {
		result.BrowserOpened = false
		result.BrowserError = err.Error()
	}
	if s.fromList && mc.signInRecheck.CompareAndSwap(false, true) {
		go mc.recheckSignIn(s)
	}
	return result, true
}

// recheckSignIn lists the tools again until sign-in s is no longer pending
// or signInRecheckFor has passed.
func (mc *Client) recheckSignIn(s *urlSignIn) {
	defer mc.signInRecheck.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), signInRecheckFor)
	defer cancel()
	tick := time.NewTicker(signInRecheckEvery)
	defer tick.Stop()
	for mc.urlSignIn.Load() == s && !mc.retired.Load() {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		mc.mu.RLock()
		cb := mc.toolDiscoveryCallback
		mc.mu.RUnlock()
		if cb == nil || !mc.IsConnected() {
			continue
		}
		listCtx, cancelList := context.WithTimeout(ctx, 30*time.Second)
		_ = cb(listCtx, mc.GetConfig().Name)
		cancelList()
	}
}
