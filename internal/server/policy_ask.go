package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 step 7 (FR-050 to FR-053, slice 7b): the `ask` effect.
//
// DecideCall names the ask rule (Decision.Ask); askBeforeDispatch, which
// every door runs after all of its other gates, asks a person through MCP
// elicitation and dispatches only on `accept` with `approve: true`.
//
// Who can be asked (FR-052): a session authenticated with a client's own
// credential (a Spec 108 client credential minted by connect, or a Spec 132
// browser login of that client) whose client id is on policy_ask_clients,
// and which declares form elicitation on this request. Everything else (a
// regular agent token, also one that reports a supported client's name, an
// administrator key, an anonymous caller, the REST replay door) is refused
// with approval_unavailable and nothing is sent.
//
// Two delivery forms, by the protocol of the request:
//
//   - 2025-06-18 / 2025-11-25 (legacy): the proxy sends elicitation/create on
//     the calling session and waits at most askTimeout. One prompt per
//     session at a time, up to askQueueDepth more waiting. The limit units of
//     the call are given back while the person decides. After `accept` the
//     credential is checked again (revoked, rotated, expired) and steps 1-6
//     run again against the revision in force, charging the limit units then
//     (FR-050); a refusal there wins, and so does a changed revision.
//   - 2026-07-28 (modern): the proxy answers the call with
//     resultType input_required carrying the prompt, keeping a pending
//     record bound to the credential, door, profile, tool, exact arguments,
//     rule id and revision. The client calls tools/call again with
//     inputResponses; the call then runs every gate again (a new request,
//     credential checked by the transport), and the answer counts only when
//     its requestState names a pending record this proxy issued, the record
//     matches the call exactly, has not expired (askTimeout) and was not used
//     before. requestState is a random handle: nothing in it is read.
//
// A call nested in code_execution waits for the answer on a legacy session.
// On a modern session it is refused with approval_unavailable: the paused
// script cannot be resumed by a second request (a follow-up).

const (
	// askTimeout is how long a prompt waits for an answer (FR-050).
	askTimeout = 120 * time.Second
	// askArgsLimit is the most bytes of rendered arguments a prompt shows
	// (contracts/cli-and-mcp.md: the person must see the whole call).
	askArgsLimit = 4 * 1024
	// askQueueDepth is how many more prompts may wait behind the open one on
	// a session (research R13); on a modern session it bounds the pending
	// records of one credential (open + queued).
	askQueueDepth = 4
	// askInputKey is the key of the proxy's prompt in inputRequests.
	askInputKey = "mcpproxy_policy_approval"
)

// policyAskState is the core's ask bookkeeping: the pending records of the
// modern form and the per-session prompt queues of the legacy form.
type policyAskState struct {
	mu       sync.Mutex
	pending  map[string]*pendingAsk
	sessions map[string]*askSessionQueue

	// now and timeout are settable by tests; unset = time.Now / askTimeout.
	now     atomic.Pointer[func() time.Time]
	timeout atomic.Int64
}

// askBinding is what a pending prompt was issued for. An answer counts only
// for a call that matches it field for field.
type askBinding struct {
	Credential string
	Door       string
	Profile    string
	Server     string
	Tool       string
	ArgsHash   string
	Rule       string
	Revision   uint64
}

type pendingAsk struct {
	binding askBinding
	expires time.Time
}

type askSessionQueue struct {
	slot    chan struct{}
	waiting int
}

func (s *policyAskState) clock() time.Time {
	if now := s.now.Load(); now != nil {
		return (*now)()
	}
	return time.Now()
}

func (s *policyAskState) wait() time.Duration {
	if d := s.timeout.Load(); d > 0 {
		return time.Duration(d)
	}
	return askTimeout
}

// issue records a pending prompt and returns its handle. It refuses when
// the credential already has askQueueDepth+1 prompts open (one shown plus askQueueDepth waiting, as on a legacy session).
func (s *policyAskState) issue(b askBinding) (string, bool) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]*pendingAsk{}
	}
	open := 0
	for id, p := range s.pending {
		if !now.Before(p.expires) {
			delete(s.pending, id)
			continue
		}
		if p.binding.Credential == b.Credential {
			open++
		}
	}
	if open > askQueueDepth {
		return "", false
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", false
	}
	id := base64.RawURLEncoding.EncodeToString(raw[:])
	s.pending[id] = &pendingAsk{binding: b, expires: now.Add(s.wait())}
	return id, true
}

