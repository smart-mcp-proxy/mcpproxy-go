package managed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// urlSignIn is a sign-in an upstream asked for with the MCP 2025-11-25
// URLElicitationRequiredError (-32042): its requests cannot be processed until
// the user opens the pages it names. It is how a server, stdio included, says
// "the user must sign in" while it keeps running (MCP authorization does not
// apply to stdio). Guarded by Client.signInMu.
type urlSignIn struct {
	// pages are the pages the refusals named, in order. The first one not
	// done is the one shown and opened. At most maxSignInPages.
	pages []*signInPage
	// listRefused: tools/list was refused, so a tools/list success ends it.
	listRefused bool
	// tools were refused by tools/call; each one's success removes it.
	tools []string
	// toolRefusals counts tools/call refusals, so the drop after an opened
	// sign-in (dropToolsAfter) leaves a newer refusal alone.
	toolRefusals int
}

// signInPage is one URL elicitation of a sign-in. The server may mint a new
// elicitation id for the same page on every refusal; a completion for any of
// them completes the page.
type signInPage struct {
	url, message string
	ids          []string // newest last, at most maxSignInIDs
	done         bool
}

const (
	maxSignInPages   = 8
	maxSignInIDs     = 8
	maxSignInTools   = 32
	maxSignInMessage = 300 // runes of the server's message kept for display
)

var (
	// signInRecheckEvery and signInRecheckFor: how often, and for how long,
	// tools are listed again after the user opened a sign-in that tools/list
	// was refused for.
	signInRecheckEvery = 5 * time.Second
	signInRecheckFor   = 10 * time.Minute
	// dropToolsAfter: once the user opened the page, refused tools stop
	// holding the sign-in after this long. A tools/call cannot be probed
	// (it needs arguments and may have effects), so without a completion
	// notification only the next call would tell; if it is refused again
	// the sign-in comes back.
	dropToolsAfter = time.Minute
)

// urlElicitations returns the URL-mode elicitations with an openable URL in
// a URLElicitationRequiredError.
func urlElicitations(err error) []mcp.ElicitationParams {
	var e mcp.URLElicitationRequiredError
	if !errors.As(err, &e) {
		return nil
	}
	var out []mcp.ElicitationParams
	for _, el := range e.Elicitations {
		if el.Mode == mcp.ElicitationModeURL && core.IsSignInURL(el.URL) {
			out = append(out, el)
		}
	}
	return out
}

