package oauth

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

// LastDiscovery returns the authorization server metadata that the last
// connection or sign-in of sc found in this process, as the `discovery` object
// of the server's oauth view (metadata_url, issuer and the three endpoints).
// It sends no request: it reads the discovery cache, expired entries included,
// since they are still what was last seen. It is nil when nothing was
// discovered for sc's URL and overrides, or the last attempt failed.
func LastDiscovery(sc *config.ServerConfig) map[string]interface{} {
	if sc == nil || sc.URL == "" {
		return nil
	}
	ov := overridesFromConfig(sc)
	c := globalDiscoveryCache
	c.mu.Lock()
	defer c.mu.Unlock()

	var doc *asMetadataDoc
	var metadataURL string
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
		return nil
	}
	return map[string]interface{}{
		"metadata_url":           metadataURL,
		"issuer":                 doc.meta.Issuer,
		"authorization_endpoint": doc.meta.AuthorizationEndpoint,
		"token_endpoint":         doc.meta.TokenEndpoint,
		"registration_endpoint":  doc.meta.RegistrationEndpoint,
	}
}
