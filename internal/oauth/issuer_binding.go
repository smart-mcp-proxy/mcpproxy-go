package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/mark3labs/mcp-go/client"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

// Spec 135 plan D4 (FR-009, FR-011, FR-013): a stored grant is used only with
// the authorization server it was issued by.

// Binding is what a row used with this snapshot is bound to.
//
// With both endpoints set by the operator it is the synthetic issuer whether
// or not a document could be fetched: the operator chose where credentials go,
// and an outage of the metadata URL must not look like a change of server.
func (s *Snapshot) Binding() storage.OAuthIssuerBinding {
	if s.pinned || s.Expected.Source == IssuerSourceSynthetic {
		origin := ""
		if u, err := url.Parse(s.AuthorizationEndpoint); err == nil && u.Scheme != "" && u.Host != "" {
			origin = u.Scheme + "://" + u.Host
		}
		return storage.OAuthIssuerBinding{Issuer: origin, Target: origin, Source: string(IssuerSourceSynthetic)}
	}
	target := s.target
	if target == "" {
		target = s.Expected.Issuer
	}
	return storage.OAuthIssuerBinding{Issuer: s.Expected.Issuer, Target: target, Source: string(s.Expected.Source)}
}

// Provisional reports that discovery had no clear answer from every address it
// asked, so a difference from a stored binding may be an outage.
func (s *Snapshot) Provisional() bool { return s.provisional }

// ConfigBinding is the binding of the snapshot an OAuth config's handler uses,
// zero when it has none.
func ConfigBinding(cfg *client.OAuthConfig) storage.OAuthIssuerBinding {
	if s := ConfigSnapshot(cfg); s != nil {
		return s.Binding()
	}
	return storage.OAuthIssuerBinding{}
}

// BindingEqual reports whether a and b name the same authorization server. It
// decides whether a write replaces the old credentials. One trailing slash is
// ignored, as in the metadata check.
func BindingEqual(a, b storage.OAuthIssuerBinding) bool { return BindingMatches(a, b, false) }

// BindingMatches reports whether credentials bound to stored may be sent to
// cur. The discovery target and the source class (default endpoints, or any
// other source) always count; the declared issuer does unless
// oauth.skip_issuer_validation is on.
func BindingMatches(stored, cur storage.OAuthIssuerBinding, skip bool) bool {
	same := func(x, y string) bool { return strings.TrimSuffix(x, "/") == strings.TrimSuffix(y, "/") }
	sameTarget := same
	if configured := string(IssuerSourceConfigured); stored.Source == configured || cur.Source == configured {
		sameTarget = func(x, y string) bool { return x == y } // an address the operator typed
	}
	fallback := string(IssuerSourceFallback)
	return (stored.Source == fallback) == (cur.Source == fallback) &&
		sameTarget(stored.Target, cur.Target) &&
		(skip || same(stored.Issuer, cur.Issuer))
}

// BoundElsewhere reports whether rec's credentials belong to another
// authorization server than cur, or cannot be attributed to one. A legacy
// unbound record, or an unknown cur, is not elsewhere.
func BoundElsewhere(rec *storage.OAuthTokenRecord, cur storage.OAuthIssuerBinding) bool {
	if rec == nil || cur.IsZero() {
		return false
	}
	stored, err := rec.IssuerBinding()
	return err != nil || (!stored.IsZero() && !BindingEqual(stored, cur))
}

// ConfigRegistrationElsewhere reports whether the client registration cfg was
// built with was stored for another authorization server than cur. That is
// known only now when the metadata was unavailable at the time. now is the
// stored row as it is at present, nil when it cannot be read: a registration
// that was unbound when cfg was built may have been bound since.
func ConfigRegistrationElsewhere(cfg *client.OAuthConfig, now *storage.OAuthTokenRecord, cur storage.OAuthIssuerBinding) bool {
	if cfg == nil || cfg.HTTPClient == nil {
		return false
	}
	w, ok := cfg.HTTPClient.Transport.(*OAuthTransportWrapper)
	if !ok || w.registration == nil {
		return false
	}
	same := now != nil && now.ClientID == w.registration.ClientID && now.ClientSecret == w.registration.ClientSecret
	return BoundElsewhere(w.registration, cur) || (same && BoundElsewhere(now, cur))
}

// IssuerChangedError refuses to send a credential to an authorization server
// it was not issued by (MCPX_OAUTH_ISSUER_CHANGED). It shows issuers as
// origins only.
type IssuerChangedError struct {
	From, To string
	// ConfiguredSecret: the refused request would also have carried a
	// configured client credential, which a new sign-in does not replace.
	ConfiguredSecret bool
}

func newIssuerChangedError(stored, cur storage.OAuthIssuerBinding, configuredSecret bool) *IssuerChangedError {
	return &IssuerChangedError{From: issuerOriginOrUnknown(stored.Issuer), To: issuerOriginOrUnknown(cur.Issuer), ConfiguredSecret: configuredSecret}
}

