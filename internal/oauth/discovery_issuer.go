package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
)

const (
	wellKnownASSuffix   = "/.well-known/oauth-authorization-server"
	wellKnownOIDCSuffix = "/.well-known/openid-configuration"
)

// MetadataIssuerMismatchError refuses an authorization server metadata
// document whose issuer is missing, ambiguous or not the one its URL was
// derived from, or that sits behind a cross-origin redirect (Spec 135 FR-006,
// FR-006a; MCPX_OAUTH_METADATA_ISSUER_MISMATCH). It ends discovery. Its text
// shows the expected issuer as an origin only and never the declared one.
type MetadataIssuerMismatchError struct {
	ExpectedOrigin string
	Reason         string
	// Overridable: the document names another issuer, the one refusal
	// oauth.skip_issuer_validation lifts (FR-014).
	Overridable bool
}

func (e *MetadataIssuerMismatchError) Error() string {
	msg := fmt.Sprintf("%s: the authorization server metadata could not be confirmed", diagnostics.OAuthMetadataIssuerMismatch)
	if e.ExpectedOrigin != "" {
		msg += " as coming from " + e.ExpectedOrigin
	}
	msg += ": " + e.Reason
	if e.Overridable {
		return msg + ". Check the server, or set oauth.skip_issuer_validation if the provider is known to misreport it"
	}
	return msg + ". This cannot be overridden"
}

// Code makes the refusal classify as MCPX_OAUTH_METADATA_ISSUER_MISMATCH.
func (e *MetadataIssuerMismatchError) Code() diagnostics.Code {
	return diagnostics.OAuthMetadataIssuerMismatch
}

func metadataRefusal(issuer, reason string) *MetadataIssuerMismatchError {
	return &MetadataIssuerMismatchError{ExpectedOrigin: issuerOrigin(issuer), Reason: reason}
}

// asMetadataRefusal returns the refusal in err's chain, or nil.
func asMetadataRefusal(err error) *MetadataIssuerMismatchError {
	var mm *MetadataIssuerMismatchError
	if errors.As(err, &mm) {
		return mm
	}
	return nil
}

// issuerPolicy says how discovery treats the issuer URL it starts from.
type issuerPolicy struct {
	// named: the URL is an issuer that Protected Resource Metadata named.
	// Otherwise it is the MCP server URL standing in for one.
	named bool
	// skip: the server's oauth.skip_issuer_validation.
	skip bool
}

func skipIssuerValidation(sc *config.ServerConfig) bool {
	return sc != nil && sc.OAuth != nil && sc.OAuth.SkipIssuerValidation != nil && *sc.OAuth.SkipIssuerValidation
}

// metadataCandidate is a well-known URL and the issuers a document found
// there may declare: the issuer the URL was derived from.
type metadataCandidate struct {
	url     string
	issuers []string
}

