// Command elicitation-compat is a stand-alone MCP server used to check how MCP
// clients handle elicitation (Spec 149, slice 7a). Its one tool, elicit_probe,
// asks the connected person (a) a plain confirm with an empty schema and (b) the
// form the policy `ask` effect will use, and appends what happened to a JSON
// Lines log: declared capability, protocol version, action, content, timing.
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

func newServer(logFile *os.File, timeout time.Duration, legacy bool) *server.MCPServer {
	p := &probe{logFile: logFile, timeout: timeout}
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
	type step struct {
		name   string
		schema any
		msg    string
	}
	var steps []step
	if scenario == "both" || scenario == "confirm" {
		steps = append(steps, step{"confirm", map[string]any{"type": "object", "properties": map[string]any{}}, "elicitation-compat (1/2): plain confirm, empty schema. Choose accept, decline or cancel."})
	}
	if scenario == "both" || scenario == "form" {
		steps = append(steps, step{"form", approveSchema(), "mcpproxy policy: approve this call?\nTool: probe:test_call\nArguments: {\"amount\": 1}\nRule: compat-check"})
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
			if lerr := p.log("elicit", with(map[string]any{"step": st.name, "outcome": kind, "error": err.Error(), "ms": ms})); lerr != nil {
				return mcp.NewToolResultError("log write failed: " + lerr.Error()), nil
			}
			out = append(out, fmt.Sprintf("%s: %s (%v)", st.name, kind, err))
		default:
			if lerr := p.log("elicit", with(map[string]any{"step": st.name, "outcome": "response", "action": string(res.Action), "content": res.Content, "ms": ms})); lerr != nil {
				return mcp.NewToolResultError("log write failed: " + lerr.Error()), nil
			}
			out = append(out, fmt.Sprintf("%s: action=%s content=%v ms=%d", st.name, res.Action, res.Content, ms))
		}
	}
	if len(steps) == 0 {
		return mcp.NewToolResultError("unknown scenario"), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("%v", out)), nil
}

func main() {
	transport := flag.String("transport", "stdio", "stdio or http")
	addr := flag.String("addr", "127.0.0.1:18149", "listen address for http")
	logPath := flag.String("log", "elicitation-compat.jsonl", "JSON Lines log file")
	timeout := flag.Duration("timeout", 120*time.Second, "how long to wait for each answer")
	legacy := flag.Bool("legacy-requests", true, "send elicitation/create even to clients on the modern (2026-07-28+) protocol; false = mcp-go refuses and the tool reports the refusal")
	flag.Parse()

	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open log:", err)
		os.Exit(1)
	}
	defer f.Close()
	s := newServer(f, *timeout, *legacy)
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
