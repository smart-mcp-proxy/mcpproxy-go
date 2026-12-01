package stdiobridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Limits and timeouts (FR-007, FR-015).
const (
	maxHeldMessages      = 256
	maxHeldBytes         = 64 << 20
	maxInflightPOSTs     = 32
	maxControlPOSTs      = 32
	maxServerRequests    = 1024
	maxReservedIDs       = 4096
	maxProgressToken     = 1024
	handshakeTimeout     = 10 * time.Second
	shutdownGrace        = 2 * time.Second
	deleteTimeout        = 2 * time.Second
	cancelWait           = 500 * time.Millisecond
	writerDrain          = 500 * time.Millisecond
	defaultStdoutStall   = 10 * time.Second
	getBackoffMin        = 200 * time.Millisecond
	getBackoffMax        = 5 * time.Second
	sweepBackoffMin      = 100 * time.Millisecond
	sweepBackoffMax      = time.Second
	serverRequestIDStart = "mcpproxy-stdio-s"
	progressTokenStart   = "mcpproxy-stdio-p"
	reservedIDPrefix     = "mcpproxy-stdio-"
)

// Options configure a Bridge.
type Options struct {
	// Candidates returns the targets to try, in order; it is called on every
	// connection attempt (FR-003).
	Candidates func() []Candidate
	// Credential is the pinned credential ("" = none).
	Credential string
	// Wait bounds the search for a core (FR-007).
	Wait time.Duration
	// Version is the bridge version for User-Agent.
	Version string
	// Logger writes to stderr only.
	Logger *zap.Logger
	// Diag writes one stderr line (the sink checks it for the credential).
	Diag func(string)
	// ProtocolVersions are the versions the bridge accepts from the core.
	ProtocolVersions []string
	// NotRunningHint is appended to the not-running stderr line (e.g. that
	// --url sends the credential to a TCP address, FR-008).
	NotRunningHint string

	// Test hooks.
	PeerCheck        func(net.Conn) error
	HandshakeTimeout time.Duration
	StdoutStall      time.Duration
}

// Bridge relays newline-delimited JSON-RPC between stdin/stdout and the
// core's Streamable HTTP endpoint (Spec 141).
type Bridge struct {
	o         Options
	log       *zap.Logger
	userAgent string
	scoped    bool

	w *writer

	reqCtx    context.Context // HTTP exchanges; cancelled when the grace ends
	reqCancel context.CancelFunc
	stopSend  chan struct{} // closed at the shutdown trigger: no new sends
	stopOnce  sync.Once
	exitOnce  sync.Once
	exitCh    chan *ExitError // the first terminal cause (nil = clean)
	inflight  tracker
	ctlSem    chan struct{}

	mu            sync.Mutex
	gen           uint64
	phase         phase
	target        *target
	sess          sessionHeaders
	trusted       bool
	initReq       *pending
	initializedIn bool // client's notifications/initialized was read
	gateOpen      bool
	pending       map[string]*pending
	queue         []*pending // ordinary messages waiting to be sent, stdin order
	queueBytes    int
	queueCond     *sync.Cond
	reserved      map[[32]byte]struct{}
	reservedFIFO  [][32]byte
	srvByBridge   map[string]*srvReq
	srvByOrig     map[string]*srvReq
	srvTokens     map[string]*srvReq
	nextSrv       uint64
	nextTok       uint64
	sessionGone   bool
}

type phase int

const (
	phaseNew         phase = iota // no initialize yet
	phaseHandshake                // initialize in flight
	phaseInitialized              // initialize answered; waiting for notifications/initialized + GET barrier
	phaseReady                    // gate open
)

// pending is one client message the bridge has not finished with.
type pending struct {
	msg       *message
	request   bool
	sent      bool
	cancelled bool
	done      bool
	gen       uint64
	// msgInitialized is the client's notifications/initialized when it was
	// read before the initialize answer (first initialize only).
	msgInitialized *message
}

// srvReq maps a server→client request's bridge id to the core's original id
// and progress token (FR-001).
type srvReq struct {
	bridgeID  string
	origID    []byte
	origKey   string
	gen       uint64
	origToken []byte
	token     string
	retired   bool
	serial    serialQueue
}

// New returns a bridge. It does not touch the network until the client's
// first initialize.
func New(o Options) *Bridge {
	if o.Logger == nil {
		o.Logger = zap.NewNop()
	}
	if o.Diag == nil {
		o.Diag = func(string) {}
	}
	if o.PeerCheck == nil {
		o.PeerCheck = peerIsCurrentUser
	}
	if o.HandshakeTimeout == 0 {
		o.HandshakeTimeout = handshakeTimeout
	}
	if o.StdoutStall == 0 {
		o.StdoutStall = defaultStdoutStall
	}
	b := &Bridge{
		o:           o,
		log:         o.Logger,
		userAgent:   "mcpproxy-stdio/" + o.Version,
		scoped:      IsScopedCredential(o.Credential),
		stopSend:    make(chan struct{}),
		exitCh:      make(chan *ExitError, 1),
		ctlSem:      make(chan struct{}, maxControlPOSTs),
		pending:     map[string]*pending{},
		reserved:    map[[32]byte]struct{}{},
		srvByBridge: map[string]*srvReq{},
		srvByOrig:   map[string]*srvReq{},
		srvTokens:   map[string]*srvReq{},
		gen:         1,
	}
	b.queueCond = sync.NewCond(&b.mu)
	return b
}

// IsScopedCredential reports whether a credential is an agent token or a
// client credential.
func IsScopedCredential(c string) bool {
	return strings.HasPrefix(c, "mcp_agt_") || strings.HasPrefix(c, "mcp_cli_")
}

