package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T141-T144 (US9, FR-050 to FR-053): the `ask` effect at the doors.
// Fixture clients answer elicitation in both protocol forms: a legacy
// session (elicitation/create, fakeElicitSession) and a 2026-07-28 request
// (input_required + a retry with inputResponses). Credentials are real
// stored client credentials, so revocation is seen by the re-check.

const (
	askProfile = "askdoor"
	askRule    = "act-needs-a-human"
	askHMAC    = "0123456789abcdef0123456789abcdef"
)

type askFixture struct {
	proxy *MCPProxyServer
	rt    *runtime.Runtime
	up    *countingUpstream
	clock *limClock
	// raw are the client credentials' secrets, by client id.
	raw map[string]string
}

// newAskFixture: profile askdoor carries an ask rule on github:act, an ask
// rule plus `limit: {per_minute: 1}` on github:metered, and is bound to the
// clients claude-code, codex and cursor and to the regular token bot.
func newAskFixture(t *testing.T) *askFixture {
	t.Helper()
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.Servers = []*config.ServerConfig{{Name: "github", Enabled: true}}
		cfg.Profiles = []config.ProfileConfig{{
			Name: askProfile, Servers: []string{"github"}, MaxTier: "destructive", CodeExecution: boolPtr(true),
		}}
	})
	up := startCountingUpstream(t, proxy, rt, "github", readSpec("act"), readSpec("metered"), readSpec("free"))
	f := &askFixture{proxy: proxy, rt: rt, up: up, clock: newLimClock(), raw: map[string]string{}}
	f.setRules(t, nil)
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())
	proxy.RefreshDirectModeTools()
	proxy.policyLimits.setClock(f.clock.Now)
	proxy.policyAsk.now.Store(func() *func() time.Time { n := f.clock.Now; return &n }())
	for _, id := range []string{"claude-code", "codex", "cursor"} {
		f.mintClient(t, id)
	}
	return f
}

// setRules makes the ask and limit rules (plus extra) the profile's rules.
func (f *askFixture) setRules(t *testing.T, extra []policydoc.Rule) {
	t.Helper()
	if snap := f.rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := f.rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	snap := f.rt.PolicySnapshot()
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs, policydoc.FeatureAsk, policydoc.FeatureLimit}
			p := doc.Profiles[askProfile]
			rules := []policydoc.Rule{
				{ID: askRule, Effect: policydoc.EffectAsk, Tools: []string{"github:act"}},
				{ID: "metered-ask", Effect: policydoc.EffectAsk, Tools: []string{"github:metered"}},
				{ID: "metered-rate", Effect: policydoc.EffectLimit, Tools: []string{"github:metered"}, Limit: &policydoc.Limit{PerMinute: 1}},
			}
			rules = append(rules, extra...)
			p.Rules = &rules
			doc.Profiles[askProfile] = p
			doc.Bindings = []policydoc.Binding{
				{Subject: policydoc.Subject{Client: "claude-code"}, Profile: askProfile, Mode: "locked"},
				{Subject: policydoc.Subject{Client: "codex"}, Profile: askProfile, Mode: "locked"},
				{Subject: policydoc.Subject{Client: "cursor"}, Profile: askProfile, Mode: "locked"},
				{Subject: policydoc.Subject{Token: "bot"}, Profile: askProfile},
				{Subject: policydoc.Subject{Anonymous: true}, Profile: askProfile},
			}
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: askProfile}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
}

// mintClient stores a client credential for id.
func (f *askFixture) mintClient(t *testing.T, id string) {
	t.Helper()
	raw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, f.rt.StorageManager().CreateAgentToken(auth.AgentToken{
		Name: auth.ClientTokenName(id), Kind: auth.KindClient, ClientID: id,
		ProfilePin: askProfile, ProfileMode: auth.ProfileModeLocked, AllowedServers: []string{"*"},
		Permissions: []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
		CreatedAt:   now, ExpiresAt: now.Add(24 * time.Hour),
	}, raw, []byte(askHMAC)))
	f.raw[id] = raw
}

// clientCtx is the context a request authenticated with id's credential
// carries (as mcpAuthMiddleware builds it).
func (f *askFixture) clientCtx(t *testing.T, id string) context.Context {
	t.Helper()
	tok, err := f.rt.StorageManager().ValidateAgentToken(f.raw[id], []byte(askHMAC))
	require.NoError(t, err)
	return auth.WithAuthContext(context.Background(), f.rt.ApplyPolicyBinding(tok.AuthContext()))
}

