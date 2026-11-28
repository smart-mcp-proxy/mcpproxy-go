package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 PR-1 upgrade guard: capturing the new listing fields, and
// normalising (or clearing) annotations.title under FR-002, never moves an
// approved tool's status or approval hash. The approval hash covers the
// contract and the four safety hints only (FR-011), never a title or extra.
func TestSpec137_UpgradeKeepsApprovedRecordsApproved(t *testing.T) {
	ro := true
	const desc, schema = "Creates a GitHub issue", `{"type":"object"}`
	cases := []struct {
		name string
		// stored is the annotations snapshot the previous binary recorded
		// (the raw upstream annotations.title).
		stored *config.ToolAnnotations
		// live is what discovery now captures for the same upstream.
		live    *config.ToolAnnotations
		listing *config.ToolListingExtras
	}{
		{name: "no extras", stored: &config.ToolAnnotations{ReadOnlyHint: &ro}, live: &config.ToolAnnotations{ReadOnlyHint: &ro}},
		{
			name:    "every extra",
			stored:  &config.ToolAnnotations{Title: "Create issue", ReadOnlyHint: &ro},
			live:    &config.ToolAnnotations{Title: "Create issue", ReadOnlyHint: &ro},
			listing: &config.ToolListingExtras{Title: "Create a GitHub issue", DeferLoading: true, TaskSupport: "optional", Meta: []byte(`{"vendor/x":1}`)},
		},
		{name: "padded annotations title trimmed", stored: &config.ToolAnnotations{Title: "  Create issue  ", ReadOnlyHint: &ro}, live: &config.ToolAnnotations{Title: "Create issue", ReadOnlyHint: &ro}},
		{name: "invalid annotations title cleared", stored: &config.ToolAnnotations{Title: "Create \u202Eeussi", ReadOnlyHint: &ro}, live: &config.ToolAnnotations{ReadOnlyHint: &ro}},
		{name: "annotations title equal to name cleared", stored: &config.ToolAnnotations{Title: "create_issue", ReadOnlyHint: &ro}, live: &config.ToolAnnotations{ReadOnlyHint: &ro}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "github", Enabled: true}})
			hash := calculateToolApprovalHash("create_issue", desc, schema, tc.stored)
			require.Equal(t, hash, calculateToolApprovalHash("create_issue", desc, schema, tc.live), "titles are not in the approval hash")
			require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
				ServerName:               "github",
				ToolName:                 "create_issue",
				ApprovedHash:             hash,
				CurrentHash:              hash,
				HashSchemaVersion:        storage.ToolApprovalHashSchemaVersion,
				CurrentHashSchemaVersion: storage.ToolApprovalHashSchemaVersion,
				Status:                   storage.ToolApprovalStatusApproved,
				CurrentDescription:       desc,
				CurrentSchema:            schema,
				CurrentAnnotations:       tc.stored,
			}))

			tool := &config.ToolMetadata{ServerName: "github", Name: "create_issue", RawName: "create_issue", Description: desc, ParamsJSON: schema, Hash: "h1", Annotations: tc.live, Listing: tc.listing}
			result, err := rt.checkToolApprovals("github", []*config.ToolMetadata{tool})
			require.NoError(t, err)
			assert.Empty(t, result.BlockedTools)
			assert.Zero(t, result.PendingCount)
			assert.Zero(t, result.ChangedCount)

			rec, err := rt.storageManager.GetToolApproval("github", "create_issue")
			require.NoError(t, err)
			assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
			assert.Equal(t, hash, rec.ApprovedHash)
			assert.Equal(t, hash, rec.CurrentHash)
			assert.EqualValues(t, storage.ToolApprovalHashSchemaVersion, rec.HashSchemaVersion)
		})
	}
}

// A record approved under the oldest formula (annotations JSON, title
// included, in the hash) whose annotations.title is now cleared as invalid
// still migrates without review: its stored contract matches the live one.
func TestSpec137_LegacyAnnotationsFormulaRecordWithClearedTitleStaysApproved(t *testing.T) {
	ro := true
	const desc, schema = "Creates a GitHub issue", `{"type":"object"}`
	raw := &config.ToolAnnotations{Title: "Create \u202Eeussi", ReadOnlyHint: &ro}
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "github", Enabled: true}})
	legacy := calculateHashWithAnnotations("create_issue", desc, schema, raw)
	require.NoError(t, rt.storageManager.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName:         "github",
		ToolName:           "create_issue",
		ApprovedHash:       legacy,
		CurrentHash:        legacy,
		Status:             storage.ToolApprovalStatusApproved,
		CurrentDescription: desc,
		CurrentSchema:      schema,
		CurrentAnnotations: raw,
	}))
	tool := &config.ToolMetadata{ServerName: "github", Name: "create_issue", RawName: "create_issue", Description: desc, ParamsJSON: schema, Hash: "h1", Annotations: &config.ToolAnnotations{ReadOnlyHint: &ro}}
	result, err := rt.checkToolApprovals("github", []*config.ToolMetadata{tool})
	require.NoError(t, err)
	assert.Empty(t, result.BlockedTools)
	assert.Zero(t, result.ChangedCount)
	rec, err := rt.storageManager.GetToolApproval("github", "create_issue")
	require.NoError(t, err)
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
}
