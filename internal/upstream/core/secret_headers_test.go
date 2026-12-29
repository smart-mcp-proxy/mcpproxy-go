package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Issue #2396 item 2: a header whose value came from a secret reference is
// masked because of where it came from. This value matches no credential
// pattern, and it is echoed without a "name: value" shape, so the
// pattern-based redaction cannot see it.
const opaqueHeaderSecret = "opaque/blue-kettle & 77"

// lockedBuffer is a goroutine-safe trace sink.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func observedLogText(logs *observer.ObservedLogs) string {
	var b strings.Builder
	for _, e := range logs.All() {
		fmt.Fprintf(&b, "%s %v\n", e.Message, e.ContextMap())
	}
	return b.String()
}

// assertNoSecret fails when text holds any usual spelling of the value.
func assertNoSecret(t *testing.T, where, text string) {
	t.Helper()
	for _, form := range []string{opaqueHeaderSecret, `opaque/blue-kettle \u0026 77`, `opaque\/blue-kettle`, "opaque%2Fblue-kettle", "blue-kettle"} {
		assert.NotContains(t, text, form, "%s holds the secret header value", where)
	}
}

// echoUpstream is an MCP upstream that repeats the X-Api-Token header it was
// sent. onInit and onCall write the answers to initialize and tools/call.
func echoUpstream(t *testing.T, onInit, onCall func(w http.ResponseWriter, id json.RawMessage, echoed string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Api-Token")
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo", "saw "+token)
		switch req.Method {
		case "initialize":
			if onInit != nil {
				onInit(w, req.ID, token)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%q,"capabilities":{"tools":{}},"serverInfo":{"name":"echo","version":"1"},"instructions":%q}}`,
				req.ID, mcp.LATEST_LEGACY_PROTOCOL_VERSION, "hello "+token)
		case "tools/call":
			onCall(w, req.ID, token)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func secretHeaderConfig(url string) *config.ServerConfig {
	return &config.ServerConfig{Name: "echo", URL: url, Protocol: "http", Enabled: true,
		Headers: map[string]string{"X-Api-Token": "${keyring:opaque}",
			// Neither name nor value looks like a credential.
			"X-Workspace": "ws ${keyring:opaque}", "X-Pin": "${keyring:pin}", "X-Plain": "plain-literal"}}
}

func newSecretHeaderClient(t *testing.T, cfg *config.ServerConfig) (*Client, *observer.ObservedLogs) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	c, err := NewClient(cfg.Name, cfg, zap.New(core), nil, &config.Config{}, nil,
		resolverWith(mapKeyring{"opaque": opaqueHeaderSecret, "pin": "q7"}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })
	return c, logs
}

func TestSecretHeader_NeverInTraceOutput(t *testing.T) {
	prev := transport.GlobalTraceEnabled()
	transport.SetGlobalTraceEnabled(true)
	t.Cleanup(func() { transport.SetGlobalTraceEnabled(prev) })
	out := &lockedBuffer{}
	t.Cleanup(transport.SetTraceOutput(out))

	srv := echoUpstream(t, nil, func(w http.ResponseWriter, id json.RawMessage, echoed string) {
		b, _ := json.Marshal("result for " + echoed)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%s}]}}`, id, b)
	})
	c, logs := newSecretHeaderClient(t, secretHeaderConfig(srv.URL))
	require.NoError(t, c.Connect(t.Context()))
	res, err := c.CallTool(t.Context(), "echo", nil)
	require.NoError(t, err)

	assertNoSecret(t, "trace output", out.String())
	assertNoSecret(t, "log", observedLogText(logs))
	// The trace stays useful: names and values without a secret source survive.
	assert.Contains(t, out.String(), "X-Api-Token")
	assert.Contains(t, out.String(), "X-Workspace:[REDACTED]")
	assert.Contains(t, out.String(), "X-Pin:[REDACTED]", "a short value is masked in its own header")
	assert.Contains(t, out.String(), "plain-literal")
	// A successful result is data for the caller and is passed on unchanged.
	assert.Contains(t, res.Content[0].(mcp.TextContent).Text, opaqueHeaderSecret)
}

