package storage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.etcd.io/bbolt"
)

// RemoteOAuthMarkerKey is the MetaBucket key of the Spec 145 remote-mode
// marker (FR-025a). It is written the first time remote mode is switched on
// and removed only by `mcpproxy oauth remote reset`. While it exists, requests
// are classified even with remote mode off, and every remote request is
// refused.
const RemoteOAuthMarkerKey = "remote_oauth_marker"

// RemoteOAuthMarker is the stored remote-mode marker.
type RemoteOAuthMarker struct {
	// FirstEnabledAt is when remote mode was first switched on.
	FirstEnabledAt time.Time `json:"first_enabled_at"`
	// ClientIPHeaders is every client_ip_header name ever configured while
	// remote mode was on, lower-cased and sorted (FR-005 (d) keeps them).
	ClientIPHeaders []string `json:"client_ip_headers,omitempty"`
}

// RemoteOAuthMarker returns the stored marker, or nil when there is none.
func (m *Manager) RemoteOAuthMarker() (*RemoteOAuthMarker, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out *RemoteOAuthMarker
	err := m.db.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		raw := meta.Get([]byte(RemoteOAuthMarkerKey))
		if raw == nil {
			return nil
		}
		var mk RemoteOAuthMarker
		if err := json.Unmarshal(raw, &mk); err != nil {
			return fmt.Errorf("decode remote-mode marker: %w", err)
		}
		out = &mk
		return nil
	})
	return out, err
}

// EnsureRemoteOAuthMarker writes the marker if it is missing and merges
// headers (case-insensitive) into its header list. It returns the stored
// marker. A marker that already holds every header is not rewritten.
func (m *Manager) EnsureRemoteOAuthMarker(headers []string, now time.Time) (*RemoteOAuthMarker, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out RemoteOAuthMarker
	err := m.db.db.Update(func(tx *bbolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists([]byte(MetaBucket))
		if err != nil {
			return err
		}
		changed := false
		if raw := meta.Get([]byte(RemoteOAuthMarkerKey)); raw != nil {
			if err := json.Unmarshal(raw, &out); err != nil {
				return fmt.Errorf("decode remote-mode marker: %w", err)
			}
		} else {
			out.FirstEnabledAt = now.UTC()
			changed = true
		}
		for _, h := range headers {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == "" || slices.Contains(out.ClientIPHeaders, h) {
				continue
			}
			out.ClientIPHeaders = append(out.ClientIPHeaders, h)
			changed = true
		}
		if !changed {
			return nil
		}
		slices.Sort(out.ClientIPHeaders)
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return meta.Put([]byte(RemoteOAuthMarkerKey), raw)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteRemoteOAuthMarker removes the marker (FR-025a reset). Deleting a
// missing marker is not an error.
func (m *Manager) DeleteRemoteOAuthMarker() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.db.Update(func(tx *bbolt.Tx) error {
		meta := tx.Bucket([]byte(MetaBucket))
		if meta == nil {
			return nil
		}
		return meta.Delete([]byte(RemoteOAuthMarkerKey))
	})
}
