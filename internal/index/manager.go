package index

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

	"go.uber.org/zap"
)

// profilesDirName is the subdirectory of index.bleve that holds per-profile
// indexes: <dataDir>/index.bleve/profiles/<slug>/. Per-profile indexes are kept
// under their own namespace (rather than directly under index.bleve/<slug>/) so
// they never collide with the shared index's internal entries — Bleve creates
// its own `store/` subdirectory and metadata files directly under index.bleve,
// and a sibling dir there could be mistaken for a profile during cleanup.
const profilesDirName = "profiles"

// Manager provides a unified interface for indexing operations.
//
// A root Manager (created via NewManager) owns the shared default index at
// <dataDir>/index.bleve plus a lazily-populated map of per-profile sub-Managers
// (Profiles v2, Spec 057). Each sub-Manager, obtained via ForProfile, wraps its
// own index at <dataDir>/index.bleve/profiles/<slug>/ and reuses the full Manager
// method surface. Sub-Managers do not themselves nest further (their profiles map
// is nil), so ForProfile is only meaningful on the root.
// ErrManagerClosed is returned when a profile index is requested after Close.
var ErrManagerClosed = errors.New("index manager is closed")

type Manager struct {
	bleveIndex *BleveIndex
	mu         sync.RWMutex
	logger     *zap.Logger

	dataDir  string              // root data dir; "" for sub-Managers
	profiles map[string]*Manager // slug -> per-profile sub-Manager (root only)
	closed   bool
}

// profilesBaseDir returns <dataDir>/index.bleve/profiles, the parent directory
// of all per-profile indexes.
func (m *Manager) profilesBaseDir() string {
	return filepath.Join(m.dataDir, "index.bleve", profilesDirName)
}

// profileIndexPath returns the on-disk index path for a profile slug.
func (m *Manager) profileIndexPath(slug string) string {
	return filepath.Join(m.profilesBaseDir(), slug)
}

// NewManager creates a new root index manager backed by the shared default index.
func NewManager(dataDir string, logger *zap.Logger) (*Manager, error) {
	bleveIndex, err := NewBleveIndex(dataDir, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bleve index: %w", err)
	}

	return &Manager{
		bleveIndex: bleveIndex,
		logger:     logger,
		dataDir:    dataDir,
		profiles:   make(map[string]*Manager),
	}, nil
}

// Close closes the index manager and every per-profile index it opened.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.closed = true
	var firstErr error
	for slug, sub := range m.profiles {
		if sub.bleveIndex != nil {
			if err := sub.bleveIndex.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(m.profiles, slug)
	}

	if m.bleveIndex != nil {
		if err := m.bleveIndex.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// IndexTool indexes a single tool
func (m *Manager) IndexTool(toolMeta *config.ToolMetadata) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bleveIndex.IndexTool(toolMeta)
}

// BatchIndexTools indexes multiple tools efficiently
func (m *Manager) BatchIndexTools(tools []*config.ToolMetadata) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bleveIndex.BatchIndex(tools)
}

// DefaultSearchLimit is the window the Manager searches use when the caller's
// limit is not positive.
const DefaultSearchLimit = 20

// SearchTools searches for tools matching the query
func (m *Manager) SearchTools(query string, limit int) ([]*config.SearchResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 {
		limit = DefaultSearchLimit // default limit
	}

	return m.bleveIndex.SearchTools(query, limit)
}

// SearchToolsScoped is SearchTools filtered to the servers inScope admits
// BEFORE the ranked cut (Spec 107 T075a). See BleveIndex.SearchToolsScoped.
func (m *Manager) SearchToolsScoped(query string, limit int, inScope func(serverName string) bool) ([]*config.SearchResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 {
		limit = DefaultSearchLimit // default limit, as SearchTools
	}

	return m.bleveIndex.SearchToolsScoped(query, limit, inScope)
}

// SearchToolsAdmitted is SearchToolsScoped's hit-level counterpart (Spec 108
// FR-011): the predicate resolves per-hit Admission (Admit/RejectScope/
// RejectPolicy) over the canonical (server, tool) identity. See
// BleveIndex.SearchToolsAdmitted.
func (m *Manager) SearchToolsAdmitted(query string, limit int, admit func(Hit) Admission) ([]*config.SearchResult, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 {
		limit = DefaultSearchLimit // default limit, as SearchTools
	}

	return m.bleveIndex.SearchToolsAdmitted(query, limit, admit)
}

// Search searches for tools matching the query (alias for SearchTools)
func (m *Manager) Search(query string, limit int) ([]*config.SearchResult, error) {
	return m.SearchTools(query, limit)
}

// DeleteTool removes a tool from the index
func (m *Manager) DeleteTool(serverName, toolName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bleveIndex.DeleteTool(serverName, toolName)
}

// DeleteServerTools removes all tools from a specific server from this index
// and from any open per-profile sub-Managers. Even if the shared index purge
// fails part-way, open profile indexes are still purged so they do not retain
// stale documents.
func (m *Manager) DeleteServerTools(serverName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	err := m.bleveIndex.DeleteServerTools(serverName)
	if profErr := m.deleteServerToolsFromOpenProfilesLocked(serverName); profErr != nil {
		err = errors.Join(err, profErr)
	}
	return err
}

