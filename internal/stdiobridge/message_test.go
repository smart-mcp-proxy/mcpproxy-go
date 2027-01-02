package stdiobridge

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReader_InvalidEnvelope(t *testing.T) {
	cases := map[string]error{
		`{"jsonrpc":"2.0","id":{},"method":"x"}`:                                        errEnvelope,
		`{"jsonrpc":"2.0","id":[],"method":"x"}`:                                        errEnvelope,
		`{"jsonrpc":"2.0","id":true,"method":"x"}`:                                      errEnvelope,
		`{"jsonrpc":"2.0","id":null,"method":"x"}`:                                      errEnvelope,
		`{"jsonrpc":"2.0","id":1,"id":2,"method":"x"}`:                                  errEnvelope,
		`{"jsonrpc":"1.0","id":1,"method":"x"}`:                                         errEnvelope,
		`{"jsonrpc":"\u0032.0","id":1,"method":"x"}`:                                    errEnvelope,
		`{"id":1,"method":"x"}`:                                                         errEnvelope,
		`{"jsonrpc":"2.0","id":1,"method":5}`:                                           errEnvelope,
		`{"jsonrpc":"2.0","id":1,"method":"x","params":3}`:                              errEnvelope,
		`{"jsonrpc":"2.0","id":1,"result":1,"error":{}}`:                                errEnvelope,
		`{"jsonrpc":"2.0","id":1,"error":{"code":1.5,"message":"x"}}`:                   errEnvelope,
		`{"jsonrpc":"2.0","id":1,"error":{"code":1}}`:                                   errEnvelope,
		`{"jsonrpc":"2.0","Id":1,"method":"x"}`:                                         errEnvelope,
		`{"jsonrpc":"2.0","method":"tools/call","params":{"Name":"x"}}`:                 errEnvelope,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"RequestId":1}}`: errEnvelope,
		`{"jsonrpc":"2.0","id":1,"method":"x","params":{"a":{"b":1,"b":2}}}`:            errEnvelope,
		`{"jsonrpc":"2.0","id":1e1001,"method":"x"}`:                                    errEnvelope,
		`{"jsonrpc":"2.0","id":"` + strings.Repeat("a", 1100) + `","method":"x"}`:       errEnvelope,
		`[1]`:     errBatch,
		`null`:    errNotObject,
		`"ping"`:  errNotObject,
		`{"a":`:   errInvalidJSON,
		`{'a':1}`: errInvalidJSON,
	}
	for in, want := range cases {
		_, err := parseFrame([]byte(in), "")
		assert.ErrorIs(t, err, want, in)
	}
	// Arguments of a tool keep their own case rules.
	_, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":{"Name":1,"name":2}}}`), "")
	assert.NoError(t, err)
}

