package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

type secretRefsController struct {
	mockImportController
	resolver *secret.Resolver
	addErr   error
	added    []*config.ServerConfig
}

func (c *secretRefsController) GetSecretResolver() *secret.Resolver { return c.resolver }

func (c *secretRefsController) AddServer(_ context.Context, s *config.ServerConfig) error {
	if c.addErr != nil {
		return c.addErr
	}
	c.added = append(c.added, s)
	return nil
}

func newSecretRefsServer(addErr error) (*Server, *secretRefsController, memoryKeyring) {
	keyring := memoryKeyring{}
	resolver := secret.NewTestWildcardResolver()
	resolver.RegisterProvider(secret.SecretTypeKeyring, keyring)
	ctrl := &secretRefsController{
		mockImportController: mockImportController{apiKey: "test-key"},
		resolver:             resolver,
		addErr:               addErr,
	}
	return NewServer(ctrl, zap.NewNop().Sugar(), nil), ctrl, keyring
}

func postImportJSON(t *testing.T, srv *Server, query string, body ImportRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/import/json"+query, bytes.NewReader(raw))
	req.Header.Set("X-API-Key", "test-key")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

// A pasted value whose field stays in Secret mode goes to the keyring, and the
// server config holds only its reference.
func TestImportServersJSON_SecretsStoreParsedValues(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	req := ImportRequest{
		Content: `{"mcpServers": {"remote": {
			"url": "https://example.com/mcp",
			"headers": {"Authorization": "Bearer pasted-token", "X-Client": "demo"},
			"env": {"API_KEY": "pasted-key", "OTHER_TOKEN": "${env:OTHER_TOKEN}", "EMPTY_TOKEN": ""}
		}}}`,
		EnvSecrets:    []string{"API_KEY", "API_KEY", "OTHER_TOKEN", "EMPTY_TOKEN", "NOT_THERE"},
		HeaderSecrets: []string{"Authorization"},
	}

	rr := postImportJSON(t, srv, "?preview=true", req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Empty(t, keyring, "a preview stores nothing")

	rr = postImportJSON(t, srv, "", req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "pasted-")
	assert.Equal(t, memoryKeyring{
		"remote-env-api-key":          "pasted-key",
		"remote-header-authorization": "Bearer pasted-token",
	}, keyring)
	require.Len(t, ctrl.added, 1)
	assert.Equal(t, map[string]string{
		"API_KEY": "${keyring:remote-env-api-key}", "OTHER_TOKEN": "${env:OTHER_TOKEN}", "EMPTY_TOKEN": "",
	}, ctrl.added[0].Env)
	assert.Equal(t, map[string]string{
		"Authorization": "${keyring:remote-header-authorization}", "X-Client": "demo",
	}, ctrl.added[0].Headers)
}

// The import picks a free name, so it neither overwrites an entry that another
// server uses nor deletes it when the import fails.
func TestImportServersJSON_SecretsLeaveExistingEntriesAlone(t *testing.T) {
	for name, addErr := range map[string]error{"added": nil, "add fails": errors.New("server already exists")} {
		t.Run(name, func(t *testing.T) {
			srv, ctrl, keyring := newSecretRefsServer(addErr)
			keyring["demo-mcp-env-api-key"] = "in-use"
			want := memoryKeyring{"demo-mcp-env-api-key": "in-use"}

			rr := postImportJSON(t, srv, "", ImportRequest{
				Content:            "API_KEY=pasted-key uvx demo-mcp",
				AllowPasteFallback: true,
				EnvSecrets:         []string{"API_KEY"},
			})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			if addErr == nil {
				want["demo-mcp-env-api-key-2"] = "pasted-key"
				require.Len(t, ctrl.added, 1)
				assert.Equal(t, "${keyring:demo-mcp-env-api-key-2}", ctrl.added[0].Env["API_KEY"])
			} else {
				assert.Contains(t, rr.Body.String(), "already_exists")
			}
			assert.Equal(t, want, keyring)
		})
	}
}

// Fields whose names differ only in characters that an entry name cannot hold
// get an entry each.
func TestImportServersJSON_SecretsWithSimilarNamesDoNotShareAnEntry(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	rr := postImportJSON(t, srv, "", ImportRequest{
		Content:    `{"mcpServers": {"demo": {"command": "uvx", "env": {"API_KEY": "one", "API-KEY": "two"}}}}`,
		EnvSecrets: []string{"API_KEY", "API-KEY"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, memoryKeyring{"demo-env-api-key": "one", "demo-env-api-key-2": "two"}, keyring)
	require.Len(t, ctrl.added, 1)
	assert.Equal(t, map[string]string{
		"API_KEY": "${keyring:demo-env-api-key}", "API-KEY": "${keyring:demo-env-api-key-2}",
	}, ctrl.added[0].Env)
}

// halfStoringKeyring writes the second entry and then reports a failure, as the
// OS keyring does when only its name list cannot be updated.
type halfStoringKeyring struct {
	memoryKeyring
	stores int
}

func (k *halfStoringKeyring) Store(ctx context.Context, ref secret.Ref, v string) error {
	k.stores++
	_ = k.memoryKeyring.Store(ctx, ref, v)
	if k.stores == 2 {
		return errors.New("failed to update secret registry")
	}
	return nil
}

func TestImportServersJSON_SecretsRolledBackWhenStoreFails(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	keyring["unrelated"] = "in-use"
	ctrl.resolver.RegisterProvider(secret.SecretTypeKeyring, &halfStoringKeyring{memoryKeyring: keyring})
	rr := postImportJSON(t, srv, "", ImportRequest{
		Content:            "API_KEY=one OTHER_KEY=two uvx demo-mcp",
		AllowPasteFallback: true,
		EnvSecrets:         []string{"API_KEY", "OTHER_KEY"},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "failed to store secret for env OTHER_KEY")
	assert.Equal(t, memoryKeyring{"unrelated": "in-use"}, keyring)
	assert.Empty(t, ctrl.added)
}

// Requests that would leave a secret in plain text or orphan an entry are
// refused before anything is written.
func TestImportServersJSON_SecretsRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		req  ImportRequest
		want string
	}{
		"text next to a reference": {
			ImportRequest{
				Content: `{"mcpServers": {"remote": {"url": "https://example.com/mcp",
					"env": {"API_KEY": "pasted-key"},
					"headers": {"Authorization": "Bearer abc-${env:SUFFIX}"}}}}`,
				EnvSecrets: []string{"API_KEY"}, HeaderSecrets: []string{"Authorization"},
			},
			"header Authorization mixes text with a secret reference",
		},
		"env also overridden": {
			ImportRequest{
				Content:    `{"mcpServers": {"demo": {"command": "uvx", "env": {"API_KEY": "pasted-key"}}}}`,
				EnvSecrets: []string{"API_KEY"}, EnvOverride: map[string]string{"API_KEY": "replacement"},
			},
			"env API_KEY has both a new value and a request to store the pasted one",
		},
		"header also overridden": {
			ImportRequest{
				Content:       `{"mcpServers": {"remote": {"url": "https://example.com/mcp", "headers": {"X-Key": "pasted-key"}}}}`,
				HeaderSecrets: []string{"X-Key"}, HeaderOverride: map[string]string{"x-key": "replacement"},
			},
			"header X-Key has both a new value and a request to store the pasted one",
		},
		"two servers": {
			ImportRequest{
				Content: `{"mcpServers": {
					"a": {"command": "uvx", "env": {"API_KEY": "one"}},
					"b": {"command": "uvx", "env": {"API_KEY": "two"}}
				}}`,
				EnvSecrets: []string{"API_KEY"},
			},
			"exactly one server",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, ctrl, keyring := newSecretRefsServer(nil)
			rr := postImportJSON(t, srv, "", tt.req)
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), tt.want)
			// The body carries a random request id, which can itself hold "abc-".
			requestID := rr.Header().Get("X-Request-Id")
			require.NotEmpty(t, requestID)
			body := strings.ReplaceAll(rr.Body.String(), requestID, "")
			assert.NotContains(t, body, "abc-")
			assert.NotContains(t, body, "pasted-key")
			assert.Empty(t, keyring)
			assert.Empty(t, ctrl.added)
		})
	}
}

