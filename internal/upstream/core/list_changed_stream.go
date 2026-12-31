package core

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	proxytransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// GH #1910: lifecycle of the standalone GET stream of a streamable-HTTP
// upstream (the mechanics, and why mcp-go's own listener is not used, are in
// internal/transport/listen_stream.go).
//
// One stream per connection, and only for an upstream whose initialize result
// advertises tools.listChanged, resources.listChanged or resources.subscribe
// (Spec 139 FR-025): any other upstream gets no GET and holds no extra
// connection. Its context derives from the instance's gate, so a
// retirement (server removal) ends it. Disconnect and a reconnect end it and
// release the connection (listenClient), so nothing can start another one for
// that connection afterwards; a session re-initialize replaces it with one on
// the new session, waiting for the old one first, so it never ends with two.
//
// The listener never runs the notification handlers itself: it queues each
// notification for a separate dispatch goroutine and goes back to reading. The
// managed layer holds its own lock across core Disconnect, and its
// tools/prompts-changed callbacks take that lock, so a stop that waited on a
// dispatch could block on its own caller until the stop timeout. A stop waits
// only for the reader; the dispatcher exits on the same context, once any
// handler call already under way returns.

// listChangedStream is one running listener.
type listChangedStream struct {
	cancel context.CancelFunc
	done   chan struct{} // closed once the reader goroutine has exited
	// readerDone is closed when the reader's run returned: the dispatcher
	// then dispatches what is still queued, unless the stream is torn down.
	readerDone chan struct{}
	// drainCtx bounds the dispatcher: the reader's own context (ctx) ends
	// with the reader, the dispatcher may still be draining after that, and
	// a teardown (stop) ends both. The stream stays registered in c.listen
	// until the dispatcher exits, so a teardown always finds it.
	drainCtx    context.Context
	drainCancel context.CancelFunc
	run         func(context.Context) proxytransport.ListenEnd
	ctx         context.Context
	queue       *notificationQueue
	// stamp is the connection and upstream session generation this stream
	// was opened on: every notification it reads carries it (Spec 139 FR-025).
	stamp notificationStamp
}

// stop tears the stream down: the reader, any reply work and the
// dispatcher's drain. It never waits.
func (s *listChangedStream) stop() {
	s.cancel()
	if s.drainCancel != nil {
		s.drainCancel()
	}
}

// notificationStamp is where an upstream notification arrived: the mcp-go
// client of the connection and the upstream session generation (an in-place
// re-initialize keeps the connection and advances the generation).
type notificationStamp struct {
	cl  *client.Client
	gen uint64
}

// listChangedStreamStopTimeout bounds how long a stop waits for the listener
// goroutine (it only has to see its context cancelled).
const listChangedStreamStopTimeout = 5 * time.Second

// maxQueuedNotificationMethods bounds the dispatch queue: notifications are
// coalesced per method, so it holds at most this many distinct methods.
const maxQueuedNotificationMethods = 8

// Bounds of the queued notifications/resources/updated: how many different
// URIs wait at once, and how long one may be. Past either the update is
// dropped, so an upstream that floods harms only its own subscribers.
const (
	maxQueuedResourceUpdates  = 1024
	maxResourceUpdateURIBytes = 8 << 10
)

// notificationQueue hands the listener's notifications to the dispatch
// goroutine without blocking the listener. A notification whose method is
// already queued is coalesced into it: a list_changed notification carries no
// payload, and one re-list answers any number of them. A resources/updated is
// coalesced only with one for the same URI (Spec 139 FR-025).
type notificationQueue struct {
	mu      sync.Mutex
	pending []mcp.JSONRPCNotification
	updated map[string]struct{} // URIs of the queued resources/updated
	wake    chan struct{}
}

func newNotificationQueue() *notificationQueue {
	return &notificationQueue{wake: make(chan struct{}, 1)}
}

