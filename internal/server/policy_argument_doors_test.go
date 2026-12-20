package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T080 (FR-010, FR-014): every dispatching door decides argument
// rules with the same function, on the arguments the upstream receives. The
// shared case table (internal/policy/testdata/argument_matcher_cases.json)
// is driven through call_tool_read, the direct surface, /mcp/s/<server>,
// nested code_execution calls and REST replay: a case that holds dispatches
// once with arguments equal to the checked ones; a case that fails or is
// unevaluable reaches the upstream zero times, and its refusal names the rule
// and a decision id that resolves to an activity row.

const argDoorProfile = "argdoor"

// argDoorCase is one row of the matcher case table.
type argDoorCase struct {
	Name     string          `json:"name"`
	Path     string          `json:"path"`
	Matcher  json.RawMessage `json:"matcher"`
	Args     json.RawMessage `json:"args"`
	RawArgs  string          `json:"raw_args"`
	LongPath int             `json:"long_path"`
	Want     string          `json:"want"`
}

// rawArgs is the case's argument object as the bytes a caller sends.
func (c argDoorCase) rawArgs() []byte {
	switch {
	case c.RawArgs != "":
		return []byte(c.RawArgs)
	case c.LongPath > 0:
		b, _ := json.Marshal(map[string]string{"path": "/" + strings.Repeat("a", c.LongPath-1)})
		return b
	default:
		return c.Args
	}
}

// outOfRange reports a case whose arguments hold a number a float64 cannot
// hold: every door refuses it as malformed before any rule (the plain
// decode refused it before Spec 149, and mcp-go refuses it on the wire).
func (c argDoorCase) outOfRange(t *testing.T) bool {
	dec := json.NewDecoder(bytes.NewReader(c.rawArgs()))
	dec.UseNumber()
	var v any
	require.NoError(t, dec.Decode(&v))
	return contracts.CheckJSONNumbersInRange(v) != nil
}

func (c argDoorCase) tool(i int) string { return fmt.Sprintf("case_%03d", i) }
func (c argDoorCase) rule(i int) string { return fmt.Sprintf("case-%03d", i) }

func loadArgDoorCases(t *testing.T) []argDoorCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "policy", "testdata", "argument_matcher_cases.json"))
	require.NoError(t, err)
	var file struct {
		Cases []argDoorCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	require.GreaterOrEqual(t, len(file.Cases), 100)
	return file.Cases
}

// argDoorFixture is a proxy whose server "github" lists one read tool per
// case and whose profile "argdoor" carries one require rule per case.
type argDoorFixture struct {
	proxy *MCPProxyServer
	rt    *runtime.Runtime
	up    *countingUpstream
	cases []argDoorCase
}

func newArgDoorFixture(t *testing.T) *argDoorFixture {
	t.Helper()
	cases := loadArgDoorCases(t)
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.Servers = []*config.ServerConfig{{Name: "github", Enabled: true}}
		cfg.Profiles = []config.ProfileConfig{{
			Name: argDoorProfile, Servers: []string{"github"}, MaxTier: "destructive",
			CodeExecution: boolPtr(true),
		}}
	})
	specs := make([]toolSpec, len(cases))
	for i, c := range cases {
		specs[i] = readSpec(c.tool(i))
	}
	up := startCountingUpstream(t, proxy, rt, "github", specs...)
	installArgDoorRules(t, rt, cases)
	// Production rewarms the profile index on the config change the policy
	// write publishes; the fixture's Server has no event loop.
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())
	proxy.RefreshDirectModeTools()
	return &argDoorFixture{proxy: proxy, rt: rt, up: up, cases: cases}
}

// installArgDoorRules writes one require rule per case into the policy
// document in force.
func installArgDoorRules(t *testing.T, rt *runtime.Runtime, cases []argDoorCase) {
	t.Helper()
	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	snap := rt.PolicySnapshot()
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			p := doc.Profiles[argDoorProfile]
			rules := make([]policydoc.Rule, 0, len(cases))
			for i, c := range cases {
				var m policydoc.Matcher
				if err := json.Unmarshal(c.Matcher, &m); err != nil {
					return runtime.ChangeHint{}, fmt.Errorf("case %q matcher: %w", c.Name, err)
				}
				rules = append(rules, policydoc.Rule{
					ID: c.rule(i), Effect: policydoc.EffectRequire,
					Tools: []string{"github:" + c.tool(i)},
					Args:  map[string]policydoc.Matcher{c.Path: m},
				})
			}
			p.Rules = &rules
			doc.Profiles[argDoorProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: argDoorProfile}, nil
		})
	require.NoError(t, err)
}

