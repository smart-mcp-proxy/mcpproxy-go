package runtime

import (
	"context"
	"fmt"
	"sync"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 slice 2: the file side of the store (hand edits, FR-026/FR-027)
// and the config side (the legacy mirror, FR-063).

// reconcilePolicyFileLocked brings the store in line with the policy file
// before a write, and is the whole reload step of the file watcher. The
// binding-write lock is held. It returns the raw hash of the file as read (the
// expectation the write's exchange checks, research R9), "" when there is no
// file.
//
//   - a file the store wrote or loaded last: nothing to do;
//   - a valid unloaded edit, byte-only ones included: loaded as a revision
//     with source `file` (the binding guard runs first);
//   - an invalid edit, or one the guard refuses: health invalid_file, the
//     revision in force stays, and ErrPolicyFileInvalid refuses the write (the
//     edit is never overwritten);
//   - no file: nothing to load; a write recreates it.
func (r *Runtime) reconcilePolicyFileLocked() (string, error) {
	h, err := r.loadPolicyFileLocked()
	if ps := r.policy; ps != nil && ps.expected.Swap(nil) != nil && ps.Snapshot().Active &&
		policyDiskMirrorDiffers(r.funnelConfigPath(), ps.Snapshot()) {
		// The file the config's mirror was waiting for is not in force
		// (refused, or gone again): the mirror goes back to the policy that is.
		if perr := r.persistPolicyMirror(); perr != nil {
			r.logger.Warn("config mirror could not be restored", zap.Error(perr))
		}
	}
	return h, err
}

func (r *Runtime) loadPolicyFileLocked() (string, error) {
	ps := r.policy
	if ps == nil || ps.sm == nil {
		return "", ErrPolicyUnavailable
	}
	if err := ps.blocked(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrPolicyUnavailable, err)
	}
	data, exists, err := ps.readPolicyFile()
	if err != nil {
		r.refuseWithoutRevision()
		ps.setHealth(PolicyStateInvalidFile, "the policy file cannot be read: "+err.Error())
		return "", fmt.Errorf("%w: %v", ErrPolicyFileInvalid, err)
	}
	if !exists {
		snap := ps.Snapshot()
		switch {
		case snap.Active:
			ps.setHealth(PolicyStateInvalidFile, fmt.Sprintf("the policy file %s is missing; revision %d stays in force and the next policy write recreates the file", ps.path, snap.Revision))
		case snap.Refuse:
			// The invalid first file is gone: back to no policy. Restoring it
			// is a new load, refused and reported again.
			ps.setRejected("")
			ps.publish(&PolicySnapshot{})
			ps.setHealth(PolicyStateNoPolicy, "")
		}
		return "", nil
	}
	h := policyFileHash(data)
	ps.mu.Lock()
	known := ps.fileHash
	ps.mu.Unlock()
	if h != "" && h == ps.rejected() {
		r.refuseWithoutRevision()
		return "", fmt.Errorf("%w: %s", ErrPolicyFileInvalid, ps.Health().Error)
	}
	if h == known {
		if ps.Health().State == PolicyStateInvalidFile {
			// The file is back to what the store wrote or loaded last.
			ps.setHealth(PolicyStateOK, "")
		}
		return h, nil
	}
	doc, err := loadDocument(data)
	if err != nil {
		r.recordInvalidFile(err)
		ps.setRejected(h)
		r.logger.Warn("the policy file is invalid; the revision in force stays", zap.String("path", ps.path), zap.Error(err))
		r.refuseWithoutRevision()
		ps.setHealth(PolicyStateInvalidFile, err.Error())
		return "", fmt.Errorf("%w: %v", ErrPolicyFileInvalid, err)
	}
	// A byte-only edit (comments, reordering) still makes a revision: the
	// revision records the file as it is (T025).
	head := ps.Snapshot()
	if err := r.checkPolicyGuard(orEmpty(head.Document), doc); err != nil {
		r.recordInvalidFile(err)
		ps.setRejected(h)
		r.logger.Warn("the policy file edit is refused by the binding guard; the revision in force stays",
			zap.String("path", ps.path), zap.Error(err))
		r.refuseWithoutRevision()
		ps.setHealth(PolicyStateInvalidFile, err.Error())
		return "", fmt.Errorf("%w: %v", ErrPolicyFileInvalid, err)
	}
	if _, err := r.commitPolicyDocLocked(policyCommitInput{
		doc: doc, source: PolicySourceFile, actor: storage.PolicyActor{Kind: "file"},
		fileBytes: data, writeFile: false,
	}); err != nil {
		r.recordInvalidFile(err)
		ps.setRejected(h)
		ps.setHealth(PolicyStateInvalidFile, err.Error())
		return "", fmt.Errorf("%w: %v", ErrPolicyFileInvalid, err)
	}
	r.logger.Info("policy file edit loaded", zap.String("path", ps.path), zap.Uint64("revision", ps.Snapshot().Revision))
	return h, nil
}

