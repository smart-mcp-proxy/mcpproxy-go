package oauth

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// Spec 113-b FR-026/FR-027: preflight OAuth discovery results (PRM, AS metadata,
// scopes) are cached per (server URL, endpoint overrides) so that repeated
// createOAuthConfigInternal calls and every new mcp-go handler stop re-fetching
// the same documents.
const (
	discoverySuccessTTL      = time.Hour
	discoveryFailureTTL      = 30 * time.Second
	discoveryCacheMaxEntries = 256
)

// discoveryKey is a hash of (kind, server URL, the four override fields, extras).
// A change to the server URL or any override yields a new key, so no hot-reload
// hook is needed; the old key ages out (FR-027).
type discoveryKey [32]byte

// discoveryOverrides are the config fields that change what discovery returns.
type discoveryOverrides struct {
	authz, token, registration, metadataURL string
}

// preflightKey is the key of a server's metadataPreflight. The issuer policy is
// part of it, so a strict refusal and an opted-out success never answer each
// other (Spec 135 FR-007).
func preflightKey(sc *config.ServerConfig, ov discoveryOverrides) discoveryKey {
	policy := "strict"
	if skipIssuerValidation(sc) {
		policy = "skip"
	}
	return makeDiscoveryKey("metadata-url", sc.URL, ov, policy)
}

func overridesFromConfig(sc *config.ServerConfig) discoveryOverrides {
	if sc == nil || sc.OAuth == nil {
		return discoveryOverrides{}
	}
	return discoveryOverrides{
		authz:        sc.OAuth.AuthorizationEndpoint,
		token:        sc.OAuth.TokenEndpoint,
		registration: sc.OAuth.RegistrationEndpoint,
		metadataURL:  sc.OAuth.AuthServerMetadataURL,
	}
}

func makeDiscoveryKey(kind, serverURL string, ov discoveryOverrides, extra ...string) discoveryKey {
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(kind)
	write(serverURL)
	write(ov.authz)
	write(ov.token)
	write(ov.registration)
	write(ov.metadataURL)
	for _, e := range extra {
		write(e)
	}
	var k discoveryKey
	copy(k[:], h.Sum(nil))
	return k
}

type discoveryEntry struct {
	key       discoveryKey
	serverURL string
	val       any
	err       error
	expires   time.Time
	el        *list.Element
}

type discoveryFlight struct {
	serverURL string
	done      chan struct{}
	val       any
	err       error
}

type discoveryCache struct {
	mu       sync.Mutex
	now      func() time.Time
	entries  map[discoveryKey]*discoveryEntry
	lru      *list.List // front = most recently used
	inflight map[discoveryKey]*discoveryFlight
	prmURL   map[string]string // server URL -> last seen resource_metadata URL
}

func newDiscoveryCache(now func() time.Time) *discoveryCache {
	if now == nil {
		now = time.Now
	}
	return &discoveryCache{
		now:      now,
		entries:  make(map[discoveryKey]*discoveryEntry),
		lru:      list.New(),
		inflight: make(map[discoveryKey]*discoveryFlight),
		prmURL:   make(map[string]string),
	}
}

// globalDiscoveryCache is shared by every server in the process.
var globalDiscoveryCache = newDiscoveryCache(time.Now)

func (c *discoveryCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *discoveryCache) removeLocked(e *discoveryEntry) {
	c.lru.Remove(e.el)
	delete(c.entries, e.key)
}

func (c *discoveryCache) lookupLocked(key discoveryKey) (any, bool, error) {
	e, ok := c.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !c.now().Before(e.expires) {
		c.removeLocked(e)
		return nil, false, nil
	}
	c.lru.MoveToFront(e.el)
	return e.val, true, e.err
}

