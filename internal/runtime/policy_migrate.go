package runtime

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-060, T038: first-start migration and the startup load.

// policyBackupSuffix is the infix of the config backup the migration writes.
const policyBackupSuffix = ".pre-policy."

// bootstrapPolicy loads the policy at startup, before the config service
// exists, and overlays the Spec 108 keys of cfg with the projection of the
// policy in force. It never fails the start: every problem is a health state
// that keeps the previous policy, or the Spec 108 keys, in force.
func bootstrapPolicy(sm *storage.Manager, cfg *config.Config, cfgPath string, logger *zap.Logger) *policyStore {
	if logger == nil {
		logger = zap.NewNop()
	}
	path := config.ResolvePolicyFilePath(cfg, cfgPath)
	ps := newPolicyStore(sm, path, logger)
	if sm == nil || cfg == nil {
		return ps
	}
	// A shell runtime: the config file is written directly (no config service
	// yet) and no session exists to notify.
	shell := &Runtime{policy: ps, logger: logger, cfg: cfg, cfgPath: cfgPath}
	shell.loadPolicyAtStartup(cfg)
	return ps
}

// loadPolicyAtStartup is the startup sequence: recover a staged write, then
// load the file against the stored head, or migrate.
func (r *Runtime) loadPolicyAtStartup(cfg *config.Config) {
	ps := r.policy
	if err := ps.sm.EnsurePolicyBuckets(); err != nil {
		// The Spec 108 keys stay in force with their pre-#2315 meaning.
		cfg.Profiles, _ = policy.LegacyProfilesBeforeAllServers(cfg.Profiles)
		ps.setHealth(PolicyStateInvalidFile, "policy storage unavailable: "+err.Error())
		ps.mu.Lock()
		ps.writeBlocked = err
		ps.mu.Unlock()
		return
	}
	loaded := config.Config{Profiles: cfg.Profiles, AnonymousProfile: cfg.AnonymousProfile, PolicyMirror: cfg.PolicyMirror}
	recovered := r.recoverPolicyPending()

	head, headDoc, herr := ps.headRevision()
	if herr != nil {
		r.logger.Error("stored policy revision unreadable", zap.Error(herr))
	}
	// migrated: this start converted the configuration. The generated copy
	// then differs from what was loaded only by what the conversion itself
	// changed (a dropped "*" servers entry), which is not a hand edit (#2388).
	migrated := false
	data, exists, rerr := ps.readPolicyFile()
	if rerr != nil {
		r.logger.Error("policy file unreadable", zap.String("path", ps.path), zap.Error(rerr))
	}
	switch {
	case rerr != nil:
		r.adoptHeadOrRefuse(head, headDoc, "the policy file cannot be read: "+rerr.Error())
	case exists && head != nil && headDoc != nil && policyFileHash(data) == head.FileHash:
		r.adoptHead(head, headDoc)
		ps.fileHash = head.FileHash
	case exists:
		doc, err := loadDocument(data)
		if err != nil {
			r.logger.Error("policy file is invalid; the previous revision stays in force",
				zap.String("path", ps.path), zap.Error(err))
			ps.setRejected(policyFileHash(data))
			r.adoptHeadOrRefuse(head, headDoc, err.Error())
			break
		}
		if head != nil && headDoc != nil {
			// The edit is loaded once the runtime is up (policyAfterBoot), with
			// the binding guard, as a running reload would; the stored head is
			// in force until then.
			r.adoptHead(head, headDoc)
			ps.fileHash = head.FileHash
			ps.bootEdit = true
			break
		}
		// No revision yet: a hand-written first file, put in force now.
		if _, err := r.commitPolicyDocLocked(policyCommitInput{
			doc: doc, source: PolicySourceFile, actor: storage.PolicyActor{Kind: "file"},
			fileBytes: data, writeFile: false,
		}); err != nil {
			r.logger.Error("policy file could not be put in force", zap.Error(err))
			ps.setRejected(policyFileHash(data))
			r.adoptHeadOrRefuse(head, headDoc, err.Error())
		}
	case head != nil && headDoc != nil:
		r.adoptHead(head, headDoc)
		ps.setHealth(PolicyStateInvalidFile, fmt.Sprintf("the policy file %s is missing; revision %d stays in force and the next policy write recreates the file", ps.path, head.ID))
	default:
		if err := r.migratePolicy(cfg, true); err != nil {
			r.logger.Error("policy migration failed; the existing profile configuration stays in force and policy writes are blocked",
				zap.Error(err))
			// The configuration stays in force with its pre-#2315 meaning:
			// a "*" servers entry matched no server, so it does not become
			// the all-servers scope here either.
			cfg.Profiles, _ = policy.LegacyProfilesBeforeAllServers(cfg.Profiles)
			ps.mu.Lock()
			ps.writeBlocked = err
			ps.mu.Unlock()
			ps.setHealth(PolicyStateInvalidFile, "migration failed: "+err.Error())
			return
		}
		migrated = true
	}

	snap := ps.Snapshot()
	if !snap.Active {
		return
	}
	edited := config.MirrorEdited(&loaded, snap.Mirror.Profiles, snap.Mirror.AnonymousProfile)
	if edited && ps.expectMirrorOf(&loaded, r.policyMirrorOptions()) {
		// Both files came from another machine: the mirror is the one of the
		// policy file that policyAfterBoot is about to load.
		edited = false
	}
	overlayPolicyConfig(cfg, snap, nil)
	if edited && !recovered && !migrated {
		r.logger.Warn("the profiles or anonymous_profile in the config file were edited by hand; they are generated from the policy file and were rewritten",
			zap.String("policy_file", ps.path))
		ps.markMirrorEdited()
	}
	if edited || recovered || loaded.PolicyMirror == nil {
		if err := r.persistPolicyMirror(); err != nil {
			r.logger.Warn("config mirror could not be written", zap.Error(err))
		}
	}
}