// botCtx is a regular agent token named bot, bound to askdoor.
func (f *askFixture) botCtx(t *testing.T) context.Context {
	t.Helper()
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	now := time.Now().UTC()
	if existing, _ := f.rt.StorageManager().GetAgentTokenByName("bot"); existing == nil {
		require.NoError(t, f.rt.StorageManager().CreateAgentToken(auth.AgentToken{
			Name: "bot", ProfilePin: askProfile, AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
			CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
		}, raw, []byte(askHMAC)))
		f.raw["bot"] = raw
	}
	tok, err := f.rt.StorageManager().ValidateAgentToken(f.raw["bot"], []byte(askHMAC))
	require.NoError(t, err)
	return auth.WithAuthContext(context.Background(), f.rt.ApplyPolicyBinding(tok.AuthContext()))
}

// fakeElicitSession is a legacy (2025-11-25) client session that answers
// elicitation/create with answer.
type fakeElicitSession struct {
	id     string
	name   string
	caps   mcp.ClientCapabilities
	answer func(ctx context.Context, req mcp.ElicitationRequest) (*mcp.ElicitationResult, error)

	mu       sync.Mutex
	prompts  []mcp.ElicitationRequest
	inflight atomic.Int32
	maxIn    atomic.Int32
}

func (s *fakeElicitSession) SessionID() string { return s.id }
func (s *fakeElicitSession) Initialize()       {}
func (s *fakeElicitSession) Initialized() bool { return true }
func (s *fakeElicitSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 8)
}
func (s *fakeElicitSession) GetClientInfo() mcp.Implementation {
	return mcp.Implementation{Name: s.name}
}
func (s *fakeElicitSession) SetClientInfo(mcp.Implementation)              {}
func (s *fakeElicitSession) GetClientCapabilities() mcp.ClientCapabilities { return s.caps }
func (s *fakeElicitSession) SetClientCapabilities(mcp.ClientCapabilities)  {}
func (s *fakeElicitSession) RequestElicitation(ctx context.Context, req mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, req)
	s.mu.Unlock()
	n := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		m := s.maxIn.Load()
		if n <= m || s.maxIn.CompareAndSwap(m, n) {
			break
		}
	}
	return s.answer(ctx, req)
}

func (s *fakeElicitSession) promptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prompts)
}

func formCaps() mcp.ClientCapabilities {
	return mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}}
}

func elicitAnswer(action mcp.ElicitationResponseAction, content any) *mcp.ElicitationResult {
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: action, Content: content}}
}

func answering(r *mcp.ElicitationResult) func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	return func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) { return r, nil }
}

var approveTrue = elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": true})

// legacy puts a legacy client session into ctx.
func legacy(ctx context.Context, s *fakeElicitSession) context.Context {
	return mcpserver.NewMCPServer("ask-test", "0").WithContext(ctx, s)
}

// modern marks ctx as a 2026-07-28 request with caps.
func modern(ctx context.Context, caps *mcp.ClientCapabilities) context.Context {
	return mcpserver.WithRequestProtocolInfo(ctx, &mcpserver.RequestProtocolInfo{
		Modern: true, ProtocolVersion: "2026-07-28", ClientCapabilities: caps,
	})
}