// push queues n. It never blocks. Only the methods the dispatcher acts
// on are queued, so notifications it would ignore (logging, progress,
// ...) can never fill the queue and crowd out a list_changed one.
func (q *notificationQueue) push(n mcp.JSONRPCNotification) {
	if !dispatchedNotification(n.Method) {
		return
	}
	q.mu.Lock()
	if q.admitLocked(n) {
		if n.Method == mcp.MethodNotificationResourceUpdated {
			// Only the URI is kept: whatever else the upstream attached
			// (_meta) is not bounded by the queue's limits.
			n = mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Notification: mcp.Notification{Method: n.Method,
				Params: mcp.NotificationParams{AdditionalFields: map[string]any{"uri": updatedResourceURI(n)}}}}
		}
		q.pending = append(q.pending, n)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// admitLocked reports whether n is to be queued: it is not queued yet, and
// there is room for its kind.
func (q *notificationQueue) admitLocked(n mcp.JSONRPCNotification) bool {
	if n.Method == mcp.MethodNotificationResourceUpdated {
		uri := updatedResourceURI(n)
		if _, queued := q.updated[uri]; uri == "" || queued || len(q.updated) >= maxQueuedResourceUpdates {
			return false
		}
		if q.updated == nil {
			q.updated = map[string]struct{}{}
		}
		q.updated[uri] = struct{}{}
		return true
	}
	for _, p := range q.pending {
		if p.Method == n.Method {
			return false
		}
	}
	return len(q.pending)-len(q.updated) < maxQueuedNotificationMethods
}

// dispatchedNotification reports whether dispatchNotification acts on method.
func dispatchedNotification(method string) bool {
	switch method {
	case string(mcp.MethodNotificationToolsListChanged), string(mcp.MethodNotificationPromptsListChanged),
		string(mcp.MethodNotificationResourcesListChanged), mcp.MethodNotificationResourceUpdated:
		return true
	default:
		return false
	}
}

// take removes and returns everything queued, oldest first.
func (q *notificationQueue) take() []mcp.JSONRPCNotification {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.pending
	q.pending, q.updated = nil, nil
	return out
}

// listChangedStreamOptions is a test seam for the backoff timings.
var listChangedStreamOptions = proxytransport.ListenStreamOptions{}

// advertisesToolsListChanged reports whether initialize said the server sends
// notifications/tools/list_changed.
func advertisesToolsListChanged(info *mcp.InitializeResult) bool {
	return info != nil && info.Capabilities.Tools != nil && info.Capabilities.Tools.ListChanged
}

// wantsListenStream reports whether initialize announced anything the
// standalone GET stream carries: tool list changes, or resource list changes
// or subscriptions (Spec 139 FR-025). The stream is opened whatever the
// aggregate_upstream_resources switch says, so switching it on at runtime
// needs no reconnect; the runtime drops resource notifications while it is off.
func wantsListenStream(info *mcp.InitializeResult) bool {
	if advertisesToolsListChanged(info) {
		return true
	}
	return info != nil && info.Capabilities.Resources != nil &&
		(info.Capabilities.Resources.ListChanged || info.Capabilities.Resources.Subscribe)
}

// startListChangedStream claims the connection cl just established (info is
// its initialize result) and starts its GET stream when it is a streamable-HTTP
// transport whose upstream advertises tools.listChanged.
//
// Connect calls it with c.mu held, so it neither takes c.mu nor waits for a
// previous listener (whose notification dispatch takes c.mu.RLock); there is
// normally none, the reconnect path having stopped it.
func (c *Client) startListChangedStream(cl *client.Client, info *mcp.InitializeResult) {
	s := c.newListChangedStream(cl, info)
	c.listenMu.Lock()
	old := c.listen
	c.listenClient = cl
	c.listen = s
	c.listenMu.Unlock()
	if old != nil {
		old.stop()
	}
	c.runListChangedStream(s)
}

// restartListChangedStream moves the GET stream of cl to the session a
// re-initialize just established (info is its initialize result), or drops it
// if the upstream no longer advertises tools.listChanged. It does nothing once
// cl's connection was released by Disconnect or a reconnect. The previous
// listener has exited before the new one sends anything. Must not be called
// with c.mu held.
func (c *Client) restartListChangedStream(cl *client.Client, info *mcp.InitializeResult) {
	s := c.newListChangedStream(cl, info)
	c.listenMu.Lock()
	if cl == nil || c.listenClient != cl {
		c.listenMu.Unlock()
		if s != nil {
			s.stop()
		}
		return
	}
	old := c.listen
	c.listen = s
	c.listenMu.Unlock()
	c.awaitListChangedStream(old)
	c.runListChangedStream(s)
}

// stopListChangedStream ends the running listener and releases the connection,
// so a racing re-initialize cannot start another one for it. With wait it
// returns once the listener goroutine has exited (bounded); callers holding
// c.mu must pass false.
func (c *Client) stopListChangedStream(wait bool) {
	c.listenMu.Lock()
	s := c.listen
	c.listen = nil
	c.listenClient = nil
	c.listenMu.Unlock()
	if s == nil {
		return
	}
	if wait {
		c.awaitListChangedStream(s)
	} else {
		s.stop()
	}
}

// endListChangedStream ends cl's running listener but keeps the connection
// claimed: a failed re-initialize leaves the next one free to restart it. It
// does nothing once cl's connection was released, so a late failure on an old
// connection cannot end the stream of the connection that replaced it.
func (c *Client) endListChangedStream(cl *client.Client) {
	c.listenMu.Lock()
	if cl == nil || c.listenClient != cl {
		c.listenMu.Unlock()
		return
	}
	s := c.listen
	c.listen = nil
	c.listenMu.Unlock()
	c.awaitListChangedStream(s)
}

// newListChangedStream builds the listener for cl, or returns nil when cl
// should have none. It does not start it.
func (c *Client) newListChangedStream(cl *client.Client, info *mcp.InitializeResult) *listChangedStream {
	sh, ok := innerTransport(cl).(*transport.StreamableHTTP)
	if !ok || !wantsListenStream(info) {
		return nil
	}
	cfg := c.httpTransportConfig(c.config, nil)
	// The stream authenticates like the transport it belongs to: the OAuth
	// bearer comes from sh itself; static headers ride along except on the
	// no-auth strategy, which connected without them.
	if c.AuthStrategy() == "no-auth" {
		cfg.Headers = nil
	}
	queue := newNotificationQueue()
	opts := listChangedStreamOptions
	opts.ProtocolVersion = info.ProtocolVersion
	opts.Logger = c.logger
	opts.OnNotification = func(n mcp.JSONRPCNotification) { c.onStreamNotification(cl, queue, n) }
	// A resource change sent while no stream was open (before the first one
	// or between two) is not replayed: every stream that opens asks for one
	// rebuild itself (queued, so it carries this stream's stamp and is
	// coalesced; the runtime debounces it and drops it while the feature is
	// off).
	// info is non-nil here: wantsListenStream refused a nil one.
	if info.Capabilities.Resources != nil && info.Capabilities.Resources.ListChanged {
		opts.OnOpen = func() {
			queue.push(mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION,
				Notification: mcp.Notification{Method: string(mcp.MethodNotificationResourcesListChanged)}})
		}
	}
	if len(c.relayFeatures()) > 0 {
		opts.OnRequest = c.relayHandler().Answer
	}
	ls := cfg.NewListenStream(sh, opts)

	ctx, cancel := context.WithCancel(c.Gate().Context())
	// The generation is read now: a connect builds the stream for the session
	// it just initialized, a re-initialize after advancing the generation.
	stamp := notificationStamp{cl: cl, gen: c.sessionGen.Load()}
	drainCtx, drainCancel := context.WithCancel(c.Gate().Context())
	return &listChangedStream{cancel: cancel, done: make(chan struct{}), readerDone: make(chan struct{}),
		drainCtx: drainCtx, drainCancel: drainCancel,
		run: ls.Run, ctx: ctx, queue: queue, stamp: stamp}
}

