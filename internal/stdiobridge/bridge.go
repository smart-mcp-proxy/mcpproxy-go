package stdiobridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Limits and timeouts (FR-007, FR-015).
const (
	maxHeldMessages   = 256
	maxHeldBytes      = 64 << 20
	maxInflightPOSTs  = 32
	maxControlPOSTs   = 32
	maxServerRequests = 1024
	maxReservedIDs    = 4096
	maxProgressToken  = 1024
	handshakeTimeout  = 10 * time.Second
	shutdownGrace     = 2 * time.Second
	deleteTimeout     = 2 * time.Second
	cancelWait        = 500 * time.Millisecond
	writerDrain       = 500 * time.Millisecond
	// shutdownLimit bounds the whole shutdown, the caller's own stderr
	// drain included (FR-015).
	shutdownLimit        = 5 * time.Second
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
	ReopenInterval   time.Duration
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
	// terminated is set with the first fatal cause; stdin admits nothing
	// after it.
	terminated atomic.Bool
	inputEnded atomic.Bool // stdin reached EOF (set before readLoop returns)
	// runCtx is Run's context: its cancellation (the first signal) stops
	// new sends at once, before Run itself starts the shutdown.
	runCtx context.Context
	// shutdownAt is when the shutdown began (unix nanoseconds; 0 = not yet).
	shutdownAt atomic.Int64
	// tooOldOnce prints the FR-003 "core too old" stderr line once.
	tooOldOnce sync.Once
	exitOnce   sync.Once
	exitCh     chan *ExitError // the first terminal cause (nil = clean)
	inflight   tracker
	ctlSem     chan struct{}

	mu            sync.Mutex
	gen           uint64
	phase         phase
	target        *target
	sess          sessionHeaders
	trusted       bool
	initReq       *pending
	heldFailed    bool   // failHeld ran: a later request is answered at admission
	heldFailMsg   string // the message failHeld used
	initializedIn bool   // client's notifications/initialized was read
	gateOpen      bool
	pending       map[string]*pending
	queue         []*pending // ordinary messages waiting to be sent, stdin order
	queueBytes    int
	queueCond     *sync.Cond
	reserved      map[[32]byte]struct{}
	reservedFIFO  [][32]byte
	srvByBridge   map[string]*srvReq
	srvByOrig     map[string]*srvReq
	srvRejecting  map[srvRejectKey]struct{} // (gen, original id) whose synthesised rejection is still being posted
	srvTokens     map[string]*srvReq
	nextSrv       uint64
	nextTok       uint64
	lost          bool   // the generation ended; nothing more is sent
	lostGen       uint64 // the generation whose loss ended the bridge
	sessionGone   bool   // the core proved the session gone: no DELETE
	live          map[*exchange]struct{}

	// Re-opening an expired idle session (reopen.go).
	initializedMsg     *message              // the client's notifications/initialized
	initResult         []byte                // the first session's initialize result
	dispatched         map[*pending]struct{} // ordinary messages whose worker runs
	nextSeq            uint64
	awaitReopen        bool               // the session expired; the re-open has not started
	reopenedAt         time.Time          // when the last re-opened session was ready
	hasState           bool               // the client set per-session state in the core
	streamCancel       context.CancelFunc // ends the current standalone stream
	beforeReopenDelete func()             // test hook: runs after tryInitialize returns, before the cleanup DELETE check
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
	replay         bool   // the bridge's own replay of initialize: never answered to the client
	resent         bool   // the second and last send of an undelivered message
	requeued       bool   // undelivered; a new pending holds the message for the next session
	seq            uint64 // dispatch order
	ex             *exchange
	wrote          chan struct{} // closed once the request was written
	wroteOnce      sync.Once
}

func (p *pending) closeWrote() {
	if p.wrote != nil {
		p.wroteOnce.Do(func() { close(p.wrote) })
	}
}

// srvReq maps a server→client request's bridge id to the core's original id
// and progress token (FR-001).
type srvRejectKey struct {
	gen   uint64
	idKey string
}