func argDoorCtx() context.Context {
	return withDirectRequestKindBox(agentCtx([]string{"*"}, []string{auth.PermRead, auth.PermWrite, auth.PermDestructive}, argDoorProfile))
}

// callRequest builds a tools/call request the way mcp-go decodes one from the
// wire: the decoded map and the raw bytes it came from.
func callRequest(t testing.TB, name string, raw []byte) mcp.CallToolRequest {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.RawArguments = append(json.RawMessage(nil), raw...)
	var decoded map[string]any
	if json.Unmarshal(raw, &decoded) == nil {
		req.Params.Arguments = decoded
	}
	return req
}

// sameJSON reports whether two JSON documents are equal value for value,
// numbers compared as their exact literals.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	decode := func(raw []byte) any {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		require.NoError(t, dec.Decode(&v), string(raw))
		return v
	}
	// An absent argument object is dispatched as {} (no arguments either way).
	norm := func(raw []byte) any {
		v := normalizeNumbers(decode(raw))
		if v == nil {
			return map[string]any{}
		}
		return v
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// normalizeNumbers compares numbers by value: 1 and 1.0 and 1e0 are one
// number (a JSON encoder may respell a literal; it never changes its value).
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if r, ok := new(big.Rat).SetString(string(x)); ok {
			return r.RatString()
		}
		return string(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = normalizeNumbers(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalizeNumbers(e)
		}
		return out
	}
	return v
}

// argDoorOutcome is what one door answered for one case.
type argDoorOutcome struct {
	refused bool
	text    string
	body    map[string]any
}

type argDoor struct {
	name string
	// skip reports cases this door cannot express (a JavaScript number is a
	// float64: the exact spellings of raw_args never reach a nested call).
	skip func(c argDoorCase) bool
	call func(t *testing.T, f *argDoorFixture, i int, c argDoorCase) argDoorOutcome
}

func toolResultOutcome(t *testing.T, res *mcp.CallToolResult, err error) argDoorOutcome {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, res)
	out := argDoorOutcome{refused: res.IsError}
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(mcp.TextContent); ok {
			out.text = tc.Text
		}
	}
	if m, ok := res.StructuredContent.(map[string]any); ok {
		out.body = m
	}
	return out
}

func argDoors() []argDoor {
	return []argDoor{
		{name: "call_tool_read", call: func(t *testing.T, f *argDoorFixture, i int, c argDoorCase) argDoorOutcome {
			wrapper, err := json.Marshal(map[string]any{"name": "github:" + c.tool(i), "args_json": string(c.rawArgs())})
			require.NoError(t, err)
			res, err := f.proxy.handleCallToolRead(argDoorCtx(), callRequest(t, "call_tool_read", wrapper))
			return toolResultOutcome(t, res, err)
		}},
		{name: "direct", call: func(t *testing.T, f *argDoorFixture, i int, c argDoorCase) argDoorOutcome {
			name := FormatDirectToolName("github", c.tool(i))
			st := f.proxy.directServer.GetTool(name)
			require.NotNil(t, st, "direct tool %s", name)
			ctx := argDoorCtx()
			setDirectRequestKind(ctx, directRequestKindCall)
			res, err := st.Handler(ctx, callRequest(t, name, c.rawArgs()))
			return toolResultOutcome(t, res, err)
		}},
		{name: "single_server", call: func(t *testing.T, f *argDoorFixture, i int, c argDoorCase) argDoorOutcome {
			single := f.proxy.SingleServerMCP("github")
			require.NotNil(t, single)
			st := single.GetTool(c.tool(i))
			require.NotNil(t, st, "single-server tool %s", c.tool(i))
			ctx := argDoorCtx()
			setDirectRequestKind(ctx, directRequestKindCall)
			res, err := st.Handler(ctx, callRequest(t, c.tool(i), c.rawArgs()))
			return toolResultOutcome(t, res, err)
		}},
		{name: "code_execution",
			skip: func(c argDoorCase) bool { return c.RawArgs != "" },
			call: func(t *testing.T, f *argDoorFixture, i int, c argDoorCase) argDoorOutcome {
				code := fmt.Sprintf(`var r = call_tool("github", %q, %s); r`, c.tool(i), c.rawArgs())
				res, err := f.proxy.handleCodeExecution(argDoorCtx(), callRequest(t, "code_execution",
					mustJSON(t, map[string]any{"code": code})))
				require.NoError(t, err)
				require.NotNil(t, res)
				text := ""
				if len(res.Content) > 0 {
					if tc, ok := res.Content[0].(mcp.TextContent); ok {
						text = tc.Text
					}
				}
				// A nested refusal is the sub-call's error envelope inside a
				// successful execution: {"ok":true,"value":{"ok":false,"error":{...}}}.
				var env struct {
					Value struct {
						OK    bool `json:"ok"`
						Error struct {
							Code    string `json:"code"`
							Message string `json:"message"`
						} `json:"error"`
					} `json:"value"`
				}
				require.NoError(t, json.Unmarshal([]byte(text), &env), text)
				return argDoorOutcome{refused: !env.Value.OK, text: env.Value.Error.Message}
			}},
	}
}