// Run bridges until stdin ends, ctx is cancelled (first signal), or a fatal
// error. It returns nil for a clean end and *ExitError otherwise.
func (b *Bridge) Run(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	b.reqCtx, b.reqCancel = context.WithCancel(context.Background())
	defer b.reqCancel()
	b.w = newWriter(stdout, b.currentGen, b.o.StdoutStall)

	go b.dispatcher()

	readDone := make(chan error, 1)
	go func() { readDone <- b.readLoop(stdin) }()

	var cause *ExitError
	select {
	case <-ctx.Done():
	case err := <-readDone:
		if err != nil {
			cause = &ExitError{Code: 1, Line: msgTooLargeLine}
		}
	case cause = <-b.exitCh:
	case <-b.w.failed:
		cause = &ExitError{Code: 1, Line: msgStdoutFailedLine}
	}
	b.shutdown(cause)
	if cause != nil && cause.Code != 0 {
		return cause
	}
	return nil
}

// terminate records the first terminal cause and triggers shutdown.
func (b *Bridge) terminate(e *ExitError) {
	b.exitOnce.Do(func() { b.exitCh <- e })
}

func (b *Bridge) currentGen() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

func (b *Bridge) stopping() bool {
	select {
	case <-b.stopSend:
		return true
	default:
		return false
	}
}

// shutdown implements FR-015: stop sending, let in-flight requests finish for
// up to 2 s, cancel them, DELETE the session, drain stdout; at most 5 s.
func (b *Bridge) shutdown(cause *ExitError) {
	b.stopOnce.Do(func() { close(b.stopSend) })
	b.mu.Lock()
	b.queueCond.Broadcast()
	b.mu.Unlock()

	done := b.inflight.closeAndWait()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		b.reqCancel()
		select {
		case <-done:
		case <-time.After(cancelWait):
		}
	}
	b.reqCancel()
	b.deleteSession()
	if cause != nil && cause.Code != 0 {
		b.failHeld(cause)
	}
	b.w.drain(writerDrain)
}

// failHeld answers every request that was never sent with the error that
// matches the terminal cause.
func (b *Bridge) failHeld(cause *ExitError) {
	b.mu.Lock()
	var held []*pending
	for _, p := range b.pending {
		if p.request && !p.sent && !p.done && !p.cancelled {
			p.done = true
			held = append(held, p)
		}
	}
	if b.initReq != nil && !b.initReq.done {
		b.initReq.done = true
		held = append(held, b.initReq)
	}
	b.mu.Unlock()
	msg := msgNotDelivered
	switch {
	case strings.HasPrefix(cause.Line, msgNotRunningPrefix) || cause.Line == msgNotRunningFixed:
		msg = cause.Line
	case strings.HasPrefix(cause.Line, msgSessionStartPrefix):
		msg = cause.Line
	}
	for _, p := range held {
		b.emitError(p.msg, codeInternal, msg, nil)
	}
}

