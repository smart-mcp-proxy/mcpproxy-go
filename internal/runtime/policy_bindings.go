package runtime

import (
	"sort"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-029, research R7: bindings are read from the document.
//
// The credential stores keep a pin and mode on every record (agent tokens,
// client API-key records, browser-login binding entries). In this build they
// are a mirror of the document's bindings, kept equal to it:
//
//   - every policy revision writes the final stored pins of the bindings it
//     changes in its commit transaction (pinWritesFor);
//   - the credential services (mint, connect, set-profile, rotation, forget,
//     revoke) keep writing their records as before, and the binding sync
//     (syncPolicyBindingsLocked) brings the document in line with them before
//     the binding-write lock is released, as one revision.
//
// Authentication uses a binding only when the document and the record agree
// (ApplyPolicyBinding): a disagreement, which can only be a write in flight or
// a failed step, resolves the credential to deny-all.

// credentialKey is the document subject key of a stored credential.
func credentialKey(t *auth.AgentToken) policy.SubjectKey {
	if t.Kind == auth.KindClient && t.ClientID != "" {
		return policy.SubjectKey("client:" + t.ClientID)
	}
	return policy.SubjectKey("token:" + t.Name)
}

// tokenNameOfKey is the credential token name a subject key names.
func tokenNameOfKey(k policy.SubjectKey) string {
	s := string(k)
	switch {
	case len(s) > 6 && s[:6] == "token:":
		return s[6:]
	case len(s) > 7 && s[:7] == "client:":
		return auth.ClientTokenName(s[7:])
	}
	return ""
}

// bindingIndex maps every credential binding of doc (token and client
// subjects) by subject key.
func bindingIndex(doc *policy.Document) map[policy.SubjectKey]policy.Binding {
	out := map[policy.SubjectKey]policy.Binding{}
	if doc == nil {
		return out
	}
	for _, b := range doc.Bindings {
		if b.Subject.Token == "" && b.Subject.Client == "" {
			continue
		}
		out[b.Subject.Key()] = b
	}
	return out
}

// storeBindings reads the bindings the credential stores hold.
func storeBindings(sm *storage.Manager) ([]policy.CredentialBinding, []policy.Issue, error) {
	if sm == nil {
		return nil, nil, nil
	}
	tokens, err := sm.ListAgentTokens()
	if err != nil {
		return nil, nil, err
	}
	oauth, err := sm.ListOAuthClientBindings()
	if err != nil {
		return nil, nil, err
	}
	creds, warns := policy.BindingsFromRecords(tokens, oauthBindingRecords(oauth))
	return creds, warns, nil
}

func oauthBindingRecords(in map[string]storage.OAuthClientBinding) []policy.OAuthBindingRecord {
	ids := make([]string, 0, len(in))
	for id := range in {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]policy.OAuthBindingRecord, 0, len(in))
	for _, id := range ids {
		b := in[id]
		out = append(out, policy.OAuthBindingRecord{ClientID: id, ProfilePin: b.ProfilePin, ProfileMode: b.ProfileMode})
	}
	return out
}

// liveSubjects returns the subject keys of every live (not revoked) ownerless
// credential record and every browser-login binding entry: the subjects whose
// binding the stores decide.
func liveSubjects(sm *storage.Manager) (map[policy.SubjectKey]bool, error) {
	out := map[policy.SubjectKey]bool{}
	if sm == nil {
		return out, nil
	}
	tokens, err := sm.ListAgentTokens()
	if err != nil {
		return nil, err
	}
	for i := range tokens {
		t := &tokens[i]
		if t.Revoked || t.UserID != "" {
			continue
		}
		out[credentialKey(t)] = true
	}
	oauth, err := sm.ListOAuthClientBindings()
	if err != nil {
		return nil, err
	}
	for id := range oauth {
		out[policy.SubjectKey("client:"+id)] = true
	}
	return out, nil
}

