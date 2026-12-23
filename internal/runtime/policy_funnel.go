package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 research R8: one write funnel with a staged commit.
//
//	1. reconcile the file (an unloaded hand edit is loaded first; an invalid
//	   one refuses the write), check the base revision;
//	2. apply the mutation to a copy, validate, run the binding guard;
//	3. stage: policy_pending + sentinel stored pins (one BBolt transaction);
//	4. closed config mirror (changed profiles and a changed anonymous target
//	   closed for an older binary);
//	5. replace the policy file (never overwriting an unread entry, R9);
//	6. commit: revision, head, final stored pins (one BBolt transaction);
//	7. publish the snapshot, write the final mirror, notify sessions.
//
// An error before 6 rolls back; a crash is recovered at the next start
// (recoverPolicyPending). The funnel changes policy only: credentials are
// minted, rotated and revoked by their own services, which keep their stored
// pins and leave the document to the binding sync (policy_bindings.go).

// PolicyWriteResult is what a funnel write made.
type PolicyWriteResult struct {
	Revision *storage.PolicyRevision
	// NoChange is set when the mutation left the document as it was; no
	// revision is made.
	NoChange bool
	Hint     ChangeHint
}

// policyCommitInput is one document to put in force.
type policyCommitInput struct {
	doc    *policy.Document
	source string
	actor  storage.PolicyActor
	// fileBytes are the bytes to record: written to the file when writeFile,
	// else the file's own bytes (a hand edit).
	fileBytes  []byte
	writeFile  bool
	expectHash string // raw hash of the file read before the write
	label      string
	// outcome and proposalID go on the policy_change row (default applied).
	outcome    string
	proposalID string
}

func policyActorOf(a Actor) storage.PolicyActor {
	return storage.PolicyActor{Kind: a.Kind, Name: a.Name, CredentialID: a.CredentialID}
}

// PolicyStoreActive reports whether a policy revision is in force.
func (r *Runtime) PolicyStoreActive() bool {
	return r.policy != nil && r.policy.Snapshot().Active
}

// PolicySnapshot returns the policy in force (never nil).
func (r *Runtime) PolicySnapshot() *PolicySnapshot { return r.policy.Snapshot() }

// PolicySnapshotAt returns the snapshot of revision rev when it is in force
// or still kept in memory, else nil.
func (r *Runtime) PolicySnapshotAt(rev uint64) *PolicySnapshot { return r.policy.SnapshotAt(rev) }

// OnPolicyPublished registers fn to run synchronously after every snapshot
// is put in force (a new revision, no policy, or the refusing state), on the
// publishing goroutine. fn must not call back into a policy write. The Spec
// 149 budget store syncs its limit rules here (FR-055).
func (r *Runtime) OnPolicyPublished(fn func(*PolicySnapshot)) {
	if r == nil || r.policy == nil || fn == nil {
		return
	}
	r.policy.onPublish(fn)
}

// PolicyHealth returns the policy health block.
func (r *Runtime) PolicyHealth() PolicyHealth { return r.policy.Health() }

// DismissPolicyNotice dismisses a one-time notice. It reports false for an
// unknown id; dismissing twice succeeds.
func (r *Runtime) DismissPolicyNotice(id string) (bool, error) {
	if r.policy == nil || r.policy.sm == nil {
		return false, nil
	}
	return r.policy.sm.DismissPolicyNotice(id)
}

// MutatePolicy is the policy write funnel (research R8). It acquires the
// binding-write lock; callers that already hold it use mutatePolicyLocked.
// baseRev 0 skips the base check (slice 2's existing doors carry no base).
func (r *Runtime) MutatePolicy(ctx context.Context, actor Actor, source string, baseRev uint64,
	mutate func(doc *policy.Document) (ChangeHint, error)) (*PolicyWriteResult, error) {
	unlock := r.LockBindingWrites()
	defer unlock()
	return r.mutatePolicyLocked(ctx, actor, source, baseRev, mutate)
}