func TestPolicyArgumentRules_EveryDoorDecidesTheCaseTable(t *testing.T) {
	f := newArgDoorFixture(t)
	for _, door := range argDoors() {
		t.Run(door.name, func(t *testing.T) {
			for i, c := range f.cases {
				if door.skip != nil && door.skip(c) {
					continue
				}
				before := len(f.up.argsOf(c.tool(i)))
				out := door.call(t, f, i, c)
				after := f.up.argsOf(c.tool(i))
				switch c.Want {
				case "holds":
					require.False(t, out.refused, "%s: case %q refused: %s", door.name, c.Name, out.text)
					require.Len(t, after, before+1, "%s: case %q must dispatch once", door.name, c.Name)
					require.True(t, sameJSON(t, c.rawArgs(), after[len(after)-1]),
						"%s: case %q dispatched %s, checked %s", door.name, c.Name, after[len(after)-1], c.rawArgs())
				case "unevaluable", "fails":
					require.True(t, out.refused, "%s: case %q (%s) was admitted", door.name, c.Name, c.Want)
					require.Len(t, after, before, "%s: refused case %q reached the upstream", door.name, c.Name)
					if c.outOfRange(t) {
						continue
					}
					require.Contains(t, out.text, fmt.Sprintf("%q", c.rule(i)), "%s: refusal names the rule", door.name)
					require.NotContains(t, out.text, argDoorProfile, "%s: refusal never names the profile", door.name)
					id := decisionIDFromText(out.text)
					require.NotEmpty(t, id, "%s: refusal carries a decision id: %s", door.name, out.text)
					rec, err := f.rt.StorageManager().GetActivity(id)
					require.NoError(t, err, "%s: decision id %s resolves", door.name, id)
					require.NotNil(t, rec.PolicyRule)
					require.Equal(t, c.rule(i), rec.PolicyRule.RuleID)
					if out.body != nil {
						require.Equal(t, policyRefusalError, out.body["error"])
						require.Equal(t, id, out.body["decision_id"])
						wantReason := policydoc.ReasonRequirementFailed
						if c.Want == "unevaluable" {
							wantReason = policydoc.ReasonRuleUnevaluable
						}
						require.Equal(t, wantReason, out.body["reason"], "%s: case %q", door.name, c.Name)
					}
				}
			}
		})
	}
}