func TestParseFrame_Shapes(t *testing.T) {
	m, err := parseFrame([]byte("{ \"jsonrpc\" : \"2.0\", \"id\": 7, \"method\": \"tools/list\",\n \"params\": {} }"), "")
	require.NoError(t, err)
	assert.Equal(t, kindRequest, m.kind)
	assert.Equal(t, `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}`, string(m.raw))
	assert.Equal(t, "7", string(m.id))
	assert.Equal(t, "tools/list", m.method)

	m, err = parseFrame([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "")
	require.NoError(t, err)
	assert.Equal(t, kindNotification, m.kind)

	m, err = parseFrame([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"x"}}`), "")
	require.NoError(t, err)
	assert.Equal(t, kindResponse, m.kind)

	m, err = parseFrame([]byte(`{"jsonrpc":"2.0","id":"a","result":{"x":1e1}}`), "")
	require.NoError(t, err)
	assert.Equal(t, `{"jsonrpc":"2.0","id":5,"result":{"x":1e1}}`, string(withID(m, []byte("5"))))
}

func TestNumericIDCanonical(t *testing.T) {
	key := func(s string) string {
		k, ok := idKey([]byte(s), false)
		require.True(t, ok, s)
		return k
	}
	assert.Equal(t, key("1"), key("1.0"))
	assert.Equal(t, key("1"), key("1e0"))
	assert.Equal(t, key("10"), key("1e1"))
	assert.Equal(t, key("0"), key("-0"))
	assert.NotEqual(t, key("1"), key("10"))
	assert.NotEqual(t, key("1"), key(`"1"`))
	_ = key("1234567890123456789012345678901234567890")
	_, ok := idKey([]byte("1e1000000000"), false)
	assert.False(t, ok)
	_, ok = idKey([]byte(strings.Repeat("1", 65)), false)
	assert.False(t, ok)
}

func TestCredentialScan(t *testing.T) {
	cred := "mcp_agt_secretvalue1234"
	for _, in := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"t":"mcp_agt_secretvalue1234"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"t":"mcp_agt_secret\u0076alue1234"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"mcp_agt_secretvalue1234":1}}`,
	} {
		m, err := parseFrame([]byte(in), cred)
		require.NoError(t, err, in)
		assert.True(t, m.credFound, in)
	}
	m, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":1,"result":{"n":31337}}`), "31337")
	require.NoError(t, err)
	assert.True(t, m.credFound)
	m, err = parseFrame([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`), cred)
	require.NoError(t, err)
	assert.False(t, m.credFound)
}

func TestProgressTokenSpan(t *testing.T) {
	m, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":3,"method":"sampling/createMessage","params":{"x":1,"_meta":{"progressToken":"abc"}}}`), "")
	require.NoError(t, err)
	tok, off := progressTokenSpan(m)
	require.Equal(t, `"abc"`, string(tok))
	out := replaceSpan(m.raw, off, len(tok), []byte(`"p1"`))
	assert.Equal(t, `{"jsonrpc":"2.0","id":3,"method":"sampling/createMessage","params":{"x":1,"_meta":{"progressToken":"p1"}}}`, string(out))
}

func TestScanner_InvalidUTF8Rejected(t *testing.T) {
	_, err := parseFrame([]byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"x\",\"params\":{\"a\":\"\xff\"}}"), "")
	assert.ErrorIs(t, err, errInvalidJSON)
}

func TestCaseCollisionLinear(t *testing.T) {
	frame := func(n int) []byte {
		var b strings.Builder
		// A method whose params the bridge reads: others skip the check.
		b.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{`)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"k%d":0`, i)
		}
		b.WriteString(`}}`)
		return []byte(b.String())
	}
	// Best of three, so one slow moment on a shared runner does not count.
	best := func(raw []byte) time.Duration {
		var fastest time.Duration
		for i := 0; i < 3; i++ {
			start := time.Now()
			_, err := parseFrame(raw, "")
			require.NoError(t, err)
			if d := time.Since(start); i == 0 || d < fastest {
				fastest = d
			}
		}
		return fastest
	}
	// The check does read these members.
	_, err := parseFrame(bytes.Replace(frame(2), []byte(`"k1"`), []byte(`"K0"`), 1), "")
	require.ErrorIs(t, err, errEnvelope)

	// Scaling, not wall clock (race and coverage builds slow both sizes alike):
	// sixteen times the members cost 16x to 25x, and about 250x under a
	// quadratic collision check. The bound sits well clear of both, so that a
	// busy runner does not cross it.
	small, large := best(frame(2500)), best(frame(40000))
	assert.Less(t, large, 64*small+50*time.Millisecond, "small=%s large=%s", small, large)
	assert.True(t, caseCollision([]member{{name: "K"}, {name: "k"}}))
	assert.True(t, caseCollision([]member{{name: "Name"}}, "name"))
	assert.True(t, caseCollision([]member{{name: "\u212a"}}, "k"), "Kelvin sign folds to k")
}

func TestIDKey_UnpairedSurrogateInvalid(t *testing.T) {
	_, ok := idKey([]byte(`"\ud800"`), false)
	assert.False(t, ok)
	k1, ok := idKey([]byte(`"�"`), false)
	assert.True(t, ok)
	k2, ok := idKey([]byte(`"😀"`), false)
	assert.True(t, ok)
	assert.NotEqual(t, k1, k2)
}

func TestFixedTexts_IncludeAcceptValue(t *testing.T) {
	assert.Contains(t, FixedTexts(), "application/json, text/event-stream")
}
