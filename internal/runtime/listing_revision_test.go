package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-021: the server row carries a listing revision that moves when
// the served listing changes without a count or state change.
func TestListingRevision_MovesOnlyForServedListingChanges(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	const other = "other"
	emit := func(reason, server string) {
		rt.emitServersChanged(reason, map[string]any{"server": server})
	}

	assert.Zero(t, rt.listingRevision(titleTestServer), "nothing changed in this process yet")
	last := int64(0)
	for _, reason := range []string{reasonToolTitlesChanged, reasonToolListingChanged, reasonToolsChanged} {
		emit(reason, titleTestServer)
		got := rt.listingRevision(titleTestServer)
		assert.Greater(t, got, last, reason)
		last = got
	}
	assert.Less(t, last, int64(1)<<53, "a JavaScript number holds it exactly")

	for _, reason := range []string{"server_state_changed", reasonToolCatalogChanged, "restart"} {
		emit(reason, titleTestServer)
	}
	emit(reasonToolTitlesChanged, other)
	assert.Equal(t, last, rt.listingRevision(titleTestServer), "another reason or server leaves it alone")

	// A title write reaches the row through the same path.
	row := map[string]interface{}{}
	rt.addListingRevision(row, titleTestServer)
	require.Equal(t, last, row["listing_revision"])
	rt.addListingRevision(row, "never-seen")
	empty := map[string]interface{}{}
	rt.addListingRevision(empty, "never-seen")
	assert.NotContains(t, empty, "listing_revision")
}
