package cliclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Issue #2281: the CLI reads the daemon's revocation field, and a daemon
// that predates it (no field) still logs out.
func TestTriggerOAuthLogout_ParsesRevocation(t *testing.T) {
	body := `{"success":true,"data":{"server":"gh","action":"logout","success":true,"revocation":{"status":"failed","detail":"refresh_token: http_status_400","endpoint":"as.example.com"}}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	c := NewClient(ts.URL, zap.NewNop().Sugar())

	rev, err := c.TriggerOAuthLogout(context.Background(), "gh")
	require.NoError(t, err)
	assert.Equal(t, &contracts.TokenRevocation{Status: "failed", Detail: "refresh_token: http_status_400", Endpoint: "as.example.com"}, rev)

	body = `{"success":true,"data":{"server":"gh","action":"logout","success":true}}`
	rev, err = c.TriggerOAuthLogout(context.Background(), "gh")
	require.NoError(t, err)
	assert.Nil(t, rev)
}