// askCall calls github:<tool> through call_tool_read with rt.
func (f *askFixture) askCall(t *testing.T, ctx context.Context, tool string, args map[string]any, rt mcp.MultiRoundTripParams) *mcp.CallToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	req := callRequest(t, "call_tool_read", mustJSON(t, map[string]any{"name": "github:" + tool, "args_json": string(raw)}))
	req.Params.MultiRoundTripParams = rt
	res, err := f.proxy.handleCallToolRead(withDirectRequestKindBox(ctx), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// directCall calls github:<tool> through the direct surface.
func (f *askFixture) directCall(t *testing.T, ctx context.Context, tool string, args map[string]any, rt mcp.MultiRoundTripParams) *mcp.CallToolResult {
	t.Helper()
	name := FormatDirectToolName("github", tool)
	st := f.proxy.directServer.GetTool(name)
	require.NotNil(t, st, "direct tool %s", name)
	ctx = withDirectRequestKindBox(ctx)
	setDirectRequestKind(ctx, directRequestKindCall)
	req := callRequest(t, name, mustJSON(t, args))
	req.Params.MultiRoundTripParams = rt
	res, err := st.Handler(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

func (f *askFixture) upCalls(tool string) int { return len(f.up.argsOf(tool)) }

func askText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

// requireAskRefusal checks a refusal at step 7 with reason.
func requireAskRefusal(t *testing.T, res *mcp.CallToolResult, reason, rule string) {
	t.Helper()
	require.True(t, res.IsError, "not refused: %+v", res)
	require.NotEqual(t, mcp.ResultTypeInputRequired, res.ResultType)
	body, _ := res.StructuredContent.(map[string]any)
	require.NotNil(t, body, "no refusal body: %s", askText(res))
	require.Equal(t, reason, body["reason"], askText(res))
	r, _ := body["rule"].(map[string]any)
	require.Equal(t, rule, r["id"])
	require.Equal(t, policydoc.EffectAsk, r["effect"])
	require.Contains(t, askText(res), fmt.Sprintf("%q", rule))
	require.NotContains(t, askText(res), askProfile)
}

// T141: a supported client on a legacy session approves once: one prompt
// with the tool, the argument values and the rule; one dispatch.
func TestPolicyAsk_LegacyApproveDispatchesOnce(t *testing.T) {
	f := newAskFixture(t)
	sess := &fakeElicitSession{id: "s-approve", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	ctx := legacy(f.clientCtx(t, "claude-code"), sess)
	res := f.askCall(t, ctx, "act", map[string]any{"amount": 900, "currency": "usd"}, mcp.MultiRoundTripParams{})
	require.False(t, res.IsError, askText(res))
	require.Equal(t, 1, f.upCalls("act"))
	require.Equal(t, 1, sess.promptCount())
	p := sess.prompts[0].Params
	require.Equal(t, "mcpproxy policy: approve this call?\nTool: github:act\nArguments: {\"amount\":900,\"currency\":\"usd\"}\nRule: "+askRule, p.Message)
	schema, _ := json.Marshal(p.RequestedSchema)
	require.JSONEq(t, `{"type":"object","properties":{"approve":{"type":"boolean","title":"Approve this call","default":false}},"required":["approve"]}`, string(schema))

	// Direct surface too.
	res = f.directCall(t, ctx, "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
	require.False(t, res.IsError, askText(res))
	require.Equal(t, 2, f.upCalls("act"))
	// A tool no ask rule matches is not asked about.
	res = f.askCall(t, ctx, "free", map[string]any{}, mcp.MultiRoundTripParams{})
	require.False(t, res.IsError, askText(res))
	require.Equal(t, 2, sess.promptCount())
}

// T141: everything but accept with approve: true is approval_denied, and
// nothing is dispatched.
func TestPolicyAsk_LegacyDenials(t *testing.T) {
	f := newAskFixture(t)
	f.proxy.policyAsk.timeout.Store(int64(50 * time.Millisecond))
	cases := map[string]func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error){
		"accept approve false":   answering(elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": false})),
		"accept without approve": answering(elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{})),
		"accept approve string":  answering(elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": "true"})),
		"accept empty":           answering(elicitAnswer(mcp.ElicitationResponseActionAccept, nil)),
		"decline":                answering(elicitAnswer(mcp.ElicitationResponseActionDecline, nil)),
		"cancel":                 answering(elicitAnswer(mcp.ElicitationResponseActionCancel, nil)),
		"error": func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			return nil, fmt.Errorf("boom")
		},
		"timeout": func(ctx context.Context, _ mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			sess := &fakeElicitSession{id: "s-" + name, name: "claude-code", caps: formCaps(), answer: answer}
			before := f.upCalls("act")
			res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
			requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
			require.Equal(t, before, f.upCalls("act"), "a refused call reached the upstream")
			require.Equal(t, 1, sess.promptCount())
			if name == "timeout" {
				require.Contains(t, askText(res), "not answered within")
			}
		})
	}
}

// T141 + FR-052: who cannot be asked gets approval_unavailable and no
// prompt.
func TestPolicyAsk_Unavailable(t *testing.T) {
	f := newAskFixture(t)
	never := func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
		t.Error("a prompt was sent to a session that cannot be asked")
		return approveTrue, nil
	}
	cases := []struct {
		name string
		ctx  context.Context
	}{
		{"no elicitation capability", legacy(f.clientCtx(t, "claude-code"), &fakeElicitSession{id: "u1", name: "claude-code", answer: never})},
		{"url-only elicitation", legacy(f.clientCtx(t, "claude-code"), &fakeElicitSession{id: "u2", name: "claude-code", caps: mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}}}, answer: never})},
		{"client not on the list", legacy(f.clientCtx(t, "cursor"), &fakeElicitSession{id: "u3", name: "cursor", caps: formCaps(), answer: never})},
		{"regular token reporting a supported name", legacy(f.botCtx(t), &fakeElicitSession{id: "u4", name: "claude-code", caps: formCaps(), answer: never})},
		// The administrator is bound to no profile: select askdoor by URL.
		{"administrator key", profile.WithProfileScope(legacy(auth.WithAuthContext(context.Background(), credentialKindContext(auth.AdminContext(), auth.CredentialKindAPIKey)), &fakeElicitSession{id: "u5", name: "claude-code", caps: formCaps(), answer: never}), f.proxy.profileScopeForSlug(askProfile))},
		{"no session", f.clientCtx(t, "claude-code")},
		{"modern without elicitation", modern(f.clientCtx(t, "claude-code"), &mcp.ClientCapabilities{})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := f.upCalls("act")
			res := f.askCall(t, c.ctx, "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
			requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
			require.Equal(t, before, f.upCalls("act"))
		})
	}

	t.Run("anonymous", func(t *testing.T) {
		ctx := legacy(auth.WithAuthContext(context.Background(), credentialKindContext(auth.AnonymousContext(), auth.CredentialKindAnonymous)),
			&fakeElicitSession{id: "u6", name: "claude-code", caps: formCaps(), answer: never})
		res := f.askCall(t, ctx, "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
	})

	t.Run("rest replay", func(t *testing.T) {
		mainSrv := f.proxy.mainServer
		mainSrv.mcpProxy = f.proxy
		seedReplayableCallWithID(t, f.proxy, mainSrv, "ask-seed", "github", "act", f.up.URL, readSpec("act").Annotations)
		before := f.upCalls("act")
		_, err := mainSrv.ReplayToolCall(f.clientCtx(t, "claude-code"), "ask-seed", nil)
		require.Error(t, err)
		var blocked *profile.ToolBlockedError
		require.ErrorAs(t, err, &blocked)
		require.Equal(t, policydoc.ReasonApprovalUnavailable, blocked.Policy["reason"])
		require.Equal(t, before, f.upCalls("act"))
	})

	t.Run("policy_ask_clients replaces the default", func(t *testing.T) {
		cfg := f.rt.Config()
		cfg.PolicyAskClients = []string{"cursor"}
		t.Cleanup(func() { cfg.PolicyAskClients = nil })
		sess := &fakeElicitSession{id: "u7", name: "cursor", caps: formCaps(), answer: answering(approveTrue)}
		before := f.upCalls("act")
		res := f.askCall(t, legacy(f.clientCtx(t, "cursor"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		require.False(t, res.IsError, askText(res))
		require.Equal(t, before+1, f.upCalls("act"))
		res = f.askCall(t, legacy(f.clientCtx(t, "claude-code"), &fakeElicitSession{id: "u8", name: "claude-code", caps: formCaps(), answer: never}), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
	})
}

// T143: arguments over 4 KiB cannot be shown in full.
func TestPolicyAsk_ArgumentsTooLong(t *testing.T) {
	f := newAskFixture(t)
	sess := &fakeElicitSession{id: "long", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"blob": strings.Repeat("x", 4200)}, mcp.MultiRoundTripParams{})
	requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
	require.Zero(t, sess.promptCount())
	require.Zero(t, f.upCalls("act"))
}

// modernPrompt asserts res is the input_required prompt and returns its
// requestState.
func modernPrompt(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	require.Equal(t, mcp.ResultTypeInputRequired, res.ResultType, askText(res))
	require.False(t, res.IsError)
	in, ok := res.InputRequests[askInputKey]
	require.True(t, ok, "inputRequests: %+v", res.InputRequests)
	require.Equal(t, mcp.MethodElicitationCreate, in.Method)
	require.NotNil(t, in.Elicitation)
	require.Contains(t, in.Elicitation.Message, "Rule: ")
	require.NotEmpty(t, res.RequestState)
	return res.RequestState
}

func answerWith(state string, r *mcp.ElicitationResult) mcp.MultiRoundTripParams {
	rt := mcp.MultiRoundTripParams{RequestState: state}
	if r != nil {
		rt.InputResponses = mcp.InputResponses{askInputKey: mcp.NewElicitationInputResponse(*r)}
	}
	return rt
}

// T141 (2026-07-28): input_required, then the retry with the answer
// dispatches exactly once.
func TestPolicyAsk_ModernApprove(t *testing.T) {
	f := newAskFixture(t)
	ctx := modern(f.clientCtx(t, "codex"), &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}})
	args := map[string]any{"amount": 900}
	res := f.askCall(t, ctx, "act", args, mcp.MultiRoundTripParams{})
	state := modernPrompt(t, res)
	require.Zero(t, f.upCalls("act"), "the prompt dispatched the call")
	msg := res.InputRequests[askInputKey].Elicitation.Message
	require.Equal(t, "mcpproxy policy: approve this call?\nTool: github:act\nArguments: {\"amount\":900}\nRule: "+askRule, msg)

	res = f.askCall(t, ctx, "act", args, answerWith(state, approveTrue))
	require.False(t, res.IsError, askText(res))
	require.Equal(t, 1, f.upCalls("act"))

	// Replayed: the record was single-use.
	res = f.askCall(t, ctx, "act", args, answerWith(state, approveTrue))
	requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
	require.Equal(t, 1, f.upCalls("act"))

	// Direct surface too.
	res = f.directCall(t, ctx, "act", args, mcp.MultiRoundTripParams{})
	state = modernPrompt(t, res)
	res = f.directCall(t, ctx, "act", args, answerWith(state, approveTrue))
	require.False(t, res.IsError, askText(res))
	require.Equal(t, 2, f.upCalls("act"))
}

// Security of the two-call form: an answer counts only for a pending prompt
// this proxy issued, bound to the credential, door, tool, exact arguments,
// rule and revision, used once, within 120 s.
func TestPolicyAsk_ModernAnswerBinding(t *testing.T) {
	f := newAskFixture(t)
	caps := &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{}}
	ctx := modern(f.clientCtx(t, "codex"), caps)
	args := map[string]any{"amount": 900}
	prompt := func() string { return modernPrompt(t, f.askCall(t, ctx, "act", args, mcp.MultiRoundTripParams{})) }

	cases := []struct {
		name string
		run  func() *mcp.CallToolResult
	}{
		{"forged state", func() *mcp.CallToolResult {
			return f.askCall(t, ctx, "act", args, answerWith("forged-state", approveTrue))
		}},
		{"no state, answer only", func() *mcp.CallToolResult {
			return f.askCall(t, ctx, "act", args, answerWith("", approveTrue))
		}},
		{"changed arguments", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "act", map[string]any{"amount": 901}, answerWith(s, approveTrue))
		}},
		{"other tool", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "metered", args, answerWith(s, approveTrue))
		}},
		{"other door", func() *mcp.CallToolResult {
			s := prompt()
			return f.directCall(t, ctx, "act", args, answerWith(s, approveTrue))
		}},
		{"other credential", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, modern(f.clientCtx(t, "claude-code"), caps), "act", args, answerWith(s, approveTrue))
		}},
		{"expired", func() *mcp.CallToolResult {
			s := prompt()
			f.clock.Advance(121 * time.Second)
			return f.askCall(t, ctx, "act", args, answerWith(s, approveTrue))
		}},
		{"missing answer", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "act", args, answerWith(s, nil))
		}},
		{"declined", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "act", args, answerWith(s, elicitAnswer(mcp.ElicitationResponseActionDecline, nil)))
		}},
		{"cancelled", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "act", args, answerWith(s, elicitAnswer(mcp.ElicitationResponseActionCancel, nil)))
		}},
		{"accepted without approve", func() *mcp.CallToolResult {
			s := prompt()
			return f.askCall(t, ctx, "act", args, answerWith(s, elicitAnswer(mcp.ElicitationResponseActionAccept, map[string]any{"approve": false})))
		}},
		{"policy revision changed", func() *mcp.CallToolResult {
			s := prompt()
			f.setRules(t, []policydoc.Rule{{ID: "unrelated", Effect: policydoc.EffectDeny, Tools: []string{"github:nothing"}}})
			return f.askCall(t, modern(f.clientCtx(t, "codex"), caps), "act", args, answerWith(s, approveTrue))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := f.upCalls("act") + f.upCalls("metered")
			res := c.run()
			rule := askRule
			if c.name == "other tool" {
				rule = "metered-ask"
			}
			requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, rule)
			require.Equal(t, before, f.upCalls("act")+f.upCalls("metered"), "a refused answer dispatched")
		})
	}

	t.Run("a refused answer is used up", func(t *testing.T) {
		s := prompt()
		res := f.askCall(t, ctx, "act", map[string]any{"amount": 1}, answerWith(s, approveTrue))
		requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
		res = f.askCall(t, ctx, "act", args, answerWith(s, approveTrue))
		requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
		require.Zero(t, f.upCalls("act"))
	})

	t.Run("an unknown state without an answer asks anew", func(t *testing.T) {
		res := f.askCall(t, ctx, "act", args, mcp.MultiRoundTripParams{RequestState: "someone-elses"})
		modernPrompt(t, res)
	})

	t.Run("at most five open prompts per credential", func(t *testing.T) {
		g := newAskFixture(t)
		gctx := modern(g.clientCtx(t, "codex"), caps)
		for i := 0; i < askQueueDepth+1; i++ {
			modernPrompt(t, g.askCall(t, gctx, "act", map[string]any{"n": i}, mcp.MultiRoundTripParams{}))
		}
		res := g.askCall(t, gctx, "act", map[string]any{"n": 99}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
		// Another credential has its own.
		modernPrompt(t, g.askCall(t, modern(g.clientCtx(t, "claude-code"), caps), "act", map[string]any{"n": 1}, mcp.MultiRoundTripParams{}))
	})
}

