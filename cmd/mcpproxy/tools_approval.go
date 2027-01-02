package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
)

var (
	// tools approve/reject flags
	toolsApprovalServer string // --server scoping
	toolsApprovalAll    bool   // --all (requires --server)
)

func newToolsApproveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approve [<server>:<tool>...]",
		Short: "Approve tools pending tool-level quarantine (Spec 032)",
		Long: `Approve one or more tools that are pending or changed in tool-level
quarantine, clearing them for use without the Web UI or MCP. Approving does not
enable a tool that was blocked or disabled; 'mcpproxy tools enable' does.

Targets may be given as <server>:<tool> pairs, or as bare tool names when
scoped with --server. Use --server <name> --all to approve every pending or
changed tool for a server. For the unified review workflow, use
'mcpproxy review approve <server> --tools ...'.

Examples:
  mcpproxy tools approve github:create_issue
  mcpproxy tools approve github:create_issue github:list_repos
  mcpproxy tools approve --server github create_issue list_repos
  mcpproxy tools approve --server github --all`,
		RunE: func(_ *cobra.Command, args []string) error {
			return runToolsApproval(args, false)
		},
	}
	cmd.Flags().StringVarP(&toolsApprovalServer, "server", "s", "", "Scope bare tool names to this server (required with --all)")
	cmd.Flags().BoolVar(&toolsApprovalAll, "all", false, "Approve all pending/changed tools for --server")
	return cmd
}

func newToolsRejectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reject [<server>:<tool>...]",
		Short: "Reject (block) tools pending tool-level quarantine (Spec 032)",
		Long: `Reject one or more tools pending tool-level quarantine. Reject maps to the
"block" action: the tool is atomically approved AND disabled (hidden), so it is
never left in the approved+enabled state. Mirrors the Web UI "Block" button.

Targets may be given as <server>:<tool> pairs, or as bare tool names when
scoped with --server. Use --server <name> --all to reject every pending or
changed tool for a server. For the unified review workflow, use
'mcpproxy review reject <server> --tools ...'.

Examples:
  mcpproxy tools reject github:delete_repo
  mcpproxy tools reject --server github delete_repo force_push
  mcpproxy tools reject --server github --all`,
		RunE: func(_ *cobra.Command, args []string) error {
			return runToolsApproval(args, true)
		},
	}
	cmd.Flags().StringVarP(&toolsApprovalServer, "server", "s", "", "Scope bare tool names to this server (required with --all)")
	cmd.Flags().BoolVar(&toolsApprovalAll, "all", false, "Reject all pending/changed tools for --server")
	return cmd
}

// resolveToolApprovalTargets validates approve/reject invocation flags and
// returns the per-server tool grouping.
//
//   - With all=true: requires a non-empty server and no positional args, and
//     returns {server: nil} with allMode=true (caller issues a single
//     approve-all/block-all call for that server).
//   - Otherwise: each positional arg is either an explicit "<server>:<tool>"
//     pair (the colon form takes precedence) or a bare tool name scoped to the
//     --server flag. Bare names without --server are rejected.
func resolveToolApprovalTargets(args []string, server string, all bool) (groups map[string][]string, allMode bool, err error) {
	if all {
		if server == "" {
			return nil, false, fmt.Errorf("--all requires --server <name>")
		}
		if len(args) > 0 {
			return nil, false, fmt.Errorf("--all cannot be combined with explicit <server>:<tool> targets")
		}
		return map[string][]string{server: nil}, true, nil
	}

	if len(args) == 0 {
		return nil, false, fmt.Errorf("no targets specified: provide <server>:<tool> args, or use --server <name> --all")
	}

	groups = make(map[string][]string)
	for _, arg := range args {
		if strings.Contains(arg, ":") {
			srv, tool, parseErr := parseServerTool(arg)
			if parseErr != nil {
				return nil, false, parseErr
			}
			groups[srv] = append(groups[srv], tool)
			continue
		}
		// Bare tool name — must be scoped via --server.
		if server == "" {
			return nil, false, fmt.Errorf("invalid target %q: use <server>:<tool> format or scope bare names with --server", arg)
		}
		groups[server] = append(groups[server], arg)
	}
	return groups, false, nil
}

// stillDisabledLookupTimeout bounds each read behind the still-disabled note.
// The reads have their own deadline, so a slow one never costs the approval.
var stillDisabledLookupTimeout = 5 * time.Second

