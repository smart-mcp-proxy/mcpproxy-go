package dialgate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func scrubSecret(s string) string { return strings.ReplaceAll(s, "SECRET", "[x]") }

func TestScrubResponse(t *testing.T) {
	errResp := &transport.JSONRPCResponse{Error: &mcp.JSONRPCErrorDetails{
		Code: -32602, Message: "bad SECRET", Data: map[string]any{"SECRET": []any{"SECRET", 1.5}}}}
	got := scrubResponse(errResp, scrubSecret)
	assert.Equal(t, "bad [x]", got.Error.Message)
	assert.Equal(t, -32602, got.Error.Code)
	assert.Equal(t, map[string]any{"[x]": []any{"[x]", 1.5}}, got.Error.Data)
	assert.Equal(t, "bad SECRET", errResp.Error.Message, "the original is not modified")

	for in, want := range map[string]string{
		// isError: every string, however it is escaped; numbers keep their text.
		`{"isError":true,"n":12345678901234567890,"content":[{"text":"a \u0053ECRET"}]}`: `{"content":[{"text":"a [x]"}],"isError":true,"n":12345678901234567890}`,
		`{"isError":true,"content":[{"text":"clean"}]}`:                                  `{"isError":true,"content":[{"text":"clean"}]}`,
		// A successful result is data for the caller.
		`{"isError":false,"content":[{"text":"SECRET"}]}`: `{"isError":false,"content":[{"text":"SECRET"}]}`,
		`{"content":[{"text":"SECRET"}]}`:                 `{"content":[{"text":"SECRET"}]}`,
	} {
		out := scrubResponse(&transport.JSONRPCResponse{Result: json.RawMessage(in)}, scrubSecret)
		assert.Equal(t, want, string(out.Result))
	}
	assert.Nil(t, scrubResponse(nil, scrubSecret))
}

type failingTransport struct{ transport.Interface }

func (failingTransport) Start(context.Context) error { return errors.New("start SECRET") }
func (failingTransport) SendRequest(context.Context, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return nil, errors.New("request SECRET")
}
func (failingTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return errors.New("notify SECRET")
}

func TestWrapTransportScrubbed_EveryErrorPath(t *testing.T) {
	w := WrapTransportScrubbed(New(), failingTransport{}, scrubSecret)
	require.EqualError(t, w.Start(t.Context()), "start [x]")
	_, err := w.SendRequest(t.Context(), transport.JSONRPCRequest{})
	require.EqualError(t, err, "request [x]")
	require.EqualError(t, w.SendNotification(t.Context(), mcp.JSONRPCNotification{}), "notify [x]")

	plain := WrapTransport(New(), failingTransport{})
	require.EqualError(t, plain.Start(t.Context()), "start SECRET")
}
