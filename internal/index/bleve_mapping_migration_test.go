package index

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis/analyzer/keyword"
	"github.com/blevesearch/bleve/v2/analysis/analyzer/standard"
	"github.com/blevesearch/bleve/v2/mapping"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// preAnnotationsMapping replicates createBleveIndex's mapping as it existed
// before the annotations_json field was added (Spec 109 PR-a), so tests can
// simulate opening an index created by an older mcpproxy version. It keeps
// bleve's default dynamic mapping, so both annotations_json and
// output_schema_json fall back to the dynamic defaults (full-text indexed,
// included in `_all`) exactly as they did on released indexes.
func preAnnotationsMapping() *mapping.IndexMappingImpl {
	indexMapping := bleve.NewIndexMapping()
	toolMapping := bleve.NewDocumentMapping()

	toolNameFieldKeyword := bleve.NewTextFieldMapping()
	toolNameFieldKeyword.Analyzer = keyword.Name
	toolNameFieldKeyword.Store = true
	toolNameFieldKeyword.Index = true
	toolMapping.AddFieldMappingsAt("tool_name", toolNameFieldKeyword)

	fullToolNameField := bleve.NewTextFieldMapping()
	fullToolNameField.Analyzer = keyword.Name
	fullToolNameField.Store = true
	fullToolNameField.Index = true
	toolMapping.AddFieldMappingsAt("full_tool_name", fullToolNameField)

	serverNameField := bleve.NewTextFieldMapping()
	serverNameField.Analyzer = keyword.Name
	serverNameField.Store = true
	serverNameField.Index = true
	toolMapping.AddFieldMappingsAt("server_name", serverNameField)

	descriptionField := bleve.NewTextFieldMapping()
	descriptionField.Analyzer = standard.Name
	descriptionField.Store = true
	descriptionField.Index = true
	toolMapping.AddFieldMappingsAt("description", descriptionField)

	paramsField := bleve.NewTextFieldMapping()
	paramsField.Analyzer = standard.Name
	paramsField.Store = true
	paramsField.Index = true
	toolMapping.AddFieldMappingsAt("params_json", paramsField)

	hashField := bleve.NewTextFieldMapping()
	hashField.Analyzer = keyword.Name
	hashField.Store = true
	hashField.Index = false
	toolMapping.AddFieldMappingsAt("hash", hashField)

	// Deliberately no annotations_json / output_schema_json mapping: this is
	// the point.

	tagsField := bleve.NewTextFieldMapping()
	tagsField.Analyzer = standard.Name
	tagsField.Store = true
	tagsField.Index = true
	toolMapping.AddFieldMappingsAt("tags", tagsField)

	searchableTextField := bleve.NewTextFieldMapping()
	searchableTextField.Analyzer = standard.Name
	searchableTextField.Store = false
	searchableTextField.Index = true
	toolMapping.AddFieldMappingsAt("searchable_text", searchableTextField)

	indexMapping.AddDocumentMapping("tool", toolMapping)
	indexMapping.DefaultMapping = toolMapping

	return indexMapping
}

// Tokens that appear ONLY inside annotations_json / output_schema_json of the
// migration fixtures, so a field-less match on them can only come from those
// two fields leaking into `_all`.
const (
	annotationsOnlyToken  = "zebracorn"
	outputSchemaOnlyToken = "quokkafield"
)

func migrationFixtureTools() []*config.ToolMetadata {
	destructive := true
	readOnly := true
	return []*config.ToolMetadata{
		{
			Name:             "delete_repo",
			ServerName:       "github",
			Description:      "Delete a repository permanently",
			ParamsJSON:       `{"type":"object","properties":{"repo":{"type":"string"}}}`,
			OutputSchemaJSON: `{"type":"object","properties":{"` + outputSchemaOnlyToken + `":{"type":"string"}}}`,
			Hash:             "hash-delete",
			Annotations: &config.ToolAnnotations{
				Title:           "Delete " + annotationsOnlyToken,
				DestructiveHint: &destructive,
			},
		},
		{
			Name:        "list_repos",
			ServerName:  "github",
			Description: "List repositories for a user",
			ParamsJSON:  `{"type":"object","properties":{"user":{"type":"string"}}}`,
			Hash:        "hash-list",
			Annotations: &config.ToolAnnotations{ReadOnlyHint: &readOnly},
		},
		{
			Name:        "read_file",
			ServerName:  "fs",
			Description: "Read a file from disk and list its repository metadata",
			ParamsJSON:  `{"type":"object","properties":{"path":{"type":"string"}}}`,
			Hash:        "hash-read",
		},
	}
}