// take removes and returns the pending prompt id names (single use), and
// whether it was still within its time.
func (s *policyAskState) take(id string) (*pendingAsk, bool) {
	if id == "" {
		return nil, false
	}
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil {
		return nil, false
	}
	delete(s.pending, id)
	return p, now.Before(p.expires)
}

var errAskQueueFull = errors.New("too many approval prompts are waiting on this session")

// acquire waits for the session's one prompt slot.
func (s *policyAskState) acquire(ctx context.Context, sessionID string) (func(), error) {
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]*askSessionQueue{}
	}
	q := s.sessions[sessionID]
	if q == nil {
		q = &askSessionQueue{slot: make(chan struct{}, 1)}
		s.sessions[sessionID] = q
	}
	if q.waiting > askQueueDepth {
		s.mu.Unlock()
		return nil, errAskQueueFull
	}
	q.waiting++
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		q.waiting--
		if q.waiting == 0 {
			delete(s.sessions, sessionID)
		}
		s.mu.Unlock()
	}
	timer := time.NewTimer(s.wait())
	defer timer.Stop()
	select {
	case q.slot <- struct{}{}:
		return func() { <-q.slot; done() }, nil
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	case <-timer.C:
		done()
		return nil, errAskQueueFull
	}
}

// askTarget is the session a prompt goes to.
type askTarget struct {
	modern     bool
	session    mcpserver.SessionWithElicitation // legacy only
	sessionKey string
	credential string
}

// askCredentialKey identifies the credential of ac (never logged).
func askCredentialKey(ac *auth.AuthContext) string {
	return string(ac.CredentialKind) + "|" + ac.CredentialID + "|" + ac.TokenGeneration + "|" + ac.GrantID + "|" + ac.ClientID
}

// askClientCredential reports whether ac is a client's own credential: a
// Spec 108 client credential or a Spec 132 browser login.
func askClientCredential(ac *auth.AuthContext) bool {
	if ac == nil || ac.Anonymous || ac.ClientID == "" {
		return false
	}
	switch ac.CredentialKind {
	case auth.CredentialKindAgentToken:
		return ac.Type == auth.AuthTypeAgent && ac.TokenKind == auth.KindClient
	case auth.CredentialKindOAuth:
		return ac.GrantID != ""
	}
	return false
}

// formElicitation reports whether caps declare form elicitation (an empty
// capability object means form, as in 2025-11-25).
func formElicitation(caps *mcp.ClientCapabilities) bool {
	if caps == nil || caps.Elicitation == nil {
		return false
	}
	return caps.Elicitation.Form != nil || caps.Elicitation.URL == nil
}

// askTargetFor decides whether this call's session can be asked (FR-052);
// why says why not.
func (p *MCPProxyServer) askTargetFor(ctx context.Context, door string) (askTarget, string) {
	if door == storage.PolicyDoorRESTReplay {
		return askTarget{}, "the REST door has no session to ask on"
	}
	ac := auth.AuthContextFromContext(ctx)
	if !askClientCredential(ac) {
		return askTarget{}, "only a session that signed in with a supported client's own credential can be asked"
	}
	clients := p.currentConfig().EffectivePolicyAskClients()
	if !slices.Contains(clients, ac.ClientID) {
		return askTarget{}, fmt.Sprintf("client %q is not on policy_ask_clients", ac.ClientID)
	}
	t := askTarget{credential: askCredentialKey(ac)}
	if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
		info := mcpserver.RequestProtocolInfoFromContext(ctx)
		if info == nil || !formElicitation(info.ClientCapabilities) {
			return askTarget{}, "the client does not declare form elicitation"
		}
		if door == storage.PolicyDoorCodeExecution {
			return askTarget{}, "a call inside code_execution cannot wait for approval on a 2026-07-28 session; call the tool directly"
		}
		t.modern = true
		return t, ""
	}
	sess := mcpserver.ClientSessionFromContext(ctx)
	if sess == nil {
		return askTarget{}, "the call has no MCP session to ask on"
	}
	info, ok := sess.(mcpserver.SessionWithClientInfo)
	if !ok {
		return askTarget{}, "the client's capabilities are unknown"
	}
	caps := info.GetClientCapabilities()
	es, ok := sess.(mcpserver.SessionWithElicitation)
	if !ok || !formElicitation(&caps) {
		return askTarget{}, "the client does not declare form elicitation"
	}
	t.session, t.sessionKey = es, sess.SessionID()
	return t, ""
}

