package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Issue #1158, review round 2, finding B1.
//
// The OAuth CALLBACK handler logged, at Info, on every single login:
//
//	zap.String("query", r.URL.RawQuery)   // the whole callback query
//	zap.String("code", params["code"])    // the authorization code itself
//
// The authorization code is a single-use credential: presented at the token
// endpoint with the PKCE verifier it yields an access token. It landed in
// ~/.mcpproxy/logs/main.log — a file that outlives the process, is readable by
// anything with disk access, and is served over REST for stdio servers — on
// every OAuth login, with no debug flag involved.
//
// The oracle is the one this issue keeps needing: no RUN of the secret's bytes
// may appear anywhere in the rendered line. A whole-string containment check
// passes against a half-mask.
func assertNoRun(t *testing.T, rendered, secret string, minRun int) {
	t.Helper()
	for i := 0; i+minRun <= len(secret); i++ {
		assert.NotContains(t, rendered, secret[i:i+minRun],
			"a %d-byte run of the credential survived into %q", minRun, rendered)
	}
}

// newObservedCallbackServer builds a CallbackServer wired to an in-memory log
// sink, with one flow parked on `state` so the delivery path is exercised.
func newObservedCallbackServer(t *testing.T, state string) (*CallbackServer, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	cs := &CallbackServer{
		ServerName: "alpha",
		logger:     zap.New(core),
		waiters:    make(map[string]chan CallbackResult),
	}
	if state != "" {
		cs.RegisterState(state)
	}
	return cs, logs
}