// DeleteServerToolsPage removes at most one search page of tools for
// serverName from this index and reports how many documents were deleted and
// whether more remain. Callers that also maintain per-profile indexes should
// purge them separately so the lock hold stays bounded to one page.
func (m *Manager) DeleteServerToolsPage(serverName string) (int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bleveIndex.DeleteServerToolsPage(serverName)
}

func (m *Manager) deleteServerToolsFromOpenProfilesLocked(serverName string) error {
	var errs []error
	for slug, sub := range m.profiles {
		if err := sub.DeleteServerTools(serverName); err != nil {
			m.logger.Warn("Failed to delete server tools from profile index",
				zap.String("profile", slug),
				zap.String("server", serverName),
				zap.Error(err))
			errs = append(errs, fmt.Errorf("profile %q: %w", slug, err))
		}
	}
	return errors.Join(errs...)
}

// GetDocumentCount returns the number of indexed documents
func (m *Manager) GetDocumentCount() (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.bleveIndex.GetDocumentCount()
}

// RebuildIndex re-creates this Manager's index with the current mapping,
// keeping every document (see BleveIndex.RebuildIndex).
//
// On the root, the rebuild renames the shared index directory, which also
// holds the per-profile indexes. Open profile indexes are closed and dropped
// first — Windows cannot rename a directory with open files inside — and
// ForProfile reopens them lazily, unchanged. A caller still holding a dropped
// sub-Manager gets errors from its closed index, as after DropProfile.
func (m *Manager) RebuildIndex() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for slug, sub := range m.profiles {
		sub.mu.Lock()
		if sub.bleveIndex != nil {
			if err := sub.bleveIndex.Close(); err != nil {
				m.logger.Warn("Failed to close profile index before rebuild",
					zap.String("profile", slug), zap.Error(err))
			}
		}
		sub.mu.Unlock()
		delete(m.profiles, slug)
	}

	return m.bleveIndex.RebuildIndex()
}

// GetStats returns indexing statistics
func (m *Manager) GetStats() (map[string]interface{}, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	docCount, err := m.bleveIndex.GetDocumentCount()
	if err != nil {
		return nil, err
	}

	stats := map[string]interface{}{
		"document_count": docCount,
		"index_type":     "bleve",
		"search_backend": "BM25",
	}

	return stats, nil
}

// ScopedDocumentCount is GetDocumentCount filtered to servers inScope admits
// (Spec 105 FR-005 G4). See BleveIndex.ScopedDocumentCount.
func (m *Manager) ScopedDocumentCount(inScope func(serverName string) bool) (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.bleveIndex.ScopedDocumentCount(inScope)
}

// GetAllIndexedServerNames returns all unique server names in the index.
func (m *Manager) GetAllIndexedServerNames() ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.bleveIndex.GetAllIndexedServerNames()
}

// GetToolsByServer retrieves all tools from a specific server
func (m *Manager) GetToolsByServer(serverName string) ([]*config.ToolMetadata, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.bleveIndex.GetToolsByServer(serverName)
}

// LoadListings sets Listing on tools read from this index; see
// BleveIndex.LoadListings.
func (m *Manager) LoadListings(tools []*config.ToolMetadata) error {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.bleveIndex.LoadListings(tools)
}

// ForProfile returns the index Manager scoped to the named profile, backed by a
// physically separate index at <dataDir>/index.bleve/profiles/<slug>/. The
// per-profile index is opened (or created) lazily on first use and cached, so
// repeated calls for the same slug return the same handle. An empty slug returns
// the root (shared default) Manager. The slug must be a valid, filesystem-safe
// profile slug (see config.IsValidProfileSlug) — invalid slugs are rejected to
// prevent path traversal. Only valid on a root Manager.
func (m *Manager) ForProfile(slug string) (*Manager, error) {
	if slug == "" {
		return m, nil
	}
	if m.profiles == nil {
		return nil, fmt.Errorf("ForProfile is only valid on the root index manager")
	}
	if !config.IsValidProfileSlug(slug) {
		return nil, fmt.Errorf("invalid profile slug %q: not filesystem-safe", slug)
	}

	// Fast path: already opened.
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrManagerClosed
	}
	if sub, ok := m.profiles[slug]; ok {
		m.mu.RUnlock()
		return sub, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}
	// Re-check under the write lock in case of a concurrent opener.
	if sub, ok := m.profiles[slug]; ok {
		return sub, nil
	}

	indexPath := m.profileIndexPath(slug)
	bleveIndex, err := newBleveIndexAt(indexPath, m.logger)
	if err != nil {
		return nil, fmt.Errorf("failed to open profile index %q: %w", slug, err)
	}

	sub := &Manager{
		bleveIndex: bleveIndex,
		logger:     m.logger,
		// Sub-Managers carry no dataDir/profiles map: they do not nest further.
	}
	m.profiles[slug] = sub
	m.logger.Info("Opened per-profile index", zap.String("profile", slug), zap.String("path", indexPath))
	return sub, nil
}

