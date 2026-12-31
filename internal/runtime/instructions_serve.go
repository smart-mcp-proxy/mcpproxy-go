package runtime

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 146 plan D4/D5: what agents receive.

// Display values of instructions_status beyond the record statuses (FR-013).
const (
	InstructionsDisplayNone    = "none"
	InstructionsDisplayOff     = "off"
	InstructionsDisplayBlocked = "blocked"
)

// InstructionsDisplayStatus is the instructions_status of a record: "off"
// when the switch is off, "none" without a record, "blocked" when blocked,
// else the record status.
func InstructionsDisplayStatus(rec *storage.InstructionsRecord, off bool) string {
	switch {
	case off:
		return InstructionsDisplayOff
	case rec == nil:
		return InstructionsDisplayNone
	case rec.Blocked:
		return InstructionsDisplayBlocked
	}
	return rec.Status
}

// instructionsServable is the record half of FR-007 (without the served
// check): an approved copy that is neither blocked nor pending/absent.
func instructionsServable(rec *storage.InstructionsRecord) bool {
	if rec == nil || rec.Blocked || !rec.HasApproved() {
		return false
	}
	switch rec.Status {
	case storage.InstructionsStatusPending, storage.InstructionsStatusAbsent:
		return false
	}
	return true
}

// instructionsWithheld reports whether an automatically approved copy is
// withheld by its last served-copy check (FR-011), from the stored record.
func instructionsWithheld(rec *storage.InstructionsRecord) bool {
	if !instructionsServable(rec) || !rec.AutomaticallyApproved() {
		return false
	}
	sc := rec.ServedCheck
	return sc == nil || sc.Hash != rec.ApprovedHash || !sc.CleanAndComplete()
}