// writeLegacyIndex creates an index at indexPath with the pre-annotations
// mapping and writes tools exactly as toolDocument would, simulating an index
// populated by an older mcpproxy version (no schema-version stamp either).
func writeLegacyIndex(t *testing.T, indexPath string, tools []*config.ToolMetadata) {
	t.Helper()
	idx, err := bleve.New(indexPath, preAnnotationsMapping())
	require.NoError(t, err)
	for _, tool := range tools {
		docID, doc := toolDocument(tool)
		// A legacy writer stored the whole annotations object, title
		// included (Spec 137 strips it from every document it writes).
		if tool.Annotations != nil {
			raw, err := json.Marshal(tool.Annotations)
			require.NoError(t, err)
			doc.AnnotationsJSON = string(raw)
		}
		require.NoError(t, idx.Index(docID, doc))
	}
	require.NoError(t, idx.Close())
}

func fieldlessMatchTotal(t *testing.T, idx bleve.Index, text string) uint64 {
	t.Helper()
	res, err := idx.Search(bleve.NewSearchRequest(bleve.NewMatchQuery(text)))
	require.NoError(t, err)
	return res.Total
}

// assertCurrentMapping asserts idx carries exactly the mapping createBleveIndex
// writes today and the current schema-version stamp.
func assertCurrentMapping(t *testing.T, idx bleve.Index) {
	t.Helper()
	want, err := currentMappingJSON()
	require.NoError(t, err)
	got, err := idx.GetInternal(bleveMappingInternalKey)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(got), "persisted mapping must equal the current mapping")
	ver, err := idx.GetInternal(indexSchemaVersionKey)
	require.NoError(t, err)
	assert.Equal(t, indexSchemaVersion, string(ver), "index must carry the current schema-version stamp")
}

// (a) An index created with the legacy mapping is rebuilt on open to the
// current mapping, keeping every document and every stored field.
func TestNewBleveIndexAt_MigratesLegacyMapping(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	tools := migrationFixtureTools()
	writeLegacyIndex(t, indexPath, tools)

	core, logs := observer.New(zap.InfoLevel)
	bi, err := newBleveIndexAt(indexPath, zap.New(core))
	require.NoError(t, err)

	assertCurrentMapping(t, bi.index)
	assert.Equal(t, 1, logs.FilterMessageSnippet("Migrated Bleve index to the current mapping").Len(),
		"the migration must be observable in the log")

	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(len(tools)), count, "migration must keep every document")

	got, err := bi.GetToolsByServer("github")
	require.NoError(t, err)
	require.Len(t, got, 2)
	byName := map[string]*config.ToolMetadata{}
	for _, tm := range got {
		byName[tm.Name] = tm
	}
	del := byName["github:delete_repo"]
	require.NotNil(t, del)
	assert.Equal(t, tools[0].Description, del.Description)
	assert.Equal(t, tools[0].ParamsJSON, del.ParamsJSON)
	assert.Equal(t, tools[0].OutputSchemaJSON, del.OutputSchemaJSON)
	assert.Equal(t, tools[0].Hash, del.Hash)
	require.NotNil(t, del.Annotations)
	// Spec 137 FR-015a: the migration rebuilds documents without the title a
	// legacy document stored.
	require.NotEmpty(t, tools[0].Annotations.Title)
	assert.Empty(t, del.Annotations.Title)
	// ...and the stored field itself no longer holds it (the reader clears
	// a title on its own, so check the raw document too).
	req := bleve.NewSearchRequest(bleve.NewDocIDQuery([]string{"github:delete_repo"}))
	req.Fields = []string{"annotations_json"}
	res, err := bi.index.Search(req)
	require.NoError(t, err)
	require.Len(t, res.Hits, 1)
	raw, _ := res.Hits[0].Fields["annotations_json"].(string)
	require.NotEmpty(t, raw)
	assert.NotContains(t, raw, `"title"`, "the rebuilt document stores no title")
	require.NotNil(t, del.Annotations.DestructiveHint)
	assert.True(t, *del.Annotations.DestructiveHint)

	// Reopening the migrated index is the steady-state restart path and must
	// not migrate again.
	require.NoError(t, bi.Close())
	core2, logs2 := observer.New(zap.InfoLevel)
	bi2, err := newBleveIndexAt(indexPath, zap.New(core2))
	require.NoError(t, err)
	defer bi2.Close()
	assert.Equal(t, 0, logs2.FilterMessageSnippet("Migrated Bleve index").Len(),
		"a current index must not be rebuilt on every open")
}

