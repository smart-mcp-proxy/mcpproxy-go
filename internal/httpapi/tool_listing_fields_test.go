package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 FR-020: the captured listing extras in the REST tool payloads.
// Every caller gets the icons, defer_loading, task_support and the emitted
// titles; everything else is for administrators.

var listingFieldKeys = []string{
	"icons", "icons_dropped", "defer_loading", "task_support", "meta", "meta_dropped",
	"pending_title", "title_invalid", "annotations_title_invalid", "listing", "listing_digest",
}

var adminListingFieldKeys = []string{
	"icons_dropped", "meta", "meta_dropped",
	"approved_title", "approved_annotations_title", "pending_title", "pending_annotations_title",
	"title_invalid", "annotations_title_invalid", "listing", "listing_digest",
}

func assertAgentListingFields(t *testing.T, tool map[string]interface{}) {
	t.Helper()
	assert.Equal(t, []interface{}{map[string]interface{}{"src": "https://example.com/i.png", "mime_type": "image/png", "sizes": []interface{}{"48x48"}, "theme": "light"}}, tool["icons"])
	assert.Equal(t, true, tool["defer_loading"])
	assert.Equal(t, "optional", tool["task_support"])
	assert.Equal(t, "Emitted top title", tool["title"])
	for _, k := range adminListingFieldKeys {
		assert.NotContains(t, tool, k, "administrator-only key %q", k)
	}
}

func listingFixtureExtras() *config.ToolListingExtras {
	return &config.ToolListingExtras{
		Title:                   "Create a GitHub issue",
		AnnotationsTitleInvalid: &toollisting.InvalidTitle{Reason: toollisting.ReasonBidiControl, Preview: `Create \u{202E}eussi`},
		Icons:                   []toollisting.Icon{{Src: "https://example.com/i.png", MIMEType: "image/png", Sizes: []string{"48x48"}, Theme: "light"}},
		IconsDropped:            &toollisting.IconsDropped{Count: 1, Items: []toollisting.IconDrop{{Index: 2, Reason: toollisting.ReasonScheme}}},
		Meta:                    json.RawMessage(`{"vendor/x":1}`),
		DeferLoading:            true,
		TaskSupport:             "optional",
	}
}

func newListingFieldsController(withMgmt bool) *toolHashController {
	ctrl := newToolHashController()
	extras := listingFixtureExtras()
	tools := map[string][]map[string]interface{}{
		"github": {
			{"name": "create_issue", "description": "Create issue", "listing": extras},
			{"name": "no_record", "description": "Never approved"},
			{"name": "edit_issue", "description": "Edit issue"},
			{"name": "bad_issue", "description": "Bad issue"},
		},
	}
	ctrl.serverTools = tools
	// Spec 137 PR-2: titles come from the approval record (pending and
	// invalid values) and the runtime projection (emitted values), never
	// from the cached extras.
	rec := ctrl.approvals["github\x00create_issue"]
	rec.CurrentTitle = "Create a GitHub issue"
	// Distinct text per field, so a guard removed from any admin-only key
	// shows up in the agent response.
	rec.ApprovedTitle = "Approved top text"
	rec.ApprovedAnnotationsTitle, rec.CurrentAnnotationsTitle = "Approved ann text", "Approved ann text"
	// The authoritative invalid diagnostic is the record's, distinct from
	// the cached extras' preview.
	rec.CurrentTitleInvalid = &toollisting.InvalidTitle{Reason: toollisting.ReasonControlChar, Preview: `Record \u{0007}only`}
	ctrl.emitted = map[string][2]string{"github\x00create_issue": {"Emitted top title", "Create issue"}}
	// A pending annotations.title and an invalid one, each on its own row.
	ctrl.approvals["github\x00edit_issue"] = &storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved, CurrentAnnotationsTitle: "Pending ann text"}
	ctrl.approvals["github\x00bad_issue"] = &storage.ToolApprovalRecord{Status: storage.ToolApprovalStatusApproved,
		CurrentAnnotationsTitleInvalid: &toollisting.InvalidTitle{Reason: toollisting.ReasonBidiControl, Preview: `Invalid ann \u{202E}text`}}
	if withMgmt {
		ctrl.mgmt.tools = tools
	} else {
		ctrl.mgmt = nil
	}
	return ctrl
}