// instructionsReviewState is the attention state of serverName's record:
// "pending", "changed", "withheld" or "" (FR-015). Nothing while the switch
// is off or the server is not configured.
func (r *Runtime) instructionsReviewState(serverName string) string {
	if r == nil || r.storageManager == nil {
		return ""
	}
	sc, err := r.storageManager.GetUpstreamServer(serverName)
	if err != nil || sc == nil || sc.UpstreamInstructionsOff() {
		return ""
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil || rec == nil || rec.Blocked {
		return ""
	}
	switch rec.Status {
	case storage.InstructionsStatusPending, storage.InstructionsStatusChanged:
		return rec.Status
	}
	if instructionsWithheld(rec) {
		return "withheld"
	}
	return ""
}

// ApprovedInstructions is the ONLY read of upstream instructions for agent
// surfaces (Spec 146 FR-007). It returns the approved copy when the server
// is enabled, not quarantined and not "off", the record is not blocked,
// pending or absent, and, for an automatic approval, the served-copy check
// of the current bundle and inventories is clean and complete. It never
// returns live upstream text.
func (r *Runtime) ApprovedInstructions(serverName string) (text, hash string, ok bool) {
	if r == nil || r.storageManager == nil {
		return "", "", false
	}
	sc, err := r.storageManager.GetUpstreamServer(serverName)
	if err != nil || sc == nil || !sc.Enabled || sc.Quarantined || sc.UpstreamInstructionsOff() {
		return "", "", false
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil || !instructionsServable(rec) {
		return "", "", false
	}
	if rec.AutomaticallyApproved() {
		check := r.servedCheckFor(serverName, rec, true)
		if !check.CleanAndComplete() {
			return "", "", false
		}
	}
	return *rec.Approved, rec.ApprovedHash, true
}

// instructionsDormant reports that serverName's instructions are not
// reviewed at all (upstream_instructions "off" or not configured): the
// served-copy watchers leave its record as it is.
func (r *Runtime) instructionsDormant(serverName string) bool {
	sc, err := r.storageManager.GetUpstreamServer(serverName)
	return err != nil || sc == nil || sc.UpstreamInstructionsOff()
}

// servedCheckFor returns the served-copy check of rec's approved copy for
// the current bundle and inventories: the stored one when its key still
// matches, otherwise a fresh scan, which is stored (asynchronously when
// async is set, so a serve never waits for the approval lock).
func (r *Runtime) servedCheckFor(serverName string, rec *storage.InstructionsRecord, async bool) *storage.InstructionsScan {
	// Readiness is read before and after the inventory: a discovery
	// published in between makes the inventory not the certified one.
	checkSeq := r.instructions.checkSeq.Add(1)
	epochBefore, readyBefore := r.ownDiscoveryEpoch(serverName)
	in := r.currentInstructionsScanInputs(serverName)
	epochAfter, readyAfter := r.ownDiscoveryEpoch(serverName)
	if !readyBefore || !readyAfter || epochBefore != epochAfter || !r.liveConnectionAt(serverName, epochAfter) {
		// Until the live connection's tools are discovered no check is
		// complete, cached or not (a reconnect keeps the old inventory and
		// its digest). Not stored.
		return &storage.InstructionsScan{Hash: rec.ApprovedHash, HoldReason: "own_tools_pending", ScannedAt: time.Now().UTC()}
	}
	if c := rec.ServedCheck; c != nil && c.Hash == rec.ApprovedHash && c.BundleDigest == in.bundleDigest &&
		c.OwnToolsDigest == in.ownDigest && c.PeersDigest == in.peersDigest && c.HoldReason == "" {
		return c
	}
	check := r.runInstructionsScan(serverName, *rec.Approved, rec.ApprovedHash, in, rec.CaptureSeq)
	store := func() { r.storeServedCheck(serverName, rec.ApprovedHash, check, checkSeq) }
	if async {
		if r.instructions.begin() {
			go func() { defer r.instructions.wg.Done(); store() }()
		}
	} else {
		store()
	}
	return check
}

// storeServedCheck writes check onto the record if its approved copy is
// still approvedHash. A check that newly withholds the copy writes a
// withheld row; any change of the served state announces instructions.changed.
// checkSeq orders checks by when they read their inputs: one older than the
// stored check is dropped, so a slow check never replaces newer evidence.
// It never changes the status (Spec 087 RT-02: re-protection never revokes).
func (r *Runtime) storeServedCheck(serverName, approvedHash string, check *storage.InstructionsScan, checkSeq uint64) {
	inc, err := r.CaptureApprovalIncarnation(serverName, 0)
	if err != nil {
		return
	}
	var emits []instructionsEmit
	err = r.WithServerApprovalLockAt(serverName, inc, func() error {
		rec, err := r.getInstructionsRecord(serverName)
		if err != nil || rec == nil || rec.ApprovedHash != approvedHash || !rec.AutomaticallyApproved() || r.instructionsDormant(serverName) {
			return err
		}
		if !r.instructions.newestServedCheck(serverName, checkSeq) {
			return nil
		}
		wasWithheld := instructionsWithheld(rec)
		prevState := instructionsDigestState(rec)
		rec.ServedCheck = check
		rec.UpdatedAt = time.Now().UTC()
		if err := r.storageManager.SaveInstructionsRecord(rec); err != nil {
			return err
		}
		e := instructionsEmit{server: serverName, currentHash: rec.ApprovedHash, status: InstructionsDisplayStatus(rec, false)}
		if instructionsWithheld(rec) && !wasWithheld {
			e.action = InstructionsActionWithheld
			e.reason = "served_check"
		}
		e.changed = prevState != instructionsDigestState(rec)
		emits = append(emits, e)
		return nil
	})
	if err != nil && r.logger != nil {
		r.logger.Debug("served-copy check not stored", zap.String("server", serverName), zap.Error(err))
	}
	r.flushInstructionsEmits(context.Background(), emits)
}

// recheckServedInstructions re-checks every automatically approved copy
// whose check key moved (bundle activation, inventory change). Runs are
// coalesced: a request during a run schedules exactly one more.
func (r *Runtime) recheckServedInstructions() {
	st := &r.instructions
	st.recheckMu.Lock()
	if st.recheckRunning {
		st.recheckAgain = true
		st.recheckMu.Unlock()
		return
	}
	st.recheckRunning = true
	st.recheckMu.Unlock()
	ctx := st.workerContext()
	if !st.begin() {
		st.recheckMu.Lock()
		st.recheckRunning = false
		st.recheckMu.Unlock()
		return
	}
	go func() {
		defer st.wg.Done()
		for {
			r.recheckServedInstructionsOnce(ctx)
			st.recheckMu.Lock()
			if !st.recheckAgain || ctx.Err() != nil {
				st.recheckRunning = false
				st.recheckMu.Unlock()
				return
			}
			st.recheckAgain = false
			st.recheckMu.Unlock()
		}
	}()
}

func (r *Runtime) recheckServedInstructionsOnce(ctx context.Context) {
	if r.storageManager == nil {
		return
	}
	recs, err := r.storageManager.ListInstructionsRecords()
	if err != nil {
		return
	}
	for _, rec := range recs {
		if ctx.Err() != nil {
			return
		}
		if !instructionsServable(rec) || !rec.AutomaticallyApproved() || r.instructionsDormant(rec.ServerName) {
			continue
		}
		r.servedCheckFor(rec.ServerName, rec, false)
	}
}

// startInstructionsWatchers re-checks served copies on bundle activation and
// on server/tool inventory changes (plan D5).
func (r *Runtime) startInstructionsWatchers(ctx context.Context) {
	unsubscribe := scanner.AddBundleActivationObserver(func(scanner.BundleActivation) { r.recheckServedInstructions() })
	ch := r.SubscribeEvents()
	go func() {
		defer unsubscribe()
		defer r.UnsubscribeEvents(ch)
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case evt, ok := <-ch:
				if !ok {
					return
				}
				if evt.Type != EventTypeServersChanged {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(time.Second)
					timerC = timer.C
				}
			case <-timerC:
				timer, timerC = nil, nil
				r.recheckServedInstructions()
			}
		}
	}()
}