// onStreamNotification handles one notification from the standalone GET
// stream of cl's connection.
func (c *Client) onStreamNotification(cl *client.Client, queue *notificationQueue, n mcp.JSONRPCNotification) {
	// Not through the queue: it coalesces per method, and each completion
	// is for a different elicitation. Neither handler blocks.
	if n.Method == string(mcp.MethodNotificationElicitationComplete) {
		c.elicitationComplete(n)
		return
	}
	// GH #1967: an upstream whose server library hands one session's
	// notifications to whichever stream reads first (mcp-go does) sends a
	// call's progress here too. Each carries its call's own token, so it
	// must not be coalesced either; Dispatch never blocks.
	if n.Method == string(mcp.MethodNotificationProgress) {
		c.progress.Dispatch(n)
		return
	}
	// GH #1968: log messages are not tied to a request and may arrive on
	// the GET stream; each is its own event, never coalesced.
	if n.Method == string(mcp.MethodNotificationMessage) {
		c.dispatchLog(cl, n)
		return
	}
	queue.push(n)
}

// runListChangedStream starts s's goroutine. A nil s is a no-op.
func (c *Client) runListChangedStream(s *listChangedStream) {
	if s == nil {
		return
	}
	serverName := c.config.Name
	c.logger.Debug("Opening the upstream's standalone GET stream for list changes",
		zap.String("server", serverName))
	go c.dispatchListChangedNotifications(s)
	go func() {
		defer close(s.done)
		end := s.run(s.ctx)
		// The reader's context (and any reply work under it) ends with the
		// reader; what it queued before is still dispatched, under the drain
		// context a teardown ends (dispatchListChangedNotifications).
		s.cancel()
		close(s.readerDone)
		switch end.Reason {
		case proxytransport.ListenUnsupported:
			c.logger.Info("Upstream does not serve the standalone GET stream; tool changes are picked up by the discovery poll",
				zap.String("server", serverName), zap.Int("status", end.Status), zap.String("detail", end.Detail))
		case proxytransport.ListenSessionTerminated:
			c.logger.Debug("Upstream GET stream: session not found; a session re-initialize or reconnect re-opens it",
				zap.String("server", serverName))
		}
	}()
}