// mutatePolicyLocked is MutatePolicy for callers holding the binding-write
// lock (the lock is not reentrant).
func (r *Runtime) mutatePolicyLocked(_ context.Context, actor Actor, source string, baseRev uint64,
	mutate func(doc *policy.Document) (ChangeHint, error)) (*PolicyWriteResult, error) {
	ps := r.policy
	if ps == nil || ps.sm == nil {
		return nil, ErrPolicyUnavailable
	}
	expect, err := r.reconcilePolicyFileLocked()
	if err != nil {
		return nil, err
	}
	head := ps.Snapshot()
	if head.Refuse {
		return nil, ErrPolicyFileInvalid
	}
	if baseRev != 0 && baseRev != head.Revision {
		return nil, &PolicyConflictError{Base: baseRev, Current: head.Revision}
	}
	base, err := r.policyBaseDocument(head)
	if err != nil {
		return nil, err
	}
	doc, err := cloneDocument(base)
	if err != nil {
		return nil, err
	}
	hint, err := mutate(doc)
	if err != nil {
		return nil, err
	}
	if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
		return nil, &ValidationError{Field: "policy" + errs[0].Path, Message: errs[0].Message}
	}
	if head.Active {
		oldHash, _ := policy.Hash(base)
		newHash, _ := policy.Hash(doc)
		if oldHash == newHash {
			return &PolicyWriteResult{NoChange: true, Hint: hint}, nil
		}
	}
	if err := r.checkPolicyGuard(base, doc); err != nil {
		return nil, err
	}
	yaml, err := policy.CanonicalYAML(doc)
	if err != nil {
		return nil, err
	}
	rev, err := r.commitPolicyDocLocked(policyCommitInput{
		doc: doc, source: source, actor: policyActorOf(actor),
		fileBytes: yaml, writeFile: true, expectHash: expect,
	})
	if err != nil {
		return nil, err
	}
	return &PolicyWriteResult{Revision: rev, Hint: hint}, nil
}

// policyBaseDocument is the document a write starts from: the head, or, when
// no revision exists yet, the current Spec 108 configuration converted
// (a first profile write on an install that had nothing to migrate).
func (r *Runtime) policyBaseDocument(head *PolicySnapshot) (*policy.Document, error) {
	if head.Active && head.Document != nil {
		return head.Document, nil
	}
	doc, _, err := r.policyFromCurrentState()
	return doc, err
}

// policyFromCurrentState converts the running Spec 108 configuration and the
// credential stores into a document (the migration's input).
func (r *Runtime) policyFromCurrentState() (*policy.Document, []policy.Issue, error) {
	var profiles []config.ProfileConfig
	anonymous := ""
	if cfg := r.Config(); cfg != nil {
		profiles = cfg.Profiles
		anonymous = cfg.AnonymousProfile
	}
	creds, warns, err := storeBindings(r.policy.sm)
	if err != nil {
		return nil, nil, err
	}
	doc, w2 := policy.FromConfig(profiles, anonymous, creds)
	return doc, append(warns, w2...), nil
}

func cloneDocument(doc *policy.Document) (*policy.Document, error) {
	if doc == nil {
		return &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{}}, nil
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	out, issues := policy.Parse(data)
	if out == nil {
		return nil, fmt.Errorf("policy document does not round-trip: %v", issues)
	}
	if out.Profiles == nil {
		out.Profiles = map[string]policy.Profile{}
	}
	return out, nil
}

// checkPolicyGuard runs the Spec 108 binding guard over the change, with the
// bindings taken from the documents (FR-029) and the credential records read
// for liveness only.
func (r *Runtime) checkPolicyGuard(before, after *policy.Document) error {
	g := r.BindingGuard()
	if g == nil {
		return nil
	}
	tokens, err := r.guardedBindingSnapshot()
	if err != nil {
		return fmt.Errorf("cannot inspect client bindings: %w", err)
	}
	oauth, err := r.oauthBindingSnapshot()
	if err != nil {
		return fmt.Errorf("cannot inspect browser-login bindings: %w", err)
	}
	return CheckBindingGuard(g, guardStateFromDocument(r.Config(), before, tokens, oauth),
		guardStateFromDocument(r.Config(), after, tokens, oauth))
}