type srvReq struct {
	bridgeID  string
	origID    []byte
	origKey   string
	gen       uint64
	origToken []byte
	token     string
	retired   bool
	replied   bool // the client's reply was read
	started   bool // the writer started the frame on stdout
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
	if o.ReopenInterval == 0 {
		o.ReopenInterval = minReopenInterval
	}
	b := &Bridge{
		o:            o,
		log:          o.Logger,
		userAgent:    "mcpproxy-stdio/" + o.Version,
		scoped:       IsScopedCredential(o.Credential),
		stopSend:     make(chan struct{}),
		exitCh:       make(chan *ExitError, 1),
		ctlSem:       make(chan struct{}, maxControlPOSTs),
		pending:      map[string]*pending{},
		reserved:     map[[32]byte]struct{}{},
		srvByBridge:  map[string]*srvReq{},
		srvByOrig:    map[string]*srvReq{},
		srvRejecting: map[srvRejectKey]struct{}{},
		srvTokens:    map[string]*srvReq{},
		live:         map[*exchange]struct{}{},
		dispatched:   map[*pending]struct{}{},
		gen:          1,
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
	b.runCtx = ctx
	b.reqCtx, b.reqCancel = context.WithCancel(context.Background())
	defer b.reqCancel()
	b.w = newWriterAfterEnd(stdout, b.currentGen, b.o.StdoutStall, func() bool {
		return b.inputEnded.Load() || b.signalled()
	})

	go b.dispatcher()

	readDone := make(chan error, 1)
	go func() {
		err := b.readLoop(stdin)
		if err != nil && b.signalled() {
			// The first signal came first: a read failure seen after it
			// does not change the clean exit (FR-015, AQ).
			err = nil
		}
		readDone <- err
	}()

	var cause, heldCause *ExitError
	select {
	case <-ctx.Done():
		select {
		case fatal := <-b.exitCh:
			if fatal.afterEnd {
				heldCause = fatal // recorded after the signal: exit 0 (AQ)
			} else {
				cause = fatal // a cause recorded before the signal wins
			}
		default:
			cause = b.stdoutCause() // so does a stdout failure
		}
	case err := <-readDone:
		switch {
		case errors.Is(err, errFrameTooLarge):
			cause = &ExitError{Code: 1, Line: msgTooLargeLine}
		case err != nil:
			cause = &ExitError{Code: 1, Line: msgStdinFailedLine}
		}
		select {
		case fatal := <-b.exitCh:
			if fatal.afterEnd {
				// Recorded after EOF: EOF came first and fixes the exit; the
				// cause still decides what held requests are told.
				heldCause = fatal
			} else {
				cause = fatal // a fatal cause recorded before EOF wins
			}
		default:
			if sc := b.stdoutCause(); sc != nil {
				cause = sc // so does a stdout failure
			}
		}
	case cause = <-b.exitCh:
		if cause.afterEnd {
			heldCause, cause = cause, nil // stdin had already ended: exit 0
		}
	case <-b.w.failed:
		cause, heldCause = b.stdoutOrFatal()
	case <-b.w.exhausted:
		cause, heldCause = b.stdoutOrFatal()
	}
	// After EOF or the first signal the exit stays 0, also when stdout
	// fails during the drain (FR-015, AQ).
	cause = b.shutdown(cause, heldCause)
	if cause != nil && cause.Code != 0 {
		return cause
	}
	return nil
}

// stdoutCause is the exit cause of a failed stdout or an exhausted error
// reserve; nil when neither happened, or when it happened after EOF or the
// first signal, which then fix the exit at 0 (FR-015, AQ).
func (b *Bridge) stdoutCause() *ExitError {
	// Either one recorded before the end decides, whichever Run sees first.
	select {
	case <-b.w.failed:
		if !b.w.failedAfterEnd.Load() {
			return &ExitError{Code: 1, Line: msgStdoutFailedLine}
		}
	default:
	}
	select {
	case <-b.w.exhausted:
		if !b.w.exhaustedAfterEnd.Load() {
			return &ExitError{Code: 1, Line: msgStdoutFailedLine}
		}
	default:
	}
	return nil
}

// stdoutOrFatal resolves a stdout failure seen first by Run: a fatal cause
// recorded before EOF or the first signal still wins over it (it was
// recorded first, or the stdout failure came after the end).
func (b *Bridge) stdoutOrFatal() (cause, heldCause *ExitError) {
	select {
	case fatal := <-b.exitCh:
		if !fatal.afterEnd {
			return fatal, nil
		}
		heldCause = fatal
	default:
	}
	return b.stdoutCause(), heldCause
}

// ExitBudget is what is left of the shutdown's 5 s bound (FR-015) for the
// caller's own last writes, at most limit; limit when no shutdown began.
func (b *Bridge) ExitBudget(limit time.Duration) time.Duration {
	at := b.shutdownAt.Load()
	if at == 0 {
		return limit
	}
	left := shutdownLimit - time.Since(time.Unix(0, at))
	return min(max(left, 0), limit)
}

// terminate records the first terminal cause and triggers shutdown.
func (b *Bridge) terminate(e *ExitError) {
	b.exitOnce.Do(func() {
		e.afterEnd = b.inputEnded.Load() || b.signalled()
		b.exitCh <- e            // buffered; recorded before the reader can see terminated
		b.terminated.Store(true) // the stdin reader admits nothing more
	})
}

func (b *Bridge) currentGen() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

// stopping reports that no new send may start: shutdown began, stdin
// ended, or the first signal arrived (FR-015). The last two are seen at
// once, before Run starts the shutdown.
func (b *Bridge) stopping() bool {
	select {
	case <-b.stopSend:
		return true
	default:
		// A recorded fatal cause stops new sends too, before Run sees it;
		// so does a failed stdout or an exhausted error reserve.
		return b.inputEnded.Load() || b.signalled() || b.terminated.Load() || b.stdoutDown()
	}
}

// stdoutDown reports that stdout failed or the error reserve ran out.
func (b *Bridge) stdoutDown() bool {
	if b.w == nil {
		return false
	}
	select {
	case <-b.w.failed:
		return true
	case <-b.w.exhausted:
		return true
	default:
		return false
	}
}

// signalled reports that Run's context was cancelled (the first signal).
func (b *Bridge) signalled() bool {
	return b.runCtx != nil && b.runCtx.Err() != nil
}

// shutdown implements FR-015: stop sending, let in-flight requests finish for
// up to 2 s, cancel them, DELETE the session, drain stdout; at most 5 s.
// shutdown stops the bridge and returns the effective cause. After EOF or
// the first signal it stays clean; a fatal cause recorded during the grace
// period only decides the error the held requests get.
func (b *Bridge) shutdown(cause, heldCause *ExitError) *ExitError {
	b.shutdownAt.CompareAndSwap(0, time.Now().UnixNano())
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
	held := cause
	if held == nil {
		held = heldCause
	}
	if held == nil {
		// EOF or the first signal ends with exit 0 (FR-015); a fatal outcome
		// recorded during the grace period still decides what the held
		// requests are told.
		select {
		case fatal := <-b.exitCh:
			held = fatal
		default:
		}
	}
	b.deleteSession()
	if held != nil && held.Code != 0 {
		b.failHeld(held)
	}
	b.w.drain(writerDrain)
	return cause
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
	msg := msgNotDelivered
	switch {
	case strings.HasPrefix(cause.Line, msgNotRunningPrefix) || cause.Line == msgNotRunningFixed:
		msg = cause.Line
	case cause.Line == msgInitializedWithheldLine:
		// FR-009a's "lost-connection error" for requests that were never
		// sent: the not-delivered message (the error table has no other
		// form, and "may have been processed" would be false).
	case strings.HasPrefix(cause.Line, msgSessionStartPrefix):
		msg = cause.Line
	}
	// A request admitted after this snapshot is answered at admission.
	b.heldFailed, b.heldFailMsg = true, msg
	b.mu.Unlock()
	for _, p := range held {
		b.emitError(p.msg, codeInternal, msg, nil)
	}
}

// deleteSession ends the HTTP session (best effort, ≤2 s, own context).
func (b *Bridge) deleteSession() {
	b.mu.Lock()
	t, sh, gone := b.target, b.sess, b.sessionGone
	b.mu.Unlock()
	if gone {
		return
	}
	b.deleteSessionTarget(t, sh)
}

func (b *Bridge) deleteSessionTarget(t *target, sh sessionHeaders) {
	if t == nil || sh.id == "" {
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
		if err != nil && !errors.Is(err, io.EOF) {
			// A read failure is not the end of input: the partial line is
			// not used and the bridge exits 1 (FR-015).
			return err
		}
		eof := err != nil
		if eof {
			// The end is recorded at once, before the last line (if any) is
			// examined, so nothing queued is sent after EOF (FR-015).
			b.inputEnded.Store(true)
		}
		if len(bytes.TrimSpace(line)) > 0 {
			if b.terminated.Load() || (!eof && b.stopping()) {
				return nil
			}
			b.handleLine(line)
			if b.terminated.Load() {
				return nil
			}
		}
		if eof {
			return nil // EOF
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
		if len(line) > maxFrame {
			return nil, errFrameTooLarge
		}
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
		// An invalid first initialize ends the bridge: no session can
		// follow (FR-009a).
		if looksLikeInitialize(line) {
			b.mu.Lock()
			first := b.phase == phaseNew
			b.mu.Unlock()
			if first {
				b.terminate(&ExitError{Code: 1, Line: msgInitInvalidLine})
			}
		}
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

// looksLikeInitialize reports whether an invalid frame names the initialize
// method (lenient decode; used only to end the bridge).
func looksLikeInitialize(line []byte) bool {
	// Every top-level "method" member counts, not only the last one: a
	// frame refused for a duplicate member still names initialize.
	dec := json.NewDecoder(bytes.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return false
		}
		var method string
		if k, _ := key.(string); strings.EqualFold(k, "method") && json.Unmarshal(v, &method) == nil && method == "initialize" {
			return true
		}
	}
	return false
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
	// The credential check comes first: its terminal handling of a first
	// initialize must not be bypassed by another refusal (FR-009a).
	if !b.idHasCredential(m.id) && valueKind(m.id) == 's' && strings.HasPrefix(decodeString(m.id), reservedIDPrefix) {
		b.reply(errorFrame(nil, codeInvalidRequest, msgReservedID, nil))
		if m.method == "initialize" {
			b.terminateFirstInit(msgInitInvalidLine) // a refused first initialize ends the bridge
		}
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
	if m.method == "server/discover" {
		// Answered by the bridge in every phase (contracts/cli.md).
		b.emitError(m, codeMethodNotFound, msgMethodNotFound, nil)
		return
	}
	if ph == phaseNew {
		b.emitError(m, codeInvalidRequest, msgInitializeFirst, nil)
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
func (b *Bridge) terminateIfFirstInit() { b.terminateFirstInit(msgCredentialInBody) }

func (b *Bridge) terminateFirstInit(line string) {
	b.mu.Lock()
	first := b.phase == phaseNew
	b.mu.Unlock()
	if first {
		b.terminate(&ExitError{Code: 1, Line: line})
	}
}

func (b *Bridge) clientNotification(m *message) {
	if m.method == "initialize" {
		// An initialize without an id is never forwarded; as the first one
		// it is an invalid first initialize and ends the bridge (FR-009a).
		b.mu.Lock()
		first := b.phase == phaseNew
		b.mu.Unlock()
		if first {
			b.reply(errorFrame(nil, codeInvalidRequest, msgInvalidRequest, nil))
			b.terminate(&ExitError{Code: 1, Line: msgInitInvalidLine})
		} else {
			b.log.Debug("dropping an initialize without an id")
		}
		return
	}
	if m.method == "notifications/initialized" {
		b.mu.Lock()
		later := b.phase == phaseNew || b.initializedIn
		b.mu.Unlock()
		if later {
			return // only the first one is used (FR-009a)
		}
	}
	if m.credFound {
		b.o.Diag(msgWithheldLine)
		if m.method == "notifications/initialized" {
			b.terminate(&ExitError{Code: 1, Line: msgInitializedWithheldLine})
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
		// One critical section: the initialize worker reads msgInitialized
		// under the same lock when it moves to phaseInitialized.
		b.mu.Lock()
		if b.phase == phaseNew || b.initializedIn {
			b.mu.Unlock()
			return
		}
		b.initializedIn = true
		if b.phase == phaseInitialized {
			b.mu.Unlock()
			go b.completeHandshake(m)
			return
		}
		b.initReq.msgInitialized = m
		b.mu.Unlock()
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
	if b.heldFailed {
		// failHeld already took its snapshot: nothing will send this.
		msg := b.heldFailMsg
		b.mu.Unlock()
		if p.request {
			b.emitError(p.msg, codeInternal, msg, nil)
		}
		return
	}
	if len(b.queue) >= maxHeldMessages || b.queueBytes+len(p.msg.raw) > maxHeldBytes {
		b.mu.Unlock()
		if p.request {
			b.emitError(p.msg, codeInternal, msgTooManyPending, nil)
		} else {
			b.o.Diag(msgNotifDroppedLine)
		}
		return
	}
	if p.request {
		b.pending[p.msg.idKey] = p
	}
	b.queue = append(b.queue, p)
	b.queueBytes += len(p.msg.raw)
	b.startReopenLocked()
	b.queueCond.Broadcast()
	b.mu.Unlock()
}

// dispatcher releases queued messages in stdin order once the gate is open,
// with at most 32 ordinary POSTs in flight (FR-007).
func (b *Bridge) dispatcher() {
	slots := make(chan struct{}, maxInflightPOSTs)
	for {
		// A message stays queued (and charged to the held budget) until a
		// POST slot is free.
		select {
		case slots <- struct{}{}:
		case <-b.stopSend:
			return
		}
		b.mu.Lock()
		for !b.stopping() && !b.lost && (!b.gateOpen || len(b.queue) == 0) {
			b.queueCond.Wait()
		}
		if b.stopping() || b.lost || !b.inflight.add() {
			b.mu.Unlock()
			return
		}
		p := b.queue[0]
		b.queue[0] = nil
		b.queue = b.queue[1:]
		b.queueBytes -= len(p.msg.raw)
		b.trackLocked(p)
		b.mu.Unlock()
		go func() {
			defer func() { <-slots; b.inflight.Done() }()
			b.sendOrdinary(p)
		}()
	}
}

// trackLocked marks p dispatched on the current generation; sendOrdinary
// removes it when it is done.
func (b *Bridge) trackLocked(p *pending) {
	p.sent = true
	p.gen = b.gen
	p.ex = b.genExchange(p.gen, nil)
	p.wrote = make(chan struct{})
	b.nextSeq++
	p.seq = b.nextSeq
	b.dispatched[p] = struct{}{}
}

// genGate returns a check, run right before an exchange's first byte, that
// its generation is still current and nothing stopped the bridge.
// genGate returns the gate of an exchange of generation gen; it runs with
// b.mu held (exchange.lock).
func (b *Bridge) genGate(gen uint64) func() bool {
	return func() bool {
		return b.gen == gen && !b.lost && !b.stopping() // FR-015: nothing new after shutdown starts
	}
}

// genExchange is an exchange of generation gen whose gate (and live, when
// set; also run with b.mu held) is checked atomically with its first byte.
func (b *Bridge) genExchange(gen uint64, live func() bool) *exchange {
	g := b.genGate(gen)
	gate := g
	if live != nil {
		gate = func() bool { return g() && live() }
	}
	return &exchange{gate: gate, lock: &b.mu}
}

func (b *Bridge) finish(p *pending) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.finishLocked(p)
}

func (b *Bridge) finishLocked(p *pending) bool {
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
	if p == nil || p.done || p.cancelled {
		b.mu.Unlock()
		return // unknown, completed, or already cancelled (coalesced)
	}
	p.cancelled = true
	if !p.sent {
		// Held: discarded locally, nothing is forwarded, its queue slot is
		// released at once.
		p.done = true
		delete(b.pending, key)
		for i, q := range b.queue {
			if q == p {
				b.queue = slices.Delete(b.queue, i, i+1) // clears the vacated slot
				b.queueBytes -= len(p.msg.raw)
				break
			}
		}
		b.mu.Unlock()
		return
	}
	if p.gen != b.gen {
		b.mu.Unlock()
		return
	}
	gen, wrote := p.gen, p.wrote
	// A request that has not committed its first byte is fenced and dropped
	// locally; no cancellation is sent and its id is not reserved. Otherwise
	// the cancellation waits until the request body was written (FR-009).
	// Fenced under b.mu, which the commitment also holds: the cancellation
	// and the first byte cannot both win.
	if p.ex.fenceIfUnwritten() {
		b.mu.Unlock()
		return
	}
	b.reserveID(key)
	b.mu.Unlock()
	if !b.inflight.add() {
		return
	}
	go func() {
		defer b.inflight.Done()
		select {
		case <-wrote:
		case <-b.stopSend:
			return
		}
		b.postControl(gen, m.raw, func() bool { // run with b.mu held
			return !p.done && b.gen == gen
		}, nil, nil)
	}()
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
// core with the core's original id (FR-001). The mapping stays live until
// the reply's POST finished, so progress queued before it still goes out and
// a core cancellation that arrives first still drops it.
func (b *Bridge) clientResponse(m *message) {
	if valueKind(m.id) != 's' {
		return
	}
	bid := decodeString(m.id)
	b.mu.Lock()
	sr := b.srvByBridge[bid]
	if sr == nil || sr.retired || sr.replied || !sr.started || sr.gen != b.gen {
		// A request not yet written to stdout cannot have a reply: the
		// client has not seen its id.
		b.mu.Unlock()
		b.log.Debug("dropping a reply to an unknown or ended server request")
		return
	}
	sr.replied = true
	b.mu.Unlock()
	if m.credFound {
		b.o.Diag(msgWithheldLine)
		// Retired behind the progress already queued for this mapping, so
		// credential-free frames ahead of the withheld reply still go out.
		sr.serial.run(func() { b.retire(sr) })
		return
	}
	body := withID(m, sr.origID)
	b.postControl(sr.gen, body, b.mappingLive(sr), &sr.serial, func() { b.retire(sr) })
}

// mappingLive reports whether sr is still mapped; it runs with b.mu held.
func (b *Bridge) mappingLive(sr *srvReq) func() bool {
	return func() bool {
		return !sr.retired && b.gen == sr.gen
	}
}

func (b *Bridge) retire(sr *srvReq) {
	b.mu.Lock()
	b.retireLocked(sr)
	b.mu.Unlock()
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
	if sr == nil || sr.retired || sr.replied || !sr.started || sr.gen != b.gen {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	off := m.paramsOff + memberOffset(m.params, "progressToken")
	body := replaceSpan(m.raw, off, len(tok), sr.origToken)
	b.postControl(sr.gen, body, b.mappingLive(sr), &sr.serial, nil)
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
				q.items = nil // drop the drained backing array
				q.running = false
				q.mu.Unlock()
				return
			}
			next := q.items[0]
			q.items[0] = nil // a dequeued closure (and its body) is released
			q.items = q.items[1:]
			q.mu.Unlock()
			next()
		}
	}()
}

// postControl posts a generation-bound control frame (a reply, progress or
// cancellation) on the control lane. It is dropped, never resent, when its
// generation ended or its POST fails; an answer that proves the session gone
// or the instance changed ends the generation (FR-009). Every body is
// checked for the credential after the bridge restored the core's id or
// token (FR-005). after, when set, runs once the frame is done.
func (b *Bridge) postControl(gen uint64, body []byte, live func() bool, q *serialQueue, after func()) {
	if b.frameHasCredential(body) {
		b.o.Diag(msgWithheldLine)
		// Behind the frames already queued on this lane, so a withheld
		// reply does not retire its mapping ahead of earlier progress.
		if after != nil {
			if q != nil {
				q.run(after)
			} else {
				after()
			}
		}
		return
	}
	if !b.inflight.add() {
		return
	}
	run := func() {
		defer b.inflight.Done()
		if after != nil {
			defer after()
		}
		select {
		case b.ctlSem <- struct{}{}:
		case <-b.stopSend:
			return
		}
		defer func() { <-b.ctlSem }()
		if b.stopping() {
			return
		}
		ex := b.genExchange(gen, live)
		b.mu.Lock()
		ok := ex.gate()
		b.mu.Unlock()
		if !ok {
			return
		}
		// The liveness of the mapping or request is checked again, with
		// b.mu held, as the first byte is committed.
		res := b.exchange(gen, body, "", false, &pending{ex: ex})
		switch {
		case res.gone && res.expired:
			b.sessionExpired(gen, true, nil)
		case res.gone:
			b.sessionLost(gen, true)
		}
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
		// The id becomes null whenever the withheld form is used (FR-005).
		frame = errorFrame(nil, code, fixedPart(msg), nil)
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
	b.relayResponseUntil(p, resp, b.reqCtx.Done())
}

// relayResponseUntil is relayResponse whose wait for stdout room ends at
// stop; it reports whether the frame was queued.
func (b *Bridge) relayResponseUntil(p *pending, resp *message, stop <-chan struct{}) bool {
	out := withID(resp, p.msg.id)
	if resp.credFound || b.frameHasCredential(out) {
		b.o.Diag(msgWithheldLine)
		b.emitError(p.msg, codeInternal, msgWithheld, nil)
		return true
	}
	if !b.w.enqueue(outFrame{data: out}, stop) {
		b.log.Debug("response not queued")
		return false
	}
	return true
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
	gone     bool // the answer proves the session gone or the instance changed
	expired  bool // a 404 from the instance the session was made with
	tooLarge bool
}

// sendOrdinary sends one ordinary client message and answers it.
func (b *Bridge) sendOrdinary(p *pending) {
	defer func() {
		p.closeWrote()
		b.mu.Lock()
		delete(b.dispatched, p)
		b.mu.Unlock()
	}()
	b.mu.Lock()
	gen := p.gen
	b.mu.Unlock()
	matchKey := ""
	if p.request {
		matchKey = p.msg.idKey
	}
	res := b.exchange(gen, p.msg.raw, matchKey, p.request, p)
	b.noteState(p, res)
	switch {
	case res.expired:
		b.sessionExpired(gen, res.gone, p)
	case res.endsGen:
		b.sessionLost(gen, res.gone)
	}
	b.mu.Lock()
	requeued := p.requeued
	b.mu.Unlock()
	if requeued {
		return
	}
	if !p.request {
		if res.kind != resAccepted {
			b.o.Diag(msgNotifRejectedLine)
		}
		return
	}
	b.mu.Lock()
	cancelled := p.cancelled
	// An answer or refusal that arrives after its generation ended is not
	// relayed: the client gets the uncertain error (FR-009 cutover rule).
	if (res.kind == resRelay || res.kind == resRefusal) && b.gen != gen {
		res = exchangeResult{kind: resUncertain}
	}
	// Completed under the same lock as the checks above: a cancellation
	// read after this point finds the request done and is not sent.
	finished := b.finishLocked(p)
	b.mu.Unlock()
	if !finished {
		return
	}
	switch res.kind {
	case resRelay:
		b.relayResponse(p, res.resp)
	case resRefusal:
		b.emitError(p.msg, codeInternal, refusalMessage(res.status, res.text), nil)
	case resUndelivered:
		if cancelled {
			return // the client gave it up and it was never delivered
		}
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
// replies). p, when set, is the ordinary message being sent: its exchange
// can be fenced by a cancellation and its wrote channel is closed once the
// request was written.
func (b *Bridge) exchange(gen uint64, body []byte, matchKey string, isRequest bool, p *pending) exchangeResult {
	ex := &exchange{}
	if p != nil {
		ex = p.ex
	}
	b.mu.Lock()
	t, sh, trusted, cur := b.target, b.sess, b.trusted, b.gen
	if t == nil || gen != cur || b.lost {
		b.mu.Unlock()
		return exchangeResult{kind: resUndelivered}
	}
	exCtx, exCancel := context.WithCancel(b.reqCtx)
	defer exCancel()
	ex.cancel = exCancel
	b.live[ex] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.live, ex)
		b.mu.Unlock()
	}()
	ctx := withExchange(exCtx, ex)
	if p != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					p.closeWrote()
				}
			},
		})
	}
	req, err := t.newRequest(ctx, http.MethodPost, body, sh, b.userAgent)
	if err != nil {
		return exchangeResult{kind: resUndelivered}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		if errors.Is(err, errInstanceChanged) && !ex.possiblyWritten() {
			// The same-connection /ready proved a new core run: the session
			// is gone and nothing was written. Recorded during the shutdown
			// too, so held requests are told (the exit stays 0 after EOF).
			return exchangeResult{kind: resUndelivered, endsGen: true, gone: true}
		}
		if b.stopping() && !ex.possiblyWritten() {
			return exchangeResult{kind: resUndelivered} // shutdown, not a lost session
		}
		if ex.isFenced() && !ex.possiblyWritten() {
			return exchangeResult{kind: resUndelivered} // fenced by a cancellation or a cutover
		}
		if !ex.possiblyWritten() {
			return exchangeResult{kind: resUndelivered, endsGen: true}
		}
		return exchangeResult{kind: resUncertain}
	}
	defer func() { exCancel(); _ = resp.Body.Close() }() // cancel first: it unblocks a read in progress
	return b.classify(resp, gen, sh, trusted, matchKey, isRequest, exCtx.Done())
}

// classify applies FR-009's ordered table to an answer. stop ends a wait
// for stdout room (the exchange's own context: a cutover cancels it).
func (b *Bridge) classify(resp *http.Response, gen uint64, sh sessionHeaders, trusted bool, matchKey string, isRequest bool, stop <-chan struct{}) exchangeResult {
	if sh.instance != "" {
		// Every value counts: a second, conflicting id is an instance change.
		got, one := singleInstance(resp.Header)
		if !one || got != sh.instance {
			_ = resp.Body.Close()
			if trusted && resp.StatusCode == http.StatusNotFound && got != "" && sessionHeadersBounded(resp.Header) {
				return exchangeResult{kind: resUndelivered, endsGen: true, gone: true, status: resp.StatusCode}
			}
			// Only another instance id proves the session gone; a missing
			// one (e.g. a gateway's own answer) still gets the cleanup DELETE.
			return exchangeResult{kind: resUncertain, endsGen: true, gone: one && got != "", status: resp.StatusCode}
		}
	}
	status := resp.StatusCode
	if !sessionHeadersBounded(resp.Header) {
		// Headers over FR-014's bounds make a later answer uncertain; a 404
		// still ends the generation.
		_ = resp.Body.Close()
		return exchangeResult{kind: resUncertain, status: status, endsGen: status == http.StatusNotFound}
	}
	if status >= 200 && status < 300 {
		if !isRequest {
			// Any 2xx completes a notification or reply; the body is not
			// waited for.
			return exchangeResult{kind: resAccepted, status: status}
		}
		if isEventStream(resp.Header.Get("Content-Type")) {
			return b.readPostStream(resp.Body, gen, matchKey, false, status, stop)
		}
		return b.readJSONAnswer(resp.Body, matchKey, status)
	}
	body, complete := readRefusalBody(resp)
	if m := matchingBodyResponse(body, complete, isEventStream(resp.Header.Get("Content-Type")), matchKey, b.o.Credential, false); m != nil {
		return exchangeResult{kind: resRelay, resp: m, status: status}
	}
	text := refusalText(body, b.o.Credential)
	switch {
	case trusted && status == http.StatusNotFound:
		return exchangeResult{kind: resUndelivered, endsGen: true, gone: true, expired: true, status: status, text: text}
	case trusted && status >= 300 && status < 500 && status != http.StatusRequestTimeout:
		return exchangeResult{kind: resRefusal, status: status, text: text}
	case !isRequest && status < 500 && status != http.StatusNotFound:
		return exchangeResult{kind: resRefusal, status: status, text: text}
	}
	gone := status == http.StatusNotFound
	return exchangeResult{kind: resUncertain, status: status, text: text, endsGen: gone, expired: gone}
}

func (b *Bridge) readJSONAnswer(body io.Reader, matchKey string, status int) exchangeResult {
	raw, err := io.ReadAll(io.LimitReader(body, maxFrame+1))
	if len(raw) > maxFrame {
		// Checked first: the size reason wins over a later read error.
		return exchangeResult{kind: resUncertain, status: status, tooLarge: true}
	}
	if err != nil {
		return exchangeResult{kind: resUncertain, status: status}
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
// stop ends a wait for stdout room (the initialize exchange passes its own
// deadline, so a slow stdout cannot hold the handshake past it).
// For the initialize exchange, a matching result that is not a valid
// initialize result is an invalid event (FR-014): discarded, read on.
func (b *Bridge) readPostStream(body io.Reader, gen uint64, matchKey string, initialize bool, status int, stop <-chan struct{}) exchangeResult {
	sr := newSSEReader(body)
	for {
		data, err := sr.next()
		if err != nil {
			return exchangeResult{kind: resUncertain, status: status, tooLarge: errors.Is(err, errFrameTooLarge)}
		}
		m, perr := parseFrame(data, b.o.Credential)
		if perr != nil {
			b.log.Debug("discarding an invalid event")
			continue
		}
		switch m.kind {
		case kindResponse:
			if m.idKey == matchKey {
				if initialize && m.errorObj == nil {
					if _, ok := validInitializeResult(m.result); !ok {
						b.log.Debug("discarding an invalid initialize result")
						continue
					}
				}
				return exchangeResult{kind: resRelay, resp: m, status: status}
			}
			b.log.Debug("dropping a response with another id on a POST stream")
		case kindRequest:
			b.serverRequest(m, gen, stop)
		case kindNotification:
			b.serverNotification(m, gen, stop)
		}
	}
}

// rejectServerRequestLocked answers a server request with a synthesised
// error; its original id stays reserved until that POST is done, so a
// duplicate cannot reach the client meanwhile. It runs with b.mu held and
// releases it.
func (b *Bridge) rejectServerRequestLocked(gen uint64, m *message, code int, msg string) {
	key := srvRejectKey{gen: gen, idKey: m.idKey}
	b.srvRejecting[key] = struct{}{}
	b.mu.Unlock()
	released := false
	release := func() {
		b.mu.Lock()
		if !released {
			released = true
			delete(b.srvRejecting, key)
		}
		b.mu.Unlock()
	}
	b.postControl(gen, errorFrame(m.id, code, msg, nil), nil, nil, release)
	if b.stopping() {
		release() // a POST refused at shutdown never runs its after-step
	}
}

// serverRefusal is the error a refused server request gets: the withheld
// error when the frame carries the credential, which wins over the other
// refusals (FR-005).
func (b *Bridge) serverRefusal(m *message, code int, msg string) (int, string, bool) {
	if m.credFound || b.frameHasCredential(m.raw) {
		return codeInternal, msgWithheld, true
	}
	return code, msg, false
}

// refuseServerRequestLocked is rejectServerRequestLocked after
// serverRefusal; it runs with b.mu held and releases it.
func (b *Bridge) refuseServerRequestLocked(gen uint64, m *message, code int, msg string) {
	code, msg, withheld := b.serverRefusal(m, code, msg)
	b.rejectServerRequestLocked(gen, m, code, msg)
	if withheld {
		b.o.Diag(msgWithheldLine)
	}
}

// serverRequest writes a core→client request under a bridge-unique id and
// progress token (FR-001, FR-009).
func (b *Bridge) serverRequest(m *message, gen uint64, stop <-chan struct{}) {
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
	if _, rejecting := b.srvRejecting[srvRejectKey{gen: gen, idKey: m.idKey}]; rejecting || b.srvByOrig[m.idKey] != nil {
		b.mu.Unlock()
		b.log.Debug("dropping a server request whose id is still outstanding")
		return
	}
	if len(b.srvByBridge) >= maxServerRequests {
		b.refuseServerRequestLocked(gen, m, codeInternal, msgTooManyServerReqs)
		return
	}
	if tok != nil && (len(tok) > maxProgressToken || (valueKind(tok) != 's' && valueKind(tok) != 'n')) {
		b.refuseServerRequestLocked(gen, m, codeInvalidParams, msgProgressTooLarge)
		return
	}
	b.nextSrv++
	sr := &srvReq{
		bridgeID: serverRequestIDStart + strconv.FormatUint(gen, 10) + "-" + strconv.FormatUint(b.nextSrv, 10),
		origID:   append([]byte(nil), m.id...),
		origKey:  m.idKey,
		gen:      gen,
	}
	if tok != nil {
		b.nextTok++
		sr.token = progressTokenStart + strconv.FormatUint(gen, 10) + "-" + strconv.FormatUint(b.nextTok, 10)
		sr.origToken = append([]byte(nil), tok...)
	}
	// Registered before the frame is rebuilt: the original id is reserved
	// while the (possibly large) frame is parsed and scanned outside b.mu.
	b.srvByBridge[sr.bridgeID] = sr
	b.srvByOrig[sr.origKey] = sr
	if sr.token != "" {
		b.srvTokens[sr.token] = sr
	}
	b.mu.Unlock()

	out := m.raw
	if tok != nil {
		out = replaceSpan(out, tokOff, len(tok), []byte(strconv.Quote(sr.token)))
	}
	// The id precedes or follows params; rewrite it on the current bytes.
	nm, err := parseFrame(out, "")
	if err != nil {
		b.retire(sr)
		return
	}
	out = withID(nm, []byte(strconv.Quote(sr.bridgeID)))
	if m.credFound || b.frameHasCredential(out) {
		// The original id stays reserved until the error is answered, so a
		// duplicate cannot reach the client meanwhile.
		b.mu.Lock()
		b.retireLocked(sr)
		if gen != b.gen || b.stopping() {
			b.mu.Unlock()
			return
		}
		b.rejectServerRequestLocked(gen, m, codeInternal, msgWithheld)
		b.o.Diag(msgWithheldLine)
		return
	}
	if !b.w.enqueue(outFrame{data: out, gen: gen, live: func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		if sr.retired {
			return false
		}
		sr.started = true
		return true
	}}, stop) {
		b.retire(sr) // never queued: the client will not see it
	}
}

// serverNotification writes a core notification; a core cancellation of a
// server request is written with its bridge id (FR-001).
func (b *Bridge) serverNotification(m *message, gen uint64, stop <-chan struct{}) {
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
		started := sr.started
		b.retireLocked(sr)
		b.mu.Unlock()
		if !started {
			return // the client never saw the request
		}
		off := m.paramsOff + memberOffset(m.params, "requestId")
		out = replaceSpan(m.raw, off, len(reqID), []byte(strconv.Quote(sr.bridgeID)))
	}
	if m.credFound || b.frameHasCredential(out) {
		b.o.Diag(msgWithheldLine)
		return
	}
	b.w.enqueue(outFrame{data: out, gen: gen}, stop)
}

// sessionLost ends generation gen and the bridge, with exit 1; it does nothing
// when that generation already ended. Only an expired idle session is re-opened
// (sessionExpired); the wider recovery of FR-009b is not implemented yet. Held
// and later requests get the not-delivered error, in-flight ones finish with
// their own outcome. Every exchange of the generation that has not written
// a byte is fenced, so nothing more reaches the old target. gone records
// that the core proved the session gone (no DELETE is sent then).
func (b *Bridge) sessionLost(gen uint64, gone bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gen == gen {
		b.sessionLostLocked(gone)
	} else if b.lost && gone && gen == b.lostGen {
		b.sessionGone = true
	}
}

func (b *Bridge) sessionLostLocked(gone bool) {
	if gone {
		b.sessionGone = true
	}
	if b.lost {
		return
	}
	b.lost = true
	b.lostGen = b.gen
	// The terminal cause is recorded before the new generation is visible,
	// so a worker that observes the change cannot record its own first.
	b.terminate(&ExitError{Code: 1, Line: msgLostLine})
	b.gen++
	for ex := range b.live {
		if !ex.fenceIfUnwritten() && ex.cancel != nil {
			// Written and still unanswered: resolved as uncertain at the
			// cutover, not when its exchange happens to return (FR-009).
			ex.cancel()
		}
	}
	b.queueCond.Broadcast()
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
			var at time.Duration
			switch {
			case b.o.Wait == 0:
				at = attemptTimeout // --wait 0: one sweep, 2 s per candidate
			case remaining <= 0:
				b.notRunning()
				return
			default:
				at = min(attemptTimeout, remaining)
			}
			// The readiness probe and the initialize's pre-write phase share
			// one attempt budget.
			attemptEnd := time.Now().Add(at)
			t, err := newTarget(c, transportOptions{
				credential:      b.o.Credential,
				userAgent:       b.userAgent,
				peerCheck:       b.o.PeerCheck,
				sessionInstance: b.sessionInstance,
				dialTimeout:     attemptTimeout, // the retained transport's dials; the attempt itself is bounded by attemptEnd
				onTooOld: func() {
					b.tooOldOnce.Do(func() { b.o.Diag(msgCoreTooOldLine) })
				},
			})
			if err != nil {
				continue
			}
			if c.Kind != KindExplicit {
				ctx, cancel := context.WithDeadline(b.reqCtx, attemptEnd)
				ok := t.ready(ctx, b.userAgent)
				cancel()
				if !ok {
					continue
				}
			}
			left := time.Until(attemptEnd)
			if left <= 0 {
				continue
			}
			if _, done := b.tryInitialize(p, t, left); done {
				return
			}
		}
		if b.stopping() {
			return // stdin closed during the sweep: a clean exit, not "not running"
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
		line += " " + b.o.NotRunningHint
	}
	b.terminate(&ExitError{Code: 1, Line: line})
}

func (b *Bridge) sessionInstance() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sess.instance
}