// deleteSession ends the HTTP session (best effort, ≤2 s, own context).
func (b *Bridge) deleteSession() {
	b.mu.Lock()
	t, sh, gone := b.target, b.sess, b.sessionGone
	b.mu.Unlock()
	if t == nil || sh.id == "" || gone {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	defer cancel()
	req, err := t.newRequest(withExchange(ctx, &exchange{}), http.MethodDelete, nil, sh, b.userAgent)
	if err != nil {
		return
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// ---------------------------------------------------------------- stdin

func (b *Bridge) readLoop(stdin io.Reader) error {
	br := bufio.NewReaderSize(stdin, 64<<10)
	for {
		line, err := readLine(br)
		if len(bytes.TrimSpace(line)) > 0 {
			if b.stopping() {
				return nil
			}
			b.handleLine(line)
		}
		if err != nil {
			if errors.Is(err, errFrameTooLarge) {
				return err
			}
			return nil
		}
	}
}

// readLine reads one line (≤32 MiB) without its "\n" / "\r\n".
func readLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(line)+len(chunk) > maxFrame+2 {
			return nil, errFrameTooLarge
		}
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		return line, err
	}
}

func (b *Bridge) reply(frame []byte) { b.w.enqueueReserve(frame) }

func (b *Bridge) handleLine(line []byte) {
	m, err := parseFrame(line, b.o.Credential)
	switch {
	case errors.Is(err, errInvalidJSON):
		b.reply(errorFrame(nil, codeParseError, msgParseError, nil))
		return
	case errors.Is(err, errBatch):
		b.reply(errorFrame(nil, codeInvalidRequest, msgBatch, nil))
		return
	case err != nil:
		b.reply(errorFrame(nil, codeInvalidRequest, msgInvalidRequest, nil))
		return
	}
	switch m.kind {
	case kindResponse:
		b.clientResponse(m)
	case kindNotification:
		b.clientNotification(m)
	case kindRequest:
		b.clientRequest(m)
	}
}

func (b *Bridge) idHasCredential(id []byte) bool {
	if b.o.Credential == "" {
		return false
	}
	if bytes.Contains(id, []byte(b.o.Credential)) {
		return true
	}
	found, _ := validateJSON(id, b.o.Credential)
	return found
}

func (b *Bridge) clientRequest(m *message) {
	if valueKind(m.id) == 's' && strings.HasPrefix(decodeString(m.id), reservedIDPrefix) {
		b.reply(errorFrame(nil, codeInvalidRequest, msgReservedID, nil))
		return
	}
	if b.idHasCredential(m.id) {
		b.reply(errorFrame(nil, codeInvalidRequest, msgCredentialInBody, nil))
		if m.method == "initialize" {
			b.terminateIfFirstInit()
		}
		return
	}
	b.mu.Lock()
	if _, dup := b.pending[m.idKey]; dup || (b.initReq != nil && !b.initReq.done && b.initReq.msg.idKey == m.idKey) {
		b.mu.Unlock()
		b.reply(errorFrame(nil, codeInvalidRequest, msgInvalidRequest, nil))
		return
	}
	if _, cancelled := b.reserved[idDigest(m.idKey)]; cancelled {
		b.mu.Unlock()
		b.emitError(m, codeInternal, msgCancelledEarlier, nil)
		return
	}
	ph := b.phase
	b.mu.Unlock()

	if m.method == "initialize" {
		if ph != phaseNew {
			b.emitError(m, codeInvalidRequest, msgAlreadyInitialized, nil)
			return
		}
		if m.credFound {
			b.emitError(m, codeInvalidRequest, msgCredentialInBody, nil)
			b.terminateIfFirstInit()
			return
		}
		b.startHandshake(m)
		return
	}
	if ph == phaseNew {
		if m.method == "server/discover" {
			b.emitError(m, codeMethodNotFound, msgMethodNotFound, nil)
		} else {
			b.emitError(m, codeInvalidRequest, msgInitializeFirst, nil)
		}
		return
	}
	if m.credFound {
		b.emitError(m, codeInvalidRequest, msgCredentialInBody, nil)
		return
	}
	b.enqueueOrdinary(&pending{msg: m, request: true})
}

// terminateIfFirstInit ends the bridge when the client's first initialize
// was refused locally: no session can follow (FR-009a).
func (b *Bridge) terminateIfFirstInit() {
	b.mu.Lock()
	first := b.phase == phaseNew
	b.mu.Unlock()
	if first {
		b.terminate(&ExitError{Code: 1, Line: msgCredentialInBody})
	}
}

func (b *Bridge) clientNotification(m *message) {
	if m.credFound {
		b.o.Diag(msgWithheldLine)
		if m.method == "notifications/initialized" {
			b.terminate(&ExitError{Code: 1, Line: msgSessionStartPrefix + "the notification contained the credential"})
		}
		return
	}
	switch m.method {
	case "notifications/cancelled":
		b.clientCancel(m)
		return
	case "notifications/progress":
		b.clientProgress(m)
		return
	case "notifications/initialized":
		b.mu.Lock()
		if b.phase == phaseNew || b.initializedIn {
			b.mu.Unlock()
			return
		}
		b.initializedIn = true
		ready := b.phase == phaseInitialized
		b.mu.Unlock()
		if ready {
			go b.completeHandshake(m)
		} else {
			b.mu.Lock()
			b.initReq.msgInitialized = m
			b.mu.Unlock()
		}
		return
	}
	b.mu.Lock()
	ph := b.phase
	b.mu.Unlock()
	if ph == phaseNew {
		return // dropped before initialize (FR-009a)
	}
	b.enqueueOrdinary(&pending{msg: m})
}

// enqueueOrdinary holds or queues an ordinary message in stdin order,
// bounded by FR-007's limits.
func (b *Bridge) enqueueOrdinary(p *pending) {
	b.mu.Lock()
	if len(b.queue) >= maxHeldMessages || b.queueBytes+len(p.msg.raw) > maxHeldBytes {
		b.mu.Unlock()
		if p.request {
			b.emitError(p.msg, codeInternal, msgTooManyPending, nil)
		} else {
			b.o.Diag("mcpproxy stdio: a notification was dropped: too many pending messages")
		}
		return
	}
	if p.request {
		b.pending[p.msg.idKey] = p
	}
	b.queue = append(b.queue, p)
	b.queueBytes += len(p.msg.raw)
	b.queueCond.Broadcast()
	b.mu.Unlock()
}

// dispatcher releases queued messages in stdin order once the gate is open,
// with at most 32 ordinary POSTs in flight (FR-007).
func (b *Bridge) dispatcher() {
	slots := make(chan struct{}, maxInflightPOSTs)
	for {
		b.mu.Lock()
		for !b.stopping() && (!b.gateOpen || len(b.queue) == 0) {
			b.queueCond.Wait()
		}
		if b.stopping() {
			b.mu.Unlock()
			return
		}
		p := b.queue[0]
		b.queue[0] = nil
		b.queue = b.queue[1:]
		b.queueBytes -= len(p.msg.raw)
		skip := p.cancelled
		b.mu.Unlock()
		if skip {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-b.stopSend:
			b.requeueFront(p)
			return
		}
		b.mu.Lock()
		if p.cancelled || b.stopping() {
			b.mu.Unlock()
			<-slots
			continue
		}
		if !b.inflight.add() {
			b.mu.Unlock()
			<-slots
			return
		}
		p.sent = true
		p.gen = b.gen
		b.mu.Unlock()
		go func() {
			defer func() { <-slots; b.inflight.Done() }()
			b.sendOrdinary(p)
		}()
	}
}

func (b *Bridge) requeueFront(p *pending) {
	b.mu.Lock()
	b.queue = append([]*pending{p}, b.queue...)
	b.mu.Unlock()
}

func (b *Bridge) finish(p *pending) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.done {
		return false
	}
	p.done = true
	if p.request && b.pending[p.msg.idKey] == p {
		delete(b.pending, p.msg.idKey)
	}
	return true
}

// clientCancel resolves a client notifications/cancelled against the
// client's own requests (FR-009).
func (b *Bridge) clientCancel(m *message) {
	reqID := paramMember(m.params, "requestId")
	key, ok := idKey(reqID, false)
	if reqID == nil || !ok {
		return
	}
	b.mu.Lock()
	if b.initReq != nil && !b.initReq.done && b.initReq.msg.idKey == key {
		b.mu.Unlock()
		return // the in-flight initialize is never cancelled toward the core
	}
	p := b.pending[key]
	if p == nil || p.done {
		b.mu.Unlock()
		return
	}
	if !p.sent {
		p.cancelled = true
		p.done = true
		delete(b.pending, key)
		b.mu.Unlock()
		return
	}
	if p.gen != b.gen {
		b.mu.Unlock()
		return
	}
	b.reserveID(key)
	gen := p.gen
	b.mu.Unlock()
	b.postControl(gen, m.raw, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !p.done && b.gen == gen
	}, nil)
}

func idDigest(key string) [32]byte { return sha256.Sum256([]byte(key)) }

// reserveID remembers an id cancelled after it was sent (caller holds mu).
func (b *Bridge) reserveID(key string) {
	d := idDigest(key)
	if _, ok := b.reserved[d]; ok {
		return
	}
	b.reserved[d] = struct{}{}
	b.reservedFIFO = append(b.reservedFIFO, d)
	if len(b.reservedFIFO) > maxReservedIDs {
		delete(b.reserved, b.reservedFIFO[0])
		b.reservedFIFO = b.reservedFIFO[1:]
	}
}