func renderedLines(logs *observer.ObservedLogs) string {
	var b strings.Builder
	for _, entry := range logs.All() {
		b.WriteString(entry.Message)
		for k, v := range entry.ContextMap() {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestCallbackHandlerNeverLogsTheAuthorizationCode(t *testing.T) {
	const code = "AUTHCODEwqYnFsUD0Rk4pQ3v7XcJ2m"
	const state = "STATENONCE9fbc41aa7d2e"

	cs, logs := newObservedCallbackServer(t, state)

	req := httptest.NewRequest(http.MethodGet, DefaultRedirectPath+
		"?code="+code+"&state="+state+"&scope=read%20write", nil)
	rec := httptest.NewRecorder()
	cs.handleCallback(rec, req)

	out := renderedLines(logs)
	require.NotEmpty(t, out, "the handler must still log — a fix that deletes the line is not the fix")

	assertNoRun(t, out, code, 6)
	assertNoRun(t, out, state, 6)

	// The diagnostics the lines exist for must survive.
	assert.Contains(t, out, "code_present=true",
		"an operator still needs to know whether the provider returned a code at all")
	assert.Contains(t, out, "scope=read write",
		"non-credential callback parameters must stay readable")
	assert.Contains(t, out, StateFingerprint(state),
		"the state fingerprint is what correlates the callback with the flow that minted it")
}

// A callback that carries no code (the provider reported an error instead) must
// still be diagnosable, and the provider's own free text must be scrubbed.
func TestCallbackHandlerScrubsProviderErrorText(t *testing.T) {
	cs, logs := newObservedCallbackServer(t, "S-unknown-flow")

	req := httptest.NewRequest(http.MethodGet, DefaultRedirectPath+
		"?error=invalid_request&error_description=bad+redirect+for+token%3Dghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789&state=S-unknown-flow", nil)
	rec := httptest.NewRecorder()
	cs.handleCallback(rec, req)

	out := renderedLines(logs)
	assert.NotContains(t, out, "ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789",
		"provider-authored error text is upstream free text and gets the free-text rule")
	assert.Contains(t, out, "invalid_request",
		"the provider's error CODE is the diagnostic and must survive")
}

// The unknown-state path builds an operator-visible error message. It quoted
// the raw state, and that message is stored and surfaced by
// RecordOAuthFailure.
func TestUnknownStateCallbackMessageCarriesNoNonce(t *testing.T) {
	const state = "STATENONCEbb17c9d4ef05"
	cs, logs := newObservedCallbackServer(t, "") // nobody waiting

	req := httptest.NewRequest(http.MethodGet, DefaultRedirectPath+"?code=X&state="+state, nil)
	rec := httptest.NewRecorder()
	cs.handleCallback(rec, req)

	out := renderedLines(logs)
	assertNoRun(t, out, state, 6)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestLogSafeCallbackQuery(t *testing.T) {
	const code = "AUTHCODEqq81mVzZlPd0"
	got := LogSafeCallbackQuery("code=" + code + "&state=abc123def456&scope=read&error_description=nope")

	assertNoRun(t, got, code, 6)
	assert.Contains(t, got, "scope=read", "a benign parameter stays readable")
	assert.Contains(t, got, "code=", "the parameter NAME survives; only the value goes")
	assert.NotContains(t, got, "state=abc123def456")

	// A query mcpproxy cannot parse still must not be published verbatim.
	assert.NotContains(t, LogSafeCallbackQuery("%zz&access_token=ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789"),
		"ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789")

	assert.Equal(t, "", LogSafeCallbackQuery(""))
}

func TestStateFingerprintCorrelatesWithoutDisclosing(t *testing.T) {
	const state = "STATENONCE-3f7a91cc"
	fp := StateFingerprint(state)

	assertNoRun(t, fp, state, 4)
	assert.Equal(t, fp, StateFingerprint(state), "the same flow must render the same handle on every line")
	assert.NotEqual(t, fp, StateFingerprint(state+"x"), "two live flows must stay distinguishable")
	assert.Equal(t, "(none)", StateFingerprint(""))
}

// Issue #2410: a request value shaped like one of our config references is not
// a reference. In a configured URL it still is.
func TestRequestValuesShapedLikeConfigReferencesAreMasked(t *testing.T) {
	const value = "${env:AUTHCODEqq81mVzZlPd0}"
	query := "code=" + url.QueryEscape(value)

	assert.NotContains(t, callbackParamField("code", value), "AUTHCODE")
	assert.NotContains(t, LogSafeCallbackQuery(query), "AUTHCODE")
	assert.NotContains(t, LogSafeQueryString(query), "AUTHCODE")
	assert.Equal(t, "https://example.com/mcp?code="+value, RedactURLQueryParams("https://example.com/mcp?code="+value))
}

func TestRedactSubmittedCode(t *testing.T) {
	const code = "4/0Aean+S0echoed"
	cause := errors.New("cause")

	for name, echoed := range map[string]string{
		"plain":        code,
		"form-encoded": url.QueryEscape(code),
		"JSON-escaped": `4\/0Aean+S0echoed`,
	} {
		t.Run(name, func(t *testing.T) {
			err := RedactSubmittedCode(fmt.Errorf("invalid_grant: bad code %s: %w", echoed, cause), code)
			assert.Equal(t, "invalid_grant: bad code "+redactedMarker+": cause", err.Error())
			assert.ErrorIs(t, err, cause)
		})
	}

	assert.Same(t, cause, RedactSubmittedCode(cause, code), "nothing to remove")
	assert.Same(t, cause, RedactSubmittedCode(cause, ""), "no code")
	assert.NoError(t, RedactSubmittedCode(nil, code))
}

// A provider that builds its error body with Go's default JSON encoder writes
// "<", ">" and "&" as \u003c, \u003e and \u0026.
func TestRedactSubmittedCode_HTMLEscapedJSON(t *testing.T) {
	const code = "ab<cd>ef&gh-echoed"
	body, err := json.Marshal(map[string]string{"error_description": "unknown code " + code})
	require.NoError(t, err)
	require.NotContains(t, string(body), code, "the fixture must carry the escaped spelling")

	got := RedactSubmittedCode(fmt.Errorf("token exchange failed (status 400): %s", body), code)
	assert.NotContains(t, got.Error(), "echoed")
	assert.Contains(t, got.Error(), redactedMarker)
}

// Issue #2413: a very short submitted code (e.g., "id") must not corrupt fixed
// identifiers or keywords such as "oauth.client_id" or "invalid_grant", while
// still redacting standalone occurrences of the code.
func TestRedactSubmittedCode_ShortCodeRespectsTokenBoundaries(t *testing.T) {
	err := errors.New("invalid_grant: bad code id (check oauth.client_id and code=id)")
	got := RedactSubmittedCode(err, "id")
	assert.Equal(t,
		"invalid_grant: bad code "+redactedMarker+" (check oauth.client_id and code="+redactedMarker+")",
		got.Error(),
	)
}

// Issue #2413: when a callback query has invalid percent-encoding in another
// parameter, a percent-encoded "code" key (e.g., "%63ode=...") must still be
// masked.
func TestLogSafeCallbackQuery_MalformedQueryWithPercentEncodedCodeKey(t *testing.T) {
	const code = "AUTHCODEqq81mVzZlPd0"
	got := LogSafeCallbackQuery("%63ode=" + code + "&bad=%ZZ&scope=read")
	assertNoRun(t, got, code, 6)
	assert.Contains(t, got, "scope=read")
	assert.Contains(t, got, "scope=read")
}

func TestLogSafeCallbackQuery_MalformedNeverMasksLessThanMain(t *testing.T) {
	cases := []struct {
		name     string
		rawQuery string
		leaked   []string
	}{
		{
			name:     "leading plus before code key",
			rawQuery: "+code=sample&bad=%ZZ",
			leaked:   []string{"sample"},
		},
		{
			name:     "prefixed callback_code key",
			rawQuery: "callback_code=sample&bad=%ZZ",
			leaked:   []string{"sample"},
		},
		{
			name:     "embedded code= in value",
			rawQuery: "url=note%20code=sample&bad=%ZZ",
			leaked:   []string{"sample"},
		},
		{
			name:     "semicolon inside code value",
			rawQuery: "code=part;tail",
			leaked:   []string{"part", "tail"},
		},
		{
			name:     "percent-encoded code key alongside bad escape",
			rawQuery: "%63ode=sample&bad=%ZZ",
			leaked:   []string{"sample"},
		},
		{
			name:     "percent-encoded sig key alongside bad escape",
			rawQuery: "%73ig=my%2Dsecret&bad=%ZZ",
			leaked:   []string{"my-secret", "my%2Dsecret"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LogSafeCallbackQuery(tc.rawQuery)
			for _, secret := range tc.leaked {
				if strings.Contains(got, secret) {
					t.Errorf("LogSafeCallbackQuery(%q) = %q, leaked %q", tc.rawQuery, got, secret)
				}
			}
		})
	}
}

func TestRedactSubmittedCode_ShortCodeInsideUnknownTokens(t *testing.T) {
	cases := []struct {
		name       string
		msg        string
		code       string
		wantAbsent string
		wantKeep   []string
	}{
		{
			name:       "short code inside prefixed token",
			msg:        "rejected authorization code prefix_z9",
			code:       "z9",
			wantAbsent: "z9",
			wantKeep:   []string{"prefix_"},
		},
		{
			name:       "repeated short code token",
			msg:        "rejected z9z9",
			code:       "z9",
			wantAbsent: "z9",
		},
		{
			name:       "percent-wrapped short code",
			msg:        "rejected %20z9%20",
			code:       "z9",
			wantAbsent: "z9",
		},
		{
			name:       "protected OAuth keywords kept while standalone short code masked",
			msg:        "invalid_grant: client_id rejected code id",
			code:       "id",
			wantKeep:   []string{"invalid_grant", "client_id", "***REDACTED***"},
		},
		{
			name:       "long repeated short code token masked linearly",
			msg:        "rejected " + strings.Repeat("z9", 5000),
			code:       "z9",
			wantAbsent: "z9",
			wantKeep:   []string{"rejected ***REDACTED***"},
		},
		{
			name:     "match crossing cached token boundary is not skipped",
			msg:      "rejected code_verİfierİ",
			code:     "rİ",
			wantKeep: []string{"code_verİfie***REDACTED***"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSubmittedCode(errors.New(tc.msg), tc.code).Error()
			if tc.wantAbsent != "" && strings.Contains(got, tc.wantAbsent) {
				t.Errorf("RedactSubmittedCode(%q, %q) = %q, leaked %q", tc.msg, tc.code, got, tc.wantAbsent)
			}
			for _, keep := range tc.wantKeep {
				if !strings.Contains(got, keep) {
					t.Errorf("RedactSubmittedCode(%q, %q) = %q, missing %q", tc.msg, tc.code, got, keep)
				}
			}
		})
	}
}