func TestToolListingFields_AdministratorSeesCapturedFields(t *testing.T) {
	for _, path := range []string{"/api/v1/tools", "/api/v1/servers/github/tools"} {
		t.Run(path, func(t *testing.T) {
			srv := NewServer(newListingFieldsController(true), zaptest.NewLogger(t).Sugar(), nil)
			tools := fetchTools(t, srv, path, toolHashTestAPIKey)
			tool := tools["create_issue"]
			require.NotNil(t, tool)

			assert.Equal(t, []interface{}{map[string]interface{}{"src": "https://example.com/i.png", "mime_type": "image/png", "sizes": []interface{}{"48x48"}, "theme": "light"}}, tool["icons"])
			assert.Equal(t, map[string]interface{}{"count": float64(1), "items": []interface{}{map[string]interface{}{"index": float64(2), "reason": "scheme"}}}, tool["icons_dropped"])
			assert.Equal(t, true, tool["defer_loading"])
			assert.Equal(t, "optional", tool["task_support"])
			assert.Equal(t, map[string]interface{}{"vendor/x": float64(1)}, tool["meta"])
			// The captured top-level title is pending (from the approval
			// record), so the emitted "title" is absent; the approved
			// annotations.title is emitted.
			assert.Equal(t, "Create a GitHub issue", tool["pending_title"])
			assert.Equal(t, true, tool["title_pending"])
			assert.Equal(t, "Emitted top title", tool["title"])
			assert.Equal(t, "Approved top text", tool["approved_title"])
			assert.Equal(t, "Approved ann text", tool["approved_annotations_title"])
			assert.Equal(t, map[string]interface{}{"title": "Create issue"}, tool["annotations"])
			assert.Equal(t, map[string]interface{}{"reason": "control_char", "preview": `Record \u{0007}only`}, tool["title_invalid"])
			assert.NotContains(t, tool, "annotations_title_invalid", "the cached extras' diagnostic is never served")
			assert.NotContains(t, tool, "listing", "the internal map key never reaches the wire")

			plain := tools["no_record"]
			require.NotNil(t, plain)
			for _, k := range listingFieldKeys {
				assert.NotContains(t, plain, k, "a tool without extras is byte-identical to before")
			}
		})
	}
}

func TestToolListingFields_AgentTokenGetsAgentFieldsOnly(t *testing.T) {
	for _, path := range []string{"/api/v1/tools", "/api/v1/servers/github/tools"} {
		t.Run(path, func(t *testing.T) {
			srv := NewServer(newListingFieldsController(true), zaptest.NewLogger(t).Sugar(), nil)
			token := newToolHashAgentToken(t, srv)
			tools := fetchTools(t, srv, path, token)
			tool := tools["create_issue"]
			require.NotNil(t, tool)
			assertAgentListingFields(t, tool)
			raw, _ := json.Marshal(tool)
			for _, marker := range []string{"Create a GitHub issue", "vendor/x", "eussi", "Record", "Approved top text", "Approved ann text"} {
				assert.NotContains(t, string(raw), marker)
			}
			// Spec 137 FR-013a: the emitted annotations.title and the
			// title_pending flag only, never the pending text.
			assert.Equal(t, true, tool["title_pending"])
			assert.Equal(t, map[string]interface{}{"title": "Create issue"}, tool["annotations"])
		})
	}
}

// The GET /api/v1/tools controller fallback (no management service) goes
// through the same enrichment, so it follows the same visibility rule.
func TestToolListingFields_ControllerFallbackFollowsSameRule(t *testing.T) {
	srv := NewServer(newListingFieldsController(false), zaptest.NewLogger(t).Sugar(), nil)
	admin := fetchTools(t, srv, "/api/v1/tools", toolHashTestAPIKey)
	assert.Equal(t, "optional", admin["create_issue"]["task_support"])

	srv = NewServer(newListingFieldsController(false), zaptest.NewLogger(t).Sugar(), nil)
	agent := fetchTools(t, srv, "/api/v1/tools", newToolHashAgentToken(t, srv))
	assertAgentListingFields(t, agent["create_issue"])
}

// Spec 137 FR-020: a row from the index fallback carries no incarnation of
// its own, so it gets no title at all (fail closed).
func TestToolListingFields_IndexFallbackRowGetsNoTitle(t *testing.T) {
	ctrl := newListingFieldsController(true)
	ctrl.mgmt.tools["github"][0]["titles_unverified"] = true
	srv := NewServer(ctrl, zaptest.NewLogger(t).Sugar(), nil)
	tool := fetchTools(t, srv, "/api/v1/servers/github/tools", toolHashTestAPIKey)["create_issue"]
	require.NotNil(t, tool)
	for _, k := range []string{"title", "approved_title", "pending_title", "title_pending", "annotations"} {
		assert.NotContains(t, tool, k)
	}
}

// Every admin-only annotations.title field reaches administrators only.
func TestToolListingFields_AnnotationsTitleFieldsAreAdminOnly(t *testing.T) {
	for _, path := range []string{"/api/v1/tools", "/api/v1/servers/github/tools"} {
		t.Run(path, func(t *testing.T) {
			srv := NewServer(newListingFieldsController(true), zaptest.NewLogger(t).Sugar(), nil)
			admin := fetchTools(t, srv, path, toolHashTestAPIKey)
			assert.Equal(t, "Pending ann text", admin["edit_issue"]["pending_annotations_title"])
			assert.Equal(t, map[string]interface{}{"reason": "bidi_control", "preview": `Invalid ann \u{202E}text`}, admin["bad_issue"]["annotations_title_invalid"])

			agent := fetchTools(t, srv, path, newToolHashAgentToken(t, srv))
			for _, name := range []string{"edit_issue", "bad_issue"} {
				raw, _ := json.Marshal(agent[name])
				assert.NotContains(t, string(raw), "Pending ann text")
				assert.NotContains(t, string(raw), "Invalid ann")
			}
			assert.Equal(t, true, agent["edit_issue"]["title_pending"])
		})
	}
}