// (a) The point of the migration: a migrated index ranks identically to an
// index freshly created from the same tools, so search results no longer
// depend on when the index was first created.
func TestNewBleveIndexAt_MigratedScoresMatchFreshIndex(t *testing.T) {
	tools := migrationFixtureTools()

	legacyPath := filepath.Join(t.TempDir(), "index.bleve")
	writeLegacyIndex(t, legacyPath, tools)
	migrated, err := newBleveIndexAt(legacyPath, zap.NewNop())
	require.NoError(t, err)
	defer migrated.Close()

	fresh, err := newBleveIndexAt(filepath.Join(t.TempDir(), "index.bleve"), zap.NewNop())
	require.NoError(t, err)
	defer fresh.Close()
	require.NoError(t, fresh.BatchIndex(tools))

	for _, q := range []string{"repository", "delete repository", "list", "read_file", "string"} {
		want, err := fresh.SearchTools(q, 10)
		require.NoError(t, err)
		got, err := migrated.SearchTools(q, 10)
		require.NoError(t, err)
		require.Len(t, got, len(want), "query %q: hit count", q)
		for i := range want {
			assert.Equal(t, want[i].Tool.Name, got[i].Tool.Name, "query %q: rank %d", q, i)
			assert.InDelta(t, want[i].Score, got[i].Score, 1e-9, "query %q: score of %s", q, want[i].Tool.Name)
		}
	}
}

// (b) annotations_json is never matchable by a field-less query, whether the
// index was created fresh, migrated from the legacy mapping on open, or
// rebuilt at runtime via RebuildIndex.
func TestAnnotationsJSON_NeverFieldlessMatchable(t *testing.T) {
	tools := migrationFixtureTools()

	// Precondition: on the legacy mapping the token IS matchable — otherwise
	// the assertions below would pass vacuously.
	legacyPath := filepath.Join(t.TempDir(), "index.bleve")
	writeLegacyIndex(t, legacyPath, tools)
	raw, err := bleve.Open(legacyPath)
	require.NoError(t, err)
	require.NotZero(t, fieldlessMatchTotal(t, raw, annotationsOnlyToken),
		"fixture must reproduce the legacy leak of annotations_json into _all")
	require.NoError(t, raw.Close())

	migrated, err := newBleveIndexAt(legacyPath, zap.NewNop())
	require.NoError(t, err)
	defer migrated.Close()

	fresh, err := newBleveIndexAt(filepath.Join(t.TempDir(), "index.bleve"), zap.NewNop())
	require.NoError(t, err)
	defer fresh.Close()
	require.NoError(t, fresh.BatchIndex(tools))

	rebuilt, err := newBleveIndexAt(filepath.Join(t.TempDir(), "index.bleve"), zap.NewNop())
	require.NoError(t, err)
	defer rebuilt.Close()
	require.NoError(t, rebuilt.BatchIndex(tools))
	require.NoError(t, rebuilt.RebuildIndex())

	for name, bi := range map[string]*BleveIndex{"fresh": fresh, "migrated": migrated, "rebuilt": rebuilt} {
		t.Run(name, func(t *testing.T) {
			assert.Zero(t, fieldlessMatchTotal(t, bi.index, annotationsOnlyToken),
				"annotations_json must not reach _all")
			results, err := bi.SearchTools(annotationsOnlyToken, 10)
			require.NoError(t, err)
			assert.Empty(t, results, "SearchTools must not match on annotation JSON")

			// The hints are still stored and read back, just not
			// searchable; the title never is (Spec 137 FR-015a).
			hits, err := bi.SearchTools("delete_repo", 10)
			require.NoError(t, err)
			require.NotEmpty(t, hits)
			require.NotNil(t, hits[0].Tool.Annotations)
			require.NotNil(t, hits[0].Tool.Annotations.DestructiveHint)
			assert.Empty(t, hits[0].Tool.Annotations.Title)
		})
	}
}