func (r *Runtime) adoptHead(head *storage.PolicyRevision, doc *policy.Document) {
	snap, err := buildSnapshot(doc, head.ID, head.Hash, r.policyMirrorOptions())
	if err != nil {
		r.logger.Error("stored policy revision does not compile", zap.Uint64("revision", head.ID), zap.Error(err))
		r.policy.publish(&PolicySnapshot{Refuse: true})
		r.policy.setHealth(PolicyStateInvalidFile, "stored revision does not compile: "+err.Error())
		return
	}
	r.policy.publish(snap)
	r.policy.setHealth(PolicyStateOK, "")
}

// adoptHeadOrRefuse keeps the stored head in force, or, when none is stored,
// refuses scoped callers (FR-027).
func (r *Runtime) adoptHeadOrRefuse(head *storage.PolicyRevision, doc *policy.Document, why string) {
	if head != nil && doc != nil {
		r.adoptHead(head, doc)
	} else {
		r.policy.publish(&PolicySnapshot{Refuse: true})
	}
	r.policy.setHealth(PolicyStateInvalidFile, why)
}

// recoverPolicyPending finishes a staged write interrupted by a crash
// (research R8): rolled forward when the file on disk holds the staged
// bytes, rolled back otherwise. It reports whether there was one.
func (r *Runtime) recoverPolicyPending() bool {
	ps := r.policy
	p, err := ps.sm.GetPolicyPending()
	if err != nil || p == nil {
		return false
	}
	h, ok, _ := fileHashOf(ps.path)
	if ok && h == p.Revision.FileHash {
		if _, err := ps.sm.CommitPolicyPending(); err != nil {
			r.logger.Error("interrupted policy write could not be rolled forward", zap.Error(err))
			return true
		}
		r.logger.Warn("an interrupted policy write was completed at startup", zap.Uint64("revision", p.Revision.ID))
		return true
	}
	if err := ps.sm.RollbackPolicyPending(); err != nil {
		r.logger.Error("interrupted policy write could not be rolled back", zap.Error(err))
		return true
	}
	r.logger.Warn("an interrupted policy write was rolled back at startup", zap.Uint64("revision", p.Revision.ID))
	return true
}

// migratePolicy is the first-start migration (FR-060): when the config has
// profiles or an anonymous profile, or a credential holds a binding, the
// config is backed up, the document is written and revision 1 is recorded
// with source `migration`. With nothing to migrate no file is written.
//
// legacy is true when cfg was read from a file that may predate the
// all-servers scope (issue #2315): a "*" servers entry matched no server
// then, so it is migrated without it (policy.LegacyProfilesBeforeAllServers)
// and the migration never widens. It is false when the profiles were just
// written through a Spec 108 door of this build, where ["*"] means every
// server.
func (r *Runtime) migratePolicy(cfg *config.Config, legacy bool) error {
	ps := r.policy
	creds, warns, err := storeBindings(ps.sm)
	if err != nil {
		return fmt.Errorf("read credential bindings: %w", err)
	}
	if len(cfg.Profiles) == 0 && cfg.AnonymousProfile == "" && len(creds) == 0 {
		ps.setHealth(PolicyStateNoPolicy, "")
		return nil
	}
	profiles := cfg.Profiles
	if legacy {
		var lw []policy.Issue
		profiles, lw = policy.LegacyProfilesBeforeAllServers(profiles)
		warns = append(warns, lw...)
	}
	doc, w2 := policy.FromConfig(profiles, cfg.AnonymousProfile, creds)
	for _, w := range append(warns, w2...) {
		r.logger.Warn("policy migration", zap.String("warning", w.String()))
	}
	if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
		return fmt.Errorf("the converted document is invalid: %s", errs[0].String())
	}
	if hook := policyMigrationFault; hook != nil {
		if err := hook("before_backup"); err != nil {
			return err
		}
	}
	backupPath := ""
	if r.cfgPath != "" {
		if data, err := os.ReadFile(r.cfgPath); err == nil {
			backup := r.cfgPath + policyBackupSuffix + time.Now().UTC().Format("20060102T150405Z") + ".bak"
			if err := os.WriteFile(backup, data, 0o600); err != nil {
				return fmt.Errorf("back up the config: %w", err)
			}
			backupPath = backup
			r.logger.Info("config backed up before the policy migration", zap.String("backup", backup))
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read the config for its backup: %w", err)
		}
	}
	if hook := policyMigrationFault; hook != nil {
		if err := hook("before_commit"); err != nil {
			return err
		}
	}
	yaml, err := policy.CanonicalYAML(doc)
	if err != nil {
		return err
	}
	rev, err := r.commitPolicyDocLocked(policyCommitInput{
		doc: doc, source: PolicySourceMigration, actor: storage.PolicyActor{Kind: "migration"},
		fileBytes: yaml, writeFile: true, label: "initial",
	})
	if err != nil {
		return err
	}
	// The first-start migration leaves a one-time notice, written with the
	// marker. A migration a later door triggers (legacy false) does not.
	var notice *storage.PolicyNotice
	if legacy && rev != nil {
		notice = &storage.PolicyNotice{ID: storage.PolicyNoticeMigration, Revision: rev.ID, Backup: backupPath}
	}
	if err := ps.sm.RecordPolicyMigration(time.Now(), notice); err != nil {
		r.logger.Warn("policy migration marker not written", zap.Error(err))
	}
	r.logger.Info("profiles and bindings migrated to the policy file", zap.String("path", ps.path))
	return nil
}