// tryInitialize sends the client's initialize to t. It returns false only
// when the attempt proved nothing was delivered (keep waiting), along with
// the session ID returned by an accepted initialize.
func (b *Bridge) tryInitialize(p *pending, t *target, attempt time.Duration) (string, bool) {
	ctx, cancel := context.WithCancel(b.reqCtx)
	defer cancel()
	var tmu sync.Mutex
	timer := time.AfterFunc(attempt, cancel)
	stopTimer := func() {
		tmu.Lock()
		timer.Stop()
		tmu.Unlock()
	}
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			// Once written, only the handshake timeout governs the answer.
			tmu.Lock()
			if timer.Stop() {
				timer = time.AfterFunc(b.o.HandshakeTimeout, cancel)
			}
			tmu.Unlock()
		},
	}
	// Shutdown fences an initialize that has not written a byte yet.
	ex := &exchange{gate: func() bool { return !b.stopping() }}
	// A replay names the core instance the expired session was made with: the
	// core's guard refuses it on any other one, before dispatch (FR-009c).
	pinned := ""
	if p.replay {
		pinned = b.sessionInstance()
	}
	req, err := t.newRequest(httptrace.WithClientTrace(withExchange(ctx, ex), trace), http.MethodPost, p.msg.raw, sessionHeaders{instance: pinned}, b.userAgent)
	if err != nil {
		return "", false
	}
	resp, err := t.client.Do(req)
	if err != nil {
		stopTimer()
		if !ex.possiblyWritten() {
			if p.replay && (errors.Is(err, errInstanceChanged) || errors.Is(err, errCoreTooOld)) {
				b.terminate(&ExitError{Code: 1, Line: msgLostLine})
				return "", true
			}
			return "", false
		}
		b.failInitializeUnlessStopping(p, msgUncertain, nil)
		return "", true
	}
	defer func() { cancel(); _ = resp.Body.Close() }() // cancel first: it unblocks a read in progress

	// Headers first: a scoped credential needs a core that runs the
	// instance guard (FR-005a), checked before any event is read.
	instance := resp.Header.Get(headerInstance)
	sid := resp.Header.Get(headerSession)
	cred := b.o.Credential
	if !sessionHeadersBounded(resp.Header) ||
		(cred != "" && (strings.Contains(sid, cred) || strings.Contains(instance, cred))) {
		b.failInitialize(p, codeInternal, refusalMessage(resp.StatusCode, msgRefusalWithheld), nil)
		return "", true
	}
	if p.replay && instance != pinned {
		// Another core answered: a restart, not an idle expiry. Nothing of its
		// answer is adopted, so the shutdown sends it no DELETE either (the
		// expired session's id is already dropped).
		b.terminate(&ExitError{Code: 1, Line: msgLostLine})
		return "", true
	}
	if b.scoped && instance == "" {
		b.mu.Lock()
		b.target, b.sess = t, sessionHeaders{id: sid}
		b.mu.Unlock()
		b.failInitialize(p, codeInternal, msgScopedUnsupported, nil)
		return "", true
	}
	b.mu.Lock()
	b.target = t
	b.sess = sessionHeaders{id: sid, instance: instance}
	b.trusted = t.cand.Kind == KindIPC && instance != ""
	first := b.initResult
	gen := b.gen
	b.mu.Unlock()

	status := resp.StatusCode
	var res exchangeResult
	switch {
	case status >= 200 && status < 300 && isEventStream(resp.Header.Get("Content-Type")):
		res = b.readPostStream(resp.Body, gen, p.msg.idKey, true, status, ctx.Done())
	case status >= 200 && status < 300:
		res = b.readJSONAnswer(resp.Body, p.msg.idKey, status)
	default:
		body, complete := readRefusalBody(resp)
		if m := matchingRefusalError(body, complete, isEventStream(resp.Header.Get("Content-Type")), p.msg.idKey, cred); m != nil {
			res = exchangeResult{kind: resRelay, resp: m, status: status}
		} else if ctx.Err() != nil {
			// The handshake deadline (or shutdown) ended the body read: the
			// outcome is not known (FR-007).
			res = exchangeResult{kind: resUncertain, status: status}
		} else {
			b.failInitialize(p, codeInternal, refusalMessage(status, refusalText(body, cred)), nil)
			return "", true
		}
	}
	stopTimer()
	if res.kind == resRelay && ctx.Err() != nil {
		// The handshake deadline (or shutdown) ended the exchange; a result
		// the stream reader had already buffered is not accepted after it.
		res = exchangeResult{kind: resUncertain, status: status}
	}
	if res.kind == resRelay && b.currentGen() != gen {
		res = exchangeResult{kind: resUncertain}
	}
	if res.kind != resRelay {
		b.failInitializeUnlessStopping(p, msgUncertain, uncertainData(res))
		return "", true
	}
	if res.resp.errorObj != nil {
		if b.finish(p) {
			b.relayResponseUntil(p, res.resp, b.reqCtx.Done()) // accepted: never dropped (FR-009a)
		}
		line := msgInitRefusedLine
		if p.replay {
			line = msgLostLine
		}
		b.terminate(&ExitError{Code: 1, Line: line})
		return "", true
	}
	version, ok := validInitializeResult(res.resp.result)
	if !ok {
		b.failInitialize(p, codeInternal, msgUncertain, nil)
		return "", true
	}
	if !b.supportsVersion(version) {
		b.failInitialize(p, codeInternal, msgUnsupportedVersion, nil)
		return "", true
	}
	if res.resp.credFound || b.frameHasCredential(withID(res.resp, p.msg.id)) {
		// The session exists: its negotiated version still goes on the
		// cleanup DELETE (the version itself holds no credential).
		b.mu.Lock()
		if b.gen == gen && (cred == "" || !strings.Contains(version, cred)) {
			b.sess.version = version
		}
		b.mu.Unlock()
		b.o.Diag(msgWithheldLine)
		b.failInitialize(p, codeInternal, msgWithheld, nil)
		return "", true
	}
	if p.replay && !sameContract(first, res.resp.result) {
		// The client's view of the core would be wrong (Story 5.4).
		b.terminate(&ExitError{Code: 1, Line: msgLostLine})
		return "", true
	}
	b.mu.Lock()
	if b.gen != gen {
		// The generation ended while the answer was read (e.g. a reply on
		// this stream proved the session gone): no success is reported.
		b.mu.Unlock()
		b.failInitializeUnlessStopping(p, msgUncertain, uncertainData(res))
		return "", true
	}
	b.sess.version = version
	if !p.replay {
		b.initResult = res.resp.result
	}
	b.mu.Unlock()
	b.finish(p)
	// The initialize answer is queued before the phase changes, so nothing
	// that notifications/initialized unblocks can reach stdout before it.
	// Accepted above (the generation check): a matching response is never
	// dropped once accepted, even when the generation ends before stdout
	// takes it (FR-009a); a stalled stdout is the watchdog's to end.
	// The answer to a replay is the bridge's own (FR-009b).
	queued := p.replay || b.relayResponseUntil(p, res.resp, b.reqCtx.Done())
	if !queued {
		if b.stopping() {
			return "", true // the shutdown grace period ended the wait: not a stdout failure
		}
		b.terminate(&ExitError{Code: 1, Line: msgStdoutFailedLine})
		return "", true
	}
	b.mu.Lock()
	b.phase = phaseInitialized
	initializedIn := p.msgInitialized
	b.mu.Unlock()
	if initializedIn != nil {
		go b.completeHandshake(initializedIn)
	}
	return sid, true
}