// refuseWithoutRevision applies FR-027 to a file that cannot be loaded while
// no revision is in force: covered credentials are refused until it is fixed.
func (r *Runtime) refuseWithoutRevision() {
	if snap := r.policy.Snapshot(); !snap.Active && !snap.Refuse {
		r.policy.publish(&PolicySnapshot{Refuse: true})
	}
}

// ReloadPolicyFile loads an edit of the policy file (the watcher's entry).
func (r *Runtime) ReloadPolicyFile() error {
	if r.policy == nil {
		return nil
	}
	unlock := r.LockBindingWrites()
	defer unlock()
	_, err := r.reconcilePolicyFileLocked()
	return err
}

// persistPolicyMirror writes the config file with the mirrored keys of the
// policy in force (the commit's overlay supplies them). Before the config
// service exists (startup) it is recorded for the end of New.
func (r *Runtime) persistPolicyMirror() error {
	if r.policy == nil {
		return nil
	}
	if r.configSvc == nil {
		r.policy.mirrorDirty.Store(true)
		return nil
	}
	path := r.funnelConfigPath()
	if path == "" {
		return nil
	}
	before := r.Config()
	_, err := r.Commit(policyMirrorCommitReason, func(tx *CommitTx) error {
		if r.configSvc.Current().Path == "" {
			// The same file the legacy config writer uses (funnelConfigPath).
			tx.setPath(path)
		}
		if policyDiskHolds(path, r.policy.mirrorForDisk(r.policy.Snapshot())) {
			// Only the running config needs the new profiles. A save would
			// put its other settings over what the file holds now: a pull that
			// changed both files is read policy first (the shorter debounce).
			tx.skipDisk = true
		} else {
			tx.ForceDisk()
		}
		tx.noWorkers()
		return nil
	})
	if err == nil && before != nil {
		if cur := r.Config(); cur != nil && config.MirrorEdited(cur, before.Profiles, before.AnonymousProfile) {
			// A profile change is live the moment the write returns, so its
			// per-profile search index is too (#1458).
			r.reconcileProfileIndexes()
			r.emitConfigReloaded(r.ConfigPath())
		}
	}
	return err
}

// policyOverlayCommit keeps the Spec 108 keys of a commit's config equal to
// the projection of the policy in force (one choke point for every config
// write, whatever its door). A commit whose build changed them is one of two
// things:
//
//   - a reload of the config file (or the boot load): a hand edit of the
//     generated mirror. It is logged, reported (health mirror_edited) and
//     rewritten (FR-063);
//   - a write by the runtime itself (a server rename rewriting references, a
//     whole-config apply): the change is kept and folded into the policy as a
//     revision right after the commit (foldProfilesIntoPolicy).
func (r *Runtime) policyOverlayCommit(tx *CommitTx) {
	ps := r.policy
	if ps == nil {
		return
	}
	snap := ps.Snapshot()
	if !snap.Active {
		if ps.blocked() != nil {
			// The Spec 108 keys are in force with their pre-#2315 meaning
			// (a failed migration or an unusable store): a "*" servers entry
			// matched no server, so a reload never makes it the all-servers
			// scope.
			if tx.next != nil {
				tx.next.Profiles, _ = policy.LegacyProfilesBeforeAllServers(tx.next.Profiles)
			}
			if tx.desired != nil {
				d := cloneCommitConfig(tx.desired)
				d.Profiles, _ = policy.LegacyProfilesBeforeAllServers(d.Profiles)
				tx.desired = d
			}
		}
		return
	}
	next := tx.next
	if next == nil {
		return
	}
	if (tx.reason == commitReasonFileReload || tx.reason == commitReasonBoot) && ps.orderHint.Load() != nil {
		ps.setOrderHint(next.Profiles) // the file's own order, maybe another machine's
	}
	// The running projection is accepted only as written: it can be wider than
	// the mirror (a conditional deny), so a reordering of it is not the
	// runtime's own copy.
	edited := config.ProfilesChanged(next.Profiles, next.AnonymousProfile, snap.Profiles, snap.AnonymousProfile) &&
		config.MirrorEdited(next, snap.Mirror.Profiles, snap.Mirror.AnonymousProfile)
	if closed := ps.closedMirror.Load(); edited && closed != nil {
		edited = config.MirrorEdited(next, closed.Profiles, closed.AnonymousProfile)
	}
	if edited && (tx.reason == commitReasonFileReload || tx.reason == commitReasonBoot) && ps.expectMirrorOf(next, r.policyMirrorOptions()) {
		edited = false // pulled together with a policy file that loads next
	}
	if edited {
		switch tx.reason {
		case commitReasonFileReload, commitReasonBoot:
			r.logger.Warn("the profiles or anonymous_profile in the config file differ from the policy; they are generated from the policy file and are rewritten",
				zap.String("reason", tx.reason), zap.String("policy_file", ps.path))
			ps.markMirrorEdited()
			if tx.reason == commitReasonBoot {
				tx.ForceDisk()
			} else {
				// A reload never writes the file itself: the rewrite follows.
				tx.policyRewrite = true
				tx.afterCommit(func(*CommitResult) {
					if err := r.persistPolicyMirror(); err != nil {
						r.logger.Warn("config mirror could not be rewritten", zap.Error(err))
					}
				})
			}
		case policyMirrorCommitReason:
			// The policy's own mirror write: the policy wins.
		default:
			// Only a commit that changed the keys itself is folded. One that
			// merely started from a config the policy has not finished
			// mirroring yet (a closed or previous mirror) is overlaid.
			if base := r.Config(); base == nil || !config.MirrorEdited(next, base.Profiles, base.AnonymousProfile) {
				break
			}
			profiles := cloneProfileList(next.Profiles)
			anon := next.AnonymousProfile
			tx.policyFold = true
			tx.afterCommit(func(*CommitResult) { r.foldProfilesIntoPolicy(profiles, anon) })
			return
		}
	}
	overlayPolicyConfig(next, snap, ps.orderFor(next.Profiles))
	if tx.desired != nil {
		d := cloneCommitConfig(tx.desired)
		overlayPolicyConfig(d, snap, ps.orderFor(d.Profiles))
		tx.desired = d
	}
}