// syncedDocument returns doc with the binding of every live credential set
// to what its record holds, and whether anything changed. Bindings of
// subjects with no live record (a token not minted yet, a revoked client)
// are kept: a document may bind a subject before it exists.
func syncedDocument(doc *policy.Document, creds []policy.CredentialBinding, live map[policy.SubjectKey]bool) (*policy.Document, bool) {
	want := map[policy.SubjectKey]policy.Binding{}
	for _, c := range creds {
		if c.Profile == storage.PolicyPendingPin {
			continue
		}
		var b policy.Binding
		switch c.Kind {
		case policy.SubjectKindToken:
			b = policy.Binding{Subject: policy.Subject{Token: c.Name}, Profile: c.Profile}
		case policy.SubjectKindClient:
			b = policy.Binding{Subject: policy.Subject{Client: c.Name}, Profile: c.Profile, Mode: c.Mode}
		default:
			continue
		}
		want[b.Subject.Key()] = b
	}
	pending := map[policy.SubjectKey]bool{}
	for _, c := range creds {
		if c.Profile == storage.PolicyPendingPin {
			k := policy.Subject{Token: c.Name}.Key()
			if c.Kind == policy.SubjectKindClient {
				k = policy.Subject{Client: c.Name}.Key()
			}
			pending[k] = true
		}
	}
	changed := false
	var out []policy.Binding
	seen := map[policy.SubjectKey]bool{}
	for _, b := range doc.Bindings {
		k := b.Subject.Key()
		if (b.Subject.Token == "" && b.Subject.Client == "") || !live[k] || pending[k] {
			out = append(out, b)
			continue
		}
		seen[k] = true
		w, ok := want[k]
		if ok && w.Profile == "" && b.Profile == "" {
			// An unbound binding (say, switchable with no starting profile)
			// the unbound record agrees with: kept as written.
			out = append(out, b)
			continue
		}
		if !ok || w.Profile == "" {
			changed = true // the record has no binding any more
			continue
		}
		if w.Profile != b.Profile || w.Mode != b.Mode {
			changed = true
		}
		out = append(out, w)
	}
	var added []policy.Binding
	for k, w := range want {
		if w.Profile == "" {
			continue // an unbound record adds no binding
		}
		if !seen[k] && live[k] && !pending[k] {
			if _, inDoc := bindingIndex(doc)[k]; inDoc {
				continue
			}
			added = append(added, w)
		}
	}
	sort.Slice(added, func(i, j int) bool { return added[i].Subject.Key() < added[j].Subject.Key() })
	if len(added) > 0 {
		changed = true
		out = append(out, added...)
	}
	if !changed {
		return doc, false
	}
	cp := *doc
	cp.Bindings = out
	return &cp, true
}

