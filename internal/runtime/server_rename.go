package runtime

import (
	"fmt"
	"slices"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// ServerRenameConflictError refuses a rename that would change what can reach
// the server: the new name is already referenced (a profile, a tool rule, an
// access grant), or a wildcard rule matches the two names differently. The
// operator edits the reference first. REST answers 409.
type ServerRenameConflictError struct{ Message string }

func (e *ServerRenameConflictError) Error() string { return e.Message }

// RenameServerResult is what a rename did.
type RenameServerResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Moved counts, per store, the records that moved to the new name; Purged
	// what the purge of the old name deleted (history that is keyed by the
	// name and not moved).
	Moved  map[string]int `json:"moved"`
	Purged map[string]int `json:"purged"`
	// Profiles lists the profiles whose server list or tool rules were
	// rewritten.
	Profiles []string `json:"profiles"`
}

// RenameServer renames a server in one config commit: the entry, every
// reference to it in the configuration (profile server lists, allow/deny/
// classify rules, server-edition access grants) and, in the same bbolt
// transaction as the row, its trust and credential state and the scope of
// the agent tokens that name it (storage.renameServerTx). The server keeps
// its approvals, quarantine state and OAuth login; its instance is replaced,
// so a running server reconnects under the new name.
func (r *Runtime) RenameServer(from, to string) (*RenameServerResult, error) {
	to = strings.TrimSpace(to)
	res := &RenameServerResult{From: from, To: to, Moved: map[string]int{}, Purged: map[string]int{}, Profiles: []string{}}
	committed, err := r.Commit("rename_server", func(tx *CommitTx) error {
		profiles, err := tx.RenameServer(from, to)
		res.Profiles = profiles
		return err
	})
	if err != nil {
		return nil, err
	}
	if committed != nil {
		if rep, ok := committed.Purged[from]; ok {
			if rep.Moved != nil {
				res.Moved = rep.Moved
			}
			if rep.Deleted != nil {
				res.Purged = rep.Deleted
			}
		}
	}
	return res, nil
}

// RenameServer renames the entry from to the new name to and rewrites every
// configuration reference to it. It returns the profiles it rewrote. The
// storage step moves the server's records (ServerCommitBatch.Renames).
func (tx *CommitTx) RenameServer(from, to string) ([]string, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return nil, &ValidationError{Field: "new_name", Message: "the new server name is required"}
	}
	if to == from {
		return nil, &ValidationError{Field: "new_name", Message: "the new name equals the current name"}
	}
	// '*' is the wildcard of token scopes, access grants and tool rules: a
	// reference rewritten to a name containing it would reach other servers.
	if strings.Contains(to, "*") {
		return nil, &ValidationError{Field: "new_name", Message: "the new server name must not contain '*'"}
	}
	i := tx.entryIndex(from)
	if i < 0 {
		return nil, &ServerNotFoundError{Name: from}
	}
	if tx.created[from] || tx.replaced[from] || tx.renamed[from] != "" {
		return nil, fmt.Errorf("%w: %q was already created, replaced or renamed in this commit", ErrCommitInvariant, from)
	}
	if tx.entry(to) != nil || tx.baseNames[to] {
		return nil, &ServerExistsError{Name: to}
	}
	stored, err := tx.loadStored()
	if err != nil {
		return nil, fmt.Errorf("failed to read stored servers: %w", err)
	}
	if _, ok := stored[to]; ok {
		return nil, &ServerExistsError{Name: to}
	}

	var tools []string
	if sm := tx.r.storageManager; sm != nil {
		records, err := sm.ListToolApprovals(from)
		if err != nil {
			return nil, fmt.Errorf("failed to read the server's tools: %w", err)
		}
		for _, rec := range records {
			tools = append(tools, rec.ToolName)
		}
	}
	// Errors the configuration already had are not this rename's to report;
	// any new one (an invalid name, or a rewritten profile rule the boot path
	// would refuse to load) refuses it.
	known := map[string]bool{}
	for _, e := range tx.next.ValidateDetailed() {
		known[e.Field+"\x00"+e.Message] = true
	}
	profiles, err := renameServerReferences(tx.next, from, to, tools)
	if err != nil {
		return nil, err
	}

	cp := config.CopyServerConfig(tx.next.Servers[i])
	cp.Name = to
	if err := tx.validateServerSecretPolicy(cp); err != nil {
		return nil, err
	}
	tx.next.Servers[i] = cp
	for _, e := range tx.next.ValidateDetailed() {
		if !known[e.Field+"\x00"+e.Message] {
			return nil, &ValidationError{Field: "new_name", Message: e.Message}
		}
	}
	tx.removed[from] = true
	tx.created[to] = true
	if tx.renamed == nil {
		tx.renamed = map[string]string{}
	}
	tx.renamed[from] = to
	return profiles, nil
}