// askPrompt renders the elicitation of contracts/cli-and-mcp.md.
func askPrompt(server, tool, ruleID, rendered string) mcp.ElicitationParams {
	return mcp.ElicitationParams{
		Mode: mcp.ElicitationModeForm,
		Message: fmt.Sprintf("mcpproxy policy: approve this call?\nTool: %s:%s\nArguments: %s\nRule: %s",
			server, tool, rendered, ruleID),
		RequestedSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approve": map[string]any{"type": "boolean", "title": "Approve this call", "default": false},
			},
			"required": []string{"approve"},
		},
	}
}

// approves reports whether an answer approves: accept with approve: true.
func approves(r *mcp.ElicitationResult) bool {
	if r == nil || r.Action != mcp.ElicitationResponseActionAccept {
		return false
	}
	content, ok := r.Content.(map[string]any)
	if !ok {
		return false
	}
	v, ok := content["approve"].(bool)
	return ok && v
}

// renderAskArgs is the arguments as the person sees them, and their hash.
func renderAskArgs(args map[string]any) (string, string, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(raw)
	return string(raw), hex.EncodeToString(sum[:]), nil
}

// askBeforeDispatch is step 7 (ask): it runs after every other gate of the
// door, right before the upstream call, so a person is never asked about a
// call another gate refuses. A nil result dispatches; otherwise it is the
// answer to return: a refusal, or (2026-07-28) the input_required prompt.
func (p *MCPProxyServer) askBeforeDispatch(ctx context.Context, decision *callPolicyResult) *callPolicyResult {
	if decision == nil || decision.Decision.Ask == nil {
		return nil
	}
	req, d := decision.req, decision.Decision
	target, why := p.askTargetFor(ctx, req.Door)
	if why != "" {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalUnavailable, why)
	}
	rendered, hash, err := renderAskArgs(req.Args)
	if err != nil {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalUnavailable, "the arguments cannot be shown")
	}
	if len(rendered) > askArgsLimit {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalUnavailable,
			fmt.Sprintf("the arguments are longer than %d bytes and cannot be shown in full", askArgsLimit))
	}
	b := askBinding{
		Credential: target.credential, Door: req.Door, Profile: d.Ask.Profile,
		Server: req.Server, Tool: req.Tool, ArgsHash: hash, Rule: d.Ask.ID, Revision: d.Revision,
	}
	if target.modern {
		return p.askModern(ctx, decision, b, rendered)
	}
	return p.askLegacy(ctx, decision, target, b, rendered)
}

// askModern is the 2026-07-28 form: answer with input_required, or check the
// answer the client sent with its retry.
func (p *MCPProxyServer) askModern(ctx context.Context, decision *callPolicyResult, b askBinding, rendered string) *callPolicyResult {
	req, d := decision.req, decision.Decision
	answer, hasAnswer := req.RoundTrip.InputResponses[askInputKey]
	state := req.RoundTrip.RequestState
	if state != "" || hasAnswer {
		pending, live := p.policyAsk.take(state)
		switch {
		case pending == nil && hasAnswer:
			return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the answer does not match an approval prompt this proxy has open (unknown, used or forged)")
		case pending == nil:
			// Not an answer to a prompt of ours: ask anew.
		case pending.binding != b:
			return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the answer was given for a different call, credential or policy revision; call again")
		case !live:
			return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, fmt.Sprintf("the prompt was not answered within %d s", int(p.policyAsk.wait().Seconds())))
		case !hasAnswer:
			return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the retry carries no answer to the prompt")
		default:
			var res mcp.ElicitationResult
			if err := answer.DecodeFor(mcp.MethodElicitationCreate); err == nil && answer.Elicitation != nil {
				res = *answer.Elicitation
			}
			if !approves(&res) {
				return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, askDeniedWhy(&res))
			}
			p.recordAskEvent(ctx, req, d, runtime.PolicyApprovalApproved, "approved by a person")
			return nil
		}
	}
	id, ok := p.policyAsk.issue(b)
	if !ok {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalUnavailable, "too many approval prompts are open for this credential")
	}
	p.recordAskEvent(ctx, req, d, runtime.PolicyApprovalRequested, "approval prompt sent (input_required)")
	out := &callPolicyResult{Refused: true, Decision: d}
	out.inputRequired = mcpserver.NewInputRequestBuilder(id).
		Elicit(askInputKey, askPrompt(req.Server, req.Tool, d.Ask.ID, rendered)).ToolResult()
	return out
}