// storeLocked records a result; c.mu must be held. ttl <= 0 selects the
// default for success/failure.
func (c *discoveryCache) storeLocked(key discoveryKey, serverURL string, val any, err error, ttl time.Duration) {
	if ttl <= 0 {
		ttl = discoverySuccessTTL
		if err != nil {
			ttl = discoveryFailureTTL
		}
	}
	if old, ok := c.entries[key]; ok {
		c.removeLocked(old)
	}
	e := &discoveryEntry{key: key, serverURL: serverURL, val: val, err: err, expires: c.now().Add(ttl)}
	e.el = c.lru.PushFront(e)
	c.entries[key] = e
	for len(c.entries) > discoveryCacheMaxEntries {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		c.removeLocked(oldest.Value.(*discoveryEntry))
	}
}

// discoverySeed is a secondary entry stored atomically with a primary result.
type discoverySeed struct {
	key discoveryKey
	val any
}

// do returns the cached result for key or runs fn once (single-flight) and caches it.
// fn may return a non-zero ttl to override the default success/failure TTL.
func (c *discoveryCache) do(key discoveryKey, serverURL string, fn func() (any, time.Duration, error)) (any, error) {
	return c.doWith(key, serverURL, func() (any, time.Duration, []discoverySeed, error) {
		v, ttl, err := fn()
		return v, ttl, nil, err
	})
}

// doWith is do whose loader may also return seeds: secondary success entries
// stored under the same flight guard and with the primary's expiry, so a result
// invalidated while its loader ran can neither store them nor outlive its source.
func (c *discoveryCache) doWith(key discoveryKey, serverURL string, fn func() (any, time.Duration, []discoverySeed, error)) (any, error) {
	c.mu.Lock()
	if v, ok, err := c.lookupLocked(key); ok {
		c.mu.Unlock()
		return v, err
	}
	if fl, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-fl.done
		// The flight belonged to an upstream instance that was retired while
		// it ran (Spec 116 PR4): its refusal says nothing about the server,
		// so this caller runs its own fetch on its own transport.
		if dialgate.IsRetired(fl.err) {
			return c.doWith(key, serverURL, fn)
		}
		return fl.val, fl.err
	}
	fl := &discoveryFlight{serverURL: serverURL, done: make(chan struct{})}
	c.inflight[key] = fl
	c.mu.Unlock()

	val, ttl, seeds, err := fn()

	c.mu.Lock()
	// An invalidation that ran while fn was in flight removed this flight: its
	// result is stale and must not repopulate the cache (waiters still get it).
	// A retired instance's refusal is not cached either (Spec 116 PR4): it
	// would fail the next instance's discovery for the failure TTL.
	if c.inflight[key] == fl && dialgate.IsRetired(err) {
		delete(c.inflight, key)
	} else if c.inflight[key] == fl {
		c.storeLocked(key, serverURL, val, err, ttl)
		if err == nil {
			for _, sd := range seeds {
				c.storeLocked(sd.key, serverURL, sd.val, nil, ttl)
			}
		}
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	fl.val, fl.err = val, err
	close(fl.done)
	return val, err
}

// invalidateServer drops every entry (all override combinations) for serverURL.
func (c *discoveryCache) invalidateServer(serverURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropServerLocked(serverURL)
	delete(c.prmURL, serverURL)
}

// dropServerLocked removes the cached entries AND the in-flight fetches of a server.
func (c *discoveryCache) dropServerLocked(serverURL string) {
	for _, e := range c.entries {
		if e.serverURL == serverURL {
			c.removeLocked(e)
		}
	}
	for k, fl := range c.inflight {
		if fl.serverURL == serverURL {
			delete(c.inflight, k)
		}
	}
}

// noteResourceMetadataURL records the resource_metadata URL a server advertised.
// When it differs from the one previously seen, the server's cached discovery
// results are stale and are dropped (FR-026). Reports whether it invalidated.
func (c *discoveryCache) noteResourceMetadataURL(serverURL, prmURL string) bool {
	if prmURL == "" {
		return false
	}
	c.mu.Lock()
	prev, seen := c.prmURL[serverURL]
	c.prmURL[serverURL] = prmURL
	c.mu.Unlock()
	if seen && prev != prmURL {
		c.mu.Lock()
		c.dropServerLocked(serverURL)
		c.mu.Unlock()
		return true
	}
	return false
}