// publishInstructionsChanged announces a change of a server's record
// (FR-015). Administrator-only on SSE.
func (r *Runtime) publishInstructionsChanged(serverName, status string) {
	r.publishEvent(newEvent(EventTypeInstructionsChanged, map[string]any{"server": serverName, "status": status}))
	r.publishEvent(newEvent(EventTypeReviewChanged, map[string]any{"server": serverName, ReviewChangedInstructionsKey: true}))
}

// announceInstructionsSwitch announces every server whose
// upstream_instructions switch differs between two published configurations:
// agents stop or start receiving its approved copy without any change of the
// record. A server without a record receives and shows nothing, so it is left
// out.
func (r *Runtime) announceInstructionsSwitch(oldCfg, newCfg *config.Config) {
	if oldCfg == nil || newCfg == nil || r.storageManager == nil {
		return
	}
	wasOff := make(map[string]bool, len(oldCfg.Servers))
	for _, sc := range oldCfg.Servers {
		if sc != nil {
			wasOff[sc.Name] = sc.UpstreamInstructionsOff()
		}
	}
	for _, sc := range newCfg.Servers {
		if sc == nil {
			continue
		}
		off := sc.UpstreamInstructionsOff()
		if was, existed := wasOff[sc.Name]; !existed || was == off {
			continue
		}
		if rec, err := r.getInstructionsRecord(sc.Name); err == nil && rec != nil {
			r.publishInstructionsChanged(sc.Name, InstructionsDisplayStatus(rec, off))
		}
	}
}

// ReviewChangedInstructionsKey marks a review.changed frame caused by an
// instructions change; internal/httpapi delivers it to administrators only.
const ReviewChangedInstructionsKey = "instructions"

// emitInstructionsChangeCtx publishes the activity event behind one
// instructions_change row. Never the text. Never call it holding L1.
func (r *Runtime) emitInstructionsChangeCtx(ctx context.Context, serverName, action, previousHash, currentHash, reason, approvedBy string) {
	payload := map[string]any{
		"server_name":   serverName,
		"action":        action,
		"previous_hash": previousHash,
		"current_hash":  currentHash,
		"reason":        reason,
		"approved_by":   approvedBy,
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := stampActor(ctx, payload); !ok {
		payload["actor_kind"] = "system"
	}
	r.publishEvent(newEvent(EventTypeActivityInstructionsChange, payload))
}