// (c) output_schema_json has an explicit stored-only mapping and is kept
// byte-for-byte on fresh and migrated indexes alike (it used to depend on the
// dynamic-mapping fallback everywhere, which Dynamic=false would have
// silently dropped).
func TestOutputSchemaJSON_StoredOnFreshAndMigratedIndexes(t *testing.T) {
	tools := migrationFixtureTools()

	legacyPath := filepath.Join(t.TempDir(), "index.bleve")
	writeLegacyIndex(t, legacyPath, tools)
	migrated, err := newBleveIndexAt(legacyPath, zap.NewNop())
	require.NoError(t, err)
	defer migrated.Close()

	fresh, err := newBleveIndexAt(filepath.Join(t.TempDir(), "index.bleve"), zap.NewNop())
	require.NoError(t, err)
	defer fresh.Close()
	require.NoError(t, fresh.BatchIndex(tools))

	for name, bi := range map[string]*BleveIndex{"fresh": fresh, "migrated": migrated} {
		t.Run(name, func(t *testing.T) {
			fm := bi.index.Mapping().FieldMappingForPath("output_schema_json")
			assert.Equal(t, "text", fm.Type, "output_schema_json must be explicitly mapped")
			assert.True(t, fm.Store, "output_schema_json must be stored")
			assert.False(t, fm.Index, "output_schema_json is JSON, not prose: stored only")

			byServer, err := bi.GetToolsByServer("github")
			require.NoError(t, err)
			var found bool
			for _, tm := range byServer {
				if tm.Name == "github:delete_repo" {
					found = true
					assert.Equal(t, tools[0].OutputSchemaJSON, tm.OutputSchemaJSON)
				}
			}
			assert.True(t, found)

			hits, err := bi.SearchTools("delete_repo", 10)
			require.NoError(t, err)
			require.NotEmpty(t, hits)
			assert.Equal(t, tools[0].OutputSchemaJSON, hits[0].Tool.OutputSchemaJSON,
				"a search hit must carry the output schema")

			assert.Zero(t, fieldlessMatchTotal(t, bi.index, outputSchemaOnlyToken),
				"output_schema_json must behave the same on every index: not in _all")
		})
	}
}

// A current mapping with a missing/older schema-version stamp (a change to how
// documents are derived, not to the mapping) must also trigger a rebuild.
func TestNewBleveIndexAt_StaleSchemaVersionTriggersRebuild(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, bi.BatchIndex(migrationFixtureTools()))
	require.NoError(t, bi.index.SetInternal(indexSchemaVersionKey, []byte("0")))
	require.NoError(t, bi.Close())

	core, logs := observer.New(zap.InfoLevel)
	bi, err = newBleveIndexAt(indexPath, zap.New(core))
	require.NoError(t, err)
	defer bi.Close()

	assert.Equal(t, 1, logs.FilterMessageSnippet("Migrated Bleve index to the current mapping").Len())
	assertCurrentMapping(t, bi.index)
	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count)
}

// The shared index directory also holds the per-profile indexes
// (index.bleve/profiles/<slug>/). Migrating the shared index must not touch
// them.
func TestNewManager_MigrationPreservesProfileIndexes(t *testing.T) {
	dataDir := t.TempDir()
	sharedPath := filepath.Join(dataDir, "index.bleve")
	writeLegacyIndex(t, sharedPath, migrationFixtureTools())

	profilePath := filepath.Join(sharedPath, profilesDirName, "dev")
	pi, err := newBleveIndexAt(profilePath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, pi.BatchIndex(migrationFixtureTools()[:1]))
	require.NoError(t, pi.Close())

	m, err := NewManager(dataDir, zap.NewNop())
	require.NoError(t, err)
	defer m.Close()

	assertCurrentMapping(t, m.bleveIndex.index)
	pm, err := m.ForProfile("dev")
	require.NoError(t, err)
	count, err := pm.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count, "the profile index must survive the shared index's migration")
}

// A crash midway through the directory swap leaves the index directory without
// index_meta.json (that file is removed first and restored last). The next open
// must recover with a fresh, empty, current index instead of failing startup,
// and must not touch the nested profiles directory.
func TestNewBleveIndexAt_RecoversFromInterruptedSwap(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, bi.BatchIndex(migrationFixtureTools()))
	require.NoError(t, bi.Close())
	require.NoError(t, os.MkdirAll(filepath.Join(indexPath, profilesDirName, "dev"), 0o755))
	require.NoError(t, os.Remove(filepath.Join(indexPath, "index_meta.json")))

	bi, err = newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()

	assertCurrentMapping(t, bi.index)
	assert.DirExists(t, filepath.Join(indexPath, profilesDirName, "dev"))
}

