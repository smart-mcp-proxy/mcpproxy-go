package managed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// urlSignIn is a sign-in an upstream asked for with the MCP 2025-11-25
// URLElicitationRequiredError (-32042): its requests cannot be processed until
// the user opens url. It is how a server, stdio included, says "the user must
// sign in" while it keeps running (MCP authorization does not apply to stdio).
// Guarded by Client.signInMu.
type urlSignIn struct {
	url, message string
	// ids are the elicitation ids the server used since the sign-in became
	// pending (some servers mint one per error); a completion for any of them
	// ends it. At most maxSignInIDs, newest last.
	ids []string
	// listRefused: tools/list was refused, so a tools/list success ends it.
	listRefused bool
	// tools were refused by tools/call; each one's success removes it.
	tools []string
}

const (
	maxSignInIDs     = 8
	maxSignInTools   = 32
	maxSignInMessage = 300 // runes of the server's message kept for display
)

// signInRecheck is how often, and for how long, tools are listed again after
// the user opened a sign-in that tools/list was refused for.
var (
	signInRecheckEvery = 5 * time.Second
	signInRecheckFor   = 10 * time.Minute
)

// firstURLElicitation returns the first URL-mode elicitation with an
// openable URL in a URLElicitationRequiredError.
func firstURLElicitation(err error) (mcp.ElicitationParams, bool) {
	var e mcp.URLElicitationRequiredError
	if !errors.As(err, &e) {
		return mcp.ElicitationParams{}, false
	}
	for _, el := range e.Elicitations {
		if el.Mode == mcp.ElicitationModeURL && core.IsSignInURL(el.URL) {
			return el, true
		}
	}
	return mcp.ElicitationParams{}, false
}

// displayMessage makes the server's message safe to show: control and format
// characters (terminal escapes, bidi overrides) and runs of white space become
// one space, and it is cut to maxSignInMessage runes.
func displayMessage(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if r := []rune(strings.TrimSpace(s)); len(r) > maxSignInMessage {
		return string(r[:maxSignInMessage]) + "…"
	}
	return strings.TrimSpace(s)
}

func appendCapped(list []string, v string, limit int) []string {
	if v == "" || slices.Contains(list, v) {
		return list
	}
	list = append(list, v)
	if len(list) > limit {
		list = list[len(list)-limit:]
	}
	return list
}

// recordURLSignIn remembers the sign-in a refused request asked for. tool is
// the refused tool, "" for tools/list. Other errors change nothing.
func (mc *Client) recordURLSignIn(err error, tool string) {
	el, ok := firstURLElicitation(err)
	if !ok {
		return
	}
	mc.signInMu.Lock()
	s := mc.signIn
	isNew := s == nil || s.url != el.URL
	if s == nil {
		s = &urlSignIn{}
		mc.signIn = s
	}
	s.url, s.message = el.URL, displayMessage(el.Message)
	s.ids = appendCapped(s.ids, el.ElicitationID, maxSignInIDs)
	if tool == "" {
		s.listRefused = true
	} else {
		s.tools = appendCapped(s.tools, tool, maxSignInTools)
	}
	mc.signInMu.Unlock()
	if isNew {
		mc.logger.Info("Upstream requires the user to sign in (URL elicitation)",
			zap.String("server", mc.GetConfig().Name),
			zap.String("refused", cmp.Or(tool, "tools/list")))
	}
}

// signInSucceeded records that a request the sign-in may have blocked worked:
// tool is the tool that succeeded, "" for tools/list. The sign-in ends when
// neither tools/list nor any refused tool is still refused.
func (mc *Client) signInSucceeded(tool string) {
	mc.signInMu.Lock()
	s := mc.signIn
	if s == nil {
		mc.signInMu.Unlock()
		return
	}
	if tool == "" {
		s.listRefused = false
	} else {
		s.tools = slices.DeleteFunc(s.tools, func(t string) bool { return t == tool })
	}
	done := !s.listRefused && len(s.tools) == 0
	if done {
		mc.signIn = nil
	}
	mc.signInMu.Unlock()
	if done {
		mc.logger.Info("Upstream sign-in completed", zap.String("server", mc.GetConfig().Name))
	}
}

