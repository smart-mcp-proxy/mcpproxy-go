package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/spf13/cobra"

	clioutput "github.com/smart-mcp-proxy/mcpproxy-go/internal/cli/output"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
)

// installMemoryPopularityProviderOnce guards installMemoryPopularityProvider
// so a CLI process that ends up calling it more than once (e.g. 'catalog
// show' after an in-process 'catalog search' fallback) installs a single
// provider rather than leaking one per call.
var installMemoryPopularityProviderOnce sync.Once

// installMemoryPopularityProvider installs a memory-only (no bbolt store)
// popularity provider for the CLI's in-process paths (Spec 110 FR-010): the
// in-process 'catalog search' fallback (no daemon running) and 'catalog
// show'. The core daemon (internal/runtime) installs its own bbolt-backed
// provider instead — this one is never wired there.
func installMemoryPopularityProvider() {
	installMemoryPopularityProviderOnce.Do(func() {
		registries.SetPopularityProvider(registries.NewGitHubStarsProvider(registries.PopularityOptions{}))
	})
}

// printCatalogDeprecationNotice prints the FR-066 deprecation note to
// stderr: 'registry search'/'registry add' remain as aliases (scripts must
// not break), but point at their 'catalog' equivalent.
func printCatalogDeprecationNotice(oldCmd, newCmd string) {
	fmt.Fprintf(os.Stderr, "Note: 'mcpproxy %s' is deprecated; use 'mcpproxy %s' instead.\n", oldCmd, newCmd)
}

// Catalog command flags (Spec 109 FR-060/066).
var (
	catalogSearchSource string
	catalogSearchTag    string
	catalogSearchLimit  int
	catalogAddName      string
	catalogAddEnv       []string
	catalogAddEnabled   bool
)

// GetCatalogCommand builds the `catalog` command group (Spec 109 FR-066): a
// source-agnostic search/browse/add flow layered over the same registries
// `registry` manages as sources.
//
// 'catalog' supersedes 'registry search'/'registry add' for DISCOVERY; the
// commands that manage catalog sources themselves — 'registry
// list'/'add-source'/'edit'/'remove' — are unchanged and keep their name
// (renaming a command group breaks scripts, research D17).
func GetCatalogCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "Browse and add MCP servers from the catalog",
		Long: `Search across every enabled catalog source (registry) in one call, or browse
the curated official/popular sections with no query.

  mcpproxy catalog search github                                  # search every source
  mcpproxy catalog search                                          # browse official + popular
  mcpproxy catalog show official/io.github.github/github-mcp-server
  mcpproxy catalog add official/io.github.github/github-mcp-server
  mcpproxy review show <name>                                      # inspect the captured tools
  mcpproxy review approve <name> --yes                             # approve once trusted

'catalog search'/'catalog add' supersede 'registry search'/'registry add'.
'registry list'/'add-source'/'edit'/'remove' still manage catalog SOURCES.`,
	}
	addConfigFlag(cmd.PersistentFlags(), &registryConfigPath, "Path to MCP configuration file")
	cmd.AddCommand(newCatalogSearchCmd(), newCatalogShowCmd(), newCatalogAddCmd())
	return cmd
}

func newCatalogSearchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Search the catalog across every enabled source",
		Long: `Search every enabled catalog source at once (FR-060), ranked by how well the name
matches, then official source, verified publisher and popularity. Omit the query to browse
the curated "official" and "popular" sections instead.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			query := ""
			if len(args) > 0 {
				query = args[0]
			}

			if err := rejectCatalogTag(catalogSearchTag); err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeInvalidInput, err.Error()).
					WithGuidance("Drop --tag and narrow with the query or --source instead"), clioutput.ErrCodeInvalidInput)
			}

			cfg, err := loadRegistryConfig()
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeConfigNotFound, err.Error()).
					WithRecoveryCommand("mcpproxy doctor"), clioutput.ErrCodeConfigNotFound)
			}
			formatter, err := GetOutputFormatter()
			if err != nil {
				return err
			}

			ctx, cancel := registryContext()
			defer cancel()
			resp, err := catalogSearch(ctx, cfg, query, catalogSearchSource, catalogSearchTag, catalogSearchLimit)
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeOperationFailed, err.Error()), clioutput.ErrCodeOperationFailed)
			}
			return renderCatalogSearch(formatter, resp)
		},
	}
	cmd.Flags().StringVar(&catalogSearchSource, "source", "", "Narrow to one catalog source id (use 'registry list' to see ids)")
	cmd.Flags().StringVarP(&catalogSearchTag, "tag", "t", "", "Not supported: catalog entries carry no tags, so a non-empty value is rejected")
	cmd.Flags().IntVarP(&catalogSearchLimit, "limit", "l", 20, "Maximum number of results (default 20, max 50)")
	return cmd
}

// rejectCatalogTag refuses a non-empty --tag: catalog entries carry no tags, so
// the filter could never match and silently ignoring it would look like a
// match (#1398 F-K). GET /catalog/search rejects the same parameter.
func rejectCatalogTag(tag string) error {
	if tag == "" {
		return nil
	}
	return fmt.Errorf("--tag is not supported: catalog entries carry no tags")
}

func newCatalogShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <source>/<id>",
		Short: "Show one catalog entry's details",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			source, id, err := parseCatalogRef(args[0])
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeInvalidInput, err.Error()).
					WithGuidance("Pass '<source>/<id>', e.g. official/io.github.github/github-mcp-server"), clioutput.ErrCodeInvalidInput)
			}

			cfg, err := loadRegistryConfig()
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeConfigNotFound, err.Error()).
					WithRecoveryCommand("mcpproxy doctor"), clioutput.ErrCodeConfigNotFound)
			}
			formatter, err := GetOutputFormatter()
			if err != nil {
				return err
			}

			ctx, cancel := registryContext()
			defer cancel()
			registries.SetRegistriesFromConfig(cfg)
			installMemoryPopularityProvider()
			reg := registries.FindRegistry(source)
			if reg == nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeServerNotFound, fmt.Sprintf("catalog source %q not found", source)).
					WithGuidance("Use 'mcpproxy registry list' to see source ids"), clioutput.ErrCodeServerNotFound)
			}
			entry, err := registries.FindServerByID(ctx, source, id, nil)
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeServerNotFound, err.Error()).
					WithGuidance("Use 'mcpproxy catalog search' to find the id"), clioutput.ErrCodeServerNotFound)
			}

			hit := registries.BuildCatalogHit(reg, *entry)
			return renderCatalogShow(formatter, catalogResultForConfig(cfg, hit))
		},
	}
	return cmd
}

func newCatalogAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add <source>/<id>",
		Short: "Add a catalog entry as a (quarantined) upstream server",
		Long: `Add a server found via 'catalog search'/'catalog show' as an upstream server.
The server is added quarantined by default; inspect it, then approve it once
you trust it:
  mcpproxy review show <name>
  mcpproxy review approve <name> --yes

This is the same keystone add operation as 'registry add <source> <id>' (Spec
070) — it just takes the combined "<source>/<id>" ref catalog results print.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			source, id, err := parseCatalogRef(args[0])
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeInvalidInput, err.Error()).
					WithGuidance("Pass '<source>/<id>', e.g. official/io.github.github/github-mcp-server"), clioutput.ErrCodeInvalidInput)
			}

			env, err := parseRegistryEnv(catalogAddEnv)
			if err != nil {
				return err
			}

			cfg, err := loadRegistryConfig()
			if err != nil {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeConfigNotFound, err.Error()).
					WithRecoveryCommand("mcpproxy doctor"), clioutput.ErrCodeConfigNotFound)
			}

			// add MUST go through the daemon (keystone op is server-side, same as
			// 'registry add').
			client, ok := newDaemonClient(cfg, nil)
			if !ok {
				return outputError(clioutput.NewStructuredError(clioutput.ErrCodeConnectionFailed,
					"adding from the catalog requires a running mcpproxy daemon").
					WithGuidance("Start the daemon, then retry").
					WithRecoveryCommand("mcpproxy serve"), clioutput.ErrCodeConnectionFailed)
			}

			ctx, cancel := registryContext()
			defer cancel()
			enabled := catalogAddEnabled
			result, err := client.AddFromRegistry(ctx, source, id, catalogAddName, env, &enabled)
			if err != nil {
				return registryAddErrorOutput(err)
			}

			outputFormat := ResolveOutputFormat()
			if outputFormat == "json" || outputFormat == "yaml" {
				formatter, _ := GetOutputFormatter()
				out, _ := formatter.Format(result)
				fmt.Println(out)
				return nil
			}

			// FR-063: identical wording to 'registry add' and the Web/macOS "Add
			// to MCPProxy" action.
			fmt.Println(registryAddMessage(result.Name, result.Quarantined))
			return nil
		},
	}
	cmd.Flags().StringVar(&catalogAddName, "name", "", "Override the server name")
	cmd.Flags().StringArrayVar(&catalogAddEnv, "env", nil, "Set an environment variable (KEY=VALUE); repeatable")
	cmd.Flags().BoolVar(&catalogAddEnabled, "enabled", true, "Whether the added server is enabled")
	return cmd
}

