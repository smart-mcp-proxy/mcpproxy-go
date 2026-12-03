package core

import (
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
		"file:///etc/passwd":                false,
		"javascript:alert(1)":               false,
		"ms-settings:":                      false,
		"https:///nohost":                   false,
		"/relative":                         false,
		"":                                  false,
	} {
		assert.Equal(t, want, IsSignInURL(u), u)
	}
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
}
