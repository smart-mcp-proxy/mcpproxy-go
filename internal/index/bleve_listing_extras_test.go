package index

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

const listingOnlyToken = "wombatlisting"

func listingTool() *config.ToolMetadata {
	return &config.ToolMetadata{
		Name: "create_issue", ServerName: "github", Description: "Create an issue", Hash: "h1",
		Listing: &config.ToolListingExtras{
			Title:                   "Title " + listingOnlyToken,
			TitleInvalid:            &toollisting.InvalidTitle{Reason: toollisting.ReasonBidiControl, Preview: "Preview " + listingOnlyToken},
			AnnotationsTitleInvalid: &toollisting.InvalidTitle{Reason: toollisting.ReasonBidiControl, Preview: "Preview " + listingOnlyToken},
			Icons:                   []toollisting.Icon{{Src: "https://example.com/i.png", Sizes: []string{"48x48"}}},
			IconsDropped:            &toollisting.IconsDropped{Count: 1, Items: []toollisting.IconDrop{{Index: 1, Reason: toollisting.ReasonScheme}}},
			Meta:                    json.RawMessage(`{"vendor/id":"` + listingOnlyToken + `"}`),
			DeferLoading:            true,
			TaskSupport:             "optional",
		},
	}
}

// storedListing is what the index keeps of listingTool: no title text.
func storedListing() *config.ToolListingExtras {
	l := *listingTool().Listing
	l.Title, l.TitleInvalid, l.AnnotationsTitleInvalid = "", nil, nil
	return &l
}

// Spec 137 FR-006/FR-015a: the extras survive the index, without any title
// text, and ordinary reads carry only their digest.
func TestListingExtras_StoredWithoutTitles(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	plain := &config.ToolMetadata{Name: "plain", ServerName: "github", Description: "No extras", Hash: "h2"}
	titleOnly := &config.ToolMetadata{Name: "titled", ServerName: "github", Description: "Only a title", Hash: "h3",
		Listing: &config.ToolListingExtras{Title: "Just a title"}}
	require.NoError(t, m.BatchIndexTools([]*config.ToolMetadata{listingTool(), plain, titleOnly}))

	results, err := m.SearchTools("create_issue", 10)
	require.NoError(t, err)
	require.NotEmpty(t, results)
	tools, err := m.GetToolsByServer("github")
	require.NoError(t, err)
	byName := map[string]*config.ToolMetadata{"hit": results[0].Tool}
	for _, tool := range tools {
		byName[config.RawToolName(tool)] = tool
	}
	want := toollisting.ListingDigest(listingTool().Listing)
	for _, name := range []string{"hit", "create_issue"} {
		assert.Equal(t, want, byName[name].ListingDigest, name)
		assert.Nil(t, byName[name].Listing, "%s: ordinary reads do not load the extras", name)
	}

	require.NoError(t, m.LoadListings([]*config.ToolMetadata{byName["hit"], byName["create_issue"], byName["plain"], byName["titled"]}))
	for _, name := range []string{"hit", "create_issue"} {
		assert.Equal(t, storedListing(), byName[name].Listing, name)
	}
	for _, name := range []string{"plain", "titled"} {
		assert.Nil(t, byName[name].Listing, name)
		assert.Empty(t, byName[name].ListingDigest, name)
	}

	// Never searchable.
	hits, err := m.SearchTools(listingOnlyToken, 10)
	require.NoError(t, err)
	assert.Empty(t, hits)
}

// A document rewritten since the row was read does not lend it other extras.
func TestLoadListings_SkipsAChangedDocument(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.IndexTool(listingTool()))
	before, err := m.GetToolsByServer("github")
	require.NoError(t, err)

	changed := listingTool()
	changed.Hash = "h1-new"
	require.NoError(t, m.IndexTool(changed))
	require.NoError(t, m.LoadListings(before))
	assert.Nil(t, before[0].Listing, "another definition")

	changed = listingTool()
	changed.Listing.DeferLoading = false
	require.NoError(t, m.IndexTool(changed))
	require.NoError(t, m.LoadListings(before))
	assert.Nil(t, before[0].Listing, "other extras")
}

// A rebuild keeps the extras.
func TestListingExtras_SurviveRebuild(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.IndexTool(listingTool()))
	require.NoError(t, m.RebuildIndex())
	tools, err := m.GetToolsByServer("github")
	require.NoError(t, err)
	require.NoError(t, m.LoadListings(tools))
	assert.Equal(t, storedListing(), tools[0].Listing)
}

// Profile indexes answer searches only; they do not copy the extras.
func TestListingExtras_NotCopiedToProfileIndexes(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.IndexTool(listingTool()))
	require.NoError(t, m.RebuildProfileFromShared("work", []string{"github"}))
	pm, err := m.ForProfile("work")
	require.NoError(t, err)
	tools, err := pm.GetToolsByServer("github")
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.Empty(t, tools[0].ListingDigest)
}

// More rows than one page load completely.
func TestLoadListings_ManyRows(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	var in []*config.ToolMetadata
	for i := 0; i < 450; i++ {
		tool := listingTool()
		tool.Name = fmt.Sprintf("tool_%d", i)
		in = append(in, tool)
	}
	require.NoError(t, m.BatchIndexTools(in))
	tools, err := m.GetToolsByServer("github")
	require.NoError(t, err)
	require.Len(t, tools, 450)
	require.NoError(t, m.LoadListings(tools))
	for _, tool := range tools {
		require.NotNil(t, tool.Listing, tool.Name)
	}
}

// The stored values must never reach `_all`.
func TestListingExtras_MappingIsStoredOnly(t *testing.T) {
	idx, err := bleve.NewMemOnly(currentIndexMapping())
	require.NoError(t, err)
	defer idx.Close()
	id, doc := toolDocument(listingTool())
	// The stored text itself holds no title, not only what is read back.
	for _, text := range []string{"Title ", "Preview ", `"title`, `"annotations_title`} {
		assert.NotContains(t, doc.ListingJSON, text)
	}
	require.NoError(t, idx.Index(id, doc))
	assert.Zero(t, fieldlessMatchTotal(t, idx, listingOnlyToken))
}

// An index of the version before the extras is rebuilt on open and keeps its
// documents; the next write then stores the extras.
func TestListingExtras_PreviousMappingIsMigrated(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	previous := currentIndexMapping()
	delete(previous.DefaultMapping.Properties, "listing_json")
	delete(previous.DefaultMapping.Properties, "listing_digest")
	old, err := bleve.New(indexPath, previous)
	require.NoError(t, err)
	require.NoError(t, old.SetInternal(indexSchemaVersionKey, []byte(indexSchemaVersion)))
	plain := listingTool()
	plain.Listing = nil
	id, doc := toolDocument(plain)
	require.NoError(t, old.Index(id, doc))
	require.NoError(t, old.Close())

	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()
	tools, err := bi.GetToolsByServer("github")
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.Empty(t, tools[0].ListingDigest)
	require.NoError(t, bi.IndexTool(listingTool()))
	tools, err = bi.GetToolsByServer("github")
	require.NoError(t, err)
	require.NoError(t, bi.LoadListings(tools))
	assert.Equal(t, storedListing(), tools[0].Listing)
}