// A leftover rebuild directory from an interrupted migration is removed on the
// next open.
func TestNewBleveIndexAt_RemovesStaleRebuildDir(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	require.NoError(t, os.MkdirAll(indexPath+rebuildDirSuffix, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(indexPath+rebuildDirSuffix, "junk"), []byte("x"), 0o600))

	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()

	assert.NoDirExists(t, indexPath+rebuildDirSuffix)
}

// RebuildIndex (previously a logging no-op) re-creates a live index with the
// current mapping and keeps every document, via the Manager surface too.
func TestManager_RebuildIndexKeepsDocuments(t *testing.T) {
	dataDir := t.TempDir()
	m, err := NewManager(dataDir, zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.BatchIndexTools(migrationFixtureTools()))

	before, err := m.SearchTools("repository", 10)
	require.NoError(t, err)
	require.NotEmpty(t, before)

	require.NoError(t, m.RebuildIndex())

	assertCurrentMapping(t, m.bleveIndex.index)
	count, err := m.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count)
	after, err := m.SearchTools("repository", 10)
	require.NoError(t, err)
	require.Len(t, after, len(before))
	for i := range before {
		assert.Equal(t, before[i].Tool.Name, after[i].Tool.Name)
		assert.InDelta(t, before[i].Score, after[i].Score, 1e-9)
	}

	// Writes keep working against the swapped-in index.
	require.NoError(t, m.IndexTool(&config.ToolMetadata{Name: "new_tool", ServerName: "fs", Description: "brand new"}))
	count, err = m.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(4), count)
	assert.NoDirExists(t, filepath.Join(dataDir, "index.bleve"+rebuildDirSuffix))
}

// Rebuild pages through the source index; coverage must not be bounded by a
// single search page.
func TestRebuildIndex_PaginatesPastOnePage(t *testing.T) {
	bi, err := newBleveIndexAt(filepath.Join(t.TempDir(), "index.bleve"), zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()
	bi.searchPageSize = 2
	require.NoError(t, bi.BatchIndex(migrationFixtureTools()))

	require.NoError(t, bi.RebuildIndex())

	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count)
}

// TestCreateBleveIndex_DynamicMappingDisabled locks in the defense-in-depth
// half of the fix: a freshly created index must not fall back to bleve's
// dynamic-field defaults for an unmapped field, so a future ToolDocument field
// added without a mapping is simply not indexed instead of silently leaking
// into `_all`.
func TestCreateBleveIndex_DynamicMappingDisabled(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")

	idx, err := createBleveIndex(indexPath)
	require.NoError(t, err)
	defer idx.Close()

	require.NoError(t, idx.Index("doc1", map[string]interface{}{
		"tool_name":     "delete_everything",
		"totally_novel": "should not become searchable via _all",
	}))

	assert.Zero(t, fieldlessMatchTotal(t, idx, "should not become searchable via _all"),
		"an unmapped field must not be dynamically indexed once Dynamic=false")
}

// Every field ToolDocument writes must be explicitly mapped: with
// Dynamic=false an unmapped field is silently neither indexed nor stored.
func TestCurrentIndexMapping_CoversEveryToolDocumentField(t *testing.T) {
	im := currentIndexMapping()
	for _, f := range []string{"tool_name", "full_tool_name", "server_name", "description", "params_json",
		"output_schema_json", "hash", "tags", "searchable_text", "annotations_json", "listing_json", "listing_digest"} {
		assert.NotEmpty(t, im.FieldMappingForPath(f).Type, "field %q has no explicit mapping", f)
	}
}

// A failure after the old index is closed (swap or reopen) must never leave
// the BleveIndex without an index: every later call, including Close, would
// nil-deref. It falls back to an empty current index, which the discovery path
// re-populates, and still reports the error.
func TestRebuildIndex_SwapFailureLeavesUsableEmptyIndex(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, bi.BatchIndex(migrationFixtureTools()))

	orig := swapIndexDirFn
	swapIndexDirFn = func(src, dst string) error {
		// Fail midway: the old metadata is already gone.
		_ = os.Remove(filepath.Join(dst, indexMetaFile))
		return os.ErrPermission
	}
	t.Cleanup(func() { swapIndexDirFn = orig })

	require.Error(t, bi.RebuildIndex())
	require.NotNil(t, bi.index)
	assertCurrentMapping(t, bi.index)
	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Zero(t, count)
	require.NoError(t, bi.IndexTool(migrationFixtureTools()[0]))
	assert.NoDirExists(t, indexPath+rebuildDirSuffix)
	require.NoError(t, bi.Close())
}

