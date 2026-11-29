package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 PR-1 (FR-020, administrator fields only): the captured listing
// extras reach the REST tool payloads of positively authenticated
// administrators. Agent tokens get none of the new fields in this PR (no
// agent-facing change until the title review lands, PR-2/PR-3).

var listingFieldKeys = []string{
	"icons", "icons_dropped", "defer_loading", "task_support", "meta", "meta_dropped",
	"pending_title", "title_invalid", "annotations_title_invalid", "listing", "listing_digest",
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
		},
	}
	ctrl.serverTools = tools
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
			// Nothing approves a title before PR-2: the captured top-level title
			// is pending, and the emitted "title" is absent.
			assert.Equal(t, "Create a GitHub issue", tool["pending_title"])
			assert.NotContains(t, tool, "title")
			assert.Equal(t, map[string]interface{}{"reason": "bidi_control", "preview": `Create \u{202E}eussi`}, tool["annotations_title_invalid"])
			assert.NotContains(t, tool, "listing", "the internal map key never reaches the wire")

			plain := tools["no_record"]
			require.NotNil(t, plain)
			for _, k := range listingFieldKeys {
				assert.NotContains(t, plain, k, "a tool without extras is byte-identical to before")
			}
		})
	}
}

func TestToolListingFields_AgentTokenGetsNoNewFields(t *testing.T) {
	for _, path := range []string{"/api/v1/tools", "/api/v1/servers/github/tools"} {
		t.Run(path, func(t *testing.T) {
			srv := NewServer(newListingFieldsController(true), zaptest.NewLogger(t).Sugar(), nil)
			token := newToolHashAgentToken(t, srv)
			tools := fetchTools(t, srv, path, token)
			tool := tools["create_issue"]
			require.NotNil(t, tool)
			for _, k := range listingFieldKeys {
				assert.NotContains(t, tool, k, "agent tokens get none of the new fields in PR-1")
			}
			raw, _ := json.Marshal(tool)
			for _, marker := range []string{"Create a GitHub issue", "example.com/i.png", "vendor/x", "eussi"} {
				assert.NotContains(t, string(raw), marker)
			}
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
	for _, k := range listingFieldKeys {
		assert.NotContains(t, agent["create_issue"], k)
	}
}