// askLegacy is the 2025 form: send elicitation/create on the session, wait,
// then check the credential and run steps 1-6 again (FR-050).
func (p *MCPProxyServer) askLegacy(ctx context.Context, decision *callPolicyResult, target askTarget, b askBinding, rendered string) *callPolicyResult {
	req, d := decision.req, decision.Decision
	// The units of a call that waits for approval are given back (FR-055);
	// the second run below charges them at the dispatch.
	decision.Release()
	release, err := p.policyAsk.acquire(ctx, target.sessionKey)
	if err != nil {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalUnavailable, "too many approval prompts are waiting on this session")
	}
	defer release()
	p.recordAskEvent(ctx, req, d, runtime.PolicyApprovalRequested, "approval prompt sent (elicitation/create)")
	wait := p.policyAsk.wait()
	ectx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	res, err := target.session.RequestElicitation(ectx, mcp.ElicitationRequest{
		Request: mcp.Request{Method: string(mcp.MethodElicitationCreate)},
		Params:  askPrompt(req.Server, req.Tool, d.Ask.ID, rendered),
	})
	switch {
	case err != nil && ectx.Err() != nil && ctx.Err() == nil:
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, fmt.Sprintf("the prompt was not answered within %d s", int(wait.Seconds())))
	case err != nil:
		p.logger.Debug("policy ask: elicitation failed", zap.Error(err))
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the client did not answer the prompt")
	case !approves(res):
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, askDeniedWhy(res))
	}
	return p.recheckAfterApproval(ctx, decision, b)
}

// recheckAfterApproval is FR-050's second run after an acceptance on a
// legacy session: the credential again, then steps 1-6 under the revision
// in force, which charges the limit units. A refusal wins; so does a
// revision or ask rule other than the one the person approved.
func (p *MCPProxyServer) recheckAfterApproval(ctx context.Context, decision *callPolicyResult, b askBinding) *callPolicyResult {
	req, d := decision.req, decision.Decision
	fresh, err := p.revalidatedAskContext(ctx)
	if err != nil {
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the credential is no longer valid")
	}
	idx := p.profileIndexCurrent(fresh)
	fresh, resolution := p.resolveForDispatch(fresh, idx)
	again := req
	again.Resolution, again.Index = resolution, idx
	rerun := p.decideCallPolicy(fresh, again)
	if rerun.Refused {
		return rerun
	}
	nd := rerun.Decision
	if nd.Ask == nil || nd.Ask.ID != b.Rule || nd.Ask.Profile != b.Profile || nd.Revision != b.Revision {
		rerun.Release()
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the policy changed while the prompt was open; call again")
	}
	if ac := auth.AuthContextFromContext(fresh); ac == nil || askCredentialKey(ac) != b.Credential {
		rerun.Release()
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the credential changed while the prompt was open")
	}
	// The door's own gates ran before the prompt opened; a server quarantined
	// or disabled, or a tool held or blocked, while the person was reading
	// must not be dispatched to.
	if g := p.evaluateExactToolGate(req.Server, req.Tool); g.serverQuarantined() ||
		g.lockStatus == storage.ToolApprovalStatusPending || g.lockStatus == storage.ToolApprovalStatusChanged || !g.callable() {
		rerun.Release()
		return p.refuseAsk(ctx, req, d, policydoc.ReasonApprovalDenied, "the tool or its server was blocked while the prompt was open")
	}
	*decision = *rerun
	p.recordAskEvent(ctx, req, d, runtime.PolicyApprovalApproved, "approved by a person")
	return nil
}