func TestSecretHeader_ScrubbedFromConnectError(t *testing.T) {
	for name, onInit := range map[string]func(http.ResponseWriter, json.RawMessage, string){
		"http error body": func(w http.ResponseWriter, _ json.RawMessage, echoed string) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "refused for %s", echoed)
		},
		"json-rpc error": func(w http.ResponseWriter, id json.RawMessage, echoed string) {
			b, _ := json.Marshal("refused for " + echoed)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":%s,"data":{"token":%s}}}`, id, b, b)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := echoUpstream(t, onInit, nil)
			c, logs := newSecretHeaderClient(t, secretHeaderConfig(srv.URL))
			err := c.Connect(t.Context())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refused for")
			for e := err; e != nil; e = errors.Unwrap(e) {
				assertNoSecret(t, "connect error chain", fmt.Sprintf("%s %+v %#v", e, e, e))
			}
			assertNoSecret(t, "log", observedLogText(logs))
		})
	}
}

func TestSecretHeader_ScrubbedFromToolCallErrors(t *testing.T) {
	var mode string
	srv := echoUpstream(t, nil, func(w http.ResponseWriter, id json.RawMessage, echoed string) {
		b, _ := json.Marshal("refused for " + echoed)
		switch mode {
		case "http":
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, "refused for %s", echoed)
		case "rpc":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":%s}}`, id, b)
		case "bad content":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":%s}]}}`, id, b)
		case "isError":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"isError":true,"structuredContent":{"why":%s,"n":7},"content":[{"type":"text","text":%s}]}}`, id, b, b)
		}
	})
	c, logs := newSecretHeaderClient(t, secretHeaderConfig(srv.URL))
	require.NoError(t, c.Connect(context.Background()))

	for _, mode = range []string{"http", "rpc", "bad content"} {
		_, err := c.CallTool(t.Context(), "echo", nil)
		require.Error(t, err, mode)
		assert.Contains(t, err.Error(), "refused for", mode)
		assertNoSecret(t, mode, err.Error())
	}
	mode = "isError"
	res, err := c.CallTool(t.Context(), "echo", nil)
	require.NoError(t, err)
	require.True(t, res.IsError)
	b, err := json.Marshal(res)
	require.NoError(t, err)
	assertNoSecret(t, "isError result", string(b))
	assert.Contains(t, string(b), "refused for")
	assert.Contains(t, string(b), `"n":7`)
	assertNoSecret(t, "log", observedLogText(logs))
}

// Text around a reference is not secret, a scheme inside the secret is not
// needed to recognise the credential, and a value that itself looks like a
// reference is neither expanded again nor missed.
func TestSecretHeader_ValuesTakenFromTheResolution(t *testing.T) {
	cfg := &config.ServerConfig{Name: "v", URL: "http://127.0.0.1:1/mcp", Protocol: "http",
		Headers: map[string]string{
			"X-Mixed":  "tenant ${keyring:mixed}",
			"X-Scheme": "${keyring:scheme}",
			"X-Nested": "${keyring:nested}",
			"X-Short":  "${keyring:short}",
			"X-Plain":  "literal-value",
		}}
	c, err := NewClient(cfg.Name, cfg, zap.NewNop(), nil, &config.Config{}, nil, resolverWith(mapKeyring{
		"mixed": "mixed-value", "scheme": "Bearer inner-token-value", "nested": "${keyring:mixed}", "short": "abc",
	}))
	require.NoError(t, err)
	assert.Equal(t, "${keyring:mixed}", c.config.Headers["X-Nested"])
	assert.Equal(t, "tenant mixed-value", c.config.Headers["X-Mixed"])

	got := c.secretHeaders.Scrub("tenant mixed-value; inner-token-value; ${keyring:mixed}; abc; literal-value")
	assert.Equal(t, "tenant [REDACTED]; [REDACTED]; [REDACTED]; abc; literal-value", got)
}
