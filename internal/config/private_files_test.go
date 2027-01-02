package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	t.Setenv(EnvAPIKeyFile, file("api-env"))
	t.Setenv(EnvOAuthTokenKeyFile, file("oauth-env"))
	t.Setenv(EnvTPABundlePath, "")
	cfg := &Config{
		APIKey:                  "${file:" + file("api-ref") + "}",
		OAuthTokenEncryptionKey: "${file:" + file("oauth-ref") + "}",
		TLS:                     &TLSConfig{KeyFile: file("tls.key")},
		PolicyFile:              file("policy.json"),
		Security:                &SecurityConfig{TPABundlePath: file("bundle.json")},
	}
	assert.ElementsMatch(t, []string{
		file("api-env"), file("api-ref"), file("oauth-env"), file("oauth-ref"),
		file("tls.key"), file("policy.json"), file("bundle.json"),
	}, PrivateFiles(cfg))
}

// Loading a config replaces the reference in api_key by the key itself.
func TestPrivateFilesFindsTheKeyFileOfALoadedConfig(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, []byte("dummy-api-key"), 0o600))
	data, err := json.Marshal(map[string]any{
		"api_key": "${file:" + key + "}", "data_dir": filepath.Join(dir, "data"), "secret_file_dirs": []string{dir},
	})
	require.NoError(t, err)
	path := filepath.Join(dir, ConfigFileName)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	cfg, err := LoadFromFile(path)
	require.NoError(t, err)
	require.NotContains(t, cfg.APIKey, "${file:")
	assert.Contains(t, PrivateFiles(cfg), key)
}