// heldToolNames names the server's tools that wait for review. It only feeds
// the still-disabled note, so a failed read names none.
func heldToolNames(client *cliclient.Client, server string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), stillDisabledLookupTimeout)
	defer cancel()
	tools, err := client.GetServerTools(ctx, server)
	if err != nil {
		return nil
	}
	var names []string
	for _, t := range tools {
		if s := getStringField(t, "approval_status"); s == "pending" || s == "changed" {
			names = append(names, getStringField(t, "name"))
		}
	}
	return names
}

// stillDisabledTools returns which of names are disabled after an approval.
// Tools the server config denies are left out: `tools enable` cannot enable
// them. The approval is already done, so a failed read names none.
func stillDisabledTools(client *cliclient.Client, server string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), stillDisabledLookupTimeout)
	defer cancel()
	tools, err := client.GetServerTools(ctx, server)
	if err != nil {
		return nil
	}
	var out []string
	for _, t := range tools {
		if name := getStringField(t, "name"); slices.Contains(names, name) && toolStateCell(t) == "disabled" {
			out = append(out, name)
		}
	}
	return out
}

// noteToolsStillDisabled says that an approval left tools disabled, and how to
// enable them. It goes to stderr so JSON/YAML stdout stays parseable.
func noteToolsStillDisabled(server string, names []string) {
	for _, name := range names {
		target := shellQuoteArg(cliSafeText(server + ":" + name))
		if strings.HasPrefix(target, "-") {
			target = "-- " + target
		}
		fmt.Fprintf(os.Stderr, "Note: tool '%s' on server '%s' is still disabled; approving does not enable it. Enable it with: mcpproxy tools enable %s\n",
			cliSafeText(name), cliSafeText(server), target)
	}
}

// runToolsApproval implements the `tools approve` and `tools reject` commands.
// When block is true it calls the block endpoint (approve+disable); otherwise
// it approves. Each server group is processed independently; the command exits
// non-zero if any group fails but still attempts the rest.
func runToolsApproval(args []string, block bool) error {
	groups, allMode, err := resolveToolApprovalTargets(args, toolsApprovalServer, toolsApprovalAll)
	if err != nil {
		return err
	}

	client, _, err := newSecurityCLIClient()
	if err != nil {
		return err
	}

	verb := "approve"
	pastTense := "approved"
	if block {
		verb = "reject"
		pastTense = "blocked"
	}

	// Deterministic ordering for stable output and JSON results.
	servers := make([]string, 0, len(groups))
	for srv := range groups {
		servers = append(servers, srv)
	}
	sort.Strings(servers)

	type serverResult struct {
		Server string   `json:"server"`
		All    bool     `json:"all,omitempty"`
		Tools  []string `json:"tools,omitempty"`
		Count  int      `json:"count"`
		Error  string   `json:"error,omitempty"`
	}

	var results []serverResult
	anyFailed := false
	disabled := make(map[string][]string) // approved tools that stay disabled
	defer func() {
		for _, srv := range servers {
			noteToolsStillDisabled(srv, disabled[srv])
		}
	}()
	for _, srv := range servers {
		tools := groups[srv]
		var count int
		var callErr error
		if block {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			count, callErr = client.BlockTools(ctx, srv, tools, allMode)
			cancel()
		} else {
			named := tools
			if allMode {
				named = heldToolNames(client, srv)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			count, callErr = client.ApproveTools(ctx, srv, tools, allMode)
			cancel()
			if callErr == nil && count > 0 {
				disabled[srv] = stillDisabledTools(client, srv, named)
			}
		}
		res := serverResult{Server: srv, All: allMode, Tools: tools, Count: count}
		if callErr != nil {
			anyFailed = true
			res.Error = callErr.Error()
		}
		results = append(results, res)
	}

	format := ResolveOutputFormat()
	if format == "json" || format == "yaml" {
		if ferr := formatAndPrint(format, results); ferr != nil {
			return ferr
		}
		if anyFailed {
			return fmt.Errorf("one or more servers failed to %s", verb)
		}
		return nil
	}

	// Table / human-readable output: one line per server group.
	for _, res := range results {
		if res.Error != "" {
			fmt.Fprintf(os.Stderr, "FAILED  %s: %s\n", res.Server, res.Error)
			continue
		}
		scope := fmt.Sprintf("%d tool(s)", res.Count)
		if res.All {
			scope = fmt.Sprintf("all pending/changed (%d tool(s))", res.Count)
		}
		fmt.Printf("OK      %s: %s %s\n", res.Server, pastTense, scope)
	}

	if anyFailed {
		return fmt.Errorf("one or more servers failed to %s (see above)", verb)
	}
	return nil
}