// parseCatalogRef splits a "<source>/<id>" ref on the FIRST '/' only, since
// an official-protocol id is itself reverse-DNS-shaped and contains further
// slashes (e.g. "io.github.github/github-mcp-server").
func parseCatalogRef(ref string) (source, id string, err error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid catalog ref %q: expected '<source>/<id>'", ref)
	}
	return parts[0], parts[1], nil
}

// catalogRef is the '<source>/<id>' ref to print for an entry. The built-in
// reference entries' ids already start with "reference/", so their id alone is
// the ref (FindServerByID also accepts the doubled form). Other sources keep
// both parts: there an exact id "<id>" would win over "<source>/<id>".
func catalogRef(source, id string) string {
	if source == "reference" && strings.HasPrefix(id, "reference/") {
		return id
	}
	return source + "/" + id
}

// isShellSafeCatalogRef reports whether ref can be printed as part of a
// ready-to-paste shell command. The id comes from a registry, so an id with
// shell metacharacters (spaces, quotes, $, ;, backticks, ...) keeps the
// '<source>/<id>' placeholder in the search footer instead.
func isShellSafeCatalogRef(ref string) bool {
	if ref == "" {
		return false
	}
	for _, r := range ref {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("._-/@:+", r):
		default:
			return false
		}
	}
	return true
}

// catalogSearch is daemon-first with an in-process fallback (mirrors
// 'registry search'), so catalog discovery works whether or not a daemon is
// running.
func catalogSearch(ctx context.Context, cfg *config.Config, q, source, tag string, limit int) (*cliclient.CatalogSearchResponse, error) {
	if client, ok := newDaemonClient(cfg, nil); ok {
		if resp, derr := client.CatalogSearch(ctx, q, source, tag, limit); derr == nil {
			return resp, nil
		}
		// Fall through to in-process on daemon error.
	}
	// Load the effective registry list (built-in defaults + the user's
	// configured sources) once, here, so catalogSearchInProcess itself stays
	// a pure function over whatever registries.ListRegistries() currently
	// returns — which is also what makes it independently testable against a
	// fixture list (registries.SetRegistriesForTest).
	registries.SetRegistriesFromConfig(cfg)
	installMemoryPopularityProvider()
	return catalogSearchInProcess(ctx, cfg, q, source, tag, limit)
}

// catalogSearchInProcess mirrors handleCatalogSearch (internal/httpapi) but
// computes "added" directly from the loaded config, since the CLI's
// in-process fallback has no scoped caller to narrow against. It reads
// whatever registries.ListRegistries() currently returns rather than loading
// it itself — see catalogSearch, its only production caller.
func catalogSearchInProcess(ctx context.Context, cfg *config.Config, q, source, tag string, limit int) (*cliclient.CatalogSearchResponse, error) {
	// Source is applied inside SearchAll, BEFORE ranking/truncation to
	// limit — filtering after truncation could silently drop a narrower
	// source's real matches that simply lost out to an official/verified
	// source for one of the truncated top-`limit` slots (same fix as
	// httpapi.handleCatalogSearch).
	hits, sections, unavailable := registries.SearchAll(ctx, q, tag, limit, registries.SearchOptions{Source: source})

	resp := &cliclient.CatalogSearchResponse{Query: q, Unavailable: unavailable}
	if resp.Unavailable == nil {
		resp.Unavailable = []registries.SourceError{}
	}
	for _, h := range hits {
		resp.Results = append(resp.Results, catalogResultForConfig(cfg, h))
	}
	if sections != nil {
		resp.Sections = &cliclient.CatalogSections{}
		for _, h := range sections.Official {
			resp.Sections.Official = append(resp.Sections.Official, catalogResultForConfig(cfg, h))
		}
		for _, h := range sections.Popular {
			resp.Sections.Popular = append(resp.Sections.Popular, catalogResultForConfig(cfg, h))
		}
	}
	return resp, nil
}

