package oauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Issue #1148, round 6. The WRITE half of the rule set lives here, next to the
// read half in redactview.go, and every write door — MCP `upstream_servers
// add|update|patch`, REST `POST`/`PATCH /api/v1/servers` — calls exactly these
// functions.
//
// It has to be one place for the same reason the read half does: internal/httpapi
// sits BELOW internal/server in the import graph, so a mirror written in
// internal/server is unreachable from REST. Round 5 left the live-rendering
// mirrors (unmaskLive*) up in internal/server while round 6 moved the live
// RENDERING onto the REST read door — which, without this move, would have
// turned REST rows from "published in the clear" into "silently corrupted",
// the one trade this branch must never make.
//
// The shape every door follows:
//
//  1. Revert what can be BOUND TO A KEY — a map key, a query-parameter name
//     plus the stored scheme+host, a named struct field.
//  2. REFUSE whatever still carries a mask this proxy rendered
//     (CheckServerWriteMasks). That covers the fields with no binding (argv,
//     scopes, isolation.extra_args) AND every field added to the config struct
//     later, so a new field fails CLOSED instead of persisting its own mask
//     over a live credential.
//
// ServerFieldMaskDecisions in serverfields.go records which fields are in (1)
// and which fall to (2), and a reflection test fails when a new field appears
// without an answer.

// UnmaskLiveEnvValues reverts env values a client echoed back exactly as a LIVE
// read door rendered them.
//
// It exists alongside UnmaskEnvValues because the live rendering runs the
// value-shaped detector over leaves the NAME rule left alone (`env: {BENIGN:
// ghp_…}`) — a rendering UnmaskEnvValues cannot recognise, since it compares
// against maskedEnvValue. Without this mirror, masking that leaf would trade a
// disclosure for the read-modify-write corruption of #1142/#1146.
//
// Binding is by KEY, exactly as UnmaskEnvValues binds, so a value can only ever
// be restored to the variable it was read from.
func UnmaskLiveEnvValues(incoming, stored map[string]string) map[string]string {
	return unmaskLiveMapValues(incoming, stored, LiveRedaction.EnvValue)
}

// UnmaskLiveHeaders is UnmaskLiveEnvValues for header maps.
func UnmaskLiveHeaders(incoming, stored map[string]string) map[string]string {
	return unmaskLiveMapValues(incoming, stored, LiveRedaction.HeaderValue)
}

func unmaskLiveMapValues(incoming, stored map[string]string, rendered func(k, v string) string) map[string]string {
	if incoming == nil || len(stored) == 0 {
		return incoming
	}
	out := make(map[string]string, len(incoming))
	for k, v := range incoming {
		if sv, ok := stored[k]; ok && v == rendered(k, sv) {
			out[k] = sv
			continue
		}
		out[k] = v
	}
	return out
}

// UnmaskLiveURL reverts a masked URL on the write path, and REFUSES the write
// when a mask it cannot bind survives.
//
// Three steps, widest binding first:
//
//  1. The whole URL echoed back byte for byte — revert to the stored URL.
//  2. A genuine edit — UnmaskURL restores the userinfo password and the
//     SENSITIVE query params under its own authority safeguard, then
//     UnmaskLiveURLParams restores, PER PARAMETER, anything the value-shaped
//     detector masked under a parameter name no matcher recognises.
//  3. Whatever still carries a mask marker is refused.
//
// Round 4 finding 2 is why (2) needs the per-parameter pass and (3) exists at
// all: for `https://host/old?opaque=ghp_…` the LIVE detector masks the value,
// but changing `/old` to `/new` defeats the whole-URL comparison in (1) and
// UnmaskURL ignores the unrecognised `opaque` parameter — so the mask was
// written through as the credential. The per-parameter revert is bound to the
// parameter name and the authority and to nothing else, so it survives an
// unrelated edit; the refusal covers everything that binding cannot reach (a
// URL moved to another host, a mask in the path or the fragment, a parameter
// whose stored counterpart is gone).
func UnmaskLiveURL(incoming, stored string) (string, error) {
	if incoming == "" {
		return incoming, nil
	}
	if stored != "" {
		if incoming == LiveRedaction.URLValue(stored) {
			return stored, nil
		}
		incoming = UnmaskLiveURLParams(UnmaskURL(incoming, stored), stored)
	}
	if ContainsMaskMarker(incoming) {
		return "", errors.New("url is a redaction placeholder, not a URL: " +
			"credentials inside the URL are masked on read, and this one cannot be bound back to the stored " +
			"value (the scheme/host changed, or the credential does not sit in a query parameter). " +
			"Resend the real URL, or omit url to leave the stored one unchanged")
	}
	return incoming, nil
}

