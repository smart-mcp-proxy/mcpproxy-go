package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Snapshot is the authorization server metadata one OAuth handler works with:
// the checked document, the operator's endpoint overrides applied, and the
// issuer its flows expect (Spec 135 plan D0). It is never modified.
type Snapshot struct {
	Expected ExpectedIssuer
	// MetadataURL is the URL the handler is configured with.
	MetadataURL string
	// The endpoints exactly as the handler reads them from the document.
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string

	body []byte // the document served to mcp-go
	// published is the authorization server's own document, overrides not
	// applied. nil when it was not found by discovery or the configured URL.
	published *OAuthServerMetadata

	// What Binding reports: the address the issuer was selected from (""
	// means the issuer itself), and whether the operator set both endpoints.
	target      string
	pinned      bool
	provisional bool
}

// ResolveASMetadata finds the authorization server metadata of a server. It is
// the one owner of that decision: mcp-go never searches for itself.
//
//   - oauth.auth_server_metadata_url, else discovery (Protected Resource
//     Metadata, then the well-known URLs), else the URL derived from an
//     endpoint override.
//   - synthetic: authorization and token overrides, when no document is had.
//   - fallback (FR-004a): no override and no document exists; the origin's
//     /authorize, /token and /register.
//
// A *MetadataIssuerMismatchError is final. Any other error means the metadata
// is not available now, and a later call may succeed.
func ResolveASMetadata(env Env, sc *config.ServerConfig, logger *zap.Logger) (*Snapshot, error) {
	ov := overridesFromConfig(sc)
	synthetic := ov.authz != "" && ov.token != ""

	if ov.metadataURL != "" {
		doc, err := configuredMetadataDoc(env, sc, ov, 10*time.Second)
		if err == nil {
			s, err := documentSnapshot(IssuerSourceConfigured, ov.metadataURL, doc, ov, false)
			if err != nil {
				return nil, err
			}
			s.published = doc.meta
			s.target, s.pinned = ov.metadataURL, synthetic
			return s, nil
		}
		if asMetadataRefusal(err) != nil {
			return nil, err
		}
		logger.Warn("Configured oauth.auth_server_metadata_url could not be fetched",
			zap.String("server", sc.Name),
			zap.String("metadata_url", logSafeURL(ov.metadataURL)),
			logSafeErrorField(err))
		if synthetic {
			return syntheticSnapshot(ov.metadataURL, ov, logger)
		}
		return nil, err
	}

	err := errors.New("the server has no URL to discover OAuth metadata from")
	if sc.URL != "" {
		var res metadataPreflight
		if res, err = cachedPreflight(env, sc, ov, logger); err == nil {
			s, err := documentSnapshot(IssuerSourceDiscovered, res.url, res.doc, ov, res.waived)
			if err != nil {
				return nil, err
			}
			s.published = res.doc.meta
			s.target, s.pinned, s.provisional = res.target, synthetic, res.provisional
			return s, nil
		}
		if asMetadataRefusal(err) != nil {
			return nil, err
		}
	}

	if derived, issuer := derivedMetadataURL(ov); derived != "" {
		var none *noMetadataError
		provisional := sc.URL != "" && (!errors.As(err, &none) || !none.absent)
		logger.Info("Using RFC 8414 metadata URL derived from the endpoint override origin",
			zap.String("server", sc.Name),
			zap.String("metadata_url", logSafeURL(derived)))
		doc, waived, err := derivedMetadataDoc(env, sc, ov, derived, issuer, 5*time.Second)
		if err == nil {
			if waived {
				warnMetadataIssuerWaived(logger, sc.Name, issuer, derived, doc.meta.Issuer)
			}
			s, err := documentSnapshot(IssuerSourceDiscovered, derived, doc, ov, waived)
			if err != nil {
				return nil, err
			}
			s.target, s.pinned, s.provisional = issuer, synthetic, provisional
			return s, nil
		}
		if asMetadataRefusal(err) != nil || !synthetic {
			return nil, err
		}
		return syntheticSnapshot(derived, ov, logger)
	}
	return fallbackSnapshot(sc, err, logger)
}

// handlerMetadataURL is the URL a handler built without a snapshot is
// configured with, so that it asks the wrapper and never searches for itself.
func handlerMetadataURL(sc *config.ServerConfig, ov discoveryOverrides) string {
	if ov.metadataURL != "" {
		return ov.metadataURL
	}
	if derived, _ := derivedMetadataURL(ov); derived != "" {
		return derived
	}
	if urls := candidateURLs(sc.URL, false); len(urls) > 0 {
		return urls[0]
	}
	return ""
}

func documentSnapshot(source IssuerSource, metadataURL string, doc *asMetadataDoc, ov discoveryOverrides, waived bool) (*Snapshot, error) {
	body, err := applyEndpointOverrides(doc.raw, ov)
	if err != nil {
		return nil, err
	}
	s, err := newSnapshot(source, metadataURL, body)
	if err != nil {
		return nil, err
	}
	s.Expected.MetadataWaived = waived
	return s, nil
}