// catalogResultForConfig builds a CatalogResult for hit, joining it against the
// loaded config the way REST does: Added, plus AddedServerName when exactly one
// configured server matches.
func catalogResultForConfig(cfg *config.Config, hit registries.CatalogHit) registries.CatalogResult {
	isAdded, name := catalogAddedFromConfig(cfg)(hit)
	result := registries.ToCatalogResult(hit, isAdded)
	result.AddedServerName = name
	return result
}

// catalogAddedFromConfig returns a resolver reporting whether a catalog hit
// matches an already-configured server (contracts/rest-api.md#catalog "added")
// and, only for a unique match, that server's name (mirrors
// httpapi.catalogAddedResolver): a registry-sourced server also needs a
// matching source, a manual add matches on install target alone.
func catalogAddedFromConfig(cfg *config.Config) func(registries.CatalogHit) (bool, string) {
	byRegistryAndTarget := make(map[string][]string)
	byTargetOnly := make(map[string][]string)
	dependsOn := make(map[string][]string)
	if cfg != nil {
		for _, s := range cfg.Servers {
			if s == nil {
				continue
			}
			dependsOn[s.Name] = s.DependsOn
			target := catalogInstallTargetForConfigServer(s)
			if s.SourceRegistryID == "" {
				// Manual add: matches any source by install target alone.
				byTargetOnly[target] = append(byTargetOnly[target], s.Name)
			} else {
				// Registry-sourced: must also match its own source, so it
				// never falsely matches a different source's identical
				// install target (contracts/rest-api.md#catalog "added").
				key := s.SourceRegistryID + "\x00" + target
				byRegistryAndTarget[key] = append(byRegistryAndTarget[key], s.Name)
			}
		}
	}
	return func(h registries.CatalogHit) (bool, string) {
		res := registries.ToCatalogResult(h, false)
		target := registries.CatalogInstallTarget(res.Install)
		names := append([]string(nil), byRegistryAndTarget[h.Source+"\x00"+target]...)
		names = append(names, byTargetOnly[target]...)
		names = slices.DeleteFunc(names, func(n string) bool { return !registries.RecipeServicesMet(res, dependsOn[n]) })
		if len(names) == 0 {
			return false, ""
		}
		// De-duplicate defensively so a malformed legacy configuration with a
		// repeated name is not reported as ambiguous.
		unique := make(map[string]struct{}, len(names))
		for _, name := range names {
			unique[name] = struct{}{}
		}
		if len(unique) == 1 {
			return true, names[0]
		}
		return true, ""
	}
}

func catalogInstallTargetForConfigServer(s *config.ServerConfig) string {
	return registries.CatalogInstallTarget(registries.CatalogInstall{
		URL:     s.URL,
		Command: s.Command,
		Args:    s.Args,
	})
}

// renderCatalogSearch prints a search response as a table (or the raw
// formatter output for json/yaml).
func renderCatalogSearch(formatter clioutput.OutputFormatter, resp *cliclient.CatalogSearchResponse) error {
	if _, isTable := formatter.(*clioutput.TableFormatter); isTable {
		if resp.Sections != nil {
			// Popular first when it has entries (popularity if available, else
			// the curated Official list), and never an empty section's header
			// and table (Spec 109 D35). Same order as the Web UI and macOS.
			printed := false
			section := func(title string, rows []registries.CatalogResult) {
				if len(rows) == 0 {
					return
				}
				if printed {
					fmt.Println()
				}
				fmt.Println(title + ":")
				printCatalogTable(formatter, rows)
				printed = true
			}
			section("Popular", resp.Sections.Popular)
			section("Official", resp.Sections.Official)
			if !printed {
				printCatalogTable(formatter, nil)
			}
		} else {
			printCatalogTable(formatter, resp.Results)
		}
		for _, u := range resp.Unavailable {
			if u.Fallback != "" {
				// The live fetch failed but its cached listing answered
				// (Spec 109 D35); the rows above are marked (cached).
				fmt.Printf("⚠ %s unavailable: %s; showing matches from its cached list\n", u.Source, u.Reason)
				continue
			}
			fmt.Printf("⚠ %s unavailable: %s\n", u.Source, u.Reason)
		}
		return nil
	}
	out, err := formatter.Format(resp)
	if err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}

