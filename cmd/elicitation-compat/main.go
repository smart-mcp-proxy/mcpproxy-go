// Command elicitation-compat is a stand-alone MCP server used to check how MCP
// clients handle elicitation (Spec 149, slice 7a). Its one tool, elicit_probe,
// asks the connected person (a) a plain confirm with an empty schema and (b) the
// form the policy `ask` effect will use, and appends what happened to a JSON
// Lines log: declared capability, protocol version, action, content, timing.
//
// Two delivery forms (--form): `elicitation_create`-style server requests
// (protocol 2025-06-18 / 2025-11-25) and the multi round-trip form of
// 2026-07-28, where the tool returns `resultType: input_required` and the
// client retries with `inputResponses`. `auto` (default) picks by the
// session's protocol, as mcpproxy's `ask` does (slice 7b).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const toolName = "elicit_probe"

// Delivery forms.
const (
	formAuto          = "auto"
	formLegacy        = "legacy"
	formInputRequired = "input_required"
)

// approveSchema is the requested schema of contracts/cli-and-mcp.md.
func approveSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"approve": map[string]any{"type": "boolean", "title": "Approve this call", "default": false},
		},
		"required": []string{"approve"},
	}
}

type probe struct {
	mu      sync.Mutex
	calls   atomic.Int64
	logFile *os.File
	timeout time.Duration
	form    string
	srv     *server.MCPServer
}

func (p *probe) log(event string, fields map[string]any) error {
	rec := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "event": event}
	for k, v := range fields {
		rec[k] = v
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.logFile == nil {
		return nil
	}
	_, err = p.logFile.Write(append(b, '\n'))
	return err
}

func newServer(logFile *os.File, timeout time.Duration, legacy bool, form string) *server.MCPServer {
	p := &probe{logFile: logFile, timeout: timeout, form: form}
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(ctx context.Context, _ any, req *mcp.InitializeRequest, res *mcp.InitializeResult) {
		var elic any
		if req.Params.Capabilities.Elicitation != nil {
			elic = req.Params.Capabilities.Elicitation
		}
		if err := p.log("initialize", map[string]any{
			"session_id":         sessionID(ctx),
			"client_name":        req.Params.ClientInfo.Name,
			"client_version":     req.Params.ClientInfo.Version,
			"protocol_requested": req.Params.ProtocolVersion,
			"protocol_answered":  res.ProtocolVersion,
			"elicitation":        elic,
			"elicitation_set":    req.Params.Capabilities.Elicitation != nil,
		}); err != nil {
			fmt.Fprintln(os.Stderr, "log write failed:", err)
		}
	})
	opts := []server.ServerOption{server.WithElicitation(), server.WithHooks(hooks)}
	if legacy {
		// Send elicitation/create even to a client on the modern protocol, to see
		// what it does with it.
		opts = append(opts, server.WithLegacyServerInitiatedRequests()) //nolint:staticcheck // deliberate: this tool probes the legacy path
	}
	s := server.NewMCPServer("elicitation-compat", "0.1.0", opts...)
	p.srv = s
	s.AddTool(mcp.NewTool(toolName,
		mcp.WithDescription("Asks the person two approval questions through MCP elicitation and reports the answers. Call it once, with no arguments."),
		mcp.WithString("scenario", mcp.Description("both (default), confirm or form")),
	), p.handle)
	return s
}

func sessionID(ctx context.Context) string {
	if sess := server.ClientSessionFromContext(ctx); sess != nil {
		return sess.SessionID()
	}
	return ""
}