// guardStateFromDocument is a GuardState whose profiles, anonymous profile and
// bindings come from doc; base supplies every other config field.
func guardStateFromDocument(base *config.Config, doc *policy.Document, tokens []auth.AgentToken, oauth []OAuthBinding) GuardState {
	cfg := &config.Config{}
	if base != nil {
		c := *base
		cfg = &c
	}
	proj := policy.Project(doc)
	cfg.Profiles = proj.Profiles
	cfg.AnonymousProfile = proj.AnonymousProfile
	bind := bindingIndex(doc)
	outTokens := make([]auth.AgentToken, len(tokens))
	copy(outTokens, tokens)
	for i := range outTokens {
		t := &outTokens[i]
		if t.UserID != "" {
			continue
		}
		b := bind[credentialKey(t)]
		t.ProfilePin, t.ProfileMode = b.Profile, b.Mode
	}
	outOAuth := make([]OAuthBinding, len(oauth))
	copy(outOAuth, oauth)
	for i := range outOAuth {
		b := bind[policy.SubjectKey("client:"+outOAuth[i].ClientID)]
		outOAuth[i].Pin, outOAuth[i].Mode = b.Profile, b.Mode
	}
	state := GuardState{Config: cfg, Tokens: outTokens, OAuthBindings: outOAuth}
	// The conditional rules of doc (FR-018). A document that does not
	// compile has no conditional rules the guard could read: the empty
	// policy keeps the comparison to the projection, never the live one.
	if compiled, err := policy.Compile(doc, 0, ""); err == nil {
		state.Policy = compiled
	} else {
		state.Policy = &policy.Compiled{Profiles: map[string]*policy.CompiledProfile{}}
	}
	return state
}

// commitPolicyDocLocked runs steps 3-7 of the staged commit for a validated
// document. The binding-write lock is held.
func (r *Runtime) commitPolicyDocLocked(in policyCommitInput) (*storage.PolicyRevision, error) {
	ps := r.policy
	old := ps.Snapshot()
	opt := r.policyMirrorOptions()
	probe, err := buildSnapshot(in.doc, 0, "", opt)
	if err != nil {
		return nil, &ValidationError{Field: "policy", Message: err.Error()}
	}
	canonical, err := policy.CanonicalJSON(in.doc)
	if err != nil {
		return nil, err
	}
	var oldDoc *policy.Document
	if old.Active {
		oldDoc = old.Document
	}
	summary, _ := json.Marshal(policy.Summarize(policy.Diff(orEmpty(oldDoc), in.doc)))
	label := in.label
	if label == "" && !old.Active {
		label = "initial"
	}
	pins := pinWritesFor(oldDoc, in.doc, !old.Active)
	now := time.Now().UTC()
	outcome := in.outcome
	if outcome == "" {
		outcome = storage.PolicyChangeApplied
	}
	row, err := json.Marshal(policyChangeRecord(now, in.source, in.actor, &storage.PolicyChangeRef{
		Door: in.source, Outcome: outcome, Label: label, Summary: summary, ProposalID: in.proposalID,
	}, ""))
	if err != nil {
		return nil, err
	}
	pending := &storage.PolicyPending{
		Revision: storage.PolicyRevision{
			Hash: probe.Hash, Time: now, Source: in.source, Actor: in.actor,
			Label: label, Summary: summary, Canonical: canonical, YAML: in.fileBytes,
			FileHash: policyFileHash(in.fileBytes),
		},
		Pins:     pins,
		Activity: row,
	}
	id, err := ps.sm.StagePolicyRevision(pending)
	if err != nil {
		return nil, fmt.Errorf("stage policy write: %w", err)
	}
	rollback := func(cause error, restoreFile *[]byte) error {
		if restoreFile != nil {
			if *restoreFile == nil {
				_ = removeIfHash(ps.path, pending.Revision.FileHash)
			} else if _, rerr := replacePolicyFile(ps.path, *restoreFile, pending.Revision.FileHash, time.Now()); rerr != nil {
				r.logger.Error("policy write failed and the previous policy file could not be put back",
					zap.String("path", ps.path), zap.Error(rerr))
			}
		}
		if rerr := ps.sm.RollbackPolicyPending(); rerr != nil {
			r.logger.Error("policy write failed and its staged state could not be rolled back",
				zap.Error(rerr))
		}
		ps.closedMirror.Store(nil)
		if old.Active {
			if err := r.persistPolicyMirror(); err != nil {
				r.logger.Warn("config mirror could not be restored after a failed policy write", zap.Error(err))
			}
		}
		return cause
	}
	if h := ps.hook(func(h *policyTestHooks) func() error { return h.afterStage }); h != nil {
		if err := h(); err != nil {
			return nil, rollback(err, nil)
		}
	}

	// Step 4: the closed mirror, written only when something an older binary
	// reads changes. A loaded file whose mirror the config already holds (both
	// were pulled) has nothing to close: an older binary read that mirror
	// before this load began, and moved bindings are held by their sentinels.
	closedWritten := false
	if old.Active && (in.writeFile || policyDiskMirrorDiffers(r.funnelConfigPath(), probe)) {
		if closed, changed := closedMirrorFor(old.Mirror, probe.Mirror); changed {
			closedWritten = true
			ps.closedMirror.Store(&closed)
			if err := r.persistPolicyMirror(); err != nil {
				return nil, rollback(fmt.Errorf("write closed config mirror: %w", err), nil)
			}
		}
	}
	if h := ps.hook(func(h *policyTestHooks) func() error { return h.afterClosedMirror }); h != nil {
		if err := h(); err != nil {
			return nil, rollback(err, nil)
		}
	}

	// Step 5: the file.
	var previousBytes []byte
	if in.writeFile {
		prev, _, _ := ps.readPolicyFile()
		previousBytes = prev
		res, err := replacePolicyFile(ps.path, in.fileBytes, in.expectHash, time.Now())
		for _, c := range res.Conflicts {
			r.logger.Warn("an edit of the policy file was moved aside", zap.String("conflict_file", c))
			ps.setConflict(c)
			r.recordPolicyChange(storage.PolicyActor{Kind: "file"}, &storage.PolicyChangeRef{
				Door: PolicySourceFile, Outcome: storage.PolicyChangeConflictFile,
				Error: fmt.Sprintf("an edit of the policy file was saved as %s", c),
			})
		}
		if err != nil {
			if errors.Is(err, errPolicyFileContended) {
				return nil, rollback(fmt.Errorf("%w: %v", ErrPolicyConflict, err), nil)
			}
			return nil, rollback(fmt.Errorf("write policy file: %w", err), nil)
		}
	}
	if h := ps.hook(func(h *policyTestHooks) func() error { return h.afterExchange }); h != nil {
		if err := h(); err != nil {
			return nil, rollback(err, restoreBytesFor(in.writeFile, previousBytes))
		}
	}

	// Step 6: commit.
	rev, committedRow, err := ps.sm.CommitPolicyPendingRow()
	if err != nil {
		return nil, rollback(fmt.Errorf("commit policy revision: %w", err), restoreBytesFor(in.writeFile, previousBytes))
	}

	// Step 7: publish, final mirror, notify.
	snap, err := buildSnapshot(in.doc, id, probe.Hash, opt)
	if err != nil { // validated above; cannot happen
		return nil, err
	}
	ps.mu.Lock()
	ps.fileHash = rev.FileHash
	ps.mu.Unlock()
	ps.closedMirror.Store(nil)
	ps.publish(snap)
	ps.setHealth(PolicyStateOK, "")
	r.publishPolicyChangeRow(committedRow)
	r.publishEvent(newEvent(EventTypePolicyChanged, map[string]any{
		"revision": rev.ID, "source": rev.Source, "label": rev.Label,
	}))
	// A revision that leaves the mirrored keys as the running config and the
	// config file already have them (a binding of a non-anonymous credential,
	// a rule an older release cannot express either way) commits no config: it
	// would only re-run the commit's reconcile on every credential write. A
	// closed mirror written in step 4 is always replaced.
	if closedWritten || !old.Active || policyMirrorKeysDiffer(r.Config(), snap) || policyDiskMirrorDiffers(r.funnelConfigPath(), snap) {
		if err := r.persistPolicyMirror(); err != nil {
			r.logger.Error("policy revision committed but the config mirror could not be written",
				zap.Uint64("revision", id), zap.Error(err))
		}
	}
	if h := ps.hook(func(h *policyTestHooks) func() error { return h.afterCommit }); h != nil {
		_ = h()
	}
	// The Spec 108 doors (rename, delete with reassign, the credential
	// services) notify the sessions they move themselves, once (FR-026); a
	// hand edit or a fold has no door to do it.
	if in.source == PolicySourceFile || in.source == PolicySourceConfig {
		r.policyPublished(old, snap)
	}
	return rev, nil
}

