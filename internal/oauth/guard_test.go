package oauth

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sentRecorder is the inner transport: it counts what the guard let through.
type sentRecorder struct {
	calls int
	body  string
}

func (r *sentRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		r.body = string(b)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

const guardTokenURL = "https://as.example/token"

func guardSend(t *testing.T, sc *SendContext, target, body string, edit func(*http.Request)) (*sentRecorder, error) {
	t.Helper()
	ctx := context.Background()
	if sc != nil {
		ctx = WithSendContext(ctx, *sc)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if edit != nil {
		edit(req)
	}
	rec := &sentRecorder{}
	resp, err := GuardedTransport(rec).RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		var refused *SendRefusedError
		require.ErrorAs(t, err, &refused)
		assert.Zero(t, rec.calls, "a refused request never reaches the network")
		assert.NotContains(t, err.Error(), "s3cr3t")
	}
	return rec, err
}

func refreshContext() *SendContext {
	return &SendContext{Op: SendRefresh, Endpoint: guardTokenURL, Credentials: []SentCredential{
		{"client_id", "cid"}, {"client_secret", "s3cr3t"}, {"refresh_token", "rt"},
	}}
}

func TestGuard_Send(t *testing.T) {
	const form = "grant_type=refresh_token&client_id=cid&client_secret=s3cr3t&refresh_token=rt&resource=https%3A%2F%2Fm"
	basic := func(id, secret string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret)) }
	}
	for name, tc := range map[string]struct {
		sc     *SendContext
		url    string
		body   string
		edit   func(*http.Request)
		reason string // "" = sent
	}{
		"listed credentials":     {sc: refreshContext(), body: form},
		"basic authentication":   {sc: refreshContext(), body: "refresh_token=rt", edit: basic("cid", "s3cr3t")},
		"no mark":                {body: form, reason: "not marked"},
		"unknown operation":      {sc: &SendContext{Op: "other", Endpoint: guardTokenURL}, body: form, reason: "not marked"},
		"another endpoint":       {sc: refreshContext(), url: "https://evil.example/token", body: form, reason: "endpoint"},
		"another path":           {sc: refreshContext(), url: guardTokenURL + "/", body: form, reason: "endpoint"},
		"no endpoint":            {sc: &SendContext{Op: SendRefresh}, body: form, reason: "endpoint"},
		"added query":            {sc: refreshContext(), url: guardTokenURL + "?x=1", body: form, reason: "endpoint"},
		"another client id":      {sc: refreshContext(), body: "client_id=other&refresh_token=rt", reason: "client_id"},
		"another secret":         {sc: refreshContext(), body: "client_id=cid&client_secret=b", reason: "client_secret"},
		"another refresh token":  {sc: refreshContext(), body: "client_id=cid&refresh_token=b", reason: "refresh_token"},
		"unlisted code":          {sc: refreshContext(), body: form + "&code=c", reason: "code"},
		"unlisted verifier":      {sc: refreshContext(), body: form + "&code_verifier=c", reason: "code_verifier"},
		"unlisted api key":       {sc: refreshContext(), body: form + "&api_key=c", reason: "api_key"},
		"other spelling":         {sc: refreshContext(), body: form + "&Client-Secret=b", reason: "Client-Secret"},
		"repeated credential":    {sc: refreshContext(), body: form + "&refresh_token=rt", reason: "refresh_token"},
		"another basic id":       {sc: refreshContext(), body: "refresh_token=rt", edit: basic("other", "s3cr3t"), reason: "Authorization"},
		"another basic secret":   {sc: refreshContext(), body: "refresh_token=rt", edit: basic("cid", "b"), reason: "Authorization"},
		"bearer on a token send": {sc: refreshContext(), body: form, edit: func(r *http.Request) { r.Header.Set("Authorization", "Bearer s3cr3t") }, reason: "Authorization"},
		"second authorization": {sc: refreshContext(), body: "refresh_token=rt", edit: func(r *http.Request) {
			r.SetBasicAuth("cid", "s3cr3t")
			r.Header.Add("Authorization", "Bearer x")
		}, reason: "Authorization"},
		"other case authorization": {sc: refreshContext(), body: "refresh_token=rt", edit: func(r *http.Request) {
			r.SetBasicAuth("cid", "s3cr3t")
			r.Header["authorization"] = []string{"Bearer x"}
		}, reason: "Authorization"},
		"not a form":             {sc: refreshContext(), body: "{}", edit: func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }, reason: "form"},
		"broken form":            {sc: refreshContext(), body: "client_id=%zz", reason: "form"},
		"registration":           {sc: &SendContext{Op: SendRegister, Endpoint: "https://as.example/register"}, url: "https://as.example/register", body: `{"client_name":"x"}`},
		"registration with auth": {sc: &SendContext{Op: SendRegister, Endpoint: "https://as.example/register"}, url: "https://as.example/register", body: `{}`, edit: basic("cid", "s3cr3t"), reason: "Authorization"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.url == "" {
				tc.url = guardTokenURL
			}
			rec, err := guardSend(t, tc.sc, tc.url, tc.body, tc.edit)
			if tc.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, 1, rec.calls)
				assert.Equal(t, tc.body, rec.body, "the body is sent unchanged")
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.reason)
		})
	}
}

