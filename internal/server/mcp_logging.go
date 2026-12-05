package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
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
	return logrelay.WithSink(ctx, logrelay.SessionSink(ctx, serverName, p.logDataCleaner(serverName), p.knownSession))
}

// logDataCleaner applies the output policy to log data like an untrusted
// tool's result text. Structured data arrives as its JSON text, whose
// escapes (a newline written \n, a name written \u0074ype) can hide from the
// detector and the control-character stripper what the client gets once it
// decodes the text. So for JSON text the decoded data is checked too, every
// member (repeated ones included) read both as "name: value" and in JSON
// syntax with its strings unescaped, and each decoded string on its own:
// block leaves out a message with a critical secret there; redact and stripping clean each decoded string
// where it stands in the text, the way they clean a tool result's text, and
// redact then leaves out a message whose decoded data still shows a secret
// (one across a name and its value), before the text is cleaned whole.
// Nothing is re-encoded but the strings that cleaning changed.
func (p *MCPProxyServer) logDataCleaner(serverName string) func(string) string {
	clean := p.untrustedTextCleaner(serverName, logSpotlightLabel, contracts.ContentTrustUntrusted, logrelay.CapData)
	return func(s string) string {
		cfg := p.config.OutputSanitisation
		if cfg == nil {
			cfg = config.DefaultOutputSanitisationConfig()
		}
		det := p.sanitisationDetector
		d := evaluateOutputSanitisation(cfg, contracts.ContentTrustUntrusted, false)
		block := cfg.IsBlock() && det != nil
		if !block && !d.redact && !d.strip {
			return clean(s)
		}
		j, ok := scanJSONText(s)
		if !ok {
			return clean(s)
		}
		if block {
			if hasCriticalDetection(det, j.decoded) {
				return "" // s's own are the cleaner's
			}
			for _, st := range j.strs {
				if hasCriticalDetection(det, st.val) {
					return ""
				}
			}
		}
		if d.redact || d.strip {
			stripSet := cfg.EnabledStripClasses()
			r, ok := j.rewritten(func(v string) string {
				out, _ := p.sanitiseTextValue(v, d, stripSet, map[string]struct{}{}, map[string]struct{}{})
				return out
			})
			if !ok {
				return ""
			}
			if d.redact && det != nil {
				if _, left := det.Redact(r.decoded); len(left) > 0 {
					return ""
				}
			}
			s = r.text
		}
		return clean(s)
	}
}

// jsonText is a JSON object or array text with its strings located.
type jsonText struct {
	text string
	strs []jsonStringToken
	// decoded is the data for the detector: each string and each member as
	// "name: value", one per line, then the data in JSON syntax with its
	// strings unescaped.
	decoded string
}

// jsonStringToken is one string token of a jsonText: its bytes text[start:end]
// and its decoded value.
type jsonStringToken struct {
	start, end int
	val        string
}

// scanJSONText reads s when it is exactly one JSON object or array, with
// nothing but whitespace after it. Tokens are read one by one, so every
// member counts, repeated names included.
func scanJSONText(s string) (jsonText, bool) {
	t := strings.TrimSpace(s)
	if t == "" || (t[0] != '{' && t[0] != '[') {
		return jsonText{}, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var b, raw strings.Builder
	j := jsonText{text: s}
	type frame struct{ object, wantName bool }
	var stack []frame
	for {
		prev := int(dec.InputOffset())
		tok, err := dec.Token()
		if err != nil {
			return jsonText{}, false
		}
		name := len(stack) > 0 && stack[len(stack)-1].object && stack[len(stack)-1].wantName
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{', '[':
				if len(stack) > 0 && stack[len(stack)-1].object {
					stack[len(stack)-1].wantName = true
					b.WriteByte('\n')
				}
				stack = append(stack, frame{object: v == '{', wantName: v == '{'})
				raw.WriteRune(rune(v))
			default:
				stack = stack[:len(stack)-1]
				raw.WriteRune(rune(v))
				raw.WriteString(", ")
			}
		case string:
			// Between the previous token and a string there are only
			// whitespace, commas and colons: its opening quote is the first.
			start := prev + strings.IndexByte(s[prev:], '"')
			j.strs = append(j.strs, jsonStringToken{start: start, end: int(dec.InputOffset()), val: v})
			b.WriteString(v)
			raw.WriteByte('"')
			raw.WriteString(v)
			raw.WriteByte('"')
			if name {
				stack[len(stack)-1].wantName = false
				b.WriteString(": ")
				raw.WriteString(": ")
			} else {
				raw.WriteString(", ")
				if len(stack) > 0 && stack[len(stack)-1].object {
					stack[len(stack)-1].wantName = true
				}
				b.WriteByte('\n')
			}
		default:
			if len(stack) > 0 && stack[len(stack)-1].object {
				stack[len(stack)-1].wantName = true
			}
			b.WriteByte('\n')
			if tok == nil {
				raw.WriteString("null")
			} else {
				fmt.Fprint(&raw, tok)
			}
			raw.WriteString(", ")
		}
		if len(stack) == 0 {
			break
		}
	}
	if strings.TrimSpace(s[dec.InputOffset():]) != "" {
		return jsonText{}, false
	}
	j.decoded = b.String() + "\n" + raw.String()
	return j, true
}

// rewritten returns j with clean applied to each string where it stands;
// strings clean leaves alone keep their bytes.
func (j jsonText) rewritten(clean func(string) string) (jsonText, bool) {
	var b strings.Builder
	last := 0
	for _, st := range j.strs {
		r := clean(st.val)
		if r == st.val {
			continue
		}
		var enc strings.Builder
		e := json.NewEncoder(&enc)
		e.SetEscapeHTML(false)
		if e.Encode(r) != nil {
			return jsonText{}, false
		}
		b.WriteString(j.text[last:st.start])
		b.WriteString(strings.TrimSuffix(enc.String(), "\n"))
		last = st.end
	}
	b.WriteString(j.text[last:])
	return scanJSONText(b.String())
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
		// Read as mcp-go reads it: with params._meta, or, when that does not
		// parse, the envelope alone.
		type envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		var msg struct {
			envelope
			Params struct {
				Meta *mcp.Meta `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &msg) != nil {
			msg.Params.Meta = nil
			if json.Unmarshal(body, &msg.envelope) != nil {
				next.ServeHTTP(w, r)
				return
			}
		}
		// A request mcp-go refuses for its protocol version (modern in the
		// body, or an unsupported header) is mcp-go's to refuse.
		if hv := r.Header.Get(mcp.HeaderProtocolVersion); mcp.IsModernProtocol(msg.Params.Meta.ProtocolVersion()) ||
			(hv != "" && !mcp.IsValidProtocolVersion(hv)) {
			next.ServeHTTP(w, r)
			return
		}
		// A notification (no id, or id null) gets no reply, and mcp-go
		// stores no level for it, so it is mcp-go's to handle; so is an id
		// that is neither a string nor a number, which mcp-go refuses: the
		// guard never echoes an id a JSON-RPC response may not carry.
		if msg.Method != string(mcp.MethodSetLogLevel) || !validRequestID(msg.ID) {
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