// restoreBytesFor is what a rollback after the file step puts back: the
// previous bytes, or nil (remove the file) when there was none.
func restoreBytesFor(written bool, prev []byte) *[]byte {
	if !written {
		return nil
	}
	return &prev
}

func (s *policyStore) hook(pick func(*policyTestHooks) func() error) func() error {
	if s.testHooks == nil {
		return nil
	}
	return pick(s.testHooks)
}

func orEmpty(doc *policy.Document) *policy.Document {
	if doc == nil {
		return &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{}}
	}
	return doc
}

// closedMirrorFor returns the new mirror with every changed profile closed and
// the anonymous profile pointed at a closed profile when the anonymous target
// or its profile changed (research R8 step 4). changed is false when an older
// binary would see no difference.
func closedMirrorFor(oldM, newM policy.MirrorResult) (policy.MirrorResult, bool) {
	oldBy := map[string]config.ProfileConfig{}
	for _, p := range oldM.Profiles {
		oldBy[p.Name] = p
	}
	newBy := map[string]bool{}
	changed := map[string]bool{}
	for _, p := range newM.Profiles {
		newBy[p.Name] = true
		if o, ok := oldBy[p.Name]; !ok || !reflect.DeepEqual(o, p) {
			changed[p.Name] = true
		}
	}
	removed := false
	for name := range oldBy {
		if !newBy[name] {
			removed = true
		}
	}
	anonChanged := oldM.AnonymousProfile != newM.AnonymousProfile ||
		(newM.AnonymousProfile != "" && changed[newM.AnonymousProfile])
	if len(changed) == 0 && !anonChanged && !removed {
		return newM, false
	}
	out := newM
	out.Profiles = policy.ClosedProfiles(newM.Profiles, changed)
	if anonChanged {
		name := newM.Closed
		if name == "" {
			taken := map[string]bool{}
			for _, p := range out.Profiles {
				taken[p.Name] = true
			}
			name = policy.ClosedProfileName
			for i := 2; taken[name]; i++ {
				name = fmt.Sprintf("%s-%d", policy.ClosedProfileName, i)
			}
			out.Profiles = append(out.Profiles, policy.ClosedProfiles([]config.ProfileConfig{{Name: name}}, map[string]bool{name: true})...)
		}
		out.AnonymousProfile = name
	}
	return out, true
}