// dispatchListChangedNotifications runs the handlers for what s's listener
// queued, until s's context ends or, once the reader ended on its own, the
// queue is drained. Nothing waits for it (see the file comment). Every entry
// carries the stream's stamp, so one from a session that was replaced
// meanwhile is dropped rather than dispatched.
func (c *Client) dispatchListChangedNotifications(s *listChangedStream) {
	dctx := s.drainCtx
	if dctx == nil {
		dctx = s.ctx
	}
	defer func() {
		if s.drainCancel != nil {
			s.drainCancel()
		}
		c.listenMu.Lock()
		if c.listen == s {
			c.listen = nil
		}
		c.listenMu.Unlock()
	}()
	drain := func() bool {
		for _, n := range s.queue.take() {
			if dctx.Err() != nil {
				return false
			}
			c.dispatchStampedNotification(n, s.stamp)
		}
		return true
	}
	for {
		select {
		case <-dctx.Done():
			return
		case <-s.queue.wake:
			if !drain() {
				return
			}
		case <-s.readerDone:
			drain()
			return
		}
	}
}

// awaitListChangedStream cancels s and waits (bounded) for its goroutine.
func (c *Client) awaitListChangedStream(s *listChangedStream) {
	if s == nil {
		return
	}
	s.stop()
	select {
	case <-s.done:
	case <-time.After(listChangedStreamStopTimeout):
		c.logger.Warn("Upstream GET stream listener did not stop in time",
			zap.String("server", c.config.Name))
	}
}

// listChangedStreamRunning reports whether a listener is running (tests).
func (c *Client) listChangedStreamRunning() bool {
	c.listenMu.Lock()
	defer c.listenMu.Unlock()
	return c.listen != nil
}