// revalidatedAskContext reads the credential of ctx again from its store:
// a revoked, expired or rotated client credential, or an ended browser
// login, fails. The result carries the policy binding in force.
func (p *MCPProxyServer) revalidatedAskContext(ctx context.Context) (context.Context, error) {
	ac := auth.AuthContextFromContext(ctx)
	if !askClientCredential(ac) {
		return nil, errors.New("not a client credential")
	}
	switch ac.CredentialKind {
	case auth.CredentialKindAgentToken:
		if p.storage == nil {
			return nil, errors.New("no token store")
		}
		rec, err := p.storage.RevalidateAgentTokenKind(ac.UserID, ac.AgentName, ac.TokenGeneration, ac.TokenKind)
		if err != nil || rec == nil {
			return nil, errors.New("credential not valid")
		}
		live := p.policyBind(rec.AuthContext())
		if live.ClientID != ac.ClientID {
			return nil, errors.New("credential changed")
		}
		return auth.WithAuthContext(ctx, live), nil
	case auth.CredentialKindOAuth:
		if p.mainServer == nil || p.mainServer.runtime == nil {
			return nil, errors.New("no login service")
		}
		live, ok := p.mainServer.runtime.OAuthLoginService().GrantAuthContext(ac.GrantID)
		if !ok || live == nil || live.ClientID != ac.ClientID {
			return nil, errors.New("login ended")
		}
		return auth.WithAuthContext(ctx, live), nil
	}
	return nil, errors.New("not a client credential")
}

// askDeniedWhy describes an answer that does not approve.
func askDeniedWhy(r *mcp.ElicitationResult) string {
	if r == nil {
		return "the client returned no answer"
	}
	switch r.Action {
	case mcp.ElicitationResponseActionDecline:
		return "the person declined"
	case mcp.ElicitationResponseActionCancel:
		return "the prompt was cancelled"
	case mcp.ElicitationResponseActionAccept:
		return "the answer did not set approve to true"
	}
	return "the answer was not an approval"
}

// refuseAsk refuses a call at step 7: the rule is the ask rule, the row
// carries no arguments (FR-050).
func (p *MCPProxyServer) refuseAsk(ctx context.Context, req callPolicyRequest, d policydoc.Decision, reason, why string) *callPolicyResult {
	rd := d
	rd.Admitted, rd.Step, rd.Reason, rd.Rule, rd.Ask = false, policydoc.StepAsk, reason, d.Ask, nil
	out := &callPolicyResult{Decision: rd}
	req.omitArgs, req.askWhy = true, why
	p.refuseByRule(ctx, req, out, rd)
	return out
}

// recordAskEvent writes the request or approval row of a prompt.
func (p *MCPProxyServer) recordAskEvent(ctx context.Context, req callPolicyRequest, d policydoc.Decision, status, msg string) {
	if p.mainServer == nil || p.mainServer.runtime == nil || d.Ask == nil {
		return
	}
	ref := storage.PolicyRuleRef{
		Profile: d.Ask.Profile, RuleID: d.Ask.ID, Effect: d.Ask.Effect, Step: policydoc.StepAsk,
		Revision: d.Revision, Door: req.Door, ArgPath: d.Ask.ArgPath, MatcherKind: d.Ask.MatcherKind,
		CallerKind: policyIdentityOf(auth.AuthContextFromContext(ctx)).Kind,
	}
	// The row's reason names what happened: the request or the approval.
	ref.Reason = status
	if _, err := p.mainServer.runtime.RecordPolicyApproval(runtime.PolicyApprovalEvent{
		ServerName: req.Server, ToolName: req.Tool, SessionID: req.SessionID, RequestID: req.RequestID,
		Status: status, Message: msg, Rule: ref, Companion: req.Companion,
	}, p.activityAttribution(ctx, req.SessionID)); err != nil {
		p.logger.Warn("policy ask: activity row not written", zap.Error(err), zap.String("rule_id", d.Ask.ID))
	}
}
