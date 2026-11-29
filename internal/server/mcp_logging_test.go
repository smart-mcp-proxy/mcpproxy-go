package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"go.uber.org/zap"
)

type logSession struct {
	progressSession
	level mcp.LoggingLevel
}

func (s *logSession) SetLogLevel(l mcp.LoggingLevel) { s.level = l }
func (s *logSession) GetLogLevel() mcp.LoggingLevel  { return s.level }

// GH #1968: a call without a session that keeps a log level gets no sink.
func TestWithLogRelay_NeedsALoggingSession(t *testing.T) {
	p := &MCPProxyServer{config: &config.Config{}}
	assert.Nil(t, logrelay.SinkFrom(p.withLogRelay(context.Background(), "srv")))
	plain := mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), &progressSession{notes: make(chan mcp.JSONRPCNotification, 1)})
	assert.Nil(t, logrelay.SinkFrom(p.withLogRelay(plain, "srv")))
	sess := &logSession{progressSession: progressSession{notes: make(chan mcp.JSONRPCNotification, 1)}, level: mcp.LoggingLevelDebug}
	assert.NotNil(t, logrelay.SinkFrom(p.withLogRelay(mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), sess), "srv")))
}

// logData sends data through one call's sink under cfg and returns the
// forwarded data, or "" when nothing was sent.
func logData(t *testing.T, cfg *config.OutputSanitisationConfig, data string) (string, bool) {
	t.Helper()
	return logDataWith(t, cfg, config.DefaultSensitiveDataDetectionConfig(), data)
}

func logDataWith(t *testing.T, cfg *config.OutputSanitisationConfig, detCfg *config.SensitiveDataDetectionConfig, data string) (string, bool) {
	t.Helper()
	p := &MCPProxyServer{config: &config.Config{OutputSanitisation: cfg}, sessionStore: NewSessionStore(zap.NewNop())}
	p.sessionStore.SetSession("s1", "log-test", "1", false, false, nil) // the session the proxy initialized
	p.sanitisationDetector = security.NewDetector(detCfg)
	sess := &logSession{progressSession: progressSession{notes: make(chan mcp.JSONRPCNotification, 4)}, level: mcp.LoggingLevelDebug}
	sctx := mcpserver.NewMCPServer("t", "1").WithContext(context.Background(), sess)
	sink := logrelay.SinkFrom(p.withLogRelay(sctx, "srv"))
	require.NotNil(t, sink)
	if !sink.Send(mcp.LoggingLevelInfo, data, nil) {
		return "", false
	}
	f := (<-sess.notes).Params.AdditionalFields
	assert.Equal(t, "srv", f["logger"], "the logger is the upstream server's name")
	assert.Equal(t, mcp.LoggingLevelInfo, f["level"])
	d, _ := f["data"].(string)
	return d, true
}