func printCatalogTable(formatter clioutput.OutputFormatter, results []registries.CatalogResult) {
	headers := []string{"SOURCE", "ID", "TITLE", "TRANSPORT", "ADDED"}
	rows := make([][]string, 0, len(results))
	for _, r := range results {
		added := ""
		if r.Added {
			added = "✓"
		}
		source := r.Source
		if r.FromCache {
			source += " (cached)"
		}
		rows = append(rows, []string{source, escapeCatalogText(r.ID), sanitizeDescriptionCell(r.Title, 40), escapeCatalogText(r.Transport), added})
	}
	out, err := formatter.FormatTable(headers, rows)
	if err == nil {
		fmt.Print(out)
	}
	ref := "<source>/<id>"
	if len(results) > 0 {
		if r := catalogRef(results[0].Source, results[0].ID); isShellSafeCatalogRef(r) {
			ref = r
		}
	}
	fmt.Printf("Found %d results. Add one with: mcpproxy catalog add %s\n", len(results), ref)
	// A recipe runs a command on this machine: say so before anyone adds it.
	var recipes []string
	for _, r := range results {
		if len(r.Services) > 0 {
			recipes = append(recipes, escapeCatalogText(r.ID))
		}
	}
	if len(recipes) > 0 {
		fmt.Printf("Adding %s also adds and runs a service (a command on this machine) once the server is approved; see 'mcpproxy catalog show <ref>'.\n", strings.Join(recipes, ", "))
	}
}

// escapeCatalogText escapes control and format runes in registry-supplied
// text (GH #938) WITHOUT truncating it. sanitizeCell(s, 0) still caps at
// detect.MaxEvidenceLen (200 runes), which would cut catalog IDs that
// `catalog add` must match exactly and hide the tail of an install command
// the operator is reviewing.
func escapeCatalogText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// escapeCatalogProse is escapeCatalogText for free text: runs of ASCII
// whitespace collapse to one space first, as sanitizeDescriptionCell does.
func escapeCatalogProse(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		switch r {
		case ' ', '\n', '\r', '\t', '\v', '\f':
			pendingSpace = b.Len() > 0
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return escapeCatalogText(b.String())
}

func renderCatalogShow(formatter clioutput.OutputFormatter, result registries.CatalogResult) error {
	if _, isTable := formatter.(*clioutput.TableFormatter); isTable {
		// Every string below comes from a remote registry; escape it like
		// upstream tool text so it cannot drive the terminal (GH #938).
		fmt.Printf("%s\n", escapeCatalogProse(result.Title))
		fmt.Printf("  ref:         %s\n", escapeCatalogText(catalogRef(result.Source, result.ID)))
		if result.Publisher != "" {
			fmt.Printf("  publisher:   %s\n", escapeCatalogText(result.Publisher))
		}
		fmt.Printf("  official:    %v\n", result.Official)
		fmt.Printf("  verified:    %v\n", result.Verified)
		fmt.Printf("  transport:   %s\n", escapeCatalogText(result.Transport))
		if result.Install.URL != "" {
			fmt.Printf("  install url: %s\n", escapeCatalogText(result.Install.URL))
		} else {
			fmt.Printf("  install cmd: %s\n", escapeCatalogText(strings.Join(append([]string{result.Install.Command}, result.Install.Args...), " ")))
		}
		if result.Description != "" {
			fmt.Printf("  description: %s\n", escapeCatalogProse(result.Description))
		}
		for _, in := range result.RequiredInputs {
			secret := ""
			if in.SecretLike {
				secret = " (secret)"
			}
			fmt.Printf("  requires:    %s%s\n", escapeCatalogText(in.Name), secret)
		}
		for _, svc := range result.Services {
			fmt.Printf("  service:     %s: %s\n", escapeCatalogText(svc.Name),
				escapeCatalogText(strings.Join(append([]string{cmp.Or(svc.Command, "image "+svc.Image)}, svc.Args...), " ")))
		}
		fmt.Printf("  added:       %v\n", result.Added)
		return nil
	}
	out, err := formatter.Format(result)
	if err != nil {
		return err
	}
	fmt.Println(out)
	return nil
}