// policyMigrationFault injects a migration failure (tests).
var policyMigrationFault func(step string) error

// overlayPolicyConfig sets the Spec 108 keys of cfg to the projection of the
// policy in force and records the mirror marker.
func overlayPolicyConfig(cfg *config.Config, snap *PolicySnapshot, order []config.ProfileConfig) {
	if cfg == nil || snap == nil || !snap.Active {
		return
	}
	if order == nil {
		order = cfg.Profiles
	}
	cfg.Profiles = orderProfilesLike(cloneProfileList(snap.Profiles), order)
	cfg.AnonymousProfile = snap.AnonymousProfile
	cfg.PolicyMirror = config.NewPolicyMirror()
}

// overlayPolicyMirror sets the Spec 108 keys of a config about to be saved to
// the legacy mirror (FR-063).
func overlayPolicyMirror(cfg *config.Config, snap *PolicySnapshot, m policy.MirrorResult, order []config.ProfileConfig) {
	if cfg == nil || snap == nil || !snap.Active {
		return
	}
	if order == nil {
		order = cfg.Profiles
	}
	cfg.Profiles = orderProfilesLike(cloneProfileList(m.Profiles), order)
	cfg.AnonymousProfile = m.AnonymousProfile
	cfg.PolicyMirror = config.NewPolicyMirror()
}

func cloneProfileList(in []config.ProfileConfig) []config.ProfileConfig {
	if in == nil {
		return nil
	}
	data := make([]config.ProfileConfig, len(in))
	for i := range in {
		data[i] = cloneProfileConfig(in[i])
	}
	return data
}

func cloneProfileConfig(p config.ProfileConfig) config.ProfileConfig {
	cp := p
	cp.Servers = append([]string(nil), p.Servers...)
	if p.Servers != nil && cp.Servers == nil {
		cp.Servers = []string{}
	}
	if p.SwitchableTo != nil {
		st := append([]string{}, (*p.SwitchableTo)...)
		cp.SwitchableTo = &st
	}
	if p.Tools != nil {
		t := *p.Tools
		t.Allow = append([]string(nil), p.Tools.Allow...)
		t.Deny = append([]string(nil), p.Tools.Deny...)
		if p.Tools.Classify != nil {
			t.Classify = make(map[string]string, len(p.Tools.Classify))
			for k, v := range p.Tools.Classify {
				t.Classify[k] = v
			}
		}
		cp.Tools = &t
	}
	return cp
}

// orderProfilesLike orders profiles as prev lists them, new names after in
// their own (sorted) order. The document keys profiles by name; the config's
// list order is kept so the file an operator reads does not reshuffle.
func orderProfilesLike(in, prev []config.ProfileConfig) []config.ProfileConfig {
	if len(in) < 2 || len(prev) == 0 {
		return in
	}
	pos := make(map[string]int, len(prev))
	for i, p := range prev {
		if _, dup := pos[p.Name]; !dup {
			pos[p.Name] = i
		}
	}
	out := make([]config.ProfileConfig, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool {
		pi, iok := pos[out[i].Name]
		pj, jok := pos[out[j].Name]
		switch {
		case iok && jok:
			return pi < pj
		case iok != jok:
			return iok
		default:
			return false
		}
	})
	return out
}
