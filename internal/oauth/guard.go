package oauth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// SendOp names the request a credential is released for.
type SendOp string

const (
	SendExchange SendOp = "code exchange"
	SendRefresh  SendOp = "token refresh"
	SendRegister SendOp = "client registration"
)

// SentCredential is one credential a marked request may carry.
type SentCredential struct{ Name, Value string }

// SendContext is what the code that starts a credential-bearing request
// decided: the operation, the endpoint it is for, and every credential it may
// carry (Spec 135 plan D0). GuardedTransport holds the request to it.
type SendContext struct {
	Op          SendOp
	Endpoint    string
	Credentials []SentCredential
}

type sendContextKey struct{}

// WithSendContext marks the POST that will be made under ctx.
func WithSendContext(ctx context.Context, sc SendContext) context.Context {
	return context.WithValue(ctx, sendContextKey{}, sc)
}

// WithTokenSend marks a token request of one client: its id and secret, and
// more.
func WithTokenSend(ctx context.Context, op SendOp, endpoint, clientID, clientSecret string, more ...SentCredential) context.Context {
	return WithSendContext(ctx, SendContext{Op: op, Endpoint: endpoint, Credentials: append([]SentCredential{
		{"client_id", clientID}, {"client_secret", clientSecret},
	}, more...)})
}

// isRegistration reports whether ctx marks a client registration.
func isRegistration(ctx context.Context) bool {
	sc, _ := ctx.Value(sendContextKey{}).(SendContext)
	return sc.Op == SendRegister
}

// SendRefusedError: the request was not sent. It names parameters, never values.
type SendRefusedError struct {
	Op     SendOp
	Reason string
}

func (e *SendRefusedError) Error() string {
	op := string(e.Op)
	if op == "" {
		op = "OAuth request"
	}
	return fmt.Sprintf("%s not sent: %s", op, e.Reason)
}

// ParamClass is the FR-010b class of an OAuth parameter name.
type ParamClass int

const (
	ParamPlain         ParamClass = iota
	ParamFlowOwned                // set by the flow or the stored grant
	ParamClientID                 // public, one per request
	ParamAssertionType            // public, token requests only
	ParamCredential               // client authentication, token requests only
)

var paramClasses = map[string]ParamClass{
	"code": ParamFlowOwned, "codeverifier": ParamFlowOwned, "codechallenge": ParamFlowOwned, "codechallengemethod": ParamFlowOwned,
	"refreshtoken": ParamFlowOwned, "accesstoken": ParamFlowOwned, "idtoken": ParamFlowOwned,
	"state": ParamFlowOwned, "redirecturi": ParamFlowOwned, "granttype": ParamFlowOwned, "responsetype": ParamFlowOwned, "scope": ParamFlowOwned,
	"clientid":            ParamClientID,
	"clientassertiontype": ParamAssertionType,
	"clientsecret":        ParamCredential, "clientassertion": ParamCredential, "assertion": ParamCredential,
}

// ClassifyParam matches name without regard to case, '-' and '_'.
func ClassifyParam(name string) ParamClass {
	if c, ok := paramClasses[normalizeParamName(name)]; ok {
		return c
	}
	if isSensitiveQueryParam(name) {
		return ParamCredential
	}
	return ParamPlain
}

// backChannelOnly: a flow-owned value that never belongs in a browser URL.
func backChannelOnly(name string) bool {
	switch normalizeParamName(name) {
	case "code", "codeverifier", "refreshtoken", "accesstoken", "idtoken":
		return true
	}
	return false
}

// releasesCredential: a token request parameter whose value must be listed.
func releasesCredential(name string) bool {
	c := ClassifyParam(name)
	return c == ParamClientID || c == ParamCredential || backChannelOnly(name)
}

// ExtraParamSentCredentials lists the oauth.extra_params that
// OAuthTransportWrapper adds to a token request and the guard checks.
func ExtraParamSentCredentials(params map[string]string) []SentCredential {
	var out []SentCredential
	for k, v := range params {
		if releasesCredential(k) {
			out = append(out, SentCredential{k, v})
		}
	}
	return out
}

// GuardedTransport is the last hop of every client that sends OAuth
// credentials. A POST is sent only when it is marked (WithSendContext), goes to
// exactly the marked endpoint, and carries only the marked credentials. It sees
// the final request, after the extra parameters were added.
func GuardedTransport(inner http.RoundTripper) http.RoundTripper {
	if inner == nil {
		inner = Env{}.transport()
	}
	return &guardedTransport{inner: inner}
}