// Log data is untrusted upstream text under the tool-result output policy.
func TestWithLogRelay_DataLikeUntrustedToolResult(t *testing.T) {
	secretMsg := "connecting with key " + progressTestSecret
	t.Run("spotlight default leaves it alone", func(t *testing.T) {
		got, ok := logData(t, policy("spotlight"), secretMsg)
		assert.True(t, ok)
		assert.Equal(t, secretMsg, got)
	})
	t.Run("redact", func(t *testing.T) {
		got, ok := logData(t, policy("redact"), secretMsg)
		assert.True(t, ok)
		assert.NotContains(t, got, progressTestSecret)
	})
	t.Run("block leaves the message out", func(t *testing.T) {
		_, ok := logData(t, policy("block"), secretMsg)
		assert.False(t, ok)
		got, ok := logData(t, policy("block"), "plain")
		assert.True(t, ok)
		assert.Equal(t, "plain", got)
	})
	t.Run("control characters inside JSON data stripped", func(t *testing.T) {
		got, ok := logData(t, policy("spotlight", func(c *config.OutputSanitisationConfig) { c.StripControlChars = true; c.SpotlightUntrusted = false }), `{"m":"\u001b[31mred\u001b[0m"}`)
		require.True(t, ok)
		var v map[string]string
		require.NoError(t, json.Unmarshal([]byte(got), &v), got)
		assert.Equal(t, "red", v["m"])
	})
	t.Run("control characters stripped", func(t *testing.T) {
		got, _ := logData(t, policy("spotlight", func(c *config.OutputSanitisationConfig) { c.StripControlChars = true }), "\x1b[31mred\x1b[0m")
		assert.Equal(t, "red", got)
	})
	t.Run("spotlight frame after the cut", func(t *testing.T) {
		long := strings.Repeat("a", logrelay.MaxDataBytes+100)
		got, _ := logData(t, policy("spotlight", func(c *config.OutputSanitisationConfig) { c.SpotlightUntrusted = true }), long)
		assert.Equal(t, security.SpotlightUntrusted(long[:logrelay.MaxDataBytes], "srv", logSpotlightLabel), got)
	})
	t.Run("a secret JSON encoding hides from the policy is not forwarded", func(t *testing.T) {
		// Structured data is forwarded as its JSON text, where the newline
		// is \n: the decoded strings are checked too.
		raw := "AWS_SECRET_ACCESS_KEY:\nwJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
		b, err := json.Marshal(map[string]any{"cfg": raw})
		require.NoError(t, err)
		got, ok := logData(t, policy("block"), string(b))
		assert.False(t, ok, "block: %s", got)
		got, ok = logData(t, policy("redact"), string(b))
		if ok {
			assert.NotContains(t, got, "wJalrXUtnFEMI", "redact: %s", got)
		}
		// Redact: each decoded string is redacted, so a secret beside one
		// the JSON text shows plainly is removed too.
		k1, k2 := "Zx9Kq2LmN8pR4tV6wY1aB3cD5eF7gH0iJ2kL4mN6", "Qw3Er5Ty7Ui9Op1As3Df5Gh7Jk9Lz1Xc3Vb5Nm7Q"
		mixed, err := json.Marshal(map[string]any{"a": "AWS_SECRET_ACCESS_KEY=" + k1, "b": "AWS_SECRET_ACCESS_KEY:\n" + k2})
		require.NoError(t, err)
		got, ok = logData(t, policy("redact"), string(mixed))
		if ok {
			assert.NotContains(t, got, k1)
			assert.NotContains(t, got, k2)
		}
		// A secret whose context is a member's name: the name ends in a tab,
		// which JSON writes \t between the name and its colon.
		k3 := "Pq8Rs6Tu4Vw2Xy0Za9Bc7De5Fg3Hi1Jk8Lm6No4P"
		named, err := json.Marshal(map[string]any{"AWS_SECRET_ACCESS_KEY\t": k3})
		require.NoError(t, err)
		got, ok = logData(t, policy("block"), string(named))
		assert.False(t, ok, "block, secret across name and value: %s", got)
		got, ok = logData(t, policy("redact"), string(named))
		if ok {
			assert.NotContains(t, got, k3, "redact, secret across name and value")
		}
		// A repeated member: the first value holds the secret, the second
		// is harmless. Each one is checked.
		dup := `{"cfg":"AWS_SECRET_ACCESS_KEY:\n` + k3 + `","cfg":"ok"}`
		got, ok = logData(t, policy("block"), dup)
		assert.False(t, ok, "block, repeated member: %s", got)
		got, ok = logData(t, policy("redact"), dup)
		if ok {
			assert.NotContains(t, got, k3, "redact, repeated member")
		}
		// Two names that redact alike keep both of their values.
		twoNames := `{"AWS_SECRET_ACCESS_KEY=` + k1 + `":"one","AWS_SECRET_ACCESS_KEY=` + k2 + `":"two"}`
		got, ok = logData(t, policy("redact"), twoNames)
		require.True(t, ok, "redact, two secret names")
		assert.NotContains(t, got, k1)
		assert.NotContains(t, got, k2)
		assert.Contains(t, got, `"one"`)
		assert.Contains(t, got, `"two"`)
		// Text after the object is not JSON: nothing of it is lost.
		tail := `{"a":"AWS_SECRET_ACCESS_KEY=` + k1 + `"}] retry scheduled`
		got, ok = logData(t, policy("redact"), tail)
		require.True(t, ok, "redact, trailing text")
		assert.NotContains(t, got, k1)
		assert.Contains(t, got, "] retry scheduled")
		// A secret a pattern finds only in JSON syntax, its name escaped.
		gcp := `{"\u0074ype":"service_account","project_id":"p"}`
		got, ok = logData(t, policy("block"), gcp)
		assert.False(t, ok, "block, escaped JSON-syntax secret: %s", got)
		// A critical rule anchored to a whole value sees each decoded
		// string on its own.
		anchored := config.DefaultSensitiveDataDetectionConfig()
		anchored.CustomPatterns = []config.CustomPattern{{Name: "corp-id", Regex: `^CORP-[0-9]{8}$`, Severity: "critical"}}
		got, ok = logDataWith(t, policy("block"), anchored, "CORP-12345678")
		require.False(t, ok, "block, plain text: %s", got)
		got, ok = logDataWith(t, policy("block"), anchored, `["\u0043ORP-12345678"]`)
		assert.False(t, ok, "block, escaped whole value: %s", got)
		got, ok = logDataWith(t, policy("redact"), anchored, `["\u0043ORP-12345678"]`)
		if ok {
			assert.NotContains(t, got, "12345678", "redact, escaped whole value")
		}
		got, ok = logData(t, policy("spotlight"), string(b))
		assert.True(t, ok, "spotlight alone changes nothing")
		assert.Equal(t, string(b), got)
		got, ok = logData(t, policy("block"), `{"cfg":"plain\nlines"}`)
		assert.True(t, ok, "nothing hidden: forwarded")
		assert.Equal(t, `{"cfg":"plain\nlines"}`, got)
		got, ok = logData(t, policy("redact"), `{"cfg":"plain\nlines","n":{"k":"v"}}`)
		assert.True(t, ok, "redact, nothing hidden: forwarded")
		assert.JSONEq(t, `{"cfg":"plain\nlines","n":{"k":"v"}}`, got)
	})
	t.Run("a secret across the cut is redacted first", func(t *testing.T) {
		msg := strings.Repeat("a", logrelay.MaxDataBytes-10) + " " + progressTestSecret
		got, _ := logData(t, policy("redact"), msg)
		assert.NotContains(t, got, progressTestSecret[:9], "the 9 bytes of the key inside the cut")
		assert.LessOrEqual(t, len(got), logrelay.MaxDataBytes)
	})
}

