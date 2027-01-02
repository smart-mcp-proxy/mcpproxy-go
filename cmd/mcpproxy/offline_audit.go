package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server"
)

// offlineAuditWarnings receives the one warning an offline command prints when
// it could not record a change. Stderr keeps `-o json` clean; tests swap it.
var offlineAuditWarnings io.Writer = os.Stderr

// offlineAuditor writes the admin_action lines of a command that changes the
// rules while the core is stopped (Spec 133 FR-021). The command holds
// config.db open for as long as it lives, so no core of this data directory
// runs beside it and the command is the file's only writer.
//
// The file is opened at the first change, so a command that changes nothing
// never creates it. A failure is warned about once and never fails the
// command. It is used from one goroutine.
type offlineAuditor struct {
	path string

	sink   audit.Sink
	writer runtime.AdminAuditor
	warned bool
}

// newOfflineAuditor returns nil when there is no audit file to write to: the
// stdout sink is the core's, never an offline command's.
func newOfflineAuditor(cfg *config.Config) *offlineAuditor {
	resolved, _, err := config.EffectiveAuditLog(cfg, config.TransportHTTP)
	if err != nil || !resolved.Enabled || resolved.Path == "" {
		return nil
	}
	return &offlineAuditor{path: resolved.Path}
}

// AdminAction implements runtime.AdminAuditor. A record the proxy's policy
// decided keeps that attribution; every other one is the command's.
func (a *offlineAuditor) AdminAction(ctx context.Context, rec runtime.AdminRecord) {
	if a.sink == nil {
		// The core resolves a relative path from its own working directory,
		// which this command cannot know. A line in some other directory would
		// be lost without anyone noticing, so it is refused out loud.
		if !filepath.IsAbs(a.path) {
			a.warn(fmt.Errorf("audit_log.path %q is relative to the directory the core runs in; set an absolute path", a.path))
			return
		}
		sink, err := audit.NewAppendSink(a.path)
		if err != nil {
			a.warn(err)
			return
		}
		a.sink, a.writer = sink, server.NewAdminAuditor(sink, nil)
	}
	if rec.Decider == nil {
		rec.Decider = &runtime.Decider{Kind: runtime.DeciderCLIOffline}
	}
	rejected, failed := audit.BuildFailures(), a.sink.WriteFailures()
	a.writer.AdminAction(ctx, rec)
	switch {
	case audit.BuildFailures() != rejected:
		a.warn(fmt.Errorf("the %s line was not valid", rec.Action))
	case a.sink.WriteFailures() != failed:
		a.warn(fmt.Errorf("cannot write to %s", a.path))
	}
}

func (a *offlineAuditor) warn(err error) {
	if a.warned {
		return
	}
	a.warned = true
	fmt.Fprintf(offlineAuditWarnings, "Warning: this change was not recorded in the audit log: %v\n", err)
}

func (a *offlineAuditor) close() {
	if a != nil && a.sink != nil {
		if err := a.sink.Close(); err != nil {
			a.warn(err)
		}
	}
}