// clientResponse posts the client's reply to a server request back to the
// core with the core's original id (FR-001).
func (b *Bridge) clientResponse(m *message) {
	if valueKind(m.id) != 's' {
		return
	}
	bid := decodeString(m.id)
	b.mu.Lock()
	sr := b.srvByBridge[bid]
	if sr == nil || sr.retired || sr.gen != b.gen {
		b.mu.Unlock()
		b.log.Debug("dropping a reply to an unknown or ended server request")
		return
	}
	b.retireLocked(sr)
	b.mu.Unlock()
	if m.credFound {
		b.o.Diag(msgWithheldLine)
		return
	}
	body := withID(m, sr.origID)
	b.postControl(sr.gen, body, nil, &sr.serial)
}

// clientProgress forwards a progress notification naming a live bridge
// token, with the original token restored (FR-009).
func (b *Bridge) clientProgress(m *message) {
	tok := paramMember(m.params, "progressToken")
	if valueKind(tok) != 's' {
		return
	}
	b.mu.Lock()
	sr := b.srvTokens[decodeString(tok)]
	if sr == nil || sr.retired || sr.gen != b.gen {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	off := m.paramsOff + memberOffset(m.params, "progressToken")
	body := replaceSpan(m.raw, off, len(tok), sr.origToken)
	b.postControl(sr.gen, body, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !sr.retired && b.gen == sr.gen
	}, &sr.serial)
}

func memberOffset(obj []byte, name string) int {
	members, _ := objectMembers(obj)
	for _, mem := range members {
		if mem.name == name {
			return mem.start
		}
	}
	return 0
}

// retireLocked forgets a server-request mapping (caller holds mu).
func (b *Bridge) retireLocked(sr *srvReq) {
	sr.retired = true
	delete(b.srvByBridge, sr.bridgeID)
	if b.srvByOrig[sr.origKey] == sr {
		delete(b.srvByOrig, sr.origKey)
	}
	if sr.token != "" {
		delete(b.srvTokens, sr.token)
	}
}

// serialQueue runs the control frames of one mapping one at a time, in
// stdin order, so progress reaches the core before the reply after it.
type serialQueue struct {
	mu      sync.Mutex
	items   []func()
	running bool
}

func (q *serialQueue) run(f func()) {
	q.mu.Lock()
	q.items = append(q.items, f)
	if q.running {
		q.mu.Unlock()
		return
	}
	q.running = true
	q.mu.Unlock()
	go func() {
		for {
			q.mu.Lock()
			if len(q.items) == 0 {
				q.running = false
				q.mu.Unlock()
				return
			}
			next := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			next()
		}
	}()
}

// postControl posts a generation-bound control frame (a reply, progress or
// cancellation) on the control lane. It is dropped, never resent, when its
// generation ended or its POST fails (FR-009).
func (b *Bridge) postControl(gen uint64, body []byte, live func() bool, q *serialQueue) {
	if !b.inflight.add() {
		return
	}
	run := func() {
		defer b.inflight.Done()
		select {
		case b.ctlSem <- struct{}{}:
		case <-b.stopSend:
			return
		}
		defer func() { <-b.ctlSem }()
		if b.currentGen() != gen || (live != nil && !live()) {
			return
		}
		res := b.exchange(gen, body, "", false)
		if res.kind != resAccepted {
			b.log.Debug("control frame not accepted", zap.Int("status", res.status))
		}
	}
	if q != nil {
		q.run(run)
		return
	}
	go run()
}

// ---------------------------------------------------------------- output

// emitError writes a JSON-RPC error answering a client request. When the
// frame would contain the credential through a dynamic part, the id becomes
// null and the text the fixed message (FR-005).
func (b *Bridge) emitError(m *message, code int, msg string, data any) {
	frame := errorFrame(m.id, code, msg, data)
	if b.frameHasCredential(frame) {
		frame = errorFrame(m.id, code, fixedPart(msg), nil)
		if b.frameHasCredential(frame) {
			frame = errorFrame(nil, code, fixedPart(msg), nil)
		}
	}
	b.reply(frame)
}

// fixedPart strips the dynamic part of a synthesised message.
func fixedPart(msg string) string {
	switch {
	case strings.HasPrefix(msg, msgNotRunningPrefix):
		return msgNotRunningFixed
	case strings.HasPrefix(msg, msgRefusedPrefix):
		return strings.TrimSuffix(msgRefusedPrefix, " (HTTP ")
	case strings.HasPrefix(msg, msgSessionStartPrefix):
		return strings.TrimSuffix(msgSessionStartPrefix, ": ")
	}
	return msg
}

func (b *Bridge) frameHasCredential(frame []byte) bool {
	if b.o.Credential == "" {
		return false
	}
	if bytes.Contains(frame, []byte(b.o.Credential)) {
		return true
	}
	found, err := validateJSON(frame, b.o.Credential)
	return err != nil || found
}

// relayResponse writes the core's matching response under the client's own
// id, or the withheld error when it contains the credential (FR-005).
func (b *Bridge) relayResponse(p *pending, resp *message) {
	out := withID(resp, p.msg.id)
	if resp.credFound || b.frameHasCredential(out) {
		b.o.Diag(msgWithheldLine)
		b.emitError(p.msg, codeInternal, msgWithheld, nil)
		return
	}
	if !b.w.enqueue(outFrame{data: out}, b.reqCtx.Done()) {
		b.log.Debug("response dropped at shutdown")
	}
}

// ---------------------------------------------------------------- exchanges

type resultKind int

const (
	resRelay       resultKind = iota + 1 // matching JSON-RPC response
	resAccepted                          // 2xx for a notification or reply
	resRefusal                           // definite refusal (FR-013)
	resUncertain                         // may have been processed
	resUndelivered                       // provably not delivered
)

type exchangeResult struct {
	kind     resultKind
	resp     *message
	status   int
	text     string
	endsGen  bool
	tooLarge bool
}

