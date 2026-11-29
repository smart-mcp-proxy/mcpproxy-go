package server

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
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
	return logrelay.WithSink(ctx, logrelay.SessionSink(ctx, serverName, p.logDataCleaner(serverName), p.knownSession))
}

// logDataCleaner applies the output policy to log data like an untrusted
// tool's result text. Structured data arrives as its JSON text, whose
// escapes (a newline written \n, a tab \t) can hide a secret from the
// detector, inside a string or between a member's name and its value. So
// for JSON text the decoded data is checked too, each member written as
// "name: value": block leaves out a message with a critical secret there;
// redact redacts each decoded string, then leaves out a message whose
// decoded data still shows a secret (one across a name and its value),
// before the text is redacted whole.
func (p *MCPProxyServer) logDataCleaner(serverName string) func(string) string {
	clean := p.untrustedTextCleaner(serverName, logSpotlightLabel, contracts.ContentTrustUntrusted, logrelay.CapData)
	return func(s string) string {
		cfg := p.config.OutputSanitisation
		if cfg == nil {
			cfg = config.DefaultOutputSanitisationConfig()
		}
		if d := p.sanitisationDetector; d != nil && (cfg.IsBlock() || cfg.IsRedact()) {
			if v, ok := decodeJSONText(s); ok {
				if cfg.IsBlock() {
					if hasCriticalDetection(d, decodedText(v)) {
						return "" // s's own are the cleaner's
					}
				} else {
					out, changed := redactJSONStrings(d, v)
					if _, left := d.Redact(decodedText(out)); len(left) > 0 {
						return ""
					}
					if changed {
						b, err := json.Marshal(out)
						if err != nil {
							return ""
						}
						s = string(b)
					}
				}
			}
		}
		return clean(s)
	}
}

// decodeJSONText decodes s when it is a JSON object or array.
func decodeJSONText(s string) (any, bool) {
	t := strings.TrimSpace(s)
	if t == "" || (t[0] != '{' && t[0] != '[') {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(t))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return nil, false
	}
	return v, true
}

// decodedText writes decoded JSON data v as text the detector can read: each
// string as it is, each object member as "name: value", one per line.
func decodedText(v any) string {
	var b strings.Builder
	writeDecoded(&b, v)
	return b.String()
}

func writeDecoded(b *strings.Builder, v any) {
	switch x := v.(type) {
	case string:
		b.WriteString(x)
		b.WriteByte('\n')
	case []any:
		for _, e := range x {
			writeDecoded(b, e)
		}
	case map[string]any:
		for k, e := range x {
			b.WriteString(k)
			b.WriteString(": ")
			if _, ok := e.(string); !ok {
				b.WriteByte('\n')
			}
			writeDecoded(b, e)
		}
	}
}

// redactJSONStrings returns v with every member name and string value
// redacted on its own, and whether anything changed.
func redactJSONStrings(d *security.Detector, v any) (any, bool) {
	switch x := v.(type) {
	case string:
		r, dets := d.Redact(x)
		return r, len(dets) > 0
	case []any:
		changed := false
		out := make([]any, len(x))
		for i, e := range x {
			var c bool
			out[i], c = redactJSONStrings(d, e)
			changed = changed || c
		}
		return out, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(x))
		for k, e := range x {
			rk, ck := redactJSONStrings(d, k)
			re, ce := redactJSONStrings(d, e)
			out[rk.(string)] = re
			changed = changed || ck || ce
		}
		return out, changed
	}
	return v, false
}

// knownSession reports whether this proxy initialized sessionID and has not
// forgotten it (a soft-closed session is kept for 30 minutes).
func (p *MCPProxyServer) knownSession(sessionID string) bool {
	return p != nil && p.sessionStore != nil && p.sessionStore.GetSession(sessionID) != nil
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
		// A body that is not JSON by its media type is the transport's to
		// refuse, checked the way mcp-go checks it, before any body is read.
		mediaType, _, mtErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if r.Method != http.MethodPost || r.Body == nil || id == "" || known == nil || known(id) ||
			mtErr != nil || mediaType != "application/json" ||
			mcp.IsModernProtocol(r.Header.Get(mcp.HeaderProtocolVersion)) {
			next.ServeHTTP(w, r)
			return
		}
		// No more is read than the transport accepts (mcp-go's default bound,
		// which the proxy does not change): a longer or unreadable body is
		// passed on as it was read, and the transport refuses it.
		if r.ContentLength > mcpserver.DefaultMaxRequestBodyBytes {
			next.ServeHTTP(w, r) // refused by the transport without being read
			return
		}
		orig := r.Body
		body, err := io.ReadAll(io.LimitReader(orig, mcpserver.DefaultMaxRequestBodyBytes+1))
		r.Body = replayBody(body, err, orig)
		if err != nil || len(body) > mcpserver.DefaultMaxRequestBodyBytes {
			next.ServeHTTP(w, r)
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		// A notification (no id, or id null) gets no reply, and mcp-go
		// stores no level for it, so it is mcp-go's to handle; so is an id
		// that is neither a string nor a number, which mcp-go refuses: the
		// guard never echoes an id a JSON-RPC response may not carry.
		if json.Unmarshal(body, &msg) != nil || msg.Method != string(mcp.MethodSetLogLevel) || !validRequestID(msg.ID) {
			next.ServeHTTP(w, r)
			return
		}
		out, _ := json.Marshal(map[string]any{
			"jsonrpc": mcp.JSONRPC_VERSION,
			"id":      msg.ID,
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

// ownSetLevelGuardKey marks a request whose route applies setLevelSessionGuard
// itself, after its own admission: /mcp/s/<server> and /mcp/p/<slug>.
type ownSetLevelGuardKey struct{}

// markOwnSetLevelGuard marks every request of a route that applies the guard
// itself, so the shared middlewares leave it to that route. The mark comes
// from the route, never from the path, which can be spelled so that it reads
// as one route while the mux sends it to another (an escaped slash).
func markOwnSetLevelGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ownSetLevelGuardKey{}, true)))
	})
}

// unlessOwnGuard applies guard to every request but those of a route marked
// by markOwnSetLevelGuard, whose handler applies it itself after its own
// admission and session checks.
func unlessOwnGuard(guard func(http.Handler) http.Handler, next http.Handler) http.Handler {
	guarded := guard(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if marked, _ := r.Context().Value(ownSetLevelGuardKey{}).(bool); marked {
			next.ServeHTTP(w, r)
			return
		}
		guarded.ServeHTTP(w, r)
	})
}

// knownMCPSession reports whether this proxy initialized sessionID.
func (s *Server) knownMCPSession(sessionID string) bool {
	return s.mcpProxy.knownSession(sessionID)
}