// Plan D0 rule 6: a published token endpoint cannot bring its own client id or
// credential in the query, even though the URL is the published one.
func TestGuard_TokenEndpointWithClientIDQuery_Refused(t *testing.T) {
	for _, query := range []string{"client_id=evil", "Client-ID=evil", "client_secret=s3cr3t", "code=c", "api_key=k"} {
		sc := refreshContext()
		sc.Endpoint = guardTokenURL + "?" + query
		_, err := guardSend(t, sc, sc.Endpoint, "client_id=cid&refresh_token=rt", nil)
		require.Error(t, err, query)
		assert.Contains(t, err.Error(), "query")
	}
	sc := refreshContext()
	sc.Endpoint = guardTokenURL + "?tenant=a"
	_, err := guardSend(t, sc, sc.Endpoint, "client_id=cid&refresh_token=rt", nil)
	assert.NoError(t, err, "a query without credentials stays usable")
}

// The mark is taken before the library builds the request. What changed in
// between is caught at the last hop.
func TestGuard_MetadataOrRegistrationChangedBeforeTransport(t *testing.T) {
	_, err := guardSend(t, refreshContext(), "https://as-b.example/token", "client_id=cid&refresh_token=rt", nil)
	require.Error(t, err)
	_, err = guardSend(t, refreshContext(), guardTokenURL, "client_id=registered-meanwhile&refresh_token=rt", nil)
	require.Error(t, err)
}

// A GET carries no credential: metadata is fetched without a mark.
func TestGuard_GetPasses(t *testing.T) {
	rec := &sentRecorder{}
	req, err := http.NewRequest(http.MethodGet, "https://as.example/.well-known/x", http.NoBody)
	require.NoError(t, err)
	resp, err := GuardedTransport(rec).RoundTrip(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 1, rec.calls)
}

func TestClassifyParam(t *testing.T) {
	for key, want := range map[string]ParamClass{
		"code": ParamFlowOwned, "Code-Verifier": ParamFlowOwned, "redirect_uri": ParamFlowOwned, "access_token": ParamFlowOwned, "scope": ParamFlowOwned,
		"client_id": ParamClientID, "ClientId": ParamClientID,
		"client_assertion_type": ParamAssertionType,
		"client_secret":         ParamCredential, "client_assertion": ParamCredential, "assertion": ParamCredential,
		"password": ParamCredential, "api_key": ParamCredential, "authToken": ParamCredential, "X-Amz-Signature": ParamCredential,
		"resource": ParamPlain, "audience": ParamPlain, "prompt": ParamPlain,
	} {
		assert.Equal(t, want, ClassifyParam(key), key)
	}
}

const guardAuthzURL = "https://as.example/authorize"

func TestAuthorizationURL_Accepted(t *testing.T) {
	assert.NoError(t, CheckAuthorizationURL(guardAuthzURL+"?response_type=code&client_id=cid&state=s&redirect_uri=u&code_challenge=c&code_challenge_method=S256&scope=a&resource=r", guardAuthzURL, "cid"))
	assert.NoError(t, CheckAuthorizationURL(guardAuthzURL+"?p=policy&client_id=cid", guardAuthzURL+"?p=policy", "cid"))
}

func TestAuthorizationURL_EndpointOrClientIDDiffersFromCapture_Refused(t *testing.T) {
	for name, u := range map[string]string{
		"host":               "https://evil.example/authorize?client_id=cid",
		"path":               "https://as.example/authorize2?client_id=cid",
		"scheme":             "http://as.example/authorize?client_id=cid",
		"escaped path":       "https://as.example/%61uthorize?client_id=cid",
		"user info":          "https://user@as.example/authorize?client_id=cid",
		"client id":          guardAuthzURL + "?client_id=other",
		"no client id":       guardAuthzURL + "?state=s",
		"repeated client id": guardAuthzURL + "?client_id=cid&client_id=other",
		"aliased client id":  guardAuthzURL + "?client_id=cid&clientId=other",
		"unparsable":         "https://as.example/authorize?client_id=%zz",
	} {
		assert.Error(t, CheckAuthorizationURL(u, guardAuthzURL, "cid"), name)
	}
	assert.Error(t, CheckAuthorizationURL(guardAuthzURL+"?client_id=cid", "", "cid"), "no captured endpoint")
}

func TestAuthorizationURL_EndpointQueryCarriesClientSecret_Refused(t *testing.T) {
	for _, q := range []string{"client_secret=s3cr3t", "Client_Secret=s3cr3t", "client_assertion=s3cr3t", "X-Amz-Signature=s3cr3t", "code=c", "refresh_token=s3cr3t", "state=a&state=b"} {
		err := CheckAuthorizationURL(guardAuthzURL+"?"+q+"&client_id=cid", guardAuthzURL+"?"+q, "cid")
		require.Error(t, err, q)
		assert.NotContains(t, err.Error(), "s3cr3t")
	}
}