// renameServerReferences rewrites the references to from in cfg and returns
// the profiles it changed. It refuses (*ServerRenameConflictError) whenever
// the rewrite could change access: a reference to the new name already
// exists (it would start to reach the server), or a wildcard rule matches the
// server's tools differently under the two names. tools are the server's
// known tool names; a placeholder tool covers patterns no known tool reaches.
func renameServerReferences(cfg *config.Config, from, to string, tools []string) ([]string, error) {
	conflict := func(format string, a ...any) error {
		return &ServerRenameConflictError{Message: fmt.Sprintf(format, a...) + "; edit it before renaming"}
	}
	probe := append(slices.Clone(tools), "", "*")
	rewritePattern := func(where, p string) (string, error) {
		server, rest, hasSep := strings.Cut(p, ":")
		if hasSep && !strings.Contains(server, "*") {
			switch server {
			case from:
				return to + ":" + rest, nil
			case to:
				return "", conflict("%s rule %q already names %q", where, p, to)
			}
			return p, nil
		}
		// The rule's own tool segment is probed too, so a rule about a tool
		// the server does not expose yet is checked as well.
		for _, t := range append(probe, rest) {
			if profile.PatternMatches(p, from+":"+t) != profile.PatternMatches(p, to+":"+t) {
				return "", conflict("%s rule %q matches %q and %q differently", where, p, from+":"+t, to+":"+t)
			}
		}
		return p, nil
	}

	var changed []string
	for pi := range cfg.Profiles {
		p := &cfg.Profiles[pi]
		where := fmt.Sprintf("profile %q", p.Name)
		touched := false
		if slices.Contains(p.Servers, to) {
			return nil, conflict("%s already lists %q", where, to)
		}
		if idx := slices.Index(p.Servers, from); idx >= 0 {
			servers := slices.Clone(p.Servers)
			servers[idx] = to
			p.Servers = servers
			touched = true
		}
		if p.Tools != nil {
			rules := *p.Tools
			for _, list := range []*[]string{&rules.Allow, &rules.Deny} {
				out := slices.Clone(*list)
				for k, pat := range out {
					np, err := rewritePattern(where, pat)
					if err != nil {
						return nil, err
					}
					if np != pat {
						out[k] = np
						touched = true
					}
				}
				*list = out
			}
			if len(rules.Classify) > 0 {
				classify := make(map[string]string, len(rules.Classify))
				for key, tier := range rules.Classify {
					if strings.HasPrefix(key, to+":") {
						return nil, conflict("%s classify entry %q already names %q", where, key, to)
					}
					if rest, ok := strings.CutPrefix(key, from+":"); ok {
						key = to + ":" + rest
						touched = true
					}
					classify[key] = tier
				}
				rules.Classify = classify
			}
			p.Tools = &rules
		}
		if touched {
			changed = append(changed, p.Name)
		}
	}

	if err := renameServerEditionReferences(cfg, from, to, conflict); err != nil {
		return nil, err
	}
	if changed == nil {
		changed = []string{}
	}
	return changed, nil
}

// renamedStoredView returns stored with each rename target aliased to its
// source's row, so the admission gate treats the renamed entry as the server
// it already is, not as a first-seen one.
func renamedStoredView(stored map[string]*config.ServerConfig, renamed map[string]string) map[string]*config.ServerConfig {
	for from, to := range renamed {
		if sc, ok := stored[from]; ok {
			stored[to] = sc
		}
	}
	return stored
}
