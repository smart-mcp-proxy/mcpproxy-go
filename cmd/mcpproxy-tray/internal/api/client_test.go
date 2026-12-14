package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestClientGetServers_LogsZeroServersOnlyOnStateChange(t *testing.T) {
	t.Parallel()

	responses := []string{
		`{"success":true,"data":{"servers":[]}}`,
		`{"success":true,"data":{"servers":[]}}`,
		`{"success":true,"data":{"servers":[{"name":"demo","connected":true,"enabled":true,"quarantined":false,"tool_count":3,"status":"connected"}]}}`,
		`{"success":true,"data":{"servers":[{"name":"demo","connected":true,"enabled":true,"quarantined":false,"tool_count":3,"status":"connected"}]}}`,
		`{"success":true,"data":{"servers":[]}}`,
	}

	var (
		mu    sync.Mutex
		index int
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/servers", r.URL.Path)

		mu.Lock()
		current := responses[index]
		if index < len(responses)-1 {
			index++
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(current))
		if err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	core, recorded := observer.New(zapcore.DebugLevel)
	client := &Client{
		baseURL:    server.URL,
		httpClient: server.Client(),
		logger:     zap.New(core).Sugar(),
	}

	expectedCounts := []int{0, 0, 1, 1, 0}
	for _, expectedCount := range expectedCounts {
		servers, err := client.GetServers()
		require.NoError(t, err)
		assert.Len(t, servers, expectedCount)
	}

	assert.Equal(t, 2, recorded.FilterMessage("API returned zero upstream servers").Len())
	assert.Equal(t, 1, recorded.FilterMessage("Server state changed").Len())
}

// TestClientGetServers_DecodesHealthVocabulary is a round-5 review finding:
// GetServers() manually decoded the health object from the raw JSON map but
// never extracted the status/usable/actions fields (Spec 109 FR-010-012)
// into HealthStatus, even though the struct declares json tags for all
// three. This exercises the real HTTP decode path (not MockClient), which
// TestServerAdapter_GetAllServers_ForwardsHealthVocabulary bypasses.
func TestClientGetServers_DecodesHealthVocabulary(t *testing.T) {
	t.Parallel()

	body := `{"success":true,"data":{"servers":[{"name":"quarantined-oauth-server","connected":false,"enabled":true,"quarantined":true,"health":{"level":"unhealthy","admin_state":"quarantined","summary":"Authentication required","action":"login","status":"sign_in_required","usable":false,"actions":["login","approve"],"sign_in_url":"https://auth.example.com/start"}}]}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(body))
		if err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client := &Client{
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	servers, err := client.GetServers()
	require.NoError(t, err)
	require.Len(t, servers, 1)
	require.NotNil(t, servers[0].Health)

	assert.Equal(t, "sign_in_required", servers[0].Health.Status)
	assert.Equal(t, false, servers[0].Health.Usable)
	assert.Equal(t, []string{"login", "approve"}, servers[0].Health.Actions)
	assert.Equal(t, "https://auth.example.com/start", servers[0].Health.SignInURL)
}

// TestClientTriggerOAuthLogin_Body: an OAuth sign-in posts no body; a server's
// own sign-in page is sent back as sign_in_url, which the core requires.
func TestClientTriggerOAuthLogin_Body(t *testing.T) {
	t.Parallel()

	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()

	client := &Client{baseURL: server.URL, httpClient: server.Client()}
	require.NoError(t, client.TriggerOAuthLogin("oauth", ""))
	require.NoError(t, client.TriggerOAuthLogin("docs", "https://auth.example.com/start?state=1"))
	assert.Equal(t, []string{"", `{"sign_in_url":"https://auth.example.com/start?state=1"}`}, got)
}
