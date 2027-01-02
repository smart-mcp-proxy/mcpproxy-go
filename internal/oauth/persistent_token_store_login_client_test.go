package oauth

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A login's code exchange must store its token and the client registration it
// was issued to in ONE transaction. Before, SaveToken kept whatever client was
// stored, so a login whose save was delayed past another login's completion
// left its refresh token next to the other login's client_id.
func TestPersistentTokenStore_LoginSaveWritesTokenAndClientTogether(t *testing.T) {
	db := newTestBolt(t)
	const name, url = "login-pair", "https://login-pair.example.com/mcp"
	key := GenerateServerKey(name, url)
	store := NewPersistentTokenStore(name, url, db)
	tok := func(rt string) *client.Token {
		return &client.Token{AccessToken: "at-" + rt, RefreshToken: rt, TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	}
	assertPair := func(wantClient, wantSecret, wantRT string, wantPort int, wantRedirect string) {
		t.Helper()
		rec, err := db.GetOAuthToken(key)
		if err != nil {
			t.Fatal(err)
		}
		if rec.ClientID != wantClient || rec.ClientSecret != wantSecret || rec.RefreshToken != wantRT ||
			rec.CallbackPort != wantPort || rec.RedirectURI != wantRedirect {
			t.Fatalf("stored client=%q secret=%q rt=%q port=%d redirect=%q; want %q %q %q %d %q",
				rec.ClientID, rec.ClientSecret, rec.RefreshToken, rec.CallbackPort, rec.RedirectURI,
				wantClient, wantSecret, wantRT, wantPort, wantRedirect)
		}
	}

	// Login B completes first.
	ctxB := WithLoginClient(context.Background(), LoginClient{ClientID: "client-b", ClientSecret: "sec-b", CallbackPort: 2222, RedirectURI: "http://127.0.0.1:2222/cb"})
	if err := store.SaveToken(ctxB, tok("rt-b")); err != nil {
		t.Fatal(err)
	}
	assertPair("client-b", "sec-b", "rt-b", 2222, "http://127.0.0.1:2222/cb")

	// Login A's delayed save lands afterwards: its own client goes with it.
	ctxA := WithLoginClient(context.Background(), LoginClient{ClientID: "client-a", ClientSecret: "sec-a", CallbackPort: 1111, RedirectURI: "http://127.0.0.1:1111/cb"})
	if err := store.SaveToken(ctxA, tok("rt-a")); err != nil {
		t.Fatal(err)
	}
	assertPair("client-a", "sec-a", "rt-a", 1111, "http://127.0.0.1:1111/cb")

	// A login that knows no callback port or redirect keeps the stored ones.
	ctxC := WithLoginClient(context.Background(), LoginClient{ClientID: "client-c"})
	if err := store.SaveToken(ctxC, tok("rt-c")); err != nil {
		t.Fatal(err)
	}
	assertPair("client-c", "", "rt-c", 1111, "http://127.0.0.1:1111/cb")

	// A save outside a login (refresh) still preserves the stored client.
	if err := store.SaveToken(context.Background(), tok("rt-d")); err != nil {
		t.Fatal(err)
	}
	assertPair("client-c", "", "rt-d", 1111, "http://127.0.0.1:1111/cb")

	// An empty login client id carries no registration: client preserved.
	if err := store.SaveToken(WithLoginClient(context.Background(), LoginClient{}), tok("rt-e")); err != nil {
		t.Fatal(err)
	}
	assertPair("client-c", "", "rt-e", 1111, "http://127.0.0.1:1111/cb")
}

// Spec 135 FR-012: a login replaces the grant and its client, so the issuer
// of the old ones no longer describes the row. A refresh keeps it.
func TestPersistentTokenStore_LoginDropsTheOldIssuerBinding(t *testing.T) {
	db := newTestBolt(t)
	const name, url = "login-issuer", "https://login-issuer.example.com/mcp"
	key := GenerateServerKey(name, url)
	store := NewPersistentTokenStore(name, url, db)
	save := func(ctx context.Context, rt string) *storage.OAuthTokenRecord {
		t.Helper()
		if err := store.SaveToken(ctx, &client.Token{AccessToken: "at-" + rt, RefreshToken: rt, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		rec, err := db.GetOAuthToken(key)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	login := WithLoginClient(context.Background(), LoginClient{ClientID: "c"})
	rec := save(login, "rt-1")
	want := storage.OAuthIssuerBinding{Issuer: "https://as.example", Target: "https://as.example", Source: string(IssuerSourceDiscovered)}
	if ok, err := db.BindOAuthIssuer(key, name, commitview.CredentialBinding{}, rec.Revision, want, storage.OAuthStaticSecrets{}); err != nil || !ok {
		t.Fatalf("bind: %v %v", ok, err)
	}
	if err := db.UpdateOAuthToken(key, func(rec *storage.OAuthTokenRecord) error { rec.MixUpProtected = true; return nil }); err != nil {
		t.Fatal(err)
	}
	rec = save(context.Background(), "rt-2")
	if got, err := rec.IssuerBinding(); err != nil || got != want || !rec.MixUpProtected {
		t.Fatalf("after a refresh: %+v, %v, protected=%v; want the binding kept", got, err, rec.MixUpProtected)
	}
	rec = save(login, "rt-3")
	if got, err := rec.IssuerBinding(); err != nil || !got.IsZero() || rec.MixUpProtected {
		t.Fatalf("after a login: %+v, %v, protected=%v; want unbound", got, err, rec.MixUpProtected)
	}
}