// metadataCandidates lists the well-known URLs of issuerURL in the order they
// are tried (Spec 135 plan D3), built from the escaped path.
//
// An issuer that PRM named has only forms derived from the whole issuer, and
// an ambiguous one is refused. Without one the MCP URL stands in: its path
// forms come first and its origin last. No issuer was named in that case, so
// a path form may also declare the MCP origin, which is the authorization
// server of an MCP server that names none; many servers answer every
// well-known path with their origin's document.
func metadataCandidates(issuerURL string, named bool) ([]metadataCandidate, error) {
	u, err := url.Parse(issuerURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if named {
			return nil, metadataRefusal("", "the issuer is not an absolute URL")
		}
		return nil, errors.New("the server URL is not an absolute URL")
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	ambiguous := ambiguousIssuerPath(path)
	if named && ambiguousIssuer(issuerURL, u) {
		return nil, metadataRefusal(issuerURL, "the issuer URL is ambiguous "+ambiguousIssuerDetail)
	}

	originForms := []metadataCandidate{
		{origin + wellKnownASSuffix, []string{origin}},
		{origin + wellKnownOIDCSuffix, []string{origin}},
	}
	if path == "" || (!named && ambiguous) {
		return originForms, nil
	}
	// The issuer keeps its own trailing slash: the comparison ignores one.
	issuers := []string{origin + u.EscapedPath()}
	if !named {
		issuers = append(issuers, origin)
	}
	// Userinfo stays on the suffix forms only, where it always was.
	withUser := origin
	if u.User != nil {
		withUser = u.Scheme + "://" + u.User.String() + "@" + u.Host
	}
	out := []metadataCandidate{
		{origin + wellKnownASSuffix + path, issuers},
		{withUser + path + wellKnownASSuffix, issuers},
	}
	if !named {
		// The OAuth form of the origin before any OIDC form, so a server
		// found today is found with the same requests.
		out = append(out, originForms[0])
	}
	out = append(out,
		metadataCandidate{origin + wellKnownOIDCSuffix + path, issuers},
		metadataCandidate{withUser + path + wellKnownOIDCSuffix, issuers})
	if !named {
		out = append(out, originForms[1])
	}
	return out, nil
}

const ambiguousIssuerDetail = "(it has a query, a fragment, an encoded slash, a dot segment or a .well-known segment)"

// ambiguousIssuer reports an issuer URL that FR-006 refuses in every mode.
// It reads raw for the query and fragment, since url.Parse drops an empty "#".
func ambiguousIssuer(raw string, u *url.URL) bool {
	return strings.ContainsAny(raw, "?#") || ambiguousIssuerPath(u.EscapedPath())
}

// ambiguousIssuerPath reports an escaped path that another issuer's
// well-known URL could collide with (FR-006).
func ambiguousIssuerPath(escaped string) bool {
	for _, seg := range strings.Split(escaped, "/") {
		dec, err := url.PathUnescape(seg)
		if err != nil || strings.Contains(dec, "/") || dec == "." || dec == ".." || strings.EqualFold(dec, ".well-known") {
			return true
		}
	}
	return false
}

func candidateURLs(issuerURL string, named bool) []string {
	candidates, err := metadataCandidates(issuerURL, named)
	if err != nil {
		return nil
	}
	urls := make([]string, 0, len(candidates))
	for _, c := range candidates {
		urls = append(urls, c.url)
	}
	return urls
}

// checkMetadataIssuer compares a document's declared issuer with the issuers
// its URL may declare, ignoring one trailing slash. nil issuers means an
// operator-configured URL: any issuer is taken as is (FR-008), but one must be
// declared. An ambiguous issuer is refused whatever the source or skip says.
// waived reports a mismatch that skip accepted.
func checkMetadataIssuer(meta *OAuthServerMetadata, issuers []string, skip bool) (waived bool, err error) {
	declared := meta.Issuer
	expected := ""
	if len(issuers) > 0 {
		expected = issuers[0]
	}
	if declared == "" {
		return false, metadataRefusal(expected, "the metadata declares no issuer")
	}
	if meta.issuerRepeated {
		return false, metadataRefusal(expected, "the metadata declares its issuer more than once")
	}
	u, perr := url.Parse(declared)
	if perr != nil || u.Scheme == "" || u.Host == "" {
		return false, metadataRefusal(expected, "the metadata declares an issuer that is not an absolute URL")
	}
	if ambiguousIssuer(declared, u) {
		return false, metadataRefusal(expected, "the metadata declares an ambiguous issuer "+ambiguousIssuerDetail)
	}
	if issuers == nil {
		return false, nil
	}
	for _, iss := range issuers {
		if strings.TrimSuffix(declared, "/") == strings.TrimSuffix(iss, "/") {
			return false, nil
		}
	}
	if skip {
		return true, nil
	}
	mm := metadataRefusal(expected, "the metadata names another issuer")
	mm.Overridable = true
	return false, mm
}

// warnMetadataIssuerWaived logs one waived comparison; server is the server's
// name, or its URL where the name is not known.
func warnMetadataIssuerWaived(logger *zap.Logger, server, expected, metadataURL, declared string) {
	logger.Warn("Authorization server metadata names another issuer; accepted because oauth.skip_issuer_validation is on, so sign-ins are not mix-up protected",
		zap.String("server", server),
		zap.String("expected_issuer", logSafeURL(expected)),
		zap.String("metadata_url", logSafeURL(metadataURL)),
		zap.String("declared_issuer", ScrubUpstreamText(logSafeURL(declared))))
}

// metadataCheckRedirect is the redirect policy of a metadata fetch (FR-006a):
// same-origin hops only, so the document comes from the host it was asked of.
func metadataCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
		return metadataRefusal(via[0].URL.Scheme+"://"+via[0].URL.Host, "the metadata request was redirected to another origin")
	}
	return CredentialCheckRedirect(req, via)
}