// T142: after an acceptance the credential and steps 1-6 run again; a
// refusal there wins (FR-050).
func TestPolicyAsk_RecheckAfterAcceptance(t *testing.T) {
	t.Run("credential revoked while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r1", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			require.NoError(t, f.rt.StorageManager().RevokeAgentToken(auth.ClientTokenName("claude-code")))
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
		require.Contains(t, askText(res), "credential")
		require.Zero(t, f.upCalls("act"))
	})
	t.Run("server quarantined while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r9", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			cur, err := f.proxy.storage.GetUpstreamServer("github")
			require.NoError(t, err)
			cur.Quarantined = true
			require.NoError(t, f.proxy.storage.UpdateUpstream("github", cur))
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
		require.Contains(t, askText(res), "blocked while the prompt was open")
		require.Zero(t, f.upCalls("act"))
	})
	t.Run("tool disabled while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r10", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			cur, err := f.proxy.storage.GetUpstreamServer("github")
			require.NoError(t, err)
			cur.Enabled = false
			require.NoError(t, f.proxy.storage.UpdateUpstream("github", cur))
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		require.True(t, res.IsError, askText(res))
		require.Zero(t, f.upCalls("act"))
	})
	t.Run("deny rule added while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r2", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			f.setRules(t, []policydoc.Rule{{ID: "stop-act", Effect: policydoc.EffectDeny, Tools: []string{"github:act"}}})
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireDeniedBy(t, res, "stop-act")
		require.Zero(t, f.upCalls("act"))
	})
	t.Run("unrelated revision published while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r3", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			f.setRules(t, []policydoc.Rule{{ID: "unrelated", Effect: policydoc.EffectDeny, Tools: []string{"github:nothing"}}})
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{})
		requireAskRefusal(t, res, policydoc.ReasonApprovalDenied, askRule)
		require.Contains(t, askText(res), "policy changed")
		require.Zero(t, f.upCalls("act"))
	})
	t.Run("limit spent while the prompt is open", func(t *testing.T) {
		f := newAskFixture(t)
		other := &fakeElicitSession{id: "r4b", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
		sess := &fakeElicitSession{id: "r4", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			// The waiting call gave its unit back: another call takes it.
			res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), other), "metered", map[string]any{"n": 2}, mcp.MultiRoundTripParams{})
			require.False(t, res.IsError, askText(res))
			return approveTrue, nil
		}}
		res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "metered", map[string]any{"n": 1}, mcp.MultiRoundTripParams{})
		require.True(t, res.IsError)
		body, _ := res.StructuredContent.(map[string]any)
		require.Equal(t, policydoc.ReasonRateLimited, body["reason"], askText(res))
		require.Equal(t, 1, f.upCalls("metered"))
	})
	t.Run("the limit unit counts from the dispatch", func(t *testing.T) {
		f := newAskFixture(t)
		sess := &fakeElicitSession{id: "r5", name: "claude-code", caps: formCaps(), answer: func(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
			f.clock.Advance(50 * time.Second)
			return approveTrue, nil
		}}
		ctx := legacy(f.clientCtx(t, "claude-code"), sess)
		res := f.askCall(t, ctx, "metered", map[string]any{"n": 1}, mcp.MultiRoundTripParams{})
		require.False(t, res.IsError, askText(res))
		// 50 s after the prompt opened, 15 s after the dispatch: still spent.
		sess.answer = answering(approveTrue)
		f.clock.Advance(15 * time.Second)
		res = f.askCall(t, ctx, "metered", map[string]any{"n": 2}, mcp.MultiRoundTripParams{})
		require.True(t, res.IsError, "the unit was charged when the prompt opened, not at the dispatch")
		f.clock.Advance(50 * time.Second)
		res = f.askCall(t, ctx, "metered", map[string]any{"n": 3}, mcp.MultiRoundTripParams{})
		require.False(t, res.IsError, askText(res))
	})
	t.Run("modern retry decides again", func(t *testing.T) {
		f := newAskFixture(t)
		caps := &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}}
		ctx := modern(f.clientCtx(t, "codex"), caps)
		s := modernPrompt(t, f.askCall(t, ctx, "act", map[string]any{"amount": 1}, mcp.MultiRoundTripParams{}))
		f.setRules(t, []policydoc.Rule{{ID: "stop-act", Effect: policydoc.EffectDeny, Tools: []string{"github:act"}}})
		res := f.askCall(t, modern(f.clientCtx(t, "codex"), caps), "act", map[string]any{"amount": 1}, answerWith(s, approveTrue))
		requireDeniedBy(t, res, "stop-act")
		require.Zero(t, f.upCalls("act"))
	})
}