// cachedDiscover is the typed front end of discoveryCache.do.
func cachedDiscover[T any](c *discoveryCache, key discoveryKey, serverURL string, fn func() (T, error)) (T, error) {
	v, err := c.do(key, serverURL, func() (any, time.Duration, error) {
		val, err := fn()
		return val, 0, err
	})
	if v == nil {
		var zero T
		return zero, err
	}
	return v.(T), err
}

// InvalidateDiscovery drops every cached discovery result for serverURL.
func InvalidateDiscovery(serverURL string) {
	globalDiscoveryCache.invalidateServer(serverURL)
}

// maxASMetadataBytes bounds an authorization server metadata document.
const maxASMetadataBytes = 1 << 20

// asMetadataDoc is one fetched RFC 8414 document: the raw bytes (so the wrapper
// can serve every field mcp-go needs, not only the ones mcpproxy models) and
// the typed view the preflight reads scopes and grant types from.
type asMetadataDoc struct {
	raw  []byte
	meta *OAuthServerMetadata
}

func parseASMetadataDoc(raw []byte) (*asMetadataDoc, error) {
	var m OAuthServerMetadata
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) == nil {
		_, m.grantTypesPresent = keys["grant_types_supported"]
		// encoding/json matches names case-insensitively, so "ISSUER" would
		// set the issuer too, and which one wins depends on their order.
		m.issuerRepeated = countIssuerMembers(raw) > 1
	}
	return &asMetadataDoc{raw: raw, meta: &m}, nil
}

// httpFetchRaw GETs a metadata document, following same-origin redirects only, with a
// size bound. Only a 200 is a success.
func httpFetchRaw(env Env, metadataURL string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	c := env.client(timeout)
	c.CheckRedirect = metadataCheckRedirect
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return readBoundedDoc(resp.Body)
}

func readBoundedDoc(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxASMetadataBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read metadata: %w", err)
	}
	if len(b) > maxASMetadataBytes {
		return nil, fmt.Errorf("metadata document exceeds %d bytes", maxASMetadataBytes)
	}
	return b, nil
}

// asDocKey is the cache key shared by the preflight and the transport wrapper,
// so one GET serves both.
func asDocKey(serverURL string, ov discoveryOverrides, metadataURL string) discoveryKey {
	return makeDiscoveryKey("as-doc", serverURL, ov, metadataURL)
}

// cachedASMetadataDoc returns the AS metadata document at metadataURL through
// the cache, fetching with fetch on a miss.
func cachedASMetadataDoc(c *discoveryCache, serverURL string, ov discoveryOverrides, metadataURL string, fetch func() ([]byte, error)) (*asMetadataDoc, error) {
	return cachedDiscover(c, asDocKey(serverURL, ov, metadataURL), serverURL, func() (*asMetadataDoc, error) {
		raw, err := fetch()
		if err != nil {
			return nil, err
		}
		return parseASMetadataDoc(raw)
	})
}

// CredentialCheckRedirect is the redirect policy of every OAuth HTTP client.
// A POST carries credentials (code, refresh token, client secret, registration)
// and follows no redirect: the caller gets the redirect as the endpoint's
// answer (Spec 135 FR-010). A GET is never downgraded to clear text (Spec 113
// FR-027a).
func CredentialCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	if via[0].Method == http.MethodPost {
		return http.ErrUseLastResponse
	}
	prev := via[len(via)-1]
	if strings.EqualFold(prev.URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") &&
		!config.IsLoopbackHost(req.URL.Hostname()) {
		return errors.New("refusing OAuth redirect from https to http on a non-loopback host")
	}
	return nil
}

// sameOrigin compares scheme, hostname and effective port, so an explicit
// default port (https://h:443) is the same origin as the bare host.
func sameOrigin(a, b *url.URL) bool {
	return originKey(a) == originKey(b)
}

func originKey(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// countIssuerMembers counts the top-level members of a JSON object that decode
// as the issuer. It reads tokens, because a map keeps one of several equal names.
func countIssuerMembers(raw []byte) int {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return 0
	}
	n := 0
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return n
		}
		if k, ok := name.(string); ok && strings.EqualFold(k, "issuer") {
			n++
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return n
		}
	}
	return n
}
