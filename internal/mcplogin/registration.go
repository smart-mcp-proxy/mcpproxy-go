package mcplogin

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientidentity"
)

// RFC 7591 error codes used by registration.
const (
	// ErrCodeInvalidRedirectURI is the error code for a refused redirect URI.
	ErrCodeInvalidRedirectURI = "invalid_redirect_uri"
	// ErrCodeInvalidClientMetadata is the error code for other refused metadata.
	ErrCodeInvalidClientMetadata = "invalid_client_metadata"
)

const (
	maxNameBytes     = 128
	maxSoftwareBytes = 64
)

// RegistrationRequest is the JSON body of POST /oauth/register.
type RegistrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	SoftwareID              string   `json:"software_id"`
	SoftwareVersion         string   `json:"software_version"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// Registration is a validated registration with its effective values. The
// caller assigns ClientID (see NewClientID) before storing or answering.
type Registration struct {
	ClientID                string
	RedirectURIs            []string
	ClientName              string
	SoftwareID              string
	SoftwareVersion         string
	TokenEndpointAuthMethod string
	GrantTypes              []string
	ResponseTypes           []string
}

// RegError is a registration refusal, shaped for an RFC 7591 error answer.
type RegError struct {
	// Code is ErrCodeInvalidRedirectURI or ErrCodeInvalidClientMetadata.
	Code string
	// Description is a human-readable reason.
	Description string
}

// Error implements error.
func (e *RegError) Error() string { return e.Code + ": " + e.Description }

// truncateUTF8 cuts s to at most max bytes without splitting a character.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// StripFormat drops every Unicode format character (category Cf: bidi
// overrides and isolates, zero-width characters, the byte order mark). A name a
// client reports is shown between the consent page's own words; with these
// controls it could reorder or hide them. Kept here, not in the shared
// clientidentity.SanitizeDisplay, so other callers keep their stored names.
func StripFormat(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

func sanitize(s string, max int) string {
	return truncateUTF8(clientidentity.SanitizeDisplay(StripFormat(s)), max)
}

// ValidateRegistration checks a request and returns the registration with the
// effective values: method "none", grants authorization_code and
// refresh_token, response type code. A request that asks for anything else is
// refused rather than silently changed.
func ValidateRegistration(req RegistrationRequest) (Registration, *RegError) {
	if err := ValidateRegisteredRedirects(req.RedirectURIs); err != nil {
		return Registration{}, &RegError{Code: ErrCodeInvalidRedirectURI, Description: err.Error()}
	}
	return validateRegistrationMetadata(req)
}

// MaxRemoteRedirectURIs caps the redirect URIs of one remote registration.
const MaxRemoteRedirectURIs = 4

// ValidateRemoteRegistration is ValidateRegistration for a remote client
// (Spec 145 FR-026): every redirect URI must equal, byte for byte, an entry of
// the configured allow-list (https only; no loopback, no prefix or pattern
// match), and at least one must be given.
func ValidateRemoteRegistration(req RegistrationRequest, allowed []string) (Registration, *RegError) {
	return ValidateRemoteRegistrationWith(req, allowed, false)
}

// ValidateRemoteRegistrationWith is ValidateRemoteRegistration that also
// accepts native loopback redirect URIs (ParseNativeRedirect) when
// nativeAllowed is true, i.e. when the operator has marked at least one
// remote client as a desktop client. Which client may use such a
// registration is decided at authorization, against the resource it names.
func ValidateRemoteRegistrationWith(req RegistrationRequest, allowed []string, nativeAllowed bool) (Registration, *RegError) {
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > MaxRemoteRedirectURIs {
		return Registration{}, &RegError{Code: ErrCodeInvalidRedirectURI,
			Description: "between 1 and 4 redirect_uris are required"}
	}
	for _, u := range req.RedirectURIs {
		if IsNativeRedirectForm(u) {
			if _, ok := ParseNativeRedirect(u); !ok || !nativeAllowed {
				return Registration{}, &RegError{Code: ErrCodeInvalidRedirectURI,
					Description: "redirect_uri is not on this server's allow-list for remote clients"}
			}
			continue
		}
		ok := false
		for _, a := range allowed {
			if u == a && strings.HasPrefix(a, "https://") {
				ok = true
				break
			}
		}
		if !ok {
			return Registration{}, &RegError{Code: ErrCodeInvalidRedirectURI,
				Description: "redirect_uri is not on this server's allow-list for remote clients"}
		}
	}
	return validateRegistrationMetadata(req)
}

func validateRegistrationMetadata(req RegistrationRequest) (Registration, *RegError) {
	if m := req.TokenEndpointAuthMethod; m != "" && m != "none" {
		return Registration{}, &RegError{Code: ErrCodeInvalidClientMetadata,
			Description: "only token_endpoint_auth_method \"none\" is supported"}
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			return Registration{}, &RegError{Code: ErrCodeInvalidClientMetadata,
				Description: "only the authorization_code and refresh_token grant types are supported"}
		}
	}
	for _, r := range req.ResponseTypes {
		if r != "code" {
			return Registration{}, &RegError{Code: ErrCodeInvalidClientMetadata,
				Description: "only the code response type is supported"}
		}
	}
	return Registration{
		RedirectURIs:            append([]string(nil), req.RedirectURIs...),
		ClientName:              sanitize(req.ClientName, maxNameBytes),
		SoftwareID:              sanitize(req.SoftwareID, maxSoftwareBytes),
		SoftwareVersion:         sanitize(req.SoftwareVersion, maxSoftwareBytes),
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
	}, nil
}

// NewClientID returns a fresh registration client id: 22 base62 characters.
func NewClientID() (string, error) { return randomBase62(22) }

// Response is the RFC 7591 201 body. It never carries a client_secret.
func (r Registration) Response(issuedAt time.Time) map[string]any {
	m := map[string]any{
		"client_id":                  r.ClientID,
		"client_id_issued_at":        issuedAt.Unix(),
		"redirect_uris":              r.RedirectURIs,
		"client_name":                r.ClientName,
		"token_endpoint_auth_method": r.TokenEndpointAuthMethod,
		"grant_types":                r.GrantTypes,
		"response_types":             r.ResponseTypes,
	}
	if r.SoftwareID != "" {
		m["software_id"] = r.SoftwareID
	}
	if r.SoftwareVersion != "" {
		m["software_version"] = r.SoftwareVersion
	}
	return m
}