type guardedTransport struct{ inner http.RoundTripper }

func (g *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost {
		return g.inner.RoundTrip(req)
	}
	sc, _ := req.Context().Value(sendContextKey{}).(SendContext)
	checked, reason := sc.check(req)
	if reason != "" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, &SendRefusedError{Op: sc.Op, Reason: reason}
	}
	return g.inner.RoundTrip(checked)
}

// maxGuardedFormBytes bounds the form the guard reads; ours are far smaller.
const maxGuardedFormBytes = 1 << 20

// check returns the request to send, or why it must not be sent.
func (sc SendContext) check(req *http.Request) (*http.Request, string) {
	switch sc.Op {
	case SendExchange, SendRefresh, SendRegister:
	default:
		return nil, "the request is not marked with what it is for"
	}
	want, err := url.Parse(sc.Endpoint)
	if sc.Endpoint == "" || err != nil || req.URL.String() != want.String() {
		return nil, "its URL is not the endpoint this sign-in uses"
	}
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return nil, "the query of the endpoint cannot be read"
	}
	for name := range query {
		if c := ClassifyParam(name); c == ParamFlowOwned || c == ParamClientID || c == ParamCredential {
			return nil, fmt.Sprintf("the query of the endpoint sets %q", name)
		}
	}

	if sc.Op == SendRegister {
		if authorizationValues(req.Header) > 0 {
			return nil, "it carries an unexpected Authorization header"
		}
		return req, ""
	}

	if n := authorizationValues(req.Header); n > 0 {
		id, secret, ok := req.BasicAuth()
		if ok {
			id, secret, ok = unescapeBasic(id, secret)
		}
		if !ok || n != 1 || !sc.lists("client_id", id) || !sc.lists("client_secret", secret) {
			return nil, "its Authorization header is not this client's"
		}
	}
	if mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" || req.Body == nil {
		return nil, "its body is not a form"
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxGuardedFormBytes+1))
	if err != nil || len(body) > maxGuardedFormBytes {
		return nil, "its form cannot be read"
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, "its form cannot be read"
	}
	for name, values := range form {
		if releasesCredential(name) && (len(values) != 1 || !sc.lists(name, values[0])) {
			return nil, fmt.Sprintf("its %q is not the one this request may carry", name)
		}
	}
	_ = req.Body.Close()
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	out.ContentLength = int64(len(body))
	return out, ""
}

// authorizationValues counts them under every spelling: net/http sends a key
// that is not in canonical form too.
func authorizationValues(h http.Header) int {
	n := 0
	for k, v := range h {
		if strings.EqualFold(k, "Authorization") {
			n += len(v)
		}
	}
	return n
}

func (sc SendContext) lists(name, value string) bool {
	n := normalizeParamName(name)
	for _, c := range sc.Credentials {
		if normalizeParamName(c.Name) == n && c.Value == value {
			return true
		}
	}
	return false
}

// unescapeBasic undoes the form encoding of RFC 6749 §2.3.1.
func unescapeBasic(id, secret string) (string, string, bool) {
	i, err1 := url.QueryUnescape(id)
	s, err2 := url.QueryUnescape(secret)
	return i, s, err1 == nil && err2 == nil
}

// CheckAuthorizationURL checks the final URL before the browser or the
// stale-client probe gets it: it is at the endpoint of this flow's metadata,
// for this flow's client, and carries nothing that belongs in a token request.
func CheckAuthorizationURL(authURL, endpoint, clientID string) error {
	refuse := func(reason string) error {
		return fmt.Errorf("the authorization URL was not used: %s", reason)
	}
	u, err := url.Parse(authURL)
	want, wantErr := url.Parse(endpoint)
	if err != nil || wantErr != nil || endpoint == "" ||
		u.Scheme != want.Scheme || !strings.EqualFold(u.Host, want.Host) || u.EscapedPath() != want.EscapedPath() || u.User != nil || want.User != nil {
		return refuse("it is not at the authorization endpoint this sign-in uses")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return refuse("its query cannot be read")
	}
	if ids := query["client_id"]; len(ids) != 1 || ids[0] != clientID {
		return refuse("its client_id is not this sign-in's")
	}
	for name, values := range query {
		switch c := ClassifyParam(name); {
		case c == ParamCredential, c == ParamAssertionType, backChannelOnly(name),
			c == ParamClientID && name != "client_id",
			c == ParamFlowOwned && len(values) != 1:
			return refuse(fmt.Sprintf("its query sets %q", name))
		}
	}
	return nil
}
