package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwords"
)

// Keystone of spec 070: a single backend op that turns a registry *reference*
// (registryID + serverID + optional overrides) into a validated, quarantined
// upstream server. Every surface (REST, MCP, CLI) funnels through here so the
// registry-result → config.ServerConfig normalization lives in exactly one
// place (CN-001) and identical input yields an identical persisted config
// (CN-004). The client never sends a config blob — the server re-derives it
// (security decision D1), so a compromised/buggy client cannot smuggle in
// arbitrary command/args or disable quarantine.

// Stable error codes shared across surfaces. Surfaces translate these to their
// own envelopes (HTTP 400/404, MCP structured error, CLI message) via
// RegistryAddErrorCode so the same failure reads the same way everywhere.
var (
	// ErrNoInstallInfo means the registry entry had neither an install command
	// nor a URL, so there is nothing runnable to persist.
	ErrNoInstallInfo = errors.New("no_install_info")
	// ErrDuplicateName means an upstream server with the target name already exists.
	ErrDuplicateName = errors.New("duplicate_name")
	// ErrRecipeEnvOverride means the request sets an env key a recipe fixes:
	// the recipe's service is started to match it, so the two must stay in step.
	ErrRecipeEnvOverride = errors.New("recipe_env_fixed")
	// ErrRecipeNotOnMCP means a recipe (a server plus the service it runs) was
	// asked for through the MCP door: an agent must not start a service.
	ErrRecipeNotOnMCP = errors.New("recipe_not_allowed")
)

// MissingRequiredInputError is returned when the registry entry declares
// required inputs that the request did not supply. It carries the missing
// names so surfaces can tell the user exactly what to provide.
type MissingRequiredInputError struct {
	Names []string
}

func (e *MissingRequiredInputError) Error() string {
	return "missing_required_input: " + strings.Join(e.Names, ", ")
}

// AddFromRegistryRequest is the reference-based input to the keystone op.
type AddFromRegistryRequest struct {
	RegistryID string            // required — must resolve via registries.FindRegistry
	ServerID   string            // required — resolved via registries.FindServerByID
	Name       string            // optional override; defaults to the entry's name/id
	Env        map[string]string // optional; satisfies declared RequiredInputs
	Enabled    *bool             // optional; defaults to true when nil

	// SourceRegistryID / SourceProvenance are stamped server-side by
	// AddServerFromRegistry from the resolved registry (MCP-866); they are NOT
	// client-settable through the REST/MCP/CLI Ref adapter. They are purely
	// informational (MCP-1072) — the derived server follows the global
	// quarantine default regardless of provenance.
	SourceRegistryID string
	SourceProvenance string
}

// RegistryAddErrorCode maps an error returned by AddServerFromRegistry (or the
// pure derivation) to its stable cross-surface code, or "" if it is not one of
// the recognized add-from-registry failures.
func RegistryAddErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, registries.ErrRegistryNotFound):
		return "registry_not_found"
	case errors.Is(err, registries.ErrServerNotFound):
		return "server_not_found"
	case errors.Is(err, ErrNoInstallInfo):
		return "no_install_info"
	case errors.Is(err, ErrDuplicateName):
		return "duplicate_name"
	case errors.Is(err, ErrRecipeEnvOverride):
		return "recipe_env_fixed"
	case errors.Is(err, ErrRecipeNotOnMCP):
		return "recipe_not_allowed"
	}
	var conflict *runtime.ServiceConflictError
	if errors.As(err, &conflict) {
		return "service_conflict"
	}
	var missing *MissingRequiredInputError
	if errors.As(err, &missing) {
		return "missing_required_input"
	}
	return ""
}