// requireDeniedBy checks a refusal by the deny rule id.
func requireDeniedBy(t *testing.T, res *mcp.CallToolResult, rule string) {
	t.Helper()
	require.True(t, res.IsError, askText(res))
	body, _ := res.StructuredContent.(map[string]any)
	require.NotNil(t, body, askText(res))
	r, _ := body["rule"].(map[string]any)
	require.Equal(t, rule, r["id"], askText(res))
	require.Equal(t, policydoc.EffectDeny, r["effect"])
}

// T143: one prompt per session at a time; up to four more wait; the sixth
// concurrent ask on the session is approval_unavailable.
func TestPolicyAsk_OnePromptPerSession(t *testing.T) {
	f := newAskFixture(t)
	release := make(chan struct{})
	sess := &fakeElicitSession{id: "queue", name: "claude-code", caps: formCaps()}
	sess.answer = func(ctx context.Context, _ mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
		select {
		case <-release:
			return approveTrue, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx := legacy(f.clientCtx(t, "claude-code"), sess)
	var wg sync.WaitGroup
	results := make(chan *mcp.CallToolResult, askQueueDepth+1)
	for i := 0; i < askQueueDepth+1; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- f.askCall(t, ctx, "act", map[string]any{"n": i}, mcp.MultiRoundTripParams{})
		}(i)
	}
	require.Eventually(t, func() bool {
		f.proxy.policyAsk.mu.Lock()
		defer f.proxy.policyAsk.mu.Unlock()
		q := f.proxy.policyAsk.sessions["queue"]
		return q != nil && q.waiting == askQueueDepth+1
	}, 5*time.Second, 10*time.Millisecond)
	res := f.askCall(t, ctx, "act", map[string]any{"n": 99}, mcp.MultiRoundTripParams{})
	requireAskRefusal(t, res, policydoc.ReasonApprovalUnavailable, askRule)
	close(release)
	wg.Wait()
	close(results)
	for r := range results {
		require.False(t, r.IsError, askText(r))
	}
	require.Equal(t, int32(1), sess.maxIn.Load(), "two prompts were open on one session at once")
	require.Equal(t, askQueueDepth+1, f.upCalls("act"))
}