// sendOrdinary sends one ordinary client message and answers it.
func (b *Bridge) sendOrdinary(p *pending) {
	b.mu.Lock()
	gen := p.gen
	b.mu.Unlock()
	matchKey := ""
	if p.request {
		matchKey = p.msg.idKey
	}
	res := b.exchange(gen, p.msg.raw, matchKey, p.request)
	if res.endsGen {
		b.sessionLost()
	}
	if !p.request {
		if res.kind != resAccepted {
			b.o.Diag("mcpproxy stdio: a notification was not accepted by MCPProxy")
		}
		return
	}
	if !b.finish(p) {
		return
	}
	switch res.kind {
	case resRelay:
		b.relayResponse(p, res.resp)
	case resRefusal:
		b.emitError(p.msg, codeInternal, refusalMessage(res.status, res.text), nil)
	case resUndelivered:
		b.emitError(p.msg, codeInternal, msgNotDelivered, nil)
	default:
		b.emitError(p.msg, codeInternal, msgUncertain, uncertainData(res))
	}
}

func refusalMessage(status int, text string) string {
	return msgRefusedPrefix + strconv.Itoa(status) + "): " + text
}

func uncertainData(res exchangeResult) any {
	d := map[string]any{}
	if res.status != 0 {
		d["status"] = res.status
	}
	if res.text != "" {
		d["text"] = res.text
	}
	if res.tooLarge {
		d["reason"] = "the answer exceeded 32 MiB"
	}
	if len(d) == 0 {
		return nil
	}
	return d
}

// exchange POSTs body on the current session and classifies the answer
// (FR-009). matchKey is the client request id ("" for notifications and
// replies).
func (b *Bridge) exchange(gen uint64, body []byte, matchKey string, isRequest bool) exchangeResult {
	b.mu.Lock()
	t, sh, trusted, cur := b.target, b.sess, b.trusted, b.gen
	b.mu.Unlock()
	if t == nil || gen != cur {
		return exchangeResult{kind: resUndelivered}
	}
	ex := &exchange{}
	req, err := t.newRequest(withExchange(b.reqCtx, ex), http.MethodPost, body, sh, b.userAgent)
	if err != nil {
		return exchangeResult{kind: resUndelivered}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		if !ex.possiblyWritten() {
			return exchangeResult{kind: resUndelivered, endsGen: true}
		}
		return exchangeResult{kind: resUncertain}
	}
	defer func() { _ = resp.Body.Close() }()
	return b.classify(resp, gen, sh, trusted, matchKey, isRequest)
}

// classify applies FR-009's ordered table to an answer.
func (b *Bridge) classify(resp *http.Response, gen uint64, sh sessionHeaders, trusted bool, matchKey string, isRequest bool) exchangeResult {
	if sh.instance != "" {
		got := resp.Header.Get(headerInstance)
		if got != sh.instance {
			_ = resp.Body.Close()
			if trusted && resp.StatusCode == http.StatusNotFound && got != "" {
				return exchangeResult{kind: resUndelivered, endsGen: true, status: resp.StatusCode}
			}
			return exchangeResult{kind: resUncertain, endsGen: true, status: resp.StatusCode}
		}
	}
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		if !isRequest {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRefusalBody))
			return exchangeResult{kind: resAccepted, status: status}
		}
		if isEventStream(resp.Header.Get("Content-Type")) {
			return b.readPostStream(resp.Body, gen, matchKey)
		}
		return b.readJSONAnswer(resp.Body, matchKey, status)
	}
	body := readRefusalBody(resp)
	if m, err := parseFrame(body, b.o.Credential); err == nil && m.kind == kindResponse && matchKey != "" && m.idKey == matchKey {
		return exchangeResult{kind: resRelay, resp: m, status: status}
	}
	text := refusalText(body, b.o.Credential)
	switch {
	case trusted && status == http.StatusNotFound:
		return exchangeResult{kind: resUndelivered, endsGen: true, status: status, text: text}
	case trusted && status >= 300 && status < 500 && status != http.StatusRequestTimeout:
		return exchangeResult{kind: resRefusal, status: status, text: text}
	case !isRequest && status < 500 && status != http.StatusNotFound:
		return exchangeResult{kind: resRefusal, status: status, text: text}
	}
	return exchangeResult{kind: resUncertain, status: status, text: text, endsGen: status == http.StatusNotFound}
}

func (b *Bridge) readJSONAnswer(body io.Reader, matchKey string, status int) exchangeResult {
	raw, err := io.ReadAll(io.LimitReader(body, maxFrame+1))
	if err != nil {
		return exchangeResult{kind: resUncertain, status: status}
	}
	if len(raw) > maxFrame {
		return exchangeResult{kind: resUncertain, status: status, tooLarge: true}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return exchangeResult{kind: resUncertain, status: status}
	}
	m, err := parseFrame(raw, b.o.Credential)
	if err != nil || m.kind != kindResponse || m.idKey != matchKey {
		return exchangeResult{kind: resUncertain, status: status}
	}
	return exchangeResult{kind: resRelay, resp: m, status: status}
}

// readPostStream relays server messages from a POST response stream until
// the response matching the request (FR-009a).
func (b *Bridge) readPostStream(body io.Reader, gen uint64, matchKey string) exchangeResult {
	sr := newSSEReader(body)
	for {
		data, err := sr.next()
		if err != nil {
			return exchangeResult{kind: resUncertain, status: http.StatusOK, tooLarge: errors.Is(err, errFrameTooLarge)}
		}
		m, perr := parseFrame(data, b.o.Credential)
		if perr != nil {
			b.log.Debug("discarding an invalid event")
			continue
		}
		switch m.kind {
		case kindResponse:
			if m.idKey == matchKey {
				return exchangeResult{kind: resRelay, resp: m, status: http.StatusOK}
			}
			b.log.Debug("dropping a response with another id on a POST stream")
		case kindRequest:
			b.serverRequest(m, gen)
		case kindNotification:
			b.serverNotification(m, gen)
		}
	}
}