// UnmaskLiveOAuth reverts masked oauth fields echoed back by a client, and
// REFUSES the write when a mask it cannot bind survives.
//
// The oauth block is REPLACED wholesale by a write, and the live view masks
// every leaf of it that looks like a credential — not just client_secret.
// Round 2 finding 6 fixed client_secret; round 4 finding 1 caught the rest:
// `extra_params` routinely holds an RFC 8707 resource indicator with a signed
// URL, which the URL rule masks, and any leaf can be masked by the value-shaped
// detector. A read-modify-write therefore persisted the MASK STRING over those
// values.
//
//   - client_secret, client_id, redirect_uri and the Spec 113-b endpoint
//     overrides — reverted, each bound to its own
//     field name, using the same rendering the read path produced.
//   - extra_params — reverted per PARAMETER NAME, exactly as env vars and
//     headers are reverted per key.
//   - scopes, and any field added to config.OAuthConfig in future — REFUSED. A
//     scope's only context is its position in a caller-supplied slice, which is
//     the same non-binding an argv token has (see CheckArgvMaskEcho), and a
//     future field has no revert at all. The residual check walks the whole
//     block, so a new field fails CLOSED instead of silently corrupting.
func UnmaskLiveOAuth(incoming, stored *config.OAuthConfig) error {
	if incoming == nil {
		return nil
	}
	if stored != nil {
		sentSecret := incoming.ClientSecret
		incoming.ClientSecret = UnmaskLiveField("client_secret", incoming.ClientSecret, stored.ClientSecret)
		restoredSecret := incoming.ClientSecret != sentSecret
		incoming.ClientID = UnmaskLiveField("client_id", incoming.ClientID, stored.ClientID)
		incoming.RedirectURI = UnmaskLiveField("redirect_uri", incoming.RedirectURI, stored.RedirectURI)
		incoming.CallbackBaseURL = UnmaskLiveField("callback_base_url", incoming.CallbackBaseURL, stored.CallbackBaseURL)
		incoming.AuthorizationEndpoint = UnmaskLiveField("authorization_endpoint", incoming.AuthorizationEndpoint, stored.AuthorizationEndpoint)
		incoming.TokenEndpoint = UnmaskLiveField("token_endpoint", incoming.TokenEndpoint, stored.TokenEndpoint)
		incoming.RegistrationEndpoint = UnmaskLiveField("registration_endpoint", incoming.RegistrationEndpoint, stored.RegistrationEndpoint)
		incoming.AuthServerMetadataURL = UnmaskLiveField("auth_server_metadata_url", incoming.AuthServerMetadataURL, stored.AuthServerMetadataURL)
		sentParams := incoming.ExtraParams
		incoming.ExtraParams = unmaskLiveMapValues(incoming.ExtraParams, stored.ExtraParams, LiveRedaction.Leaf)
		// The UnmaskURL authority rule: a stored secret never follows the
		// block to a host the caller chose. Extra parameters count too: the
		// transport sends them with the token request.
		restored, label := "", ""
		if restoredSecret {
			restored, label = "oauth.client_secret is the masked stored secret", "the client secret"
		} else if k, ok := restoredMapKey(sentParams, incoming.ExtraParams); ok {
			restored, label = "oauth.extra_params."+k+" is the masked stored value", "extra parameter "+k
		}
		if field := movedOAuthEndpoint(incoming, stored); restored != "" && field != "" {
			return fmt.Errorf("%s, but oauth.%s now points to a different origin: "+
				"the stored secret is never sent to a new host, so type %s again", restored, field, label)
		}
	}
	if path, ok := FindMaskMarker("oauth", NormalizeForRedaction(incoming)); ok {
		return fmt.Errorf("oauth%s is a redaction placeholder, not a value: "+
			"it carries no key this proxy can bind the stored secret to, so it is never restored on write. "+
			"Resend the real value, or omit the oauth block to leave the stored one unchanged",
			strings.TrimPrefix(path, "oauth"))
	}
	return nil
}