// findWorkingMetadataDoc tries the well-known URLs of issuerURL and returns
// the first usable document. A refusal (*MetadataIssuerMismatchError) ends the
// search; an unreachable or incomplete document does not.
func findWorkingMetadataDoc(env Env, issuerURL string, policy issuerPolicy, timeout time.Duration) (string, *asMetadataDoc, bool, error) {
	res, err := searchMetadataDoc(env, issuerURL, policy, timeout)
	return res.url, res.doc, res.waived, err
}

// searchMetadataDoc is findWorkingMetadataDoc with the discovery target of the
// result (plan D4): the issuer that was named, else the form of the MCP URL
// that the document's address was derived from.
func searchMetadataDoc(env Env, issuerURL string, policy issuerPolicy, timeout time.Duration) (metadataPreflight, error) {
	logger := zap.L().Named("oauth.discovery")
	candidates, err := metadataCandidates(issuerURL, policy.named)
	if err != nil {
		return metadataPreflight{}, err
	}
	var lastErr error
	absent := true
	for _, c := range candidates {
		raw, err := httpFetchRaw(env, c.url, timeout)
		if err != nil {
			if asMetadataRefusal(err) != nil {
				return metadataPreflight{}, err
			}
			lastErr = err
			absent = absent && saysNoDocument(err)
			logger.Debug("Metadata URL validation failed",
				zap.String("metadata_url", logSafeURL(c.url)),
				logSafeErrorField(err))
			continue
		}
		doc, err := parseASMetadataDoc(raw)
		if err != nil {
			lastErr = err
			absent = absent && !json.Valid(raw) // a web page is no document, a malformed one is
			continue
		}
		if doc.meta.AuthorizationEndpoint == "" || doc.meta.TokenEndpoint == "" {
			lastErr = errors.New("metadata missing required fields")
			absent = false
			continue
		}
		waived, err := checkMetadataIssuer(doc.meta, c.issuers, policy.skip)
		if err != nil {
			return metadataPreflight{}, err
		}
		logger.Info("Found working OAuth metadata URL",
			zap.String("server_url", logSafeURL(issuerURL)),
			zap.String("metadata_url", logSafeURL(c.url)),
			zap.String("issuer", logSafeURL(doc.meta.Issuer)))
		target := issuerURL
		if !policy.named {
			target = c.issuers[0]
		}
		// Without a named issuer, an address before this one that failed may
		// hold the document that was used last time.
		return metadataPreflight{url: c.url, doc: doc, waived: waived, target: target, provisional: !policy.named && !absent}, nil
	}
	return metadataPreflight{}, &noMetadataError{issuer: issuerURL, named: policy.named, absent: absent,
		err: fmt.Errorf("no working metadata URL found for %s (tried %v): %w",
			logSafeURL(issuerURL), logSafeURLs(candidateURLs(issuerURL, policy.named)), lastErr)}
}

// configuredMetadataDoc reads the operator's auth_server_metadata_url through
// the cache and requires it to declare an issuer (FR-008).
func configuredMetadataDoc(env Env, sc *config.ServerConfig, ov discoveryOverrides, timeout time.Duration) (*asMetadataDoc, error) {
	doc, err := cachedASMetadataDoc(globalDiscoveryCache, sc.URL, ov, ov.metadataURL, func() ([]byte, error) {
		return httpFetchRaw(env, ov.metadataURL, timeout)
	})
	if err != nil {
		return nil, err
	}
	if _, err := checkMetadataIssuer(doc.meta, nil, false); err != nil {
		return nil, err
	}
	return doc, nil
}

// derivedMetadataDoc reads the document at the URL derived from the endpoint
// overrides and checks it against that origin.
func derivedMetadataDoc(env Env, sc *config.ServerConfig, ov discoveryOverrides, metadataURL, issuer string, timeout time.Duration) (*asMetadataDoc, bool, error) {
	doc, err := cachedASMetadataDoc(globalDiscoveryCache, sc.URL, ov, metadataURL, func() ([]byte, error) {
		return httpFetchRaw(env, metadataURL, timeout)
	})
	if err != nil {
		return nil, false, err
	}
	waived, err := checkMetadataIssuer(doc.meta, []string{issuer}, skipIssuerValidation(sc))
	if err != nil {
		return nil, false, err
	}
	return doc, waived, nil
}