// matchingRefusalError returns the matching JSON-RPC error of a complete
// non-2xx answer to initialize (FR-009).
func matchingRefusalError(body []byte, complete, sse bool, matchKey, cred string) *message {
	return matchingBodyResponse(body, complete, sse, matchKey, cred, true)
}

// matchingBodyResponse returns the matching JSON-RPC response of a complete
// non-2xx answer: the body itself, or an event of an SSE body (FR-009).
func matchingBodyResponse(body []byte, complete, sse bool, matchKey, cred string, errorOnly bool) *message {
	if !complete || matchKey == "" {
		return nil
	}
	match := func(data []byte) *message {
		if m, err := parseFrame(data, cred); err == nil && m.kind == kindResponse && m.idKey == matchKey && (!errorOnly || m.errorObj != nil) {
			return m
		}
		return nil
	}
	if !sse {
		return match(body)
	}
	sr := newSSEReader(bytes.NewReader(body))
	for {
		data, err := sr.next()
		if err != nil {
			return nil
		}
		if m := match(data); m != nil {
			return m
		}
	}
}

// failInitializeUnlessStopping answers an initialize whose outcome is
// unknown; when shutdown caused it (the grace period cancelled the POST),
// the bridge's clean exit is kept (FR-015).
// During the shutdown the cause is recorded too: it does not change the
// exit code (recorded after EOF or the signal), but held requests are told
// they were not delivered.
func (b *Bridge) failInitializeUnlessStopping(p *pending, msg string, data any) {
	b.failInitialize(p, codeInternal, msg, data)
}