// serverRequest writes a core→client request under a bridge-unique id and
// progress token (FR-001, FR-009).
func (b *Bridge) serverRequest(m *message, gen uint64) {
	if b.idHasCredential(m.id) {
		b.o.Diag(msgWithheldLine)
		return // dropped unanswered (FR-005)
	}
	tok, tokOff := progressTokenSpan(m)
	b.mu.Lock()
	if gen != b.gen || b.stopping() {
		b.mu.Unlock()
		return
	}
	if len(m.id) > maxStringID {
		b.mu.Unlock()
		return
	}
	if b.srvByOrig[m.idKey] != nil {
		b.mu.Unlock()
		b.log.Debug("dropping a server request whose id is still outstanding")
		return
	}
	if len(b.srvByBridge) >= maxServerRequests {
		b.mu.Unlock()
		b.postControl(gen, errorFrame(m.id, codeInternal, msgTooManyServerReqs, nil), nil, nil)
		return
	}
	if tok != nil && (len(tok) > maxProgressToken || (valueKind(tok) != 's' && valueKind(tok) != 'n')) {
		b.mu.Unlock()
		b.postControl(gen, errorFrame(m.id, codeInvalidParams, msgProgressTooLarge, nil), nil, nil)
		return
	}
	b.nextSrv++
	sr := &srvReq{
		bridgeID: serverRequestIDStart + strconv.FormatUint(gen, 10) + "-" + strconv.FormatUint(b.nextSrv, 10),
		origID:   append([]byte(nil), m.id...),
		origKey:  m.idKey,
		gen:      gen,
	}
	out := m.raw
	if tok != nil {
		b.nextTok++
		sr.token = progressTokenStart + strconv.FormatUint(gen, 10) + "-" + strconv.FormatUint(b.nextTok, 10)
		sr.origToken = append([]byte(nil), tok...)
		out = replaceSpan(out, tokOff, len(tok), []byte(strconv.Quote(sr.token)))
	}
	// The id precedes or follows params; rewrite it on the current bytes.
	nm, err := parseFrame(out, "")
	if err != nil {
		b.mu.Unlock()
		return
	}
	out = withID(nm, []byte(strconv.Quote(sr.bridgeID)))
	if m.credFound || b.frameHasCredential(out) {
		b.mu.Unlock()
		b.o.Diag(msgWithheldLine)
		b.postControl(gen, errorFrame(m.id, codeInternal, msgWithheld, nil), nil, nil)
		return
	}
	b.srvByBridge[sr.bridgeID] = sr
	b.srvByOrig[sr.origKey] = sr
	if sr.token != "" {
		b.srvTokens[sr.token] = sr
	}
	b.mu.Unlock()
	b.w.enqueue(outFrame{data: out, gen: gen, live: func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !sr.retired
	}}, b.reqCtx.Done())
}

// serverNotification writes a core notification; a core cancellation of a
// server request is written with its bridge id (FR-001).
func (b *Bridge) serverNotification(m *message, gen uint64) {
	if b.currentGen() != gen {
		return
	}
	out := m.raw
	if m.method == "notifications/cancelled" {
		reqID := paramMember(m.params, "requestId")
		key, ok := idKey(reqID, false)
		if reqID == nil || !ok {
			return
		}
		b.mu.Lock()
		sr := b.srvByOrig[key]
		if sr == nil || sr.gen != gen {
			b.mu.Unlock()
			return
		}
		b.retireLocked(sr)
		b.mu.Unlock()
		off := m.paramsOff + memberOffset(m.params, "requestId")
		out = replaceSpan(m.raw, off, len(reqID), []byte(strconv.Quote(sr.bridgeID)))
	}
	if m.credFound || b.frameHasCredential(out) {
		b.o.Diag(msgWithheldLine)
		return
	}
	b.w.enqueue(outFrame{data: out, gen: gen}, b.reqCtx.Done())
}

// sessionLost ends the current generation. Recovery (re-open and replay,
// FR-009b) is not implemented yet, so the bridge ends with exit 1: held and
// later requests get the not-delivered error, in-flight ones finish with
// their own outcome.
func (b *Bridge) sessionLost() {
	b.mu.Lock()
	if b.sessionGone {
		b.mu.Unlock()
		return
	}
	b.sessionGone = true
	b.gen++
	b.mu.Unlock()
	b.terminate(&ExitError{Code: 1, Line: msgLostLine})
}

// ---------------------------------------------------------------- handshake

// startHandshake waits for a core and sends the client's initialize.
func (b *Bridge) startHandshake(m *message) {
	p := &pending{msg: m, request: true}
	b.mu.Lock()
	b.phase = phaseHandshake
	b.initReq = p
	b.mu.Unlock()
	if !b.inflight.add() {
		return
	}
	go func() {
		defer b.inflight.Done()
		b.handshake(p)
	}()
}

func (b *Bridge) handshake(p *pending) {
	deadline := time.Now().Add(b.o.Wait)
	backoff := sweepBackoffMin
	for {
		for _, c := range b.o.Candidates() {
			if b.stopping() {
				return
			}
			remaining := time.Until(deadline)
			at := min(attemptTimeout, remaining)
			if at <= 0 {
				at = attemptTimeout // --wait 0: one sweep, 2 s per candidate
			}
			t, err := newTarget(c, transportOptions{
				credential:      b.o.Credential,
				userAgent:       b.userAgent,
				peerCheck:       b.o.PeerCheck,
				sessionInstance: b.sessionInstance,
				dialTimeout:     at,
			})
			if err != nil {
				continue
			}
			if c.Kind != KindExplicit {
				ctx, cancel := context.WithTimeout(b.reqCtx, at)
				ok := t.ready(ctx, b.userAgent)
				cancel()
				if !ok {
					continue
				}
			}
			if b.tryInitialize(p, t, at) {
				return
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			b.notRunning()
			return
		}
		select {
		case <-time.After(min(backoff, remaining)):
		case <-b.stopSend:
			return
		}
		backoff = min(backoff*2, sweepBackoffMax)
	}
}

func (b *Bridge) notRunning() {
	line := msgNotRunningPrefix + b.o.Wait.String() + msgNotRunningSuffix
	if b.o.Credential != "" && strings.Contains(line, b.o.Credential) {
		line = msgNotRunningFixed
	}
	if b.o.NotRunningHint != "" {
		b.o.Diag("mcpproxy stdio: " + b.o.NotRunningHint)
	}
	b.terminate(&ExitError{Code: 1, Line: line})
}

func (b *Bridge) sessionInstance() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sess.instance
}