// ClearAll removes every document from this index, leaving it empty.
func (m *Manager) ClearAll() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bleveIndex.DeleteAll()
}

// RebuildProfileFromShared (re)builds the named profile's index to contain
// exactly the tools of the given servers, sourced from the shared default index.
// The profile index is cleared first, so the operation is idempotent and only
// ever touches the named profile — other profiles are left untouched (reload
// isolation). Servers with no indexed tools contribute nothing; an empty server
// list yields an empty profile index.
func (m *Manager) RebuildProfileFromShared(slug string, servers []string) error {
	_, err := m.RebuildProfileFromSharedFiltered(slug, servers, nil)
	return err
}

// RebuildProfileFromSharedFiltered (re)builds the named profile's index from
// the shared index while checking admit(server) both before copying each
// server's tools and after writing the batch. If a server loses ownership
// mid-rebuild (e.g. a concurrent quarantine commit whose shared purge failed),
// its copied documents are immediately purged from the profile index and it is
// omitted from the returned admitted server list (issue #2498).
func (m *Manager) RebuildProfileFromSharedFiltered(slug string, servers []string, admit func(string) bool) ([]string, error) {
	pm, err := m.ForProfile(slug)
	if err != nil {
		return nil, err
	}

	if err := pm.ClearAll(); err != nil {
		return nil, fmt.Errorf("failed to clear profile index %q: %w", slug, err)
	}

	var (
		tools    []*config.ToolMetadata
		admitted []string
	)
	for _, srv := range servers {
		if admit != nil && !admit(srv) {
			continue
		}
		srvTools, err := m.GetToolsByServer(srv)
		if err != nil {
			return nil, fmt.Errorf("failed to read shared index for server %q: %w", srv, err)
		}
		admitted = append(admitted, srv)
		// The listing extras stay in the shared index only: GetToolsByServer
		// does not load them, and a profile index only answers searches.
		tools = append(tools, srvTools...)
	}

	if len(tools) > 0 {
		if err := pm.BatchIndexTools(tools); err != nil {
			return nil, err
		}
	}

	if admit != nil && len(admitted) > 0 {
		kept := make([]string, 0, len(admitted))
		for _, srv := range admitted {
			if admit(srv) {
				kept = append(kept, srv)
				continue
			}
			if err := pm.DeleteServerTools(srv); err != nil {
				return nil, fmt.Errorf("failed to purge newly unadmitted server %q from profile %q: %w", srv, slug, err)
			}
		}
		admitted = kept
	}

	return admitted, nil
}

// DropProfile closes the named profile's index (if open) and removes its on-disk
// directory. It is a no-op if the profile was never opened and its directory does
// not exist. The empty (default) slug cannot be dropped.
func (m *Manager) DropProfile(slug string) error {
	if slug == "" {
		return fmt.Errorf("cannot drop the shared default index")
	}
	if m.dataDir == "" {
		return fmt.Errorf("DropProfile is only valid on the root index manager")
	}
	if !config.IsValidProfileSlug(slug) {
		return fmt.Errorf("invalid profile slug %q: not filesystem-safe", slug)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if sub, ok := m.profiles[slug]; ok {
		if sub.bleveIndex != nil {
			if err := sub.bleveIndex.Close(); err != nil {
				m.logger.Warn("Failed to close profile index before drop",
					zap.String("profile", slug), zap.Error(err))
			}
		}
		delete(m.profiles, slug)
	}

	dir := m.profileIndexPath(slug)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to remove profile index dir %q: %w", dir, err)
	}
	m.logger.Info("Dropped per-profile index", zap.String("profile", slug), zap.String("path", dir))
	return nil
}

// ExistingProfileDirs returns the slugs of every per-profile index directory
// present on disk under <dataDir>/index.bleve/profiles/, regardless of whether
// it is currently open. Only valid, filesystem-safe slug directories are
// returned. Used to reclaim orphaned profile indexes left by a prior run.
func (m *Manager) ExistingProfileDirs() ([]string, error) {
	if m.dataDir == "" {
		return nil, nil
	}
	base := m.profilesBaseDir()
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read index dir %q: %w", base, err)
	}

	var slugs []string
	for _, e := range entries {
		if e.IsDir() && config.IsValidProfileSlug(e.Name()) {
			slugs = append(slugs, e.Name())
		}
	}
	return slugs, nil
}

// ProfileSlugs returns the slugs of all currently open per-profile indexes.
func (m *Manager) ProfileSlugs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	slugs := make([]string, 0, len(m.profiles))
	for slug := range m.profiles {
		slugs = append(slugs, slug)
	}
	return slugs
}

// SetSearchPageSizeForTest overrides the Bleve full-scan / paginated-delete
// page size for deterministic multi-page tests in other packages.
func (m *Manager) SetSearchPageSizeForTest(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 && m.bleveIndex != nil {
		m.bleveIndex.searchPageSize = n
	}
}