// policyMirrorCommitReason is the reason of the policy's own mirror commits.
const policyMirrorCommitReason = "policy_mirror"

// foldProfilesIntoPolicy makes a revision from profile keys a runtime config
// write changed. It runs after that commit; when the binding-write lock is
// held (the writer is inside a binding-guarded door) it runs once the lock is
// free. A fold that cannot be written leaves the running config as the write
// made it (a server rename's references must keep following the server) and
// reports health invalid_file until a later write succeeds.
func (r *Runtime) foldProfilesIntoPolicy(profiles []config.ProfileConfig, anon string) {
	run := func() {
		r.policy.setOrderHint(profiles)
		_, err := r.mutatePolicyLocked(context.Background(), Actor{Kind: "system"}, PolicySourceConfig, 0,
			func(doc *policy.Document) (ChangeHint, error) {
				*doc = *patchDocFromConfig(doc, &config.Config{Profiles: profiles, AnonymousProfile: anon}, TokenRewrite{})
				return ChangeHint{}, nil
			})
		if err != nil {
			r.logger.Error("a configuration change to profiles could not be written to the policy file; it is in force until restart",
				zap.Error(err))
			r.policy.setHealth(PolicyStateInvalidFile, "a profile change could not be written to the policy: "+err.Error())
		}
	}
	if r.bindingWriteMu.TryLock() {
		run()
		r.bindingWriteMu.Unlock()
		return
	}
	if !r.policyWork.begin() {
		return
	}
	go func() {
		defer r.policyWork.end()
		r.bindingWriteMu.Lock()
		defer r.bindingWriteMu.Unlock()
		run()
	}()
}

// policyDiskConfig returns the config to write to disk: cfg with the mirrored
// keys set to the legacy mirror (or the closed mirror during a staged write).
func (r *Runtime) policyDiskConfig(cfg *config.Config) *config.Config {
	if r.policy == nil || cfg == nil {
		return cfg
	}
	snap := r.policy.Snapshot()
	if !snap.Active {
		return cfg
	}
	out := cloneCommitConfig(cfg)
	overlayPolicyMirror(out, snap, r.policy.mirrorForDisk(snap), r.policy.orderFor(out.Profiles))
	return out
}

// policyAfterBoot runs once the boot reconcile has published the config: the
// credential stores are synced into the document (a credential written by an
// older binary since the last start) and a mirror write wanted at startup is
// made.
func (r *Runtime) policyAfterBoot() {
	if r.policy == nil || !r.policyWork.begin() {
		return
	}
	defer r.policyWork.end()
	unlock := r.LockBindingWrites() // the release runs the binding sync
	if r.policy.takeBootEdit() {
		// An edit found at startup is loaded here, through the same checks
		// (the binding guard included) as an edit made while running.
		if _, err := r.reconcilePolicyFileLocked(); err != nil {
			r.logger.Warn("policy file edit found at startup not loaded", zap.Error(err))
		}
	}
	unlock()
	if r.policy.takeMirrorDirty() {
		if err := r.persistPolicyMirror(); err != nil {
			r.logger.Warn("config mirror could not be written at startup", zap.Error(err))
		}
	}
}

// recordInvalidFile writes the policy_change row of a hand edit that was not
// loaded (FR-024). It is called once per distinct file content: a refused
// content is remembered and not looked at again.
func (r *Runtime) recordInvalidFile(cause error) {
	r.recordPolicyChange(storage.PolicyActor{Kind: "file"}, &storage.PolicyChangeRef{
		Door: PolicySourceFile, Outcome: storage.PolicyChangeInvalidFile, Error: cause.Error(),
	})
}

// policyWorkGroup tracks background work (the policy store's, and title
// decisions after a config commit) so Close can wait for it; once closed, new work is refused.
type policyWorkGroup struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (g *policyWorkGroup) begin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

func (g *policyWorkGroup) end() { g.wg.Done() }

func (g *policyWorkGroup) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

func (g *policyWorkGroup) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.wg.Wait()
}