func (p *probe) handle(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scenario := req.GetString("scenario", "both")
	ids := map[string]any{"session_id": sessionID(ctx), "call_id": p.calls.Add(1)}
	with := func(f map[string]any) map[string]any {
		for k, v := range ids {
			f[k] = v
		}
		return f
	}
	if sess, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo); ok {
		ci, caps := sess.GetClientInfo(), sess.GetClientCapabilities()
		if err := p.log("call", with(map[string]any{
			"client_name": ci.Name, "client_version": ci.Version,
			"elicitation": caps.Elicitation, "elicitation_set": caps.Elicitation != nil,
			"protocol_in_request": server.RequestProtocolVersion(ctx),
			"modern_protocol":     mcp.IsModernProtocol(server.RequestProtocolVersion(ctx)),
		})); err != nil {
			return mcp.NewToolResultError("log write failed: " + err.Error()), nil
		}
	}
	var steps []promptStep
	if scenario == "both" || scenario == "confirm" {
		steps = append(steps, promptStep{"confirm", map[string]any{"type": "object", "properties": map[string]any{}}, "elicitation-compat (1/2): plain confirm, empty schema. Choose accept, decline or cancel."})
	}
	if scenario == "both" || scenario == "form" {
		steps = append(steps, promptStep{"form", approveSchema(), "mcpproxy policy: approve this call?\nTool: probe:test_call\nArguments: {\"amount\": 1}\nRule: compat-check"})
	}
	if len(steps) == 0 {
		return mcp.NewToolResultError("unknown scenario"), nil
	}
	if p.form == formInputRequired || (p.form == formAuto && mcp.IsModernProtocol(server.RequestProtocolVersion(ctx))) {
		return p.inputRequired(req, steps, with)
	}
	var out []string
	for _, st := range steps {
		r := mcp.ElicitationRequest{Params: mcp.ElicitationParams{Message: st.msg, RequestedSchema: st.schema}}
		r.Method = string(mcp.MethodElicitationCreate)
		cctx, cancel := context.WithTimeout(ctx, p.timeout)
		start := time.Now()
		res, err := p.srv.RequestElicitation(cctx, r)
		cancel()
		ms := time.Since(start).Milliseconds()
		switch {
		case err != nil:
			kind := "error"
			if cctx.Err() == context.DeadlineExceeded {
				kind = "timeout"
			}
			if lerr := p.log("elicit", with(map[string]any{"step": st.name, "delivery": "elicitation_create", "outcome": kind, "error": err.Error(), "ms": ms})); lerr != nil {
				return mcp.NewToolResultError("log write failed: " + lerr.Error()), nil
			}
			out = append(out, fmt.Sprintf("%s: %s (%v)", st.name, kind, err))
		default:
			if lerr := p.log("elicit", with(map[string]any{"step": st.name, "delivery": "elicitation_create", "outcome": "response", "action": string(res.Action), "content": res.Content, "ms": ms})); lerr != nil {
				return mcp.NewToolResultError("log write failed: " + lerr.Error()), nil
			}
			out = append(out, fmt.Sprintf("%s: action=%s content=%v ms=%d", st.name, res.Action, res.Content, ms))
		}
	}
	return mcp.NewToolResultText(fmt.Sprintf("%v", out)), nil
}

// promptStep is one question of the probe.
type promptStep struct {
	name   string
	schema any
	msg    string
}

// inputRequired is the 2026-07-28 form: the first call returns the questions
// as an input_required result; the retry carries the answers, keyed by step
// name, and the request state echoed back.
func (p *probe) inputRequired(req mcp.CallToolRequest, steps []promptStep, with func(map[string]any) map[string]any) (*mcp.CallToolResult, error) {
	rt := req.Params.MultiRoundTripParams
	if len(rt.InputResponses) == 0 {
		state := fmt.Sprintf("probe-%v", with(map[string]any{})["call_id"])
		b := server.NewInputRequestBuilder(state)
		names := make([]string, 0, len(steps))
		for _, st := range steps {
			b.Elicit(st.name, mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: st.msg, RequestedSchema: st.schema})
			names = append(names, st.name)
		}
		if err := p.log("input_required", with(map[string]any{"delivery": formInputRequired, "steps": names, "request_state": state})); err != nil {
			return mcp.NewToolResultError("log write failed: " + err.Error()), nil
		}
		return b.ToolResult(), nil
	}
	var out []string
	for _, st := range steps {
		resp, ok := rt.InputResponses[st.name]
		fields := map[string]any{"step": st.name, "delivery": formInputRequired, "request_state": rt.RequestState}
		var line string
		if ok && resp.DecodeFor(mcp.MethodElicitationCreate) == nil && resp.Elicitation != nil {
			fields["outcome"], fields["action"], fields["content"] = "response", string(resp.Elicitation.Action), resp.Elicitation.Content
			line = fmt.Sprintf("%s: action=%s content=%v", st.name, resp.Elicitation.Action, resp.Elicitation.Content)
		} else {
			fields["outcome"] = "missing"
			line = st.name + ": no answer in inputResponses"
		}
		if err := p.log("elicit", with(fields)); err != nil {
			return mcp.NewToolResultError("log write failed: " + err.Error()), nil
		}
		out = append(out, line)
	}
	return mcp.NewToolResultText(fmt.Sprintf("%v", out)), nil
}

func main() {
	transport := flag.String("transport", "stdio", "stdio or http")
	addr := flag.String("addr", "127.0.0.1:18149", "listen address for http")
	logPath := flag.String("log", "elicitation-compat.jsonl", "JSON Lines log file")
	timeout := flag.Duration("timeout", 120*time.Second, "how long to wait for each answer")
	legacy := flag.Bool("legacy-requests", true, "with --form legacy: send elicitation/create even to clients on the modern (2026-07-28+) protocol; false = mcp-go refuses and the tool reports the refusal")
	form := flag.String("form", formAuto, "auto (by the session's protocol), legacy (elicitation/create) or input_required (2026-07-28 multi round-trip)")
	flag.Parse()

	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open log:", err)
		os.Exit(1)
	}
	defer f.Close()
	switch *form {
	case formAuto, formLegacy, formInputRequired:
	default:
		fmt.Fprintln(os.Stderr, "unknown --form", *form)
		os.Exit(2)
	}
	s := newServer(f, *timeout, *legacy, *form)
	switch *transport {
	case "stdio":
		err = server.ServeStdio(s)
	case "http":
		err = server.NewStreamableHTTPServer(s).Start(*addr)
	default:
		err = fmt.Errorf("unknown transport %q", *transport)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