// AddServerFromRegistry resolves the referenced registry server, re-derives a
// validated config.ServerConfig server-side, and persists it quarantined.
func (s *Server) AddServerFromRegistry(ctx context.Context, req *AddFromRegistryRequest) (*config.ServerConfig, error) {
	if req == nil {
		return nil, errors.New("nil request")
	}

	// Shared resolution path (CN-001): same lookup for every surface. Returns
	// registries.ErrRegistryNotFound / ErrServerNotFound, which propagate as
	// stable codes. A nil guesser is fine — entries carry their own install
	// command/URL; repository guessing is a search-time enrichment.
	entry, err := registries.FindServerByID(ctx, req.RegistryID, req.ServerID, nil)
	if err != nil {
		return nil, err
	}

	// Stamp the source registry + its (authoritatively-computed) provenance so
	// surfaces can show a server's origin (MCP-866). Provenance is informational
	// only (MCP-1072) — it no longer changes the quarantine decision.
	req.SourceRegistryID = req.RegistryID
	if reg := registries.FindRegistry(req.RegistryID); reg != nil {
		req.SourceProvenance = reg.Provenance
	}

	// Quarantine default comes from global config — never from the request
	// (CN-002). Fall back to quarantining when config is unavailable (safe default).
	quarantineDefault := true
	if cfg := s.runtime.Config(); cfg != nil {
		quarantineDefault = cfg.DefaultQuarantineForNewServer()
	}

	if actor, ok := runtime.RequestActor(ctx); ok && actor.Surface == profile.SurfaceMCP && len(entry.Services) > 0 {
		return nil, fmt.Errorf("%w: %s runs a service; add it from the Web UI, CLI or REST API", ErrRecipeNotOnMCP, entry.ID)
	}

	serverCfg, err := buildServerConfigFromEntry(entry, req, quarantineDefault)
	if err != nil {
		return nil, err
	}

	// Spec 086 stage 3 (FR-011): re-resolve the quarantine default per-server from
	// the derived server's trust_mode now that the ServerConfig exists. The
	// registry path never carries a client-supplied trust_mode (CN-002), so
	// serverCfg.TrustMode is empty and this resolves to manual -> quarantine,
	// identical to the global default computed above. Routing through the helper
	// keeps a single admission seam and lets a future registry entry that carries
	// a trust_mode admit auto servers unquarantined without touching this site.
	if cfg := s.runtime.Config(); cfg != nil {
		serverCfg.Quarantined = cfg.QuarantineDefaultForServer(serverCfg)
	}

	// A recipe's services go in first, so the server finds them when it
	// connects. A taken name is refused before anything is written, and a
	// failed add takes back the services it wrote.
	var addedServices []string
	actor, _ := runtime.RequestActor(ctx)
	if len(entry.Services) > 0 {
		if cfg := s.runtime.Config(); cfg != nil && slices.ContainsFunc(cfg.Servers, func(sc *config.ServerConfig) bool {
			return sc != nil && sc.Name == serverCfg.Name
		}) {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateName, serverCfg.Name)
		}
		var err error
		if addedServices, err = s.runtime.ServicesService().Ensure(ctx, actor, entry.Services); err != nil {
			return nil, err
		}
	}

	// Persist via the shared add path (duplicate check + storage + runtime sync).
	if err := s.AddServer(ctx, serverCfg); err != nil {
		s.dropServices(ctx, actor, addedServices)
		if strings.Contains(err.Error(), "already exists") {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateName, serverCfg.Name)
		}
		return nil, err
	}

	return serverCfg, nil
}

// dropServices takes back services a failed add wrote. One that a server now
// depends on (another add reused it in the meantime) stays; see Retract.
func (s *Server) dropServices(ctx context.Context, actor runtime.Actor, names []string) {
	if len(names) == 0 {
		return
	}
	if err := s.runtime.ServicesService().Retract(ctx, actor, names); err != nil {
		s.logger.Warn("Could not take back the services of a failed add", zap.Strings("services", names), zap.Error(err))
	}
}

// AddServerFromRegistryRef is the surface-facing adapter over the keystone
// AddServerFromRegistry. It builds the reference request from primitive args
// (so callers across the import graph need not depend on the server-internal
// request type), and on failure projects the typed error into a stable
// cross-surface contracts.RegistryAddError (CN-001) so REST/MCP/CLI report the
// same code. On success the second return is nil.
func (s *Server) AddServerFromRegistryRef(ctx context.Context, registryID, serverID, name string, env map[string]string, enabled *bool) (*config.ServerConfig, *contracts.RegistryAddError, error) {
	cfg, err := s.AddServerFromRegistry(ctx, &AddFromRegistryRequest{
		RegistryID: registryID,
		ServerID:   serverID,
		Name:       name,
		Env:        env,
		Enabled:    enabled,
	})
	if err != nil {
		return nil, newRegistryAddError(err), err
	}
	return cfg, nil, nil
}

// newRegistryAddError projects an add-from-registry failure onto the stable
// cross-surface error contract. Returns nil for a nil error. For a
// missing-required-input failure it carries the offending input names so a
// surface can tell the user exactly which --env keys to supply (FR-003).
func newRegistryAddError(err error) *contracts.RegistryAddError {
	if err == nil {
		return nil
	}
	re := &contracts.RegistryAddError{
		Code:    RegistryAddErrorCode(err),
		Message: err.Error(),
	}
	var missing *MissingRequiredInputError
	if errors.As(err, &missing) {
		re.MissingInputs = missing.Names
	}
	return re
}