// movedOAuthEndpoint returns the name of the first endpoint override whose
// origin (scheme and host:port) differs between the two blocks, counting an
// added or removed override as a change, or "" when none moved.
func movedOAuthEndpoint(a, b *config.OAuthConfig) string {
	pairs := []struct{ name, a, b string }{
		{"authorization_endpoint", a.AuthorizationEndpoint, b.AuthorizationEndpoint},
		{"token_endpoint", a.TokenEndpoint, b.TokenEndpoint},
		{"registration_endpoint", a.RegistrationEndpoint, b.RegistrationEndpoint},
		{"auth_server_metadata_url", a.AuthServerMetadataURL, b.AuthServerMetadataURL},
	}
	for _, p := range pairs {
		if urlOrigin(p.a) != urlOrigin(p.b) {
			return p.name
		}
	}
	return ""
}

// restoredMapKey returns the first key (sorted) whose value the revert
// changed to a non-empty stored value, and whether there is one. An empty
// key is a key like any other; an empty stored value carries no credential.
func restoredMapKey(sent, restored map[string]string) (string, bool) {
	var keys []string
	for k, v := range restored {
		if v != "" && sent[k] != v {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "", false
	}
	sort.Strings(keys)
	return keys[0], true
}

// urlOrigin is scheme://host:port with ASCII-only lowercasing (Unicode case
// folding would equate hosts IDNA resolves differently, such as U+0130 and
// "i") and the scheme's default port made explicit.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	scheme := asciiLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + asciiLower(u.Hostname()) + ":" + port
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// CheckOAuthWriteKeys refuses an oauth block (a JSON object) that names a
// key config.OAuthConfig does not have. The block replaces the stored one,
// so a misspelled key would otherwise save an empty block and sign the
// server out. It also refuses "autodiscovery": true, the marker of OAuth
// found at runtime, which has no block to save.
func CheckOAuthWriteKeys(raw json.RawMessage) error {
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil || block == nil {
		return nil // not an object: the typed decode reports it
	}
	// The keys a read returns (contracts.OAuthConfig) are the stored ones
	// plus read-only state, which a write accepts and ignores so a block
	// read and sent back as it is still saves.
	known := jsonKeys(reflect.TypeOf(contracts.OAuthConfig{}))
	for k := range jsonKeys(reflect.TypeOf(config.OAuthConfig{})) {
		known[k] = true
	}
	var unknown []string
	for k, v := range block {
		switch {
		case k == "autodiscovery":
			if string(bytes.TrimSpace(v)) == "true" {
				return errors.New("oauth.autodiscovery is true: this server's OAuth was found at runtime and has no settings to save. " +
					"Send the settings to store without autodiscovery, or omit oauth to leave it unchanged")
			}
		case known[k]:
		default:
			unknown = append(unknown, "oauth."+k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown OAuth setting %s: nothing was saved (check the spelling)", strings.Join(unknown, ", "))
	}
	return nil
}

func jsonKeys(t reflect.Type) map[string]bool {
	keys := make(map[string]bool, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// ClearRestoredOAuthValues returns a copy of restored (sent after
// UnmaskLiveOAuth) with every value the revert brought back from the stored
// block cleared, and the names of those fields. A write door validates that
// copy to explain a refusal: its errors can then quote only what the caller
// sent, never a stored value the read door withheld.
func ClearRestoredOAuthValues(sent, restored *config.OAuthConfig) (*config.OAuthConfig, []string) {
	if sent == nil || restored == nil {
		return restored, nil
	}
	out := *restored
	var names []string
	clear := func(name string, sentV string, field *string) {
		if *field != "" && *field != sentV {
			*field = ""
			names = append(names, "oauth."+name)
		}
	}
	clear("client_secret", sent.ClientSecret, &out.ClientSecret)
	clear("client_id", sent.ClientID, &out.ClientID)
	clear("redirect_uri", sent.RedirectURI, &out.RedirectURI)
	clear("callback_base_url", sent.CallbackBaseURL, &out.CallbackBaseURL)
	clear("authorization_endpoint", sent.AuthorizationEndpoint, &out.AuthorizationEndpoint)
	clear("token_endpoint", sent.TokenEndpoint, &out.TokenEndpoint)
	clear("registration_endpoint", sent.RegistrationEndpoint, &out.RegistrationEndpoint)
	clear("auth_server_metadata_url", sent.AuthServerMetadataURL, &out.AuthServerMetadataURL)
	if len(restored.ExtraParams) > 0 {
		params := make(map[string]string, len(restored.ExtraParams))
		keys := make([]string, 0, len(restored.ExtraParams))
		for k := range restored.ExtraParams {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := restored.ExtraParams[k]
			if v != sent.ExtraParams[k] {
				// Keep the key: a rule about the key itself (a reserved
				// parameter name) must still fire, but never with the value.
				names = append(names, "oauth.extra_params."+k)
				v = ""
			}
			params[k] = v
		}
		out.ExtraParams = params
	}
	return &out, names
}

// UnmaskLiveField reverts one scalar field echoed back exactly as a live read
// door rendered it, bound to the field NAME the rendering was keyed on.
func UnmaskLiveField(key, incoming, stored string) string {
	if incoming == "" || stored == "" {
		return incoming
	}
	if incoming == LiveRedaction.Leaf(key, stored) {
		return stored
	}
	return incoming
}

// CheckServerWriteMasks is the fail-closed net on EVERY server write door.
//
// After the key-bound reverts above have restored what they can bind, anything
// still carrying a mask this proxy rendered is refused. That is what makes the
// scheme total rather than a list of fields somebody remembered: a field with
// no revert (args, oauth.scopes, isolation.extra_args), a mask relocated to a
// field it was never read from, and — the case five review rounds kept
// producing — a field ADDED to config.ServerConfig later, all fail CLOSED
// instead of persisting the mask over a live credential.
//
// `what` names the thing being written, for the operator-facing message.
func CheckServerWriteMasks(what string, v interface{}) error {
	path, ok := FindMaskMarker("", NormalizeForRedaction(v))
	if !ok {
		return nil
	}
	return fmt.Errorf("%s%s is a redaction placeholder, not a value: "+
		"secrets are masked on read and this mask carries no key this proxy can bind the stored value to, "+
		"so it is never restored on write. Resend the real value, or omit the field to leave the stored one unchanged",
		what, strings.TrimPrefix(path, "."))
}

// FindMaskMarker walks a generic JSON value and returns the dotted path of the
// first string leaf still carrying a mask this proxy rendered.
//
// Walking the whole value rather than checking a hand-written field list is the
// point: it is what makes a field ADDED to the struct later fail closed instead
// of quietly round-tripping its own mask into the config.
func FindMaskMarker(path string, v interface{}) (string, bool) {
	switch typed := v.(type) {
	case map[string]interface{}:
		for k, val := range typed {
			if p, ok := FindMaskMarker(path+"."+k, val); ok {
				return p, true
			}
		}
	case []interface{}:
		for i, val := range typed {
			if p, ok := FindMaskMarker(fmt.Sprintf("%s[%d]", path, i), val); ok {
				return p, true
			}
		}
	case string:
		if ContainsMaskMarker(typed) {
			return path, true
		}
	}
	return "", false
}

// NormalizeForRedaction turns an arbitrary typed config value into generic JSON
// (maps / slices / json.Number / string / bool) so the walkers above and the
// redaction walker in internal/server can inspect it key by key. json.Number
// keeps integers exact instead of degrading them to float64 and rendering as
// 1.048576e+06. On failure the value is returned unchanged; the walkers' default
// branch then passes it through.
func NormalizeForRedaction(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return v
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	var out interface{}
	if err := dec.Decode(&out); err != nil {
		return v
	}
	return out
}

// ResolveOAuthWrite prepares an oauth block that a write door (REST PATCH,
// MCP upstream_servers update/patch) received to REPLACE the stored block:
// masks echoed from a read are reverted to the stored values, then the block
// is validated as on create. Validation errors quote field values, and a
// restored value is one the read door withheld (a hand-edited redirect_uri
// with a token in its query is tolerated on load but refused here), so a
// refusal is explained from the block with the restored values cleared: its
// message can quote only what the caller sent.
func ResolveOAuthWrite(incoming, stored *config.OAuthConfig) error {
	sent := *incoming
	if err := UnmaskLiveOAuth(incoming, stored); err != nil {
		return err
	}
	validate := func(o *config.OAuthConfig) error {
		if err := o.Validate(); err != nil {
			return err
		}
		return o.ValidateRefreshReplay()
	}
	err := validate(incoming)
	if err == nil {
		return nil
	}
	cleared, names := ClearRestoredOAuthValues(&sent, incoming)
	if len(names) == 0 {
		return err
	}
	if cerr := validate(cleared); cerr != nil {
		return cerr
	}
	if len(names) == 1 {
		return fmt.Errorf("the stored value of %s is not valid; it is masked on read, so send a new value instead of the mask", names[0])
	}
	return fmt.Errorf("at least one stored value among %s is not valid; they are masked on read, so send a new value for the invalid one instead of its mask",
		strings.Join(names, ", "))
}