// Writing keyring entries through an import has the same gate as POST /secrets.
func TestImportServersJSON_SecretsRefusedForAgentToken(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	raw, err := json.Marshal(ImportRequest{
		Content:            "API_KEY=pasted-key uvx demo-mcp",
		AllowPasteFallback: true,
		EnvSecrets:         []string{"API_KEY"},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/import/json", bytes.NewReader(raw))
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{Type: auth.AuthTypeAgent}))
	rr := httptest.NewRecorder()
	srv.handleImportServersJSON(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Empty(t, keyring)
	assert.Empty(t, ctrl.added)
}

// The preview starts a field in Secret mode when its value is a credential,
// whatever the field is called.
func TestImportServersJSON_PreviewFlagsCredentialUnderCustomName(t *testing.T) {
	srv, _, _ := newSecretRefsServer(nil)
	rr := postImportJSON(t, srv, "?preview=true", ImportRequest{
		Content: `{"mcpServers": {"remote": {"url": "https://example.com/mcp",
			"headers": {"X-Acme": "mcp_cli_1234567890", "X-Client": "demo"},
			"env": {"REGION": "eu", "STORE": "postgres://user:hunter2@db.example.com/app"}}}}`,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body struct {
		Data ImportResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Len(t, body.Data.Imported, 1)
	got := map[string]bool{}
	for _, f := range body.Data.Imported[0].Headers {
		got[f.Name] = f.SecretLike
	}
	for _, f := range body.Data.Imported[0].Env {
		got[f.Name] = f.SecretLike
	}
	assert.Equal(t, map[string]bool{"X-Acme": true, "X-Client": false, "REGION": false, "STORE": true}, got)
	assert.NotContains(t, rr.Body.String(), "1234567890")
	assert.NotContains(t, rr.Body.String(), "hunter2")
}