// tryInitialize sends the client's initialize to t. It returns false only
// when the attempt proved nothing was delivered (keep waiting).
func (b *Bridge) tryInitialize(p *pending, t *target, attempt time.Duration) bool {
	ctx, cancel := context.WithCancel(b.reqCtx)
	defer cancel()
	timer := time.AfterFunc(attempt, cancel)
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			// Once written, only the handshake timeout governs the answer.
			if timer.Stop() {
				timer = time.AfterFunc(b.o.HandshakeTimeout, cancel)
			}
		},
	}
	ex := &exchange{}
	req, err := t.newRequest(httptrace.WithClientTrace(withExchange(ctx, ex), trace), http.MethodPost, p.msg.raw, sessionHeaders{}, b.userAgent)
	if err != nil {
		return false
	}
	resp, err := t.client.Do(req)
	if err != nil {
		timer.Stop()
		if !ex.possiblyWritten() {
			return false
		}
		b.failInitialize(p, codeInternal, msgUncertain, nil)
		return true
	}
	defer func() { _ = resp.Body.Close() }()

	// Headers first: a scoped credential needs a core that runs the
	// instance guard (FR-005a), checked before any event is read.
	instance := resp.Header.Get(headerInstance)
	sid := resp.Header.Get(headerSession)
	cred := b.o.Credential
	if len(sid) > maxSessionID || len(instance) > maxInstanceID ||
		(cred != "" && (strings.Contains(sid, cred) || strings.Contains(instance, cred))) {
		b.failInitialize(p, codeInternal, refusalMessage(resp.StatusCode, msgRefusalWithheld), nil)
		return true
	}
	if b.scoped && instance == "" {
		b.mu.Lock()
		b.target, b.sess = t, sessionHeaders{id: sid}
		b.mu.Unlock()
		b.failInitialize(p, codeInternal, msgScopedUnsupported, nil)
		return true
	}
	b.mu.Lock()
	b.target = t
	b.sess = sessionHeaders{id: sid, instance: instance}
	b.trusted = t.cand.Kind == KindIPC && instance != ""
	gen := b.gen
	b.mu.Unlock()

	status := resp.StatusCode
	var res exchangeResult
	switch {
	case status >= 200 && status < 300 && isEventStream(resp.Header.Get("Content-Type")):
		res = b.readPostStream(resp.Body, gen, p.msg.idKey)
	case status >= 200 && status < 300:
		res = b.readJSONAnswer(resp.Body, p.msg.idKey, status)
	default:
		body := readRefusalBody(resp)
		if m, err := parseFrame(body, cred); err == nil && m.kind == kindResponse && m.idKey == p.msg.idKey && m.errorObj != nil {
			res = exchangeResult{kind: resRelay, resp: m, status: status}
		} else {
			b.failInitialize(p, codeInternal, refusalMessage(status, refusalText(body, cred)), nil)
			return true
		}
	}
	timer.Stop()
	if res.kind != resRelay {
		b.failInitialize(p, codeInternal, msgUncertain, uncertainData(res))
		return true
	}
	if res.resp.errorObj != nil {
		b.finish(p)
		b.relayResponse(p, res.resp)
		b.terminate(&ExitError{Code: 1, Line: "mcpproxy stdio: MCPProxy refused initialize"})
		return true
	}
	version, ok := validInitializeResult(res.resp.result)
	if !ok {
		b.failInitialize(p, codeInternal, msgUncertain, nil)
		return true
	}
	if !b.supportsVersion(version) {
		b.failInitialize(p, codeInternal, msgUnsupportedVersion, nil)
		return true
	}
	if res.resp.credFound || b.frameHasCredential(withID(res.resp, p.msg.id)) {
		b.o.Diag(msgWithheldLine)
		b.failInitialize(p, codeInternal, msgWithheld, nil)
		return true
	}
	b.mu.Lock()
	b.sess.version = version
	b.phase = phaseInitialized
	initializedIn := p.msgInitialized
	b.mu.Unlock()
	b.finish(p)
	b.relayResponse(p, res.resp)
	if initializedIn != nil {
		go b.completeHandshake(initializedIn)
	}
	return true
}

// failInitialize answers the client's initialize with an error and ends the
// bridge (exit 1).
func (b *Bridge) failInitialize(p *pending, code int, msg string, data any) {
	if b.finish(p) {
		b.emitError(p.msg, code, msg, data)
	}
	b.terminate(&ExitError{Code: 1, Line: lineFor(msg)})
}

// lineFor turns a JSON-RPC error message into the stderr line.
func lineFor(msg string) string {
	if strings.HasPrefix(msg, "mcpproxy stdio:") {
		return msg
	}
	return "mcpproxy stdio: " + msg
}

func (b *Bridge) supportsVersion(v string) bool {
	if len(b.o.ProtocolVersions) == 0 {
		return true
	}
	for _, s := range b.o.ProtocolVersions {
		if s == v {
			return true
		}
	}
	return false
}

// validInitializeResult checks FR-009's shape of an initialize result and
// returns its protocol version.
func validInitializeResult(result []byte) (string, bool) {
	members, ok := objectMembers(result)
	if !ok || caseCollision(members, "protocolVersion", "capabilities", "serverInfo", "instructions", "_meta") {
		return "", false
	}
	pv := lookup(members, "protocolVersion")
	caps := lookup(members, "capabilities")
	si := lookup(members, "serverInfo")
	if valueKind(pv) != 's' || valueKind(caps) != 'o' || valueKind(si) != 'o' {
		return "", false
	}
	if ins := lookup(members, "instructions"); ins != nil && valueKind(ins) != 's' {
		return "", false
	}
	sim, ok := objectMembers(si)
	if !ok || caseCollision(sim, "name", "version") ||
		valueKind(lookup(sim, "name")) != 's' || valueKind(lookup(sim, "version")) != 's' {
		return "", false
	}
	cm, ok := objectMembers(caps)
	if !ok || caseCollision(cm, "tools", "prompts", "resources", "logging") {
		return "", false
	}
	for _, name := range []string{"tools", "prompts", "resources", "logging"} {
		v := lookup(cm, name)
		if v == nil {
			continue
		}
		if valueKind(v) != 'o' {
			return "", false
		}
		vm, ok := objectMembers(v)
		if !ok || caseCollision(vm, "listChanged", "subscribe") {
			return "", false
		}
		for _, flag := range []string{"listChanged", "subscribe"} {
			if f := lookup(vm, flag); f != nil && valueKind(f) != 'b' {
				return "", false
			}
		}
	}
	return decodeString(pv), true
}

