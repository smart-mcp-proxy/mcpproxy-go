package core

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestIsSignInURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://example.com/login?state=1": true,
		"http://127.0.0.1:8080/cb":          true,
		"http://localhost/cb":               true,
		"http://[::1]:9/cb":                 true,
		"http://example.com/login":          false, // plain http only on this machine
		"https://github.com@evil.example/":  false, // user info hides the real host
		"https://u:p@example.com/":          false,
		"file:///etc/passwd":                false,
		"javascript:alert(1)":               false,
		"ms-settings:":                      false,
		"https:///nohost":                   false,
		"/relative":                         false,
		"":                                  false,
		"https://xn--gthub-n4a.com/":        true, // punycode shows what it is
		"https://example.com:443/x":         true,
		"https://example.com:99999/x":       false, // port out of range
		"https://example.com:0/x":           false,
		"https://exa\u202emple.com/":        false, // bidi override in the host
		"https://example.com\uff0fevil/":    false, // fullwidth slash
		"https://[fe80::1%25eth0]/":         false, // zone id
		"https://example.com/\u0080":        false, // C1 control
		"https://example.com/\u009b31m":     false, // C1 CSI
		"https://g\u0456thub.com/":          false, // Cyrillic i
		"https://example.com/a b":           false,
		"https://%D0%B0pple.com/":           false, // decodes to a Cyrillic look-alike
	} {
		assert.Equal(t, want, IsSignInURL(u), u)
	}
	base := "https://example.com/?s="
	assert.True(t, IsSignInURL(base+strings.Repeat("a", MaxSignInURLLength-len(base))), "at the cap")
	assert.False(t, IsSignInURL(base+strings.Repeat("a", MaxSignInURLLength-len(base)+1)), "over the cap")
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	assert.Error(t, c.OpenSignInURL("file:///etc/passwd"))
}

func TestDispatchNotification_ElicitationComplete(t *testing.T) {
	c := &Client{config: &config.ServerConfig{Name: "s"}, logger: zap.NewNop()}
	var got []string
	c.SetOnElicitationCompleteCallback(func(id string) { got = append(got, id) })
	n := mcp.JSONRPCNotification{Notification: mcp.Notification{Method: string(mcp.MethodNotificationElicitationComplete)}}
	n.Params.AdditionalFields = map[string]any{"elicitationId": "e1"}
	c.dispatchNotification(n)
	n.Params.AdditionalFields = map[string]any{}
	c.dispatchNotification(n)
	assert.Equal(t, []string{"e1"}, got)

	// The standalone GET stream hands it over the same way.
	n.Params.AdditionalFields = map[string]any{"elicitationId": "e2"}
	c.onStreamNotification(nil, nil, n)
	assert.Equal(t, []string{"e1", "e2"}, got)
}