// buildServerConfigFromEntry is the pure derivation core: registry entry +
// request overrides + the proxy's quarantine default → a validated
// config.ServerConfig. No network, no storage — fully unit-testable.
func buildServerConfigFromEntry(entry *registries.ServerEntry, req *AddFromRegistryRequest, quarantineDefault bool) (*config.ServerConfig, error) {
	if entry == nil {
		return nil, ErrNoInstallInfo
	}
	if req == nil {
		req = &AddFromRegistryRequest{}
	}

	// Refuse before persisting anything if declared inputs are unmet (lists names).
	if missing := missingRequiredInputs(entry, req.Env); len(missing) > 0 {
		return nil, &MissingRequiredInputError{Names: missing}
	}

	name := req.Name
	if name == "" {
		name = entry.Name
	}
	if name == "" {
		name = entry.ID
	}

	cfg := &config.ServerConfig{
		Name:                     name,
		Quarantined:              quarantineDefault, // follows the global default for every origin (MCP-1072)
		Enabled:                  true,
		SourceRegistryID:         req.SourceRegistryID,
		SourceRegistryProvenance: req.SourceProvenance,
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}

	if len(entry.Services) > 0 {
		// Case-insensitive: on Windows "searxng_url" is the same variable as
		// "SEARXNG_URL", so a different case must not slip past.
		for k := range req.Env {
			for fixed := range entry.Env {
				if strings.EqualFold(k, fixed) {
					return nil, fmt.Errorf("%w: %s", ErrRecipeEnvOverride, k)
				}
			}
		}
	}

	// The entry's fixed env, then any supplied env (overrides + required-input values).
	if len(entry.Env)+len(req.Env) > 0 {
		cfg.Env = maps.Clone(entry.Env)
		if cfg.Env == nil {
			cfg.Env = make(map[string]string, len(req.Env))
		}
		maps.Copy(cfg.Env, req.Env)
	}
	for _, svc := range entry.Services {
		cfg.DependsOn = append(cfg.DependsOn, svc.Name)
	}

	// Derive transport: prefer a stdio install command, else an http/remote URL.
	installCmd := resolveInstallCmd(entry)
	switch {
	case installCmd != "":
		command, args := parseInstallCommand(installCmd)
		if command == "" {
			return nil, ErrNoInstallInfo
		}
		cfg.Protocol = "stdio"
		cfg.Command = command
		cfg.Args = args
	case entry.URL != "":
		cfg.Protocol = "http"
		cfg.URL = entry.URL
	case entry.ConnectURL != "":
		cfg.Protocol = "http"
		cfg.URL = entry.ConnectURL
	default:
		return nil, ErrNoInstallInfo
	}

	return cfg, nil
}

// resolveInstallCmd returns the entry's install command, falling back to a
// repository-info-derived npm install command when the entry itself has none.
func resolveInstallCmd(entry *registries.ServerEntry) string {
	if entry.InstallCmd != "" {
		return entry.InstallCmd
	}
	if entry.RepositoryInfo != nil && entry.RepositoryInfo.NPM != nil && entry.RepositoryInfo.NPM.Exists {
		return entry.RepositoryInfo.NPM.InstallCmd
	}
	return ""
}

// parseInstallCommand splits an install command into command + args,
// quote-aware (matches internal/registries/catalog.go's toCatalogInstall) so
// a quoted argument survives identically on both the configured-server side
// (here) and the catalog side: CatalogInstallTarget joins the two by
// re-splitting each with the same rule, and a naive whitespace split (the
// original client-side behavior) breaks that join for any install command
// with a quoted arg (review round 4 F-B). Falls back to a naive whitespace
// split only when shellwords can't parse the command at all (e.g.
// unbalanced quotes), so a malformed-but-historically-working command still
// adds instead of failing outright.
func parseInstallCommand(installCmd string) (command string, args []string) {
	if parts, err := shellwords.Split(installCmd); err == nil && len(parts) > 0 {
		return parts[0], parts[1:]
	}
	fields := strings.Fields(installCmd)
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], fields[1:]
}

// missingRequiredInputs returns the names of declared/detected required inputs
// that env does not satisfy with a non-empty value.
func missingRequiredInputs(entry *registries.ServerEntry, env map[string]string) []string {
	var missing []string
	for _, in := range registries.DetectRequiredInputs(entry) {
		if v, ok := env[in.Name]; !ok || v == "" {
			missing = append(missing, in.Name)
		}
	}
	return missing
}
