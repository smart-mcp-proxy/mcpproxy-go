package oauth

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

// LastDiscovery returns the authorization server metadata that the last
// connection or sign-in of sc found in this process, and the URL it was read
// from. It sends no request: it reads the discovery cache, expired entries
// included, since they are still what was last seen. ok is false when nothing
// was discovered for sc's URL and overrides, or the last attempt failed.
func LastDiscovery(sc *config.ServerConfig) (metadataURL string, meta OAuthServerMetadata, ok bool) {
	if sc == nil || sc.URL == "" {
		return "", OAuthServerMetadata{}, false
	}
	ov := overridesFromConfig(sc)
	c := globalDiscoveryCache
	c.mu.Lock()
	defer c.mu.Unlock()

	var doc *asMetadataDoc
	if ov.metadataURL != "" {
		// A configured metadata URL replaces discovery (Spec 113 FR-024).
		metadataURL = ov.metadataURL
		if e := c.entries[asDocKey(sc.URL, ov, ov.metadataURL)]; e != nil && e.err == nil {
			doc, _ = e.val.(*asMetadataDoc)
		}
	} else if e := c.entries[makeDiscoveryKey("metadata-url", sc.URL, ov)]; e != nil && e.err == nil {
		if res, isPreflight := e.val.(metadataPreflight); isPreflight {
			metadataURL, doc = res.url, res.doc
		}
	}
	if doc == nil || doc.meta == nil {
		return "", OAuthServerMetadata{}, false
	}
	return metadataURL, *doc.meta, true
}
