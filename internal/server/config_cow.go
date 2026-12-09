package server

import (
	"errors"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// configWithAppendedServer returns a NEW *config.Config carrying every server
// current already had plus sc. It never writes through current.
//
// runtime.Config() hands back the PUBLISHED configuration snapshot — the very
// pointer other goroutines read concurrently and lock-free. Appending to
// current.Servers in place writes that shared struct's slice header (and, when
// append has spare capacity, the backing array), while readers are ranging over
// it: a data race under the Go memory model, and a reader can observe a length
// that is already past the element it is about to read.
//
// The set of concurrent readers is not hypothetical and keeps growing: the
// background LoadConfiguredServers / DiscoverAndIndexTools passes, the httpapi
// handlers, and — since the server edition's per-user door — an
// api.AdminServersProvider call on every authenticated request.
//
// Copy-on-write is the convention this package already follows for the config
// snapshot (see add_registry_source.go and addServerInternal); this is the one
// helper both server-append sites share so a third cannot drift back to an
// in-place append. The clone is shallow by design: only the Servers slice is
// being changed, and every *ServerConfig in it is treated as read-only by
// everything that reads a published snapshot.
//
// Returns nil when current is nil, so callers keep their existing nil guard.
func configWithAppendedServer(current *config.Config, sc *config.ServerConfig) *config.Config {
	if current == nil {
		return nil
	}
	updated := *current
	servers := append([]*config.ServerConfig(nil), current.Servers...)
	// Replace a same-name entry instead of appending a second one: two
	// entries under one name make every name-keyed reader ambiguous.
	replaced := false
	for i, existing := range servers {
		if existing != nil && existing.Name == sc.Name {
			servers[i] = sc
			replaced = true
			break
		}
	}
	if !replaced {
		servers = append(servers, sc)
	}
	updated.Servers = servers
	return &updated
}

// ServerExistsError is returned when a create-only add names a server that is
// already configured. Its text is part of the contract: the REST 409 mapping,
// cliclient, `upstream add --if-not-exists` and the registry add all match on
// "already exists". Since Spec 116 the runtime's commit raises it.
type ServerExistsError = runtime.ServerExistsError

// createServer is the single create-only door for new upstream servers. It is
// one config commit (Spec 116): the existence check runs against the live
// configuration (and any row still stored under the name) inside the commit
// lock, and the live config, storage and the file all receive the server
// before this returns. configCommitMu gives the exclusion the old createMu
// gave. On any error nothing has been written.
func (s *Server) createServer(sc *config.ServerConfig) error {
	_, err := s.createServerCommitted(sc, nil)
	return err
}

// createServerCommitted is createServer returning the entry AS COMMITTED,
// read from the create commit's own snapshot (issue #1698, review round 2):
// the admission gate may have quarantined it, and a later commit must not
// leak into what this add is recorded as. It falls back to sc only when the
// commit published no snapshot naming the server. svcs are services the server
// needs: they are added in the same commit, so a failed add writes none.
func (s *Server) createServerCommitted(sc *config.ServerConfig, svcs []config.ServiceConfig) (*config.ServerConfig, error) {
	if h := s.createAfterConfigRead; h != nil {
		h(sc.Name)
	}
	res, err := s.runtime.Commit("create_server", func(tx *runtime.CommitTx) error {
		if err := tx.CreateServer(sc); err != nil {
			return err
		}
		if len(svcs) == 0 {
			return nil
		}
		return tx.MutateGlobal(func(cfg *config.Config) error { return runtime.EnsureServices(cfg, svcs) })
	})
	if err == nil {
		if res != nil && res.Snapshot != nil {
			if live := res.Snapshot.GetServer(sc.Name); live != nil {
				return live, nil
			}
		}
		return sc, nil
	}
	var exists *ServerExistsError
	if errors.As(err, &exists) {
		return nil, exists
	}
	if errors.Is(err, storage.ErrUpstreamExists) {
		return nil, &ServerExistsError{Name: sc.Name}
	}
	var conflict *runtime.ServiceConflictError
	if errors.As(err, &conflict) {
		return nil, conflict // about the recipe's service, not the server: say so as it is
	}
	return nil, fmt.Errorf("failed to save server: %w", err)
}

// configWithoutServer returns a NEW *config.Config that omits the named server,
// or nil when current is nil or does not list it. Copy-on-write for the same
// reason as configWithAppendedServer.
func configWithoutServer(current *config.Config, name string) *config.Config {
	if current == nil {
		return nil
	}
	found := false
	servers := make([]*config.ServerConfig, 0, len(current.Servers))
	for _, existing := range current.Servers {
		if existing != nil && existing.Name == name {
			found = true
			continue
		}
		servers = append(servers, existing)
	}
	if !found {
		return nil
	}
	updated := *current
	updated.Servers = servers
	return &updated
}

// removeServerFromConfig removes a server through one config commit (Spec 116):
// the live config, its storage row and its whole purge set (tool and prompt
// approvals, OAuth tokens and DCR client, scan reports and jobs, integrity
// baseline, call history, tool hashes; PR2), and the file lose it together,
// and the commit purges its tools from the index and its in-memory state. A
// delete followed immediately by an add of the same name therefore always
// succeeds, starts clean (#1562), and no later save can resurrect the server
// (#1559). Unknown names fail with runtime.ErrServerNotFound. It returns what
// the purge deleted.
func (s *Server) removeServerFromConfig(name string) (storage.PurgeReport, error) {
	if s.runtime == nil {
		return storage.PurgeReport{}, fmt.Errorf("runtime not available")
	}
	// The informational-scan bookkeeping of a removed server is forgotten by
	// the purge observer (forgetInformationalScansOnPurge), which runs only
	// after the commit persisted: a removal that fails to persist leaves the
	// server configured and must keep its known mark and retry budget.
	res, err := s.runtime.Commit("remove_server", func(tx *runtime.CommitTx) error {
		return tx.RemoveServer(name)
	})
	if err != nil {
		return storage.PurgeReport{}, err
	}
	rep := storage.PurgeReport{Server: name}
	if res != nil {
		if r, ok := res.Purged[name]; ok {
			rep = r
		}
	}
	return rep, nil
}
