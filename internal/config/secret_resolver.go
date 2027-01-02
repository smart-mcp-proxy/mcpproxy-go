package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// NewResolverForConfig is an alias for BuildSecretResolver.
func NewResolverForConfig(cfg *Config, configPath string, scope secret.ResolveScope) *secret.Resolver {
	return BuildSecretResolver(cfg, configPath, scope)
}

// BuildSecretResolver constructs a secret resolver for the loaded configuration.
func BuildSecretResolver(cfg *Config, configPath string, scope secret.ResolveScope) *secret.Resolver {
	wildcard, roots, disabled := EffectiveSecretFileDirRoots(cfg, true)

	policy := &secret.FilePolicy{Scope: scope}
	if disabled {
		policy.Disabled = true
	} else if wildcard {
		policy.Wildcard = true
	} else {
		policy.AllowedRoots = append([]string(nil), roots...)
	}

	if scope == secret.ScopeUpstream {
		cfgPath := ResolveConfigPath(cfg, configPath)
		policy.Deny = secret.DenyPaths{
			ConfigFile:     cfgPath,
			DataDir:        cfg.DataDir,
			DataSecretsDir: filepath.Join(cfg.DataDir, "secrets"),
			AdminKeyPaths:  adminKeySourcePaths(cfg),
		}
	}

	return secret.NewResolverWithOptions(secret.ResolverOptions{
		Scope:      scope,
		FilePolicy: policy,
	})
}

func adminKeySourcePaths(cfg *Config) []string {
	var paths []string
	if path := os.Getenv(EnvAPIKeyFile); path != "" {
		paths = append(paths, path)
	}
	if cfg != nil && secret.IsSecretRef(cfg.APIKey) {
		if ref, err := secret.ParseSecretRef(cfg.APIKey); err == nil && ref.Type == secret.SecretTypeFile {
			paths = append(paths, ref.Name)
		}
	}
	return paths
}

// PrivateFiles returns the files with mcpproxy's own keys and rules that can
// lie outside its data directory. They do not have to exist.
func PrivateFiles(cfg *Config) []string {
	paths := adminKeySourcePaths(cfg)
	if path := os.Getenv(EnvOAuthTokenKeyFile); path != "" {
		paths = append(paths, path)
	}
	var security *SecurityConfig
	if cfg != nil {
		// Loading replaces a reference in api_key by the key. The file has it.
		paths = append(paths, adminKeySourcePaths(PersistableConfig(cfg, cfg.loadConfigPath))...)
		if ref, ok := parseOAuthTokenKeyRef(strings.TrimSpace(cfg.OAuthTokenEncryptionKey)); ok && ref.Type == secret.SecretTypeFile {
			paths = append(paths, ref.Name)
		}
		if cfg.TLS != nil && cfg.TLS.KeyFile != "" {
			paths = append(paths, cfg.TLS.KeyFile)
		}
		paths = append(paths, ResolvePolicyFilePath(cfg, cfg.loadConfigPath))
		security = cfg.Security
	}
	if path := security.EffectiveTPABundlePath(); path != "" {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// BuildSecretResolverForKeyringCLI is proxy-scoped with ${file:} disabled.
// CLI `secrets` keyring store/get/delete/list and upstream --secret-* flags only
// touch keyring (and optional operator env names), not server-entry file refs.
func BuildSecretResolverForKeyringCLI() *secret.Resolver {
	return secret.NewResolverWithOptions(secret.ResolverOptions{
		Scope:      secret.ScopeProxy,
		FilePolicy: secret.NewDisabledFilePolicy(secret.ScopeProxy),
	})
}

// ConfigFilePathForPolicy returns the path used for deny-list policy (load path
// when set, otherwise the default under data_dir).
func (c *Config) ConfigFilePathForPolicy() string {
	if c != nil && c.loadConfigPath != "" {
		return c.loadConfigPath
	}
	return ResolveConfigPath(c, "")
}

// BuildSecretResolverForDataDirExpand builds a proxy-scoped resolver used only
// while resolving data_dir: allow-list entries are independent of data_dir, so
// a ${file:} data_dir cannot include its own derived secrets directory.
func BuildSecretResolverForDataDirExpand(cfg *Config) *secret.Resolver {
	wildcard, roots, disabled := EffectiveSecretFileDirRoots(cfg, false)
	policy := &secret.FilePolicy{Scope: secret.ScopeProxy}
	if disabled {
		policy.Disabled = true
	} else if wildcard {
		policy.Wildcard = true
	} else {
		policy.AllowedRoots = append([]string(nil), roots...)
	}
	return secret.NewResolverWithOptions(secret.ResolverOptions{
		Scope:      secret.ScopeProxy,
		FilePolicy: policy,
	})
}