// GH #1968: logging/setLevel under a session id this proxy never initialized
// is refused before mcp-go stores a level for it; everything else passes.
func TestSetLevelSessionGuard(t *testing.T) {
	known := func(id string) bool { return id == "known" }
	reached := 0
	h := setLevelSessionGuard(known, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reached++
		_, _ = w.Write(b)
	}))
	post := func(session, version, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if session != "" {
			r.Header.Set(mcpserver.HeaderKeySessionID, session)
		}
		if version != "" {
			r.Header.Set(mcp.HeaderProtocolVersion, version)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	setLevel := `{"jsonrpc":"2.0","id":7,"method":"logging/setLevel","params":{"level":"debug"}}`

	for _, body := range []string{setLevel, `{"jsonrpc":"2.0","id":7,"METHOD":"logging/setLevel","params":{"level":"debug"}}`} {
		reached = 0
		w := post("forged", "", body)
		assert.Equal(t, 0, reached, "refused before mcp-go: %s", body)
		var resp struct {
			ID    json.RawMessage `json:"id"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
		require.NotNil(t, resp.Error)
		assert.Equal(t, mcp.INVALID_REQUEST, resp.Error.Code)
		assert.JSONEq(t, "7", string(resp.ID))
	}

	// An id that is neither a string nor a number is mcp-go's to refuse: the
	// guard never echoes an invalid id.
	for _, id := range []string{`[]`, `{}`, `true`} {
		body := `{"jsonrpc":"2.0","id":` + id + `,"method":"logging/setLevel","params":{"level":"debug"}}`
		reached = 0
		assert.Equal(t, body, post("forged", "", body).Body.String())
		assert.Equal(t, 1, reached, "passed on: %s", body)
	}
	reached = 0
	w := post("forged", "", `{"jsonrpc":"2.0","id":"a-7","method":"logging/setLevel","params":{"level":"debug"}}`)
	assert.Equal(t, 0, reached, "a string id is refused with that id")
	assert.Contains(t, w.Body.String(), `"id":"a-7"`)

	// A body the transport refuses by its media type is the transport's to
	// refuse: the guard does not answer it first.
	for _, ct := range []string{"", "text/plain", "application/json-seq", "application/json;;"} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(setLevel))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		r.Header.Set(mcpserver.HeaderKeySessionID, "forged")
		reached = 0
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		assert.Equal(t, 1, reached, "content type %q is the transport's", ct)
		assert.Equal(t, setLevel, w.Body.String())
	}
	rq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(setLevel))
	rq.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
	rq.Header.Set(mcpserver.HeaderKeySessionID, "forged")
	reached = 0
	h.ServeHTTP(httptest.NewRecorder(), rq)
	assert.Equal(t, 0, reached, "a JSON media type with parameters is still guarded")

	// A request mcp-go refuses for its protocol version (modern in _meta, or
	// an unsupported header) is mcp-go's to refuse.
	modernMeta := `{"jsonrpc":"2.0","id":7,"method":"logging/setLevel","params":{"level":"debug","_meta":{"` + mcp.MetaKeyProtocolVersion + `":"` + mcp.ProtocolVersion20260728 + `"}}}`
	reached = 0
	post("forged", "", modernMeta)
	assert.Equal(t, 1, reached, "modern _meta is mcp-go's")
	reached = 0
	post("forged", "1999-01-01", setLevel)
	assert.Equal(t, 1, reached, "an unsupported version header is mcp-go's")
	// _meta mcp-go cannot read: it reads the envelope alone and would store
	// the level, so the guard refuses it.
	reached = 0
	post("forged", "", `{"jsonrpc":"2.0","id":7,"method":"logging/setLevel","params":{"level":"debug","_meta":5}}`)
	assert.Equal(t, 0, reached, "unreadable _meta: still refused")

	// A notification (no id, or id null) gets no reply, and mcp-go stores no
	// level for it: passed on.
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"logging/setLevel","params":{"level":"debug"}}`,
		`{"jsonrpc":"2.0","id":null,"method":"logging/setLevel","params":{"level":"debug"}}`,
	} {
		reached = 0
		assert.Equal(t, body, post("forged", "", body).Body.String())
		assert.Equal(t, 1, reached, "a notification is mcp-go's: %s", body)
	}

	reached = 0
	assert.Equal(t, setLevel, post("known", "", setLevel).Body.String(), "a session this proxy initialized")
	assert.Equal(t, setLevel, post("", "", setLevel).Body.String(), "no session id: mcp-go's to judge")
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`
	assert.Equal(t, call, post("forged", "", call).Body.String(), "other methods, body intact")
	assert.Equal(t, 3, reached)

	// A body longer than the transport accepts is passed on whole, unread
	// past the bound, for the transport to refuse.
	reached = 0
	big := setLevel[:len(setLevel)-1] + `,"pad":"` + strings.Repeat("x", mcpserver.DefaultMaxRequestBodyBytes) + `"}`
	assert.Equal(t, big, post("forged", "", big).Body.String())
	assert.Equal(t, 1, reached)

	// A body declared longer than that is not read at all.
	var readBytes int64
	h2 := setLevelSessionGuard(known, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readBytes = -1
		if cr, ok := r.Body.(*countingReader); ok {
			readBytes = cr.n
		}
	}))
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Body = &countingReader{r: strings.NewReader(big)}
	r.ContentLength = int64(len(big))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(mcpserver.HeaderKeySessionID, "forged")
	h2.ServeHTTP(httptest.NewRecorder(), r)
	assert.Equal(t, int64(0), readBytes, "passed on unread")

	// Requests the mux routed to /mcp/s/<server> are left to that route's own
	// check; the path alone does not decide it.
	reached = 0
	shared := unlessOwnGuard(func(next http.Handler) http.Handler { return setLevelSessionGuard(known, next) }, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		w.WriteHeader(http.StatusTeapot)
	}))
	send := func(h http.Handler, path string) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(setLevel))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(mcpserver.HeaderKeySessionID, "forged")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	assert.Equal(t, http.StatusOK, send(shared, "/mcp/s%2Fslow"), "an escaped slash is not the single-server route")
	assert.Equal(t, http.StatusOK, send(shared, "/mcp/s/slow"), "unmarked: refused")
	assert.Equal(t, http.StatusTeapot, send(markOwnSetLevelGuard(shared), "/mcp/s/slow"))
	assert.Equal(t, 1, reached)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (c *countingReader) Close() error { return nil }

// scanJSONText locates every string token exactly, renders members as
// "name: value", and takes only one object or array with nothing after it.
func TestScanJSONText(t *testing.T) {
	in := ` {"a" : "x\ty", "n":{"k":["v", 1, true, null, {"z":"w"}]}, "a":"é\"q"} `
	j, ok := scanJSONText(in)
	require.True(t, ok)
	var vals []string
	for _, st := range j.strs {
		var v string
		require.NoError(t, json.Unmarshal([]byte(in[st.start:st.end]), &v), in[st.start:st.end])
		assert.Equal(t, st.val, v)
		vals = append(vals, v)
	}
	assert.Equal(t, []string{"a", "x\ty", "n", "k", "v", "z", "w", "a", "é\"q"}, vals)
	assert.Equal(t, "a: x\ty\nn: \nk: \nv\n\n\n\nz: w\na: é\"q\n"+
		"\n"+`{"a": "x`+"\t"+`y", "n": {"k": ["v", 1, true, null, {"z": "w", }, ], }, "a": "é"q", }, `, j.decoded)
	for _, bad := range []string{`{"a":1}x`, `{"a":1}]`, `{"a":1}{}`, `{"a":`, `"s"`, `1`, ``, `[1,]`} {
		_, ok := scanJSONText(bad)
		assert.False(t, ok, bad)
	}
	det := security.NewDetector(config.DefaultSensitiveDataDetectionConfig())
	r, ok := j.rewritten(func(v string) string { out, _ := det.Redact(v); return out })
	require.True(t, ok)
	assert.Equal(t, in, r.text, "nothing to redact: bytes kept")
}
