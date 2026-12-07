package mcplogin

import (
	"crypto/rand"
	"strings"
)

// Spec 145: the credentials of remote browser login. They keep the Spec 132
// formats (FR-024) with their own prefixes (FR-021), and the remote refresh
// MAC carries its own label, so no remote credential ever verifies as a
// loopback one or the other way round.
const (
	// RemoteCodePrefix starts every remote authorization code.
	RemoteCodePrefix = "mcp_rac_"
	// RemoteAccessTokenPrefix starts every remote access token.
	RemoteAccessTokenPrefix = "mcp_rat_"
	// RemoteRefreshTokenPrefix starts every remote refresh token.
	RemoteRefreshTokenPrefix = "mcp_rrt_"

	remoteRefreshLabel = "rrt"
)

// Hash kinds of remote secrets (HashSecret).
const (
	// KindRemoteAccess labels hashes of remote access tokens.
	KindRemoteAccess = "remote_access"
	// KindRemoteRefresh labels hashes of remote refresh-token secrets.
	KindRemoteRefresh = "remote_refresh"
	// KindRemoteCode labels hashes of remote authorization codes.
	KindRemoteCode = "remote_code"
	// KindRemoteCookie labels hashes of waiting-page binding-cookie secrets.
	KindRemoteCookie = "remote_cookie"
)

// NewRemoteAccessToken returns "mcp_rat_" plus 43 base64url characters.
func NewRemoteAccessToken() (string, error) {
	s, err := randomSecret()
	if err != nil {
		return "", err
	}
	return RemoteAccessTokenPrefix + s, nil
}

// NewRemoteCode returns a fresh remote authorization code.
func NewRemoteCode() (string, error) {
	s, err := randomSecret()
	if err != nil {
		return "", err
	}
	return RemoteCodePrefix + s, nil
}

// NewRemoteRefreshToken issues "mcp_rrt_<grantID>_<secret>_<mac>".
func NewRemoteRefreshToken(key []byte, grantID string) (token, secret string, err error) {
	return newRefreshTokenClass(key, RemoteRefreshTokenPrefix, remoteRefreshLabel, grantID)
}

// ParseRemoteRefreshToken verifies a remote refresh token (stateless MAC
// check, constant time); see ParseRefreshToken.
func ParseRemoteRefreshToken(key []byte, token string) (grantID, secret string, ok bool) {
	return parseRefreshTokenClass(key, RemoteRefreshTokenPrefix, remoteRefreshLabel, token)
}

// IsRemoteAccessToken reports whether s carries the remote access prefix.
func IsRemoteAccessToken(s string) bool { return strings.HasPrefix(s, RemoteAccessTokenPrefix) }

// NewRemoteSecret returns 256 random bits, base64url (request handles and
// binding-cookie secrets).
func NewRemoteSecret() (string, error) { return randomSecret() }

// --- user codes (FR-014) ----------------------------------------------------------

// userCodeAlphabet is 32 unambiguous symbols: no 0, 1, I or O.
const userCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// UserCodeLen is the number of symbols in a user code (40 bits).
const UserCodeLen = 8

// NewUserCode returns 8 symbols drawn uniformly from the 32-symbol alphabet
// (each from 5 random bits; 256 is a multiple of 32, so there is no bias).
func NewUserCode() (string, error) {
	b := make([]byte, UserCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, UserCodeLen)
	for i, c := range b {
		out[i] = userCodeAlphabet[int(c)%len(userCodeAlphabet)]
	}
	return string(out), nil
}

// NormalizeUserCode accepts a code as typed (any case, surrounding spaces,
// one optional '-' or space between the two halves) and returns its 8-symbol
// form. ok is false for anything else.
func NormalizeUserCode(in string) (string, bool) {
	s := strings.ToUpper(strings.TrimSpace(in))
	if len(s) == UserCodeLen+1 && (s[4] == '-' || s[4] == ' ') {
		s = s[:4] + s[5:]
	}
	if len(s) != UserCodeLen {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(userCodeAlphabet, s[i]) < 0 {
			return "", false
		}
	}
	return s, true
}

// FormatUserCode shows a normalised code as XXXX-XXXX.
func FormatUserCode(c string) string {
	if len(c) != UserCodeLen {
		return c
	}
	return c[:4] + "-" + c[4:]
}