// newSnapshot reads the issuer and endpoints from body with the decoder mcp-go
// uses, so the snapshot and the handler cannot disagree about them.
func newSnapshot(source IssuerSource, metadataURL string, body []byte) (*Snapshot, error) {
	var m struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		RegistrationEndpoint  string `json:"registration_endpoint"`
		IssSupported          bool   `json:"authorization_response_iss_parameter_supported"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}
	return &Snapshot{
		Expected: ExpectedIssuerFromMetadata(source, m.Issuer, m.IssSupported, metadataURL,
			m.AuthorizationEndpoint, m.TokenEndpoint, m.RegistrationEndpoint),
		MetadataURL:           metadataURL,
		AuthorizationEndpoint: m.AuthorizationEndpoint,
		TokenEndpoint:         m.TokenEndpoint,
		RegistrationEndpoint:  m.RegistrationEndpoint,
		body:                  body,
	}, nil
}

// applyEndpointOverrides writes the operator's endpoints over a document.
func applyEndpointOverrides(raw []byte, ov discoveryOverrides) ([]byte, error) {
	if ov.authz == "" && ov.token == "" && ov.registration == "" {
		return raw, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}
	if m == nil {
		return nil, errors.New("the metadata is not a JSON object")
	}
	for k, v := range map[string]string{
		"authorization_endpoint": ov.authz,
		"token_endpoint":         ov.token,
		"registration_endpoint":  ov.registration,
	} {
		if v != "" {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

// builtSnapshot is a snapshot of a document mcpproxy writes itself.
func builtSnapshot(source IssuerSource, metadataURL, issuer, authz, token, registration string) (*Snapshot, error) {
	doc := map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                authz,
		"token_endpoint":                        token,
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
	}
	if registration != "" {
		doc["registration_endpoint"] = registration
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return newSnapshot(source, metadataURL, body)
}

// syntheticSnapshot is built from the endpoint overrides (FR-004). Its issuer
// is the authorization endpoint's origin.
func syntheticSnapshot(metadataURL string, ov discoveryOverrides, logger *zap.Logger) (*Snapshot, error) {
	au, err := url.Parse(ov.authz)
	if err != nil {
		return nil, err
	}
	logger.Info("Authorization server metadata unreachable; using a document built from the endpoint overrides",
		zap.String("metadata_url", logSafeURL(metadataURL)),
		zap.String("authorization_endpoint", logSafeURL(ov.authz)),
		zap.String("token_endpoint", logSafeURL(ov.token)))
	return builtSnapshot(IssuerSourceSynthetic, metadataURL, au.Scheme+"://"+au.Host, ov.authz, ov.token, ov.registration)
}

// noMetadataError: no well-known URL of the issuer gave a usable document.
type noMetadataError struct {
	issuer string // where the search started
	named  bool   // the issuer was named by Protected Resource Metadata
	// absent: every URL answered that it has no such document. False when a
	// server failed or sent an incomplete document, which says nothing about
	// where the endpoints are.
	absent bool
	err    error
}

func (e *noMetadataError) Error() string { return e.err.Error() }
func (e *noMetadataError) Unwrap() error { return e.err }

// saysNoDocument reports a fetch error that means the document does not exist,
// as opposed to a server that could not answer.
func saysNoDocument(err error) bool {
	var st errHTTPStatus
	if !errors.As(err, &st) {
		return false
	}
	return st < 500 && st != http.StatusTooManyRequests && st != http.StatusRequestTimeout
}

// fallbackSnapshot uses the default endpoints of the issuer's origin (FR-004a).
// An issuer with a path never authorised them, so it has no fallback.
func fallbackSnapshot(sc *config.ServerConfig, cause error, logger *zap.Logger) (*Snapshot, error) {
	var none *noMetadataError
	if !errors.As(cause, &none) || !none.absent {
		return nil, cause
	}
	u, err := url.Parse(none.issuer)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, cause
	}
	origin := u.Scheme + "://" + u.Host
	issuer := origin
	if none.named {
		if u.EscapedPath() != "" && u.EscapedPath() != "/" {
			return nil, WrapDiscoveryFailed(fmt.Errorf("OAuth discovery failed: authorization server %s publishes no metadata, and its issuer has a path, so the default endpoints of the host are not used",
				issuerOrigin(none.issuer)))
		}
		issuer = none.issuer
	}
	logger.Info("The authorization server publishes no metadata; using its default endpoints",
		zap.String("server", sc.Name),
		zap.String("origin", issuerOrigin(origin)))
	return builtSnapshot(IssuerSourceFallback, candidateURLs(none.issuer, none.named)[0], issuer, origin+"/authorize", origin+"/token", origin+"/register")
}

// ConfigSnapshot returns the snapshot an OAuth config's handler uses, or nil
// when it has none yet or the config was not built by this package.
func ConfigSnapshot(cfg *client.OAuthConfig) *Snapshot {
	if cfg == nil || cfg.HTTPClient == nil {
		return nil
	}
	w, ok := cfg.HTTPClient.Transport.(*OAuthTransportWrapper)
	if !ok {
		return nil
	}
	return w.currentSnapshot()
}