// failInitialize answers the client's initialize with an error and ends the
// bridge (exit 1).
func (b *Bridge) failInitialize(p *pending, code int, msg string, data any) {
	if b.finish(p) {
		b.emitError(p.msg, code, msg, data)
	}
	if p.replay {
		b.terminate(&ExitError{Code: 1, Line: msgLostLine})
		return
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
	reopened := b.initializedMsg != nil
	b.initializedMsg = m
	b.mu.Unlock()

	res := b.timedExchange(gen, m.raw, b.o.HandshakeTimeout)
	if res.gone || res.endsGen {
		b.sessionLost(gen, res.gone)
		return
	}
	if res.kind == resUndelivered && b.stopping() {
		return // shutdown fenced it before a byte was written: a clean exit
	}
	// A refusal (even during the grace period) decides what the held
	// requests are told; the exit after EOF or a signal stays 0.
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
	go b.getStream(gen, open, time.Now().Add(b.o.HandshakeTimeout))
	select {
	case <-barrier:
	case <-time.After(b.o.HandshakeTimeout):
	case <-b.stopSend:
		return
	}
	b.mu.Lock()
	b.phase = phaseReady
	b.gateOpen = true
	if reopened {
		b.reopenedAt = time.Now()
	}
	b.queueCond.Broadcast()
	b.mu.Unlock()
	if reopened {
		b.announceLists(gen)
	}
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
		ex := b.genExchange(gen, nil)
		req, err := t.newRequest(withExchange(ctx, ex), http.MethodPost, body, sh, b.userAgent)
		if err != nil {
			done <- exchangeResult{kind: resUndelivered}
			return
		}
		resp, err := t.client.Do(req)
		if err != nil {
			switch {
			case errors.Is(err, errInstanceChanged) && !ex.possiblyWritten():
				// The same-connection /ready proved a new core run.
				done <- exchangeResult{kind: resUndelivered, endsGen: true, gone: true}
			case !ex.possiblyWritten():
				// Fenced or failed before a byte was written.
				done <- exchangeResult{kind: resUndelivered}
			default:
				done <- exchangeResult{kind: resUncertain}
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		done <- b.classify(resp, gen, sh, trusted, "", false, b.reqCtx.Done())
	}()
	return <-done
}

// getStream keeps the standalone server-to-client stream open for the
// session (FR-009a). It never resumes (no Last-Event-ID).
// startupDeadline, when set, bounds every header wait made before the
// startup barrier opened: a retry then is closed at that deadline too
// (FR-009a), not given a fresh handshake timeout.
func (b *Bridge) getStream(gen uint64, opened func(), startupDeadline time.Time) {
	barrierOpen := false
	openBarrier := func() {
		barrierOpen = true
		opened()
	}
	defer openBarrier()
	if !b.inflight.add() {
		return
	}
	defer b.inflight.Done()
	backoff := getBackoffMin
	for !b.stopping() && b.currentGen() == gen {
		b.mu.Lock()
		t, sh, trusted := b.target, b.sess, b.trusted
		b.mu.Unlock()
		ex := b.genExchange(gen, nil)
		// A GET that sends no headers within the handshake timeout is closed
		// and handled as a dropped stream (FR-009a).
		ctx, cancel := context.WithCancel(b.reqCtx)
		b.mu.Lock()
		if b.gen == gen {
			b.streamCancel = cancel
		}
		b.mu.Unlock()
		wait := b.o.HandshakeTimeout
		if left := time.Until(startupDeadline); !barrierOpen && !startupDeadline.IsZero() && left > 0 {
			wait = min(wait, left) // past the deadline a retry gets the full timeout
		}
		var timedOut atomic.Bool
		headerTimer := time.AfterFunc(wait, func() { timedOut.Store(true); cancel() })
		req, err := t.newRequest(withExchange(ctx, ex), http.MethodGet, nil, sh, b.userAgent)
		if err != nil {
			headerTimer.Stop()
			cancel()
			return
		}
		resp, err := t.client.Do(req)
		headerTimer.Stop()
		if err != nil {
			cancel()
			if b.stopping() {
				if errors.Is(err, errInstanceChanged) && !ex.possiblyWritten() {
					b.sessionLost(gen, true) // held requests are told (exit stays 0)
				}
				return
			}
			if timedOut.Load() && !errors.Is(err, errInstanceChanged) {
				// Our own header deadline (also the startup barrier's): a
				// dropped stream, retried with backoff (FR-009a).
				openBarrier()
			} else if !ex.possiblyWritten() {
				// Dial failure: the core went away (or a new run answered).
				b.sessionLost(gen, errors.Is(err, errInstanceChanged))
				return
			}
		} else {
			done := b.handleGETAnswer(resp, gen, sh, trusted, openBarrier, ctx.Done())
			_ = resp.Body.Close()
			cancel()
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
// must not be retried. stop ends a wait for stdout room (the stream's own
// context: a cutover cancels it).
func (b *Bridge) handleGETAnswer(resp *http.Response, gen uint64, sh sessionHeaders, trusted bool, opened func(), stop <-chan struct{}) bool {
	if got, one := singleInstance(resp.Header); sh.instance != "" && (!one || got != sh.instance) {
		b.sessionLost(gen, one && got != "") // a missing id does not prove the session gone
		return true
	}
	if !sessionHeadersBounded(resp.Header) {
		if resp.StatusCode == http.StatusNotFound {
			// The status alone proves the session gone: end the generation
			// before the barrier opens, as for a bounded 404.
			b.sessionLost(gen, trusted)
			opened()
			return true
		}
		// Headers over FR-014's bounds: nothing of this stream is used.
		opened()
		b.log.Warn("standalone server stream answer exceeded the header bounds; continuing without it")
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
					b.o.Diag(msgStreamTooLargeLine)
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
				b.serverRequest(m, gen, stop)
			case kindNotification:
				b.serverNotification(m, gen, stop)
			}
		}
	case status == http.StatusMethodNotAllowed:
		opened()
		return true
	case status == http.StatusNotFound:
		// End the generation before the barrier opens, so no held message
		// is released toward a session the GET proved gone.
		b.sessionExpired(gen, trusted, nil)
		opened()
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