func (e *IssuerChangedError) Error() string {
	where := e.From + " → " + e.To
	if e.From == e.To {
		where = "another issuer or metadata address on " + e.To
	}
	msg := fmt.Sprintf("%s (%s). ", diagnostics.OAuthIssuerChangedText, where)
	if e.ConfiguredSecret {
		return msg + "The configured client credentials belong to the old one. Update them for the new server, or revert the upstream. If they are right for the new one, remove the server and add it again."
	}
	return msg + "Sign in again to use it."
}

// Code makes the refusal classify as MCPX_OAUTH_ISSUER_CHANGED.
func (e *IssuerChangedError) Code() diagnostics.Code { return diagnostics.OAuthIssuerChanged }

func asIssuerChanged(err error) *IssuerChangedError {
	var changed *IssuerChangedError
	if errors.As(err, &changed) {
		return changed
	}
	return nil
}

// IssuerCheck is what a stored row is checked against before use.
type IssuerCheck struct {
	Current     storage.OAuthIssuerBinding
	Provisional bool // see Snapshot.Provisional
	Skip        bool // oauth.skip_issuer_validation
	// Secrets are the configured client credentials (ConfiguredClientSecrets).
	// A refusal then asks for other ones, and the first use of an unbound row
	// records them too.
	Secrets storage.OAuthStaticSecrets
	// TokenEndpointConfigured: oauth.token_endpoint is set, so where the
	// secrets go does not follow from the issuer.
	TokenEndpointConfigured bool
}

// EnsureBound decides whether the credentials in rec may be sent to
// c.Current. Call it before every send. An unbound row is bound first, and the
// write is committed before this returns (FR-011); *rec then holds the
// committed row, so the caller's own write does not look like someone else's.
// A lost commit is settled against the row that won.
//
// Every error means that nothing was sent: *IssuerChangedError for another
// server, a terminal failure for a row that needs a new sign-in, and a passing
// one otherwise.
func EnsureBound(db *storage.BoltDB, serverKey, server string, cb commitview.CredentialBinding, rec *storage.OAuthTokenRecord, c IssuerCheck) error {
	if c.Current.Issuer == "" || c.Current.Target == "" || c.Current.Source == "" {
		return MarkRefreshNotSent(fmt.Errorf("the authorization server of %s is not known", server))
	}
	for range 3 {
		stored, err := rec.IssuerBinding()
		if err != nil {
			return errIncompleteBinding()
		}
		if !stored.IsZero() {
			switch {
			case BindingMatches(stored, c.Current, c.Skip):
				return nil
			case c.Provisional:
				return MarkRefreshNotSent(unconfirmedError(server))
			default:
				return MarkRefreshNotSent(newIssuerChangedError(stored, c.Current, len(c.Secrets.Values) > 0))
			}
		}
		_, err = db.BindOAuthIssuer(serverKey, server, cb, rec.Revision, c.Current, c.Secrets)
		switch {
		case errors.Is(err, tokenseal.ErrPlaintextTooLarge):
			return unusableSignIn("it is too large to be stored with its authorization server")
		case errors.Is(err, storage.ErrOAuthIssuerBindingPartial):
			return errIncompleteBinding()
		case err != nil:
			return MarkRefreshNotSent(storedRowError(server, err))
		}
		now, err := db.GetOAuthTokenBound(serverKey, cb)
		if err != nil {
			return MarkRefreshNotSent(storedRowError(server, err))
		}
		if now.RefreshToken != rec.RefreshToken || now.ClientID != rec.ClientID {
			return MarkRefreshNotSent(fmt.Errorf("the stored sign-in of %s was replaced", server))
		}
		*rec = *now
	}
	return MarkRefreshNotSent(fmt.Errorf("the stored sign-in of %s keeps changing", server))
}

// EnsureSecretsBound decides whether the configured client secrets in c may be
// sent to c.Current (FR-012). They belong to the server they were first used
// with, whatever happened to the sign-in since, and a new sign-in does not
// change that. record is for the caller that is about to send them: a secret
// with no server yet is then bound to c.Current, before this returns. Every
// error means that nothing was sent.
func EnsureSecretsBound(db *storage.BoltDB, serverKey, server string, cb commitview.CredentialBinding, c IssuerCheck, record bool) error {
	if len(c.Secrets.Values) == 0 {
		return nil
	}
	if c.Current.Issuer == "" || c.Current.Target == "" || c.Current.Source == "" {
		return MarkRefreshNotSent(fmt.Errorf("the authorization server of %s is not known", server))
	}
	check := func(bound []storage.OAuthSecretIssuer, err error) error {
		if err != nil {
			return MarkRefreshNotSent(storedRowError(server, err))
		}
		for _, b := range bound {
			switch {
			case b.IsZero():
			case !BindingMatches(b.OAuthIssuerBinding, c.Current, c.Skip):
				if c.Provisional {
					return MarkRefreshNotSent(unconfirmedError(server))
				}
				return MarkRefreshNotSent(newIssuerChangedError(b.OAuthIssuerBinding, c.Current, true))
			case c.TokenEndpointConfigured && b.TokenOrigin != c.Secrets.TokenOrigin:
				return MarkRefreshNotSent(newIssuerChangedError(
					storage.OAuthIssuerBinding{Issuer: b.TokenOrigin}, storage.OAuthIssuerBinding{Issuer: c.Secrets.TokenOrigin}, true))
			}
		}
		return nil
	}
	bound, recorded, err := db.OAuthStaticSecretIssuers(serverKey, server, cb, c.Secrets)
	if err = check(bound, err); err != nil || recorded || !record {
		return err
	}
	return check(db.BindOAuthStaticSecrets(serverKey, server, cb, c.Secrets, c.Current))
}