// T143: a nested code_execution call prompts on the session that started
// the script, which waits; on a 2026-07-28 session it is refused.
func TestPolicyAsk_NestedCodeExecution(t *testing.T) {
	f := newAskFixture(t)
	run := func(ctx context.Context) (bool, string) {
		code := `var r = call_tool("github", "act", {"amount": 5}); r`
		res, err := f.proxy.handleCodeExecution(withDirectRequestKindBox(ctx), callRequest(t, "code_execution", mustJSON(t, map[string]any{"code": code})))
		require.NoError(t, err)
		var env struct {
			Value struct {
				OK    bool `json:"ok"`
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"value"`
		}
		require.NoError(t, json.Unmarshal([]byte(askText(res)), &env), askText(res))
		return env.Value.OK, env.Value.Error.Message
	}
	sess := &fakeElicitSession{id: "nested", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	ok, msg := run(legacy(f.clientCtx(t, "claude-code"), sess))
	require.True(t, ok, msg)
	require.Equal(t, 1, sess.promptCount())
	require.Equal(t, 1, f.upCalls("act"))

	declined := &fakeElicitSession{id: "nested-no", name: "claude-code", caps: formCaps(), answer: answering(elicitAnswer(mcp.ElicitationResponseActionDecline, nil))}
	ok, msg = run(legacy(f.clientCtx(t, "claude-code"), declined))
	require.False(t, ok)
	require.Contains(t, msg, policydoc.ReasonApprovalDenied[:8])
	require.Equal(t, 1, f.upCalls("act"))

	ok, msg = run(modern(f.clientCtx(t, "codex"), &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}}))
	require.False(t, ok)
	require.Contains(t, msg, "code_execution cannot wait for approval")
	require.Equal(t, 1, f.upCalls("act"))
}

// T144: the rows of a prompt and its answer carry no argument values.
func TestPolicyAsk_ActivityRowsCarryNoArguments(t *testing.T) {
	f := newAskFixture(t)
	secret := "do-not-store-me"
	ok := &fakeElicitSession{id: "rows", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), ok), "act", map[string]any{"note": secret}, mcp.MultiRoundTripParams{})
	require.False(t, res.IsError, askText(res))
	no := &fakeElicitSession{id: "rows-no", name: "claude-code", caps: formCaps(), answer: answering(elicitAnswer(mcp.ElicitationResponseActionDecline, nil))}
	res = f.askCall(t, legacy(f.clientCtx(t, "claude-code"), no), "act", map[string]any{"note": secret}, mcp.MultiRoundTripParams{})
	require.True(t, res.IsError)

	rows, _, err := f.rt.StorageManager().ListActivities(storage.ActivityFilter{Types: []string{string(storage.ActivityTypePolicyDecision)}, Limit: 100})
	require.NoError(t, err)
	statuses := map[string]int{}
	for _, r := range rows {
		if r.PolicyRule == nil || r.PolicyRule.Step != policydoc.StepAsk {
			continue
		}
		statuses[r.Status]++
		require.Empty(t, r.Arguments, "row %s (%s) stores arguments", r.ID, r.Status)
		raw, _ := json.Marshal(r)
		require.NotContains(t, string(raw), secret, "row %s carries an argument value", r.ID)
		require.Equal(t, askRule, r.PolicyRule.RuleID)
		require.False(t, storage.AttemptRoleOf(r).Counted && r.Status != storage.ActivityStatusBlocked, "a prompt row counts as an attempt")
	}
	require.Equal(t, map[string]int{runtime.PolicyApprovalRequested: 2, runtime.PolicyApprovalApproved: 1, storage.ActivityStatusBlocked: 1}, statuses)
}

// An ask rule whose condition cannot be evaluated refuses before any prompt;
// its row carries the rule but no argument values either.
func TestPolicyAsk_UnevaluableRowCarriesNoArguments(t *testing.T) {
	f := newAskFixture(t)
	hundred := 100.0
	f.setRules(t, []policydoc.Rule{{ID: "free-small", Effect: policydoc.EffectAsk, Tools: []string{"github:free"},
		Args: map[string]policydoc.Matcher{"amount": {Max: &hundred}}}})
	sess := &fakeElicitSession{id: "unev", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	secret := "acct-73142"
	res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "free", map[string]any{"amount": "lots", "account": secret}, mcp.MultiRoundTripParams{})
	require.True(t, res.IsError, askText(res))
	require.Zero(t, sess.promptCount())
	require.Zero(t, f.upCalls("free"))
	rec, err := f.rt.StorageManager().GetActivity(decisionIDFromText(askText(res)))
	require.NoError(t, err)
	require.Equal(t, "free-small", rec.PolicyRule.RuleID)
	require.Equal(t, policydoc.ReasonRuleUnevaluable, rec.PolicyRule.Reason)
	require.Empty(t, rec.Arguments)
	raw, _ := json.Marshal(rec)
	require.NotContains(t, string(raw), secret)
}

// T145: the session store keeps the form elicitation capability and the
// negotiated protocol version of a legacy session.
func TestSessionStore_Elicitation(t *testing.T) {
	s := NewSessionStore(zap.NewNop())
	s.SetSession("e1", "claude-code", "2.1", false, false, nil)
	s.SetSessionElicitation("e1", true, "2025-11-25")
	got := s.GetSession("e1")
	require.True(t, got.Elicitation)
	require.Equal(t, "2025-11-25", got.ProtocolVersion)
	s.SetSessionElicitation("missing", true, "x") // no entry: nothing happens
	require.Nil(t, s.GetSession("missing"))
	require.True(t, formElicitation(&mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{}}), "an empty capability object means form")
	require.False(t, formElicitation(&mcp.ClientCapabilities{}))
}