// displayMessage makes the server's message safe to show: control and format
// characters (terminal escapes, bidi overrides) and runs of white space become
// one space, and it is cut to maxSignInMessage runes.
func displayMessage(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if r := []rune(s); len(r) > maxSignInMessage {
		return string(r[:maxSignInMessage]) + "…"
	}
	return s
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

// shown is the page a pending sign-in shows and opens, nil when none.
func (s *urlSignIn) shown() *signInPage {
	if s == nil {
		return nil
	}
	for _, p := range s.pages {
		if !p.done {
			return p
		}
	}
	return nil
}

func (s *urlSignIn) shownURL() string {
	if p := s.shown(); p != nil {
		return p.url
	}
	return ""
}

// SetSignInChangedCallback sets the callback told when the page a server's
// sign-in shows appears, changes or goes away (health has no state event for
// it). It is called outside the client's locks.
func (mc *Client) SetSignInChangedCallback(cb func()) {
	mc.signInMu.Lock()
	mc.onSignInChanged = cb
	mc.signInMu.Unlock()
}

// updateSignIn changes the sign-in record under its lock and tells the
// callback when the page shown changed.
func (mc *Client) updateSignIn(change func()) {
	mc.signInMu.Lock()
	before := mc.signIn.shownURL()
	change()
	after := mc.signIn.shownURL()
	cb := mc.onSignInChanged
	mc.signInMu.Unlock()
	if before == after {
		return
	}
	name := mc.GetConfig().Name
	if after != "" {
		mc.logger.Info("Upstream requires the user to sign in (URL elicitation)", zap.String("server", name))
	} else {
		mc.logger.Info("Upstream sign-in no longer pending", zap.String("server", name))
	}
	if cb != nil {
		cb()
	}
}

// recordURLSignIn remembers the sign-in a refused request asked for. tool is
// the refused tool, "" for tools/list. Other errors change nothing.
func (mc *Client) recordURLSignIn(err error, tool string) {
	els := urlElicitations(err)
	if len(els) == 0 {
		return
	}
	mc.logger.Debug("Request refused until the user signs in",
		zap.String("server", mc.GetConfig().Name), zap.String("refused", cmp.Or(tool, "tools/list")))
	mc.updateSignIn(func() {
		s := mc.signIn
		if s == nil {
			s = &urlSignIn{}
			mc.signIn = s
		}
		for _, el := range els {
			i := slices.IndexFunc(s.pages, func(p *signInPage) bool { return p.url == el.URL })
			if i < 0 {
				s.pages = append(s.pages, &signInPage{url: el.URL})
				if len(s.pages) > maxSignInPages {
					s.pages = s.pages[1:]
				}
				i = len(s.pages) - 1
			}
			p := s.pages[i]
			p.message = displayMessage(el.Message)
			p.ids = appendCapped(p.ids, el.ElicitationID, maxSignInIDs)
			p.done = false // refused again: not done after all
		}
		// The latest refusal says what is still needed: a page it does not
		// name was finished (servers need not send a completion), so it must
		// not stay in front of the ones it does name.
		for _, p := range s.pages {
			if !slices.ContainsFunc(els, func(el mcp.ElicitationParams) bool { return el.URL == p.url }) {
				p.done = true
			}
		}
		if tool == "" {
			s.listRefused = true
		} else {
			s.tools = appendCapped(s.tools, tool, maxSignInTools)
			s.toolRefusals++
		}
	})
}

// endIfUnblocked drops the record once nothing it blocked is refused.
func (mc *Client) endIfUnblocked() {
	if s := mc.signIn; s != nil && !s.listRefused && len(s.tools) == 0 {
		mc.signIn = nil
	}
}

// toolSucceeded records that tool worked: it no longer holds the sign-in.
func (mc *Client) toolSucceeded(tool string) {
	mc.updateSignIn(func() {
		if s := mc.signIn; s != nil {
			s.tools = slices.DeleteFunc(s.tools, func(t string) bool { return t == tool })
			mc.endIfUnblocked()
		}
	})
}

// listSucceeded records that tools/list worked; refused tools it no longer
// lists stop holding the sign-in too.
func (mc *Client) listSucceeded(tools []*config.ToolMetadata) {
	mc.updateSignIn(func() {
		s := mc.signIn
		if s == nil {
			return
		}
		s.listRefused = false
		s.tools = slices.DeleteFunc(s.tools, func(t string) bool {
			return !slices.ContainsFunc(tools, func(m *config.ToolMetadata) bool { return m != nil && m.Name == t })
		})
		mc.endIfUnblocked()
	})
}

// resetURLSignIn forgets any pending sign-in (a new connection, a disconnect).
func (mc *Client) resetURLSignIn() {
	mc.updateSignIn(func() { mc.signIn = nil })
}

// elicitationCompleted handles notifications/elicitation/complete: the page
// with that elicitation id is done. When every page is, the sign-in is over
// and, if tools/list was refused, the tools are listed again.
func (mc *Client) elicitationCompleted(id string) {
	relist := false
	mc.updateSignIn(func() {
		s := mc.signIn
		if s == nil {
			return
		}
		for _, p := range s.pages {
			if slices.Contains(p.ids, id) {
				p.done = true
			}
		}
		if s.shown() == nil {
			relist = s.listRefused
			mc.signIn = nil
		}
	})
	if relist {
		mc.refreshTools("sign-in completed")
	}
}

// PendingURLSignIn returns the page a pending upstream sign-in asks the user
// to open and the server's message (made safe to display); url is "" when
// none is. Only a connected server whose own MCP authorization is fine has
// one: a disconnected or OAuth-refused server signs in through OAuth first.
func (mc *Client) PendingURLSignIn() (url, message string) {
	if !mc.IsConnected() || mc.oauthCallRequired.Load() {
		return "", ""
	}
	mc.signInMu.Lock()
	defer mc.signInMu.Unlock()
	if p := mc.signIn.shown(); p != nil {
		return p.url, p.message
	}
	return "", ""
}

// listSignInPending reports whether a sign-in that tools/list was refused for
// is pending.
func (mc *Client) listSignInPending() bool {
	mc.signInMu.Lock()
	defer mc.signInMu.Unlock()
	return mc.signIn != nil && mc.signIn.listRefused
}

// StartURLSignIn opens the pending sign-in page in the browser. ok is false
// when no sign-in is pending. confirmedURL must be the pending URL, which the
// caller showed the user (the MCP elicitation spec requires the full URL be
// shown before it is opened); otherwise nothing opens and the error (wrapping
// core.ErrSignInNotConfirmed) names the URL. When tools/list was refused, the
// tools are listed again every few seconds until it succeeds, for a while, so
// the server comes up once the user has signed in; refused tools stop holding
// the sign-in after dropToolsAfter.
func (mc *Client) StartURLSignIn(confirmedURL string) (result *core.OAuthStartResult, ok bool, err error) {
	return mc.StartURLSignInWithOptions(confirmedURL, core.LoginOptions{})
}

// StartURLSignInWithOptions is StartURLSignIn for one login's options: with
// NoBrowser the page is not opened, only returned (GH #2282); the sign-in is
// otherwise started the same way.
func (mc *Client) StartURLSignInWithOptions(confirmedURL string, opts core.LoginOptions) (result *core.OAuthStartResult, ok bool, err error) {
	url, _ := mc.PendingURLSignIn()
	if url == "" {
		return nil, false, nil
	}
	if confirmedURL != url {
		return nil, true, fmt.Errorf("%w: %s asks you to sign in at %s", core.ErrSignInNotConfirmed, mc.GetConfig().Name, url)
	}
	result = &core.OAuthStartResult{AuthURL: url, BrowserOpened: true}
	if err := mc.coreClient.OpenSignInURLWithOptions(url, opts); err != nil {
		result.BrowserOpened = false
		result.BrowserError = err.Error()
	}
	if mc.listSignInPending() && mc.signInRecheck.CompareAndSwap(false, true) {
		go mc.recheckSignIn()
	}
	mc.signInMu.Lock()
	s := mc.signIn
	seen := 0
	if s != nil {
		seen = s.toolRefusals
	}
	mc.signInMu.Unlock()
	if s != nil {
		time.AfterFunc(dropToolsAfter, func() {
			mc.updateSignIn(func() {
				if mc.signIn == s && s.toolRefusals == seen {
					s.tools = nil
					mc.endIfUnblocked()
				}
			})
		})
	}
	return result, true, nil
}

// signInsInProgress holds the name of each server whose sign-in the user
// started and whose tools recheckSignIn lists again until it completes.
var signInsInProgress sync.Map

// URLSignInInProgress reports whether the user started name's URL sign-in and
// the server has not let its tools through yet (for at most signInRecheckFor).
// Lock-free: the supervisor asks it, under its own lock, to keep a quarantined
// server's inspection exemption while the user signs in, as for OAuth.
func URLSignInInProgress(name string) bool {
	_, ok := signInsInProgress.Load(name)
	return ok
}

// recheckSignIn lists the tools again while a sign-in tools/list was refused
// for is pending, for at most signInRecheckFor, and has the tools re-indexed
// once the list goes through.
func (mc *Client) recheckSignIn() {
	defer mc.signInRecheck.Store(false)
	name := mc.GetConfig().Name
	signInsInProgress.Store(name, mc)
	defer signInsInProgress.CompareAndDelete(name, mc)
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
		listCtx, cancelList := context.WithTimeout(ctx, 30*time.Second)
		_, err := mc.ListTools(listCtx) // a refusal is recorded by the list itself
		cancelList()
		if err == nil {
			mc.refreshTools("sign-in completed")
			return
		}
	}
}