// wrappedIndex aliases bleve.Index so it can be embedded under a field name
// other than "Index": bleve.Index itself declares an Index(id, data) method,
// which an embedded field literally named "Index" would shadow, breaking
// promotion.
type wrappedIndex = bleve.Index

// erroringCloseIndex wraps a real bleve.Index so Close tears the underlying
// index down (delegating to the real Close, mirroring scorch: the internal
// teardown — closing closeCh and draining async tasks — runs unconditionally
// before the error-prone final store close) but still reports a synthetic
// error, exercising the same shape as a real close failure (e.g. the
// underlying bbolt store's own Close failing).
type erroringCloseIndex struct {
	wrappedIndex
}

func (e erroringCloseIndex) Close() error {
	_ = e.wrappedIndex.Close()
	return errors.New("simulated close failure")
}

// F1.1 (review round 1): RebuildIndex must not leave b.index pointing at the
// old index's handle when closing it fails. The old index is torn down
// internally the moment Close is called, regardless of the error it returns,
// so serving it (or double-closing it later) would panic. RebuildIndex must
// swap in the already-built replacement instead of discarding it and
// returning early with the dead handle still installed.
func TestRebuildIndex_OldIndexCloseFailureStillSwaps(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, bi.BatchIndex(migrationFixtureTools()))

	bi.index = erroringCloseIndex{wrappedIndex: bi.index}

	require.NoError(t, bi.RebuildIndex(),
		"a Close() error on the old index must not fail the migration: the old index is unusable either way and the replacement is already built")
	require.NotNil(t, bi.index)
	assertCurrentMapping(t, bi.index)
	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count, "the already-built replacement must be swapped in, not discarded")

	// The swapped-in index must be a live, independent handle: writes and a
	// later Close must both succeed (a double-close on the torn-down old
	// handle would panic instead).
	require.NoError(t, bi.IndexTool(&config.ToolMetadata{Name: "new_tool", ServerName: "fs", Description: "brand new"}))
	assert.NoDirExists(t, indexPath+rebuildDirSuffix)
	require.NoError(t, bi.Close())
}

func skipIfPermissionsUnenforced(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions are not enforced")
	}
}

// Ported from PR 1378 review round 8, finding 1: a migration that fails
// before the old index is closed (here: the rebuild directory cannot be
// created) must keep serving the stale-mapping index, not fail startup.
func TestNewBleveIndexAt_MigrationFailureKeepsStaleIndexServing(t *testing.T) {
	skipIfPermissionsUnenforced(t)
	parent := t.TempDir()
	indexPath := filepath.Join(parent, "index.bleve")
	writeLegacyIndex(t, indexPath, migrationFixtureTools())

	require.NoError(t, os.Chmod(parent, 0o555))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	core, logs := observer.New(zap.WarnLevel)
	bi, err := newBleveIndexAt(indexPath, zap.New(core))
	require.NoError(t, err, "a failed migration must not fail index startup")
	defer bi.Close()

	assert.Equal(t, 1, logs.FilterMessageSnippet("Bleve index migration failed").Len(),
		"the swallowed failure must be logged")
	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count, "the stale index keeps serving every document")
	results, err := bi.SearchTools("repository", 10)
	require.NoError(t, err)
	assert.NotEmpty(t, results)
	reason, err := indexStaleReason(bi.index)
	require.NoError(t, err)
	assert.NotEmpty(t, reason, "the stale index is returned as-is and is migrated on a later open")
}

// Ported from PR 1378 review round 9, finding 1: a file inside the old index's
// store that cannot be deleted (write bit stripped from store/) must not strand
// the swap. The old index directory is renamed aside as a whole, which needs
// write access to its parent only.
func TestNewBleveIndexAt_MigrationSurvivesUnremovableStore(t *testing.T) {
	skipIfPermissionsUnenforced(t)
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	writeLegacyIndex(t, indexPath, migrationFixtureTools())

	storeDir := filepath.Join(indexPath, "store")
	require.DirExists(t, storeDir, "test assumption: scorch lays out indexPath/store")
	require.NoError(t, os.Chmod(storeDir, 0o555))
	t.Cleanup(func() {
		_ = os.Chmod(storeDir, 0o755)
		chmodRetiredStores(indexPath)
	})

	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	assertCurrentMapping(t, bi.index)
	count, err := bi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), count)
	require.NoError(t, bi.Close())

	// The undeletable retired copy must not break the next open either.
	bi, err = newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()
	assertCurrentMapping(t, bi.index)
}