// EndpointOrigin is the scheme and host of an endpoint URL, "" when it has none.
func EndpointOrigin(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func unconfirmedError(server string) error {
	return fmt.Errorf("the OAuth metadata of %s is not fully available, so its authorization server could not be confirmed", server)
}

// ConfiguredClientSecrets lists the configured credentials that a token request
// of this server carries: oauth.client_secret when the configured client is in
// use, and the credentials in oauth.extra_params, one of which may replace it.
func ConfiguredClientSecrets(o *config.OAuthConfig) []string {
	if o == nil {
		return nil
	}
	var out []string
	_, replaced := o.ExtraParams["client_secret"] // set in the form by name
	if o.ClientID != "" && o.ClientSecret != "" && !replaced {
		out = append(out, o.ClientSecret)
	}
	for k, v := range o.ExtraParams {
		if v != "" && ClassifyParam(k) == ParamCredential {
			out = append(out, v)
		}
	}
	return out
}

// SignInRefused returns what is wrong with the stored sign-in when err, from
// EnsureBound or AccessTokenAllowed, is a refusal that only a new sign-in, a
// configuration change or the return of the old server ends. nil otherwise.
func SignInRefused(err error) error {
	if changed := asIssuerChanged(err); changed != nil {
		return changed
	}
	var failed *RefreshFailure
	if errors.As(err, &failed) && failed.Class.IsTerminal() {
		return failed
	}
	return nil
}

// AccessTokenAllowed is EnsureBound for handing out rec's access token, which
// goes to the MCP server and not to the authorization server. Metadata that is
// unavailable (zero c.Current) or only partly available is therefore no reason to stop a working token, and not
// good enough to bind an unbound row to for the long run.
func AccessTokenAllowed(db *storage.BoltDB, serverKey, server string, cb commitview.CredentialBinding, rec *storage.OAuthTokenRecord, c IssuerCheck) error {
	stored, err := rec.IssuerBinding()
	if err != nil {
		return errIncompleteBinding()
	}
	if c.Current.IsZero() || (c.Provisional && (stored.IsZero() || !BindingMatches(stored, c.Current, c.Skip))) {
		return nil
	}
	return EnsureBound(db, serverKey, server, cb, rec, c)
}

func storedRowError(server string, err error) error {
	if IsTokenUndecryptable(err) {
		return TokenUndecryptableError(server, err)
	}
	return fmt.Errorf("failed to record the authorization server of %s: %w", server, err)
}

// unusableSignInError: the stored sign-in cannot be tied to an authorization
// server, so none of it is used.
type unusableSignInError struct{ reason string }

func (e *unusableSignInError) Error() string {
	return "the stored sign-in cannot be used: " + e.reason + "; re-authentication required"
}

func isUnusableSignIn(err error) bool {
	var unusable *unusableSignInError
	return errors.As(err, &unusable)
}

func unusableSignIn(reason string) error {
	return MarkRefreshNotSent(&RefreshFailure{Class: RefreshClassTerminalOther, Err: &unusableSignInError{reason: reason}})
}

func errIncompleteBinding() error {
	return unusableSignIn("its authorization server is recorded incompletely")
}

type loginIssuer struct {
	binding   storage.OAuthIssuerBinding
	protected bool
}

type loginIssuerKey struct{}

// WithLoginIssuer marks ctx as a login's code exchange with the authorization
// server b: the token SaveToken persists under it is stored bound to b.
// protected is the login's IssuerDecision.Protected.
func WithLoginIssuer(ctx context.Context, b storage.OAuthIssuerBinding, protected bool) context.Context {
	return context.WithValue(ctx, loginIssuerKey{}, loginIssuer{binding: b, protected: protected})
}

// applyLoginIssuer records the login's authorization server on rec. keepsClient
// says that the login stores no client registration of its own: one that
// belongs to another server is dropped rather than relabelled.
func applyLoginIssuer(ctx context.Context, rec *storage.OAuthTokenRecord, keepsClient bool) {
	login, ok := ctx.Value(loginIssuerKey{}).(loginIssuer)
	if !ok {
		if !keepsClient {
			rec.ClearIssuerBinding()
		}
		return
	}
	if keepsClient && BoundElsewhere(rec, login.binding) {
		rec.ClientID, rec.ClientSecret = "", ""
	}
	rec.Issuer, rec.DiscoveryTarget, rec.IssuerSource = login.binding.Issuer, login.binding.Target, login.binding.Source
	rec.MixUpProtected = login.protected && !login.binding.IsZero()
}
