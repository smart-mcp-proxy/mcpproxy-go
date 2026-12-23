package httpapi

import (
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// TestActivityExport_TransportRequestIDVisibility: the export doors (CSV and
// JSON lines) show transport_request_id on a scoped caller's own rows only;
// foreign rows carry it blank. A row whose only claim to the caller's token is
// `_auth_*` arguments (which a code_execution script can pass) is foreign for
// this field. An administrator sees every row's value.
func TestActivityExport_TransportRequestIDVisibility(t *testing.T) {
	records := []*storage.ActivityRecord{
		attribRecord("own", "alpha", "alpha_tool", func(r *storage.ActivityRecord) {
			r.RequestID, r.TransportRequestID = "attempt-own", "xrid-own"
			r.TokenName = "scoped-ci"
		}),
		attribRecord("forged", "alpha", "alpha_tool", func(r *storage.ActivityRecord) {
			r.RequestID, r.TransportRequestID = "attempt-forged", "xrid-forged"
			r.Arguments = map[string]interface{}{"_auth_token_prefix": "PLACEHOLDER", "_auth_agent_name": "scoped-ci", "_auth_auth_type": "agent"}
		}),
		attribRecord("foreign", "alpha", "alpha_tool", func(r *storage.ActivityRecord) {
			r.RequestID, r.TransportRequestID = "attempt-foreign", "xrid-foreign"
			r.Arguments = map[string]interface{}{"_auth_token_prefix": "mcp_cli_bbbb", "_auth_agent_name": "client-zed", "_auth_auth_type": "agent"}
		}),
	}
	ctrl := &scopeParamsController{records: records}
	scoped, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	records[0].TokenPrefix = auth.TokenPrefix(token)
	records[1].Arguments["_auth_token_prefix"] = auth.TokenPrefix(token)
	admin := scopeParamsAdminServer(t, ctrl)

	csvCells := func(srv *Server, key string, query ...string) map[string]string {
		rec := scopeGet(t, srv, "/api/v1/activity/export?format=csv"+strings.Join(query, ""), key)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		require.NoError(t, err)
		header := rows[0]
		// Spec 149 appended policy_revision, policy_change_outcome, rule_id,
		// rule_effect, decision_step, decision_reason, tool_tier and max_tier
		// after it.
		last := len(header) - 9
		require.Equal(t, "transport_request_id", header[last], "transport_request_id comes before the Spec 149 policy columns")
		require.Equal(t, "duration_us", header[last-1], "right after duration_us")
		out := map[string]string{}
		for _, row := range rows[1:] {
			require.Len(t, row, len(header))
			out[row[0]] = row[last]
		}
		return out
	}
	jsonLines := func(srv *Server, key string, query ...string) map[string]string {
		rec := scopeGet(t, srv, "/api/v1/activity/export?format=json"+strings.Join(query, ""), key)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		out := map[string]string{}
		body := strings.TrimSpace(rec.Body.String())
		if body == "" {
			return out
		}
		for _, line := range strings.Split(body, "\n") {
			var m map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(line), &m), line)
			v, _ := m["transport_request_id"].(string)
			out[m["id"].(string)] = v
		}
		return out
	}

	wantScoped := map[string]string{"own": "xrid-own", "forged": "", "foreign": ""}
	wantAdmin := map[string]string{"own": "xrid-own", "forged": "xrid-forged", "foreign": "xrid-foreign"}

	assert.Equal(t, wantScoped, csvCells(scoped, token), "scoped CSV")
	assert.Equal(t, wantScoped, jsonLines(scoped, token), "scoped JSON lines")
	assert.Equal(t, wantAdmin, csvCells(admin, scopeAdminAPIKey), "admin CSV")
	assert.Equal(t, wantAdmin, jsonLines(admin, scopeAdminAPIKey), "admin JSON lines")

	rec := scopeGet(t, scoped, "/api/v1/activity/export?format=csv", token)
	assert.NotContains(t, rec.Body.String(), "xrid-foreign")
	assert.NotContains(t, rec.Body.String(), "xrid-forged")
	rec = scopeGet(t, scoped, "/api/v1/activity/export?format=json", token)
	assert.NotContains(t, rec.Body.String(), "xrid-foreign")
	assert.NotContains(t, rec.Body.String(), "xrid-forged")

	// Filtering by a transport id: a scoped caller cannot confirm a guessed
	// foreign X-Request-Id from which rows come back, only its own.
	none := map[string]string{}
	for _, tc := range []struct {
		name  string
		srv   *Server
		key   string
		query string
		want  map[string]string
	}{
		{"scoped, foreign id", scoped, token, "&request_id=xrid-foreign", none},
		{"scoped, forged-arguments id", scoped, token, "&request_id=xrid-forged", none},
		{"scoped, own id", scoped, token, "&request_id=xrid-own", map[string]string{"own": "xrid-own"}},
		{"admin, foreign id", admin, scopeAdminAPIKey, "&request_id=xrid-foreign", map[string]string{"foreign": "xrid-foreign"}},
	} {
		assert.Equal(t, tc.want, csvCells(tc.srv, tc.key, tc.query), tc.name+" CSV")
		assert.Equal(t, tc.want, jsonLines(tc.srv, tc.key, tc.query), tc.name+" JSON lines")
	}
}