// resetURLSignIn forgets any pending sign-in (a new connection).
func (mc *Client) resetURLSignIn() {
	mc.signInMu.Lock()
	mc.signIn = nil
	mc.signInMu.Unlock()
}

// elicitationCompleted handles notifications/elicitation/complete: when it
// names one of the pending sign-in's elicitations, the sign-in is done and,
// if tools/list was refused, the tools are listed again.
func (mc *Client) elicitationCompleted(id string) {
	mc.signInMu.Lock()
	s := mc.signIn
	if s == nil || !slices.Contains(s.ids, id) {
		mc.signInMu.Unlock()
		return
	}
	mc.signIn = nil
	relist := s.listRefused
	mc.signInMu.Unlock()
	mc.logger.Info("Upstream reported its sign-in complete", zap.String("server", mc.GetConfig().Name))
	if relist {
		mc.refreshTools("sign-in completed")
	}
}

// PendingURLSignIn returns the sign-in URL and the server's message (made
// safe to display) of a pending upstream sign-in; url is "" when none is.
func (mc *Client) PendingURLSignIn() (url, message string) {
	mc.signInMu.Lock()
	defer mc.signInMu.Unlock()
	if mc.signIn == nil {
		return "", ""
	}
	return mc.signIn.url, mc.signIn.message
}

// listSignInPending reports whether a sign-in that tools/list was refused for
// is pending.
func (mc *Client) listSignInPending() bool {
	mc.signInMu.Lock()
	defer mc.signInMu.Unlock()
	return mc.signIn != nil && mc.signIn.listRefused
}

// StartURLSignIn opens the pending sign-in URL in the browser. ok is false
// when no sign-in is pending. confirmedURL must be the pending URL, which the
// caller showed the user (the MCP elicitation spec requires the full URL be
// shown before it is opened); otherwise nothing opens and the error (wrapping
// core.ErrSignInNotConfirmed) names the URL. When tools/list was refused, the tools
// are listed again every few seconds until it succeeds, for a while, so the
// server comes up once the user has signed in.
func (mc *Client) StartURLSignIn(confirmedURL string) (result *core.OAuthStartResult, ok bool, err error) {
	url, _ := mc.PendingURLSignIn()
	if url == "" {
		return nil, false, nil
	}
	if confirmedURL != url {
		return nil, true, fmt.Errorf("%w: %s asks you to sign in at %s", core.ErrSignInNotConfirmed, mc.GetConfig().Name, url)
	}
	result = &core.OAuthStartResult{AuthURL: url, BrowserOpened: true}
	if err := mc.coreClient.OpenSignInURL(url); err != nil {
		result.BrowserOpened = false
		result.BrowserError = err.Error()
	}
	if mc.listSignInPending() && mc.signInRecheck.CompareAndSwap(false, true) {
		go mc.recheckSignIn()
	}
	return result, true, nil
}

// recheckSignIn lists the tools again while a sign-in tools/list was refused
// for is pending, for at most signInRecheckFor.
func (mc *Client) recheckSignIn() {
	defer mc.signInRecheck.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), signInRecheckFor)
	defer cancel()
	tick := time.NewTicker(signInRecheckEvery)
	defer tick.Stop()
	for mc.listSignInPending() && !mc.retired.Load() {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !mc.IsConnected() {
			continue
		}
		mc.mu.RLock()
		cb := mc.toolDiscoveryCallback
		mc.mu.RUnlock()
		if cb == nil {
			return
		}
		listCtx, cancelList := context.WithTimeout(ctx, 30*time.Second)
		_ = cb(listCtx, mc.GetConfig().Name) // a refusal is recorded by listTools
		cancelList()
	}
}