// policyMirrorOptions are the run-time facts the mirror needs. In slice 2
// the guard has no rule-aware state of its own: it holds anonymous callers
// exactly as an older binary's guard does on the same data.
func (r *Runtime) policyMirrorOptions() policy.MirrorOptions { return policy.MirrorOptions{} }

// policyPublished runs after a revision is in force. The config mirror write
// already published the new profiles (the profile-change observer re-lists
// the sessions they govern and reconciles their indexes); the sessions of
// credentials whose binding moved are re-listed here (FR-026).
func (r *Runtime) policyPublished(old, snap *PolicySnapshot) {
	var oldDoc *policy.Document
	if old != nil && old.Active {
		oldDoc = old.Document
	}
	moved := movedBindingTokenNames(oldDoc, snap.Document)
	if len(moved) == 0 {
		return
	}
	if s := r.ProfilesService(); s != nil {
		if h := s.sessionHook(); h != nil {
			h.ProfileTokensMoved(moved)
		}
	}
}

// movedBindingTokenNames returns the credential token names whose binding
// differs between two documents.
func movedBindingTokenNames(a, b *policy.Document) []string {
	ia, ib := bindingIndex(a), bindingIndex(b)
	seen := map[string]bool{}
	var out []string
	add := func(k policy.SubjectKey) {
		name := tokenNameOfKey(k)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for k, v := range ia {
		if w, ok := ib[k]; !ok || w != v {
			add(k)
		}
	}
	for k := range ib {
		if _, ok := ia[k]; !ok {
			add(k)
		}
	}
	return out
}

// policyMirrorKeysDiffer reports whether the running config's mirrored keys
// differ from the mirror of snap.
func policyMirrorKeysDiffer(cfg *config.Config, snap *PolicySnapshot) bool {
	if cfg == nil || snap == nil {
		return true
	}
	return config.MirrorEdited(cfg, snap.Mirror.Profiles, snap.Mirror.AnonymousProfile)
}

// policyDiskMirrorDiffers reports whether the config file's mirrored keys
// differ from the mirror of snap (round 7: a wider mirror restored into the
// file by hand and not reloaded yet must be rewritten, not left for an older
// binary). Any other read failure or a parse failure counts as a difference.
func policyDiskMirrorDiffers(path string, snap *PolicySnapshot) bool {
	if path == "" || snap == nil {
		return true
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// No file holds no mirror at all: an older binary reads no profile,
		// so a pinned credential is denied, never widened.
		return false
	}
	if err != nil {
		return true
	}
	onDisk, err := config.MirrorKeysInFile(data)
	if err != nil {
		return true
	}
	return config.MirrorEdited(onDisk, snap.Mirror.Profiles, snap.Mirror.AnonymousProfile)
}

// policyDiskHolds reports whether the config file already carries the mirror m
// and its marker, so there is nothing to write into it.
func policyDiskHolds(path string, m policy.MirrorResult) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	onDisk, err := config.MirrorKeysInFile(data)
	return err == nil && onDisk.PolicyMirror != nil && !config.MirrorEdited(onDisk, m.Profiles, m.AnonymousProfile)
}
