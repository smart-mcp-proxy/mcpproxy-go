package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
)

// logSpotlightLabel names log data in the spotlight frame, where a tool's
// result names the tool: «untrusted:<server>/logging».
const logSpotlightLabel = "logging"

// withLogRelay returns ctx carrying a sink that sends the upstream's
// notifications/message to this call's MCP client session while the call is
// in flight (GH #1968). A call without a session that keeps a log level gets
// no sink, so nothing is forwarded to it.
//
// Only the call_tool_* wrapper and the direct surface (server__tool,
// /mcp/s/<server>) call this; a code_execution sub-call never gets a sink.
// The call itself has passed the caller's reach checks, so a session that
// receives serverName's log messages is one that can see serverName.
func (p *MCPProxyServer) withLogRelay(ctx context.Context, serverName string) context.Context {
	return logrelay.WithSink(ctx, logrelay.SessionSink(ctx, serverName,
		p.untrustedTextCleaner(serverName, logSpotlightLabel, contracts.ContentTrustUntrusted, logrelay.CapData)))
}

// setLevelSessionGuard refuses logging/setLevel under a Streamable HTTP
// session id this proxy never initialized (GH #1968). mcp-go accepts any
// well-formed session id, treats it as initialized and keeps the level it
// sets until that session is deleted, so without this any caller could grow
// that store with ids of its own making. A session that initialized here
// (known) passes, as does every other request; a modern-era request passes
// too, since mcp-go answers setLevel there with method not found and stores
// nothing. The method is read the way mcp-go reads it (encoding/json into a
// struct), so the two cannot disagree about which requests are setLevel.
func setLevelSessionGuard(known func(sessionID string) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(mcpserver.HeaderKeySessionID)
		if r.Method != http.MethodPost || r.Body == nil || id == "" || known == nil || known(id) ||
			mcp.IsModernProtocol(r.Header.Get(mcp.HeaderProtocolVersion)) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(body, &msg) != nil || msg.Method != string(mcp.MethodSetLogLevel) {
			next.ServeHTTP(w, r)
			return
		}
		reqID := msg.ID
		if len(reqID) == 0 {
			reqID = json.RawMessage("null")
		}
		out, _ := json.Marshal(map[string]any{
			"jsonrpc": mcp.JSONRPC_VERSION,
			"id":      reqID,
			"error": map[string]any{
				"code":    mcp.INVALID_REQUEST,
				"message": "logging/setLevel needs a session initialized with this server",
			},
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	})
}

// knownMCPSession reports whether this proxy initialized sessionID.
func (s *Server) knownMCPSession(sessionID string) bool {
	return s.mcpProxy != nil && s.mcpProxy.sessionStore != nil && s.mcpProxy.sessionStore.GetSession(sessionID) != nil
}
