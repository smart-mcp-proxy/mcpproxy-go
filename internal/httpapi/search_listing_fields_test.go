package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type listingSearchController struct{ *toolHashController }

func (c *listingSearchController) SearchTools(string, int) ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{"tool": map[string]interface{}{"name": "github:create_issue", "server_name": "github", "listing": listingFixtureExtras()}, "score": 2.0},
		{"tool": map[string]interface{}{"name": "github:plain", "server_name": "github"}, "score": 1.0},
	}, nil
}

func (c *listingSearchController) SearchToolsScoped(q string, n int, _ func(string) bool) ([]map[string]interface{}, error) {
	return c.SearchTools(q, n)
}

// Spec 137 FR-020: search hits follow the same visibility rule as the tool
// listings, and carry no title text.
func TestSearchTools_ListingFields(t *testing.T) {
	search := func(t *testing.T, srv *Server, key string) map[string]map[string]interface{} {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/index/search?q=issue", nil)
		req.Header.Set("X-API-Key", key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		for _, text := range []string{"Create a GitHub issue", "eussi"} {
			assert.NotContains(t, w.Body.String(), text, "title text")
		}
		var resp struct {
			Data struct {
				Results []struct {
					Tool map[string]interface{} `json:"tool"`
				} `json:"results"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		out := map[string]map[string]interface{}{}
		for _, r := range resp.Data.Results {
			out[r.Tool["name"].(string)] = r.Tool
		}
		for _, k := range listingFieldKeys {
			assert.NotContains(t, out["plain"], k)
		}
		return out
	}
	srv := NewServer(&listingSearchController{newListingFieldsController(true)}, zaptest.NewLogger(t).Sugar(), nil)

	admin := search(t, srv, toolHashTestAPIKey)["create_issue"]
	agent := search(t, srv, newToolHashAgentToken(t, srv))["create_issue"]
	for who, tool := range map[string]map[string]interface{}{"admin": admin, "agent": agent} {
		assert.NotEmpty(t, tool["icons"], who)
		assert.Equal(t, true, tool["defer_loading"], who)
		assert.Equal(t, "optional", tool["task_support"], who)
		assert.NotContains(t, tool, "listing", who)
	}
	assert.Equal(t, map[string]interface{}{"vendor/x": float64(1)}, admin["meta"])
	assert.NotEmpty(t, admin["icons_dropped"])
	for _, k := range adminListingFieldKeys {
		assert.NotContains(t, agent, k)
	}
}