// The interrupted-swap recovery must also route around an undeletable store:
// otherwise a directory without index_meta.json and with an unremovable store
// fails every startup.
func TestNewBleveIndexAt_InterruptedSwapRecoverySurvivesUnremovableStore(t *testing.T) {
	skipIfPermissionsUnenforced(t)
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, bi.Close())
	require.NoError(t, os.Remove(filepath.Join(indexPath, indexMetaFile)))

	storeDir := filepath.Join(indexPath, "store")
	require.NoError(t, os.Chmod(storeDir, 0o555))
	t.Cleanup(func() {
		_ = os.Chmod(storeDir, 0o755)
		chmodRetiredStores(indexPath)
	})

	bi, err = newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()
	assertCurrentMapping(t, bi.index)
}

// chmodRetiredStores restores write access to stores retired by
// retireIndexEntries so t.TempDir's cleanup can delete them.
func chmodRetiredStores(indexPath string) {
	dirs, _ := filepath.Glob(indexPath + retiredDirSuffix + "*")
	for _, d := range dirs {
		_ = os.Chmod(filepath.Join(d, "store"), 0o755)
	}
}

// A crash between retiring the shared index directory and moving profiles/
// back leaves the profile indexes in the retired directory. The next open must
// return them before deleting the leftover.
func TestNewBleveIndexAt_RestoresProfilesFromRetiredLeftover(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	retired := indexPath + retiredDirSuffix + "123"
	pi, err := newBleveIndexAt(filepath.Join(retired, profilesDirName, "dev"), zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, pi.BatchIndex(migrationFixtureTools()[:1]))
	require.NoError(t, pi.Close())

	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()

	assert.NoDirExists(t, retired)
	pi, err = newBleveIndexAt(filepath.Join(indexPath, profilesDirName, "dev"), zap.NewNop())
	require.NoError(t, err)
	defer pi.Close()
	count, err := pi.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count)
}

// Rebuilding the shared index renames its directory, which holds profiles/.
// Open per-profile indexes are closed first (Windows cannot rename a directory
// with open files inside) and reopen lazily with their documents intact.
func TestManager_RebuildIndexWithOpenProfileIndex(t *testing.T) {
	m, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.BatchIndexTools(migrationFixtureTools()))
	require.NoError(t, m.RebuildProfileFromShared("dev", []string{"github"}))
	require.Contains(t, m.ProfileSlugs(), "dev")

	require.NoError(t, m.RebuildIndex())

	assert.NotContains(t, m.ProfileSlugs(), "dev", "open profile indexes are closed before the directory rename")
	pm, err := m.ForProfile("dev")
	require.NoError(t, err)
	count, err := pm.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(2), count)
}

// Spec 137 FR-015a: a v2 index (current mapping) whose documents still store
// annotations.title is rebuilt once on open, and the rebuilt documents store
// no title.
func TestNewBleveIndexAt_V2DocumentsLoseStoredTitle(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.bleve")
	bi, err := newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	tool := migrationFixtureTools()[0]
	docID, doc := toolDocument(tool)
	raw, err := json.Marshal(tool.Annotations)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"title"`)
	doc.AnnotationsJSON = string(raw) // as a v2 writer stored it
	require.NoError(t, bi.index.Index(docID, doc))
	require.NoError(t, bi.index.SetInternal(indexSchemaVersionKey, []byte("2")))
	require.NoError(t, bi.Close())

	bi, err = newBleveIndexAt(indexPath, zap.NewNop())
	require.NoError(t, err)
	defer bi.Close()
	req := bleve.NewSearchRequest(bleve.NewDocIDQuery([]string{docID}))
	req.Fields = []string{"annotations_json"}
	res, err := bi.index.Search(req)
	require.NoError(t, err)
	require.Len(t, res.Hits, 1)
	stored, _ := res.Hits[0].Fields["annotations_json"].(string)
	assert.NotContains(t, stored, `"title"`)
}