// pinWritesFor returns the stored pins a revision moving from oldDoc to
// newDoc must write: every credential binding that was added, changed or
// removed. all writes every binding of newDoc (the first revision).
func pinWritesFor(oldDoc, newDoc *policy.Document, all bool) []storage.PolicyPinWrite {
	oi, ni := bindingIndex(oldDoc), bindingIndex(newDoc)
	var out []storage.PolicyPinWrite
	add := func(k policy.SubjectKey, b policy.Binding, removed bool) {
		w := storage.PolicyPinWrite{Pin: b.Profile, Mode: b.Mode}
		switch {
		case b.Subject.Token != "":
			w.Kind, w.Name = storage.PolicyPinToken, b.Subject.Token
			w.Mode = ""
		case b.Subject.Client != "":
			w.Kind, w.Name = storage.PolicyPinClient, b.Subject.Client
			if removed {
				w.Pin, w.Mode = "", auth.ProfileModeSwitchable
			} else if w.Mode == "" {
				w.Mode = auth.ProfileModeSwitchable
				if w.Pin != "" {
					w.Mode = auth.ProfileModeLocked
				}
			}
		default:
			return
		}
		if removed && w.Kind == storage.PolicyPinToken {
			w.Pin = ""
		}
		out = append(out, w)
		_ = k
	}
	for k, b := range ni {
		if o, ok := oi[k]; all || !ok || o != b {
			add(k, b, false)
		}
	}
	for k, b := range oi {
		if _, ok := ni[k]; !ok {
			add(k, b, true)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// syncPolicyBindingsLocked brings the document's credential bindings in line
// with the credential stores (one revision when they differ). It runs while
// the binding-write lock is held, right before it is released, so every
// credential write makes its revision before any other writer runs. A
// failure is logged and leaves the two disagreeing, which authentication
// resolves to deny-all for the affected credentials.
func (r *Runtime) syncPolicyBindingsLocked() {
	ps := r.policy
	if ps == nil || ps.sm == nil || !ps.Snapshot().Active || ps.Snapshot().Refuse {
		return
	}
	read := func() ([]policy.CredentialBinding, map[policy.SubjectKey]bool, bool) {
		creds, _, err := storeBindings(ps.sm)
		if err == nil {
			var live map[policy.SubjectKey]bool
			if live, err = liveSubjects(ps.sm); err == nil {
				return creds, live, true
			}
		}
		r.logger.Warn("policy binding sync: cannot read the credential stores", zap.Error(err))
		return nil, nil, false
	}
	creds, live, ok := read()
	if !ok {
		return
	}
	if r.adoptDocumentBindingsForNewSubjects(creds, live) {
		if creds, live, ok = read(); !ok {
			return
		}
	}
	head := ps.Snapshot()
	doc, changed := syncedDocument(head.Document, creds, live)
	if !changed {
		return
	}
	if errs, _ := policy.Validate(doc, nil); len(errs) > 0 {
		r.logger.Error("policy binding sync: the synced document is invalid; the credential keeps deny-all until fixed",
			zap.String("error", errs[0].String()))
		ps.setHealth(PolicyStateInvalidFile, "credential bindings could not be written to the policy: "+errs[0].String())
		return
	}
	expect, err := r.reconcilePolicyFileLocked()
	if err != nil {
		r.logger.Warn("policy binding sync deferred: the policy file cannot be written", zap.Error(err))
		return
	}
	// The reconcile may have loaded an edit and written its pins: read the
	// stores again so the sync does not put back what the edit changed.
	if creds, live, ok = read(); !ok {
		return
	}
	head = ps.Snapshot()
	doc, changed = syncedDocument(head.Document, creds, live)
	if !changed {
		return
	}
	yaml, err := policy.CanonicalYAML(doc)
	if err != nil {
		r.logger.Error("policy binding sync failed", zap.Error(err))
		return
	}
	if _, err := r.commitPolicyDocLocked(policyCommitInput{
		doc: doc, source: PolicySourceCredential, actor: storage.PolicyActor{Kind: "credential_service"},
		fileBytes: yaml, writeFile: true, expectHash: expect,
	}); err != nil {
		r.logger.Error("policy binding sync failed; affected credentials resolve to deny-all until the next write",
			zap.Error(err))
	}
}

// ApplyPolicyBinding returns the AuthContext of an authenticated credential
// with its profile pin and mode taken from the policy in force (FR-029,
// research R7). It is called wherever an AuthContext is built for a
// credential. Covered credentials are ownerless agent tokens, client API-key
// credentials and browser-login clients; remote (Spec 145) clients, owned
// tokens, administrators and anonymous callers are returned unchanged.
//
//   - no revision in force: unchanged (the Spec 108 records decide);
//   - an invalid file with no stored revision (FR-027): deny-all;
//   - otherwise the document's binding is used when the record agrees with
//     it, and a disagreement resolves to deny-all.
//
// The returned context carries the revision it was resolved against.
func (r *Runtime) ApplyPolicyBinding(ac *auth.AuthContext) *auth.AuthContext {
	if r == nil || r.policy == nil {
		return ac
	}
	return applyPolicyBinding(r.policy.Snapshot(), ac)
}

func applyPolicyBinding(snap *PolicySnapshot, ac *auth.AuthContext) *auth.AuthContext {
	if ac == nil || snap == nil || (!snap.Active && !snap.Refuse) {
		return ac
	}
	if ac.Type != auth.AuthTypeAgent || ac.UserID != "" || ac.IsRemote() {
		return ac
	}
	var key policy.SubjectKey
	switch {
	case ac.ClientID != "":
		key = policy.SubjectKey("client:" + ac.ClientID)
	case ac.AgentName != "":
		key = policy.SubjectKey("token:" + ac.AgentName)
	default:
		return ac
	}
	out := *ac
	out.PolicyRevision = snap.Revision
	if snap.Refuse {
		out.ProfilePin, out.ProfileMode = storage.PolicyPendingPin, auth.ProfileModeLocked
		return &out
	}
	b := snap.Compiled.Bindings[key]
	agree := b.Profile == ac.ProfilePin
	if ac.ClientID != "" {
		agree = agree && normalizeMode(b.Mode, b.Profile) == normalizeMode(ac.ProfileMode, ac.ProfilePin)
	}
	if !agree {
		out.ProfilePin = storage.PolicyPendingPin
		if ac.ClientID != "" {
			out.ProfileMode = auth.ProfileModeLocked
		}
		return &out
	}
	return &out
}

// normalizeMode treats an unset client mode as the Spec 108 default for its
// pin, so a record written before modes existed agrees with the document.
func normalizeMode(mode, pin string) string {
	if pin == "" {
		return "" // an unbound credential: its mode decides nothing
	}
	if mode != "" {
		return mode
	}
	return auth.ProfileModeLocked
}

// adoptDocumentBindingsForNewSubjects gives a credential that appeared since
// the last sync, created without a profile, the binding the document already
// holds for it (a document may bind a client before it connects): the record
// takes the document's pin instead of the document losing its binding. A
// credential created with an explicit profile keeps it (the sync then writes
// it into the document). On the first sync after start every unbound record
// counts as new. It reports whether it wrote any record.
func (r *Runtime) adoptDocumentBindingsForNewSubjects(creds []policy.CredentialBinding, live map[policy.SubjectKey]bool) bool {
	ps := r.policy
	prev := ps.lastLive
	ps.lastLive = live
	if prev == nil {
		// First sync after start: a credential created while the core was
		// stopped is new too, and the document's binding wins over an unbound
		// record (narrower, never wider).
		prev = map[policy.SubjectKey]bool{}
	}
	pinned := map[policy.SubjectKey]bool{}
	for _, c := range creds {
		if c.Profile == "" {
			continue
		}
		k := policy.Subject{Token: c.Name}.Key()
		if c.Kind == policy.SubjectKindClient {
			k = policy.Subject{Client: c.Name}.Key()
		}
		pinned[k] = true
	}
	idx := bindingIndex(ps.Snapshot().Document)
	var bind []policy.Binding
	for k := range live {
		if prev[k] || pinned[k] {
			continue
		}
		if b, ok := idx[k]; ok && b.Profile != "" {
			bind = append(bind, b)
		}
	}
	if len(bind) == 0 {
		return false
	}
	writes := pinWritesFor(orEmpty(nil), &policy.Document{Bindings: bind}, true)
	if err := ps.sm.WritePolicyPins(writes); err != nil {
		r.logger.Warn("policy binding sync: a new credential could not take its document binding; it is denied until the next write",
			zap.Error(err))
		return false
	}
	return true
}
