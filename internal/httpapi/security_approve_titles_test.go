package httpapi

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

const securityApprovePath = "/api/v1/servers/my-server/security/approve"

// Spec 137 FR-012: the bound server approval carries the title intent.
func TestSecurityApprove_TitleIntent(t *testing.T) {
	sec := &mockSecurityController{}
	w := postJSON(t, newTestServerWithSecurity(t, sec), securityApprovePath,
		`{"force":true,"block":["b"],"expected_hashes":{"a":"rv3-a"},"expected_incarnation":9,"approve_titles":["a","a"]}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, []string{"a"}, sec.reviewedTitles, "each name once")
	assert.Equal(t, map[string]string{"a": "rv3-a"}, sec.reviewedExpected)
	assert.Equal(t, []string{"b"}, sec.approvedBlocks)
	assert.Equal(t, int64(9), sec.reviewedInc)
	assert.True(t, sec.approvedForce)
	assert.Contains(t, w.Body.String(), `"titles_approved":1`)

	w = postJSON(t, newTestServerWithSecurity(t, &mockSecurityController{}), securityApprovePath, `{"expected_hashes":{},"approve_titles":[]}`)
	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), "titles_approved")
}

func TestSecurityApprove_TitleIntentBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"unbound":              `{"approve_titles":["a"]}`,
		"null binding":         `{"expected_hashes":null,"approve_titles":["a"]}`,
		"empty entry":          `{"expected_hashes":{"a":"x"},"approve_titles":[""]}`,
		"null entry":           `{"expected_hashes":{"a":"x"},"approve_titles":[null]}`,
		"repeated field":       `{"expected_hashes":{"a":"x"},"expected_hashes":{},"approve_titles":["a"]}`,
		"repeated intent":      `{"expected_hashes":{"a":"x"},"approve_titles":["a"],"approve_titles":[]}`,
		"intent then null":     `{"expected_hashes":{"a":"x"},"approve_titles":["a"],"approve_titles":null}`,
		"negative incarnation": `{"expected_hashes":{"a":"x"},"expected_incarnation":-1,"approve_titles":["a"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			sec := &mockSecurityController{}
			w := postJSON(t, newTestServerWithSecurity(t, sec), securityApprovePath, body)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Zero(t, sec.reviewedCalls)
			assert.Empty(t, sec.approvedBy, "no approval ran")
		})
	}
	sec := &mockSecurityController{approveErr: fmt.Errorf("failed to save integrity baseline: %w: blocked", internalRuntime.ErrTitleIntentInvalid)}
	w := postJSON(t, newTestServerWithSecurity(t, sec), securityApprovePath, `{"expected_hashes":{"a":"x"},"approve_titles":["a"]}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}