// decisionIDFromText extracts the decision id of a refusal text
// ("... [policy revision N, decision <id>]").
func decisionIDFromText(text string) string {
	const marker = ", decision "
	i := strings.LastIndex(text, marker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	if j := strings.IndexByte(rest, ']'); j >= 0 {
		return rest[:j]
	}
	return ""
}

// REST replay dispatches the arguments the policy decided on (the request's
// replacement arguments, else the recorded ones).
func TestPolicyArgumentRules_RESTReplayDecidesTheCaseTable(t *testing.T) {
	f := newArgDoorFixture(t)
	mainSrv := f.proxy.mainServer
	mainSrv.mcpProxy = f.proxy
	seedReplayableCallWithID(t, f.proxy, mainSrv, "argdoor-seed", "github", f.cases[0].tool(0), f.up.URL, readSpec(f.cases[0].tool(0)).Annotations)
	for i, c := range f.cases {
		if c.outOfRange(t) {
			// Not storable as a record (the REST door refuses the body).
			continue
		}
		before := len(f.up.argsOf(c.tool(i)))
		id := fmt.Sprintf("argdoor-%03d", i)
		var args map[string]any
		dec := json.NewDecoder(bytes.NewReader(c.rawArgs()))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&args))
		recordReplayable(t, f, id, c.tool(i), args)
		_, err := mainSrv.ReplayToolCall(argDoorCtx(), id, nil)
		after := f.up.argsOf(c.tool(i))
		if c.Want == "holds" {
			require.NoError(t, err, "case %q", c.Name)
			require.Len(t, after, before+1, "case %q must dispatch once", c.Name)
			require.True(t, sameJSON(t, c.rawArgs(), after[len(after)-1]), "case %q dispatched %s", c.Name, after[len(after)-1])
			continue
		}
		require.Error(t, err, "case %q (%s) was admitted", c.Name, c.Want)
		require.Len(t, after, before, "refused case %q reached the upstream", c.Name)
		var blocked *profile.ToolBlockedError
		require.ErrorAs(t, err, &blocked)
		require.NotNil(t, blocked.Policy, "case %q: replay refusal carries the policy body", c.Name)
		id2, _ := blocked.Policy["decision_id"].(string)
		require.NotEmpty(t, id2)
		_, gerr := f.rt.StorageManager().GetActivity(id2)
		require.NoError(t, gerr)
	}
}

// recordReplayable stores one replayable tool call of github:tool.
func recordReplayable(t *testing.T, f *argDoorFixture, id, tool string, args map[string]any) {
	t.Helper()
	sm := f.rt.StorageManager()
	identity, err := sm.RegisterServerIdentity(&config.ServerConfig{Name: "github", URL: f.up.URL, Protocol: "streamable-http", Enabled: true}, "")
	require.NoError(t, err)
	require.NoError(t, sm.RecordToolCall(&storage.ToolCallRecord{
		ID: id, ServerID: identity.ID, ServerName: "github", ToolName: tool,
		Arguments: args, Timestamp: time.Now(), Annotations: readSpec(tool).Annotations,
	}))
}

// Spec 149 T154 (SC-008): a refusal by a rule names the rule id and the
// revision id, and `policy explain` names the same rule (and the same
// revision) for the same call. Every refusing case of the table, through the
// real call door, against the evaluator explain is built on.
func TestPolicyArgumentRules_RefusalAndExplainNameTheSameRule(t *testing.T) {
	f := newArgDoorFixture(t)
	ev, err := f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: argDoorProfile})
	require.NoError(t, err)
	snap := f.rt.PolicySnapshot()
	refused := 0
	for i, c := range f.cases {
		if c.Want == "holds" || c.outOfRange(t) {
			continue
		}
		door := argDoors()[0] // call_tool_read
		out := door.call(t, f, i, c)
		require.True(t, out.refused, "case %q", c.Name)
		require.Contains(t, out.text, fmt.Sprintf("%q", c.rule(i)), "refusal names the rule")
		require.Contains(t, out.text, fmt.Sprintf("policy revision %d,", snap.Revision), "refusal names the revision")

		var args map[string]any
		require.NoError(t, json.Unmarshal(c.rawArgs(), &args))
		ce := ev.EvaluateCall(snap.Compiled, "github", c.tool(i), args)
		require.False(t, ce.Callable, "explain agrees the call is refused: %q", c.Name)
		require.Equal(t, CallGatePolicy, ce.Gate, c.Name)
		require.NotNil(t, ce.Decision, c.Name)
		require.NotNil(t, ce.Decision.Rule, c.Name)
		require.Equal(t, c.rule(i), ce.Decision.Rule.ID, "explain names the same rule: %q", c.Name)
		require.Equal(t, snap.Revision, ce.Decision.Revision, c.Name)
		refused++
	}
	require.GreaterOrEqual(t, refused, 50, "the table must exercise many refusals")
}