// completeHandshake posts the client's notifications/initialized, opens the
// standalone stream and opens the gate once the stream is open or definitely
// refused, at most 10 s later (FR-009a).
func (b *Bridge) completeHandshake(m *message) {
	if !b.inflight.add() {
		return
	}
	defer b.inflight.Done()
	b.mu.Lock()
	gen := b.gen
	b.mu.Unlock()

	res := b.timedExchange(gen, m.raw, b.o.HandshakeTimeout)
	if res.kind != resAccepted {
		reason := "the core did not accept notifications/initialized"
		if res.status != 0 {
			reason += " (HTTP " + strconv.Itoa(res.status) + ")"
		}
		b.terminate(&ExitError{Code: 1, Line: msgSessionStartPrefix + reason})
		return
	}
	barrier := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(barrier) }) }
	go b.getStream(gen, open)
	select {
	case <-barrier:
	case <-time.After(b.o.HandshakeTimeout):
	case <-b.stopSend:
		return
	}
	b.mu.Lock()
	b.phase = phaseReady
	b.gateOpen = true
	b.queueCond.Broadcast()
	b.mu.Unlock()
}

// timedExchange is exchange bounded by timeout.
func (b *Bridge) timedExchange(gen uint64, body []byte, timeout time.Duration) exchangeResult {
	done := make(chan exchangeResult, 1)
	ctx, cancel := context.WithTimeout(b.reqCtx, timeout)
	defer cancel()
	go func() {
		b.mu.Lock()
		t, sh, trusted, cur := b.target, b.sess, b.trusted, b.gen
		b.mu.Unlock()
		if t == nil || gen != cur {
			done <- exchangeResult{kind: resUndelivered}
			return
		}
		ex := &exchange{}
		req, err := t.newRequest(withExchange(ctx, ex), http.MethodPost, body, sh, b.userAgent)
		if err != nil {
			done <- exchangeResult{kind: resUndelivered}
			return
		}
		resp, err := t.client.Do(req)
		if err != nil {
			done <- exchangeResult{kind: resUncertain}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		done <- b.classify(resp, gen, sh, trusted, "", false)
	}()
	return <-done
}

// getStream keeps the standalone server-to-client stream open for the
// session (FR-009a). It never resumes (no Last-Event-ID).
func (b *Bridge) getStream(gen uint64, opened func()) {
	defer opened()
	if !b.inflight.add() {
		return
	}
	defer b.inflight.Done()
	backoff := getBackoffMin
	for !b.stopping() && b.currentGen() == gen {
		b.mu.Lock()
		t, sh, trusted := b.target, b.sess, b.trusted
		b.mu.Unlock()
		ex := &exchange{}
		req, err := t.newRequest(withExchange(b.reqCtx, ex), http.MethodGet, nil, sh, b.userAgent)
		if err != nil {
			return
		}
		resp, err := t.client.Do(req)
		if err != nil {
			if b.stopping() {
				return
			}
			if !ex.possiblyWritten() {
				b.sessionLost() // dial failure: the core went away
				return
			}
		} else {
			done := b.handleGETAnswer(resp, gen, sh, trusted, opened)
			_ = resp.Body.Close()
			if done {
				return
			}
		}
		select {
		case <-time.After(backoff):
		case <-b.stopSend:
			return
		}
		backoff = min(backoff*2, getBackoffMax)
	}
}

// handleGETAnswer handles one GET answer; it returns true when the stream
// must not be retried.
func (b *Bridge) handleGETAnswer(resp *http.Response, gen uint64, sh sessionHeaders, trusted bool, opened func()) bool {
	if sh.instance != "" && resp.Header.Get(headerInstance) != sh.instance {
		b.sessionLost()
		return true
	}
	status := resp.StatusCode
	switch {
	case status == http.StatusOK && isEventStream(resp.Header.Get("Content-Type")):
		opened()
		sr := newSSEReader(resp.Body)
		for {
			data, err := sr.next()
			if err != nil {
				if errors.Is(err, errFrameTooLarge) {
					b.o.Diag("mcpproxy stdio: the server stream sent an event over 32 MiB; stream stopped")
					return true
				}
				return false // dropped: reopen without Last-Event-ID
			}
			m, perr := parseFrame(data, b.o.Credential)
			if perr != nil {
				continue
			}
			switch m.kind {
			case kindRequest:
				b.serverRequest(m, gen)
			case kindNotification:
				b.serverNotification(m, gen)
			}
		}
	case status == http.StatusMethodNotAllowed:
		opened()
		return true
	case status == http.StatusNotFound:
		opened()
		_ = trusted
		b.sessionLost()
		return true
	case status >= 500:
		return false
	default:
		opened()
		b.log.Warn("standalone server stream refused; continuing without it", zap.Int("status", status))
		return true
	}
}

// tracker counts in-flight work. Unlike sync.WaitGroup it refuses new work
// once shutdown began, so an Add can never race the final wait.
type tracker struct {
	mu     sync.Mutex
	n      int
	closed bool
	zero   chan struct{}
}

func (t *tracker) add() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.n++
	return true
}

// Done marks one unit of work finished.
func (t *tracker) Done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	if t.n == 0 && t.closed && t.zero != nil {
		close(t.zero)
		t.zero = nil
	}
}

// closeAndWait refuses new work and returns a channel closed once the
// running work finished.
func (t *tracker) closeAndWait() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	ch := make(chan struct{})
	if t.n == 0 {
		close(ch)
		return ch
	}
	t.zero = ch
	return ch
}
