package autoroute

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func scoped(key string, scope Scope, rev string) Input {
	in := input(key, rev, 1000, measured(950, 500, 300))
	in.Scope = scope
	return in
}

var (
	unscoped = Scope{Category: ScopeUnscoped}
	byToken  = Scope{Category: ScopeToken}
	work     = Scope{Category: ScopeProfile, Profile: "work"}
)

func wantState(t *testing.T, s AdminStatus, state string, scope Scope, historical bool, others int) {
	t.Helper()
	if s.State != state || s.Decision == nil || s.Decision.Scope != scope || s.Decision.Historical != historical || s.OtherScopes != others {
		t.Fatalf("got state %q, decision %+v, %d other scopes; want %q, %v, historical %v, %d",
			s.State, s.Decision, s.OtherScopes, state, scope, historical, others)
	}
}

func TestAdminStateNoSession(t *testing.T) {
	tr, _ := newTestTracker()
	if s := tr.Admin(); s.State != StateNoSession || s.Decision != nil || s.Latest == nil || s.Recent == nil {
		t.Fatalf("%+v", s)
	}
}

func TestAdminShowsTheUnscopedVerdict(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Bind(scoped("a", unscoped, "r1"))
	tr.Bind(scoped("t1", byToken, "r2"))
	tr.Bind(scoped("t2", byToken, "r3"))
	wantState(t, tr.Admin(), StateDecided, unscoped, false, 2)
}

func TestAdminNoUnscopedVerdict(t *testing.T) {
	tr, clock := newTestTracker()
	for _, in := range []Input{scoped("t", byToken, "r1"), scoped("p", work, "r2")} {
		tr.Bind(in)
		tr.Release(in.ScopeKey)
	}
	wantState(t, tr.Admin(), StateNoUnscoped, work, false, 1)
	clock.t = clock.t.Add(25 * time.Hour)
	wantState(t, tr.Admin(), StateNoUnscoped, work, true, 0)
}

// A profile may be named like a category; it never replaces the unscoped record.
func TestAdminKeepsTheLastUnscopedRecord(t *testing.T) {
	tr, clock := newTestTracker()
	tr.Bind(scoped("a", unscoped, "r1"))
	tr.Release("a")
	lookalike := Scope{Category: ScopeProfile, Profile: ScopeUnscoped}
	for i := range maxRecent + 5 {
		tr.Bind(scoped("p", lookalike, fmt.Sprint("p", i)))
	}
	clock.t = clock.t.Add(25 * time.Hour)
	wantState(t, tr.Admin(), StateNoRetained, unscoped, true, 1)

	// Shown, never reused: the next session is decided without history.
	rec := tr.Bind(scoped("a", unscoped, "r1"))
	if rec.PreviousRung != "" || rec.PriorEligibility != nil || !rec.DecidedAt.Equal(clock.t) {
		t.Fatalf("a historical record took part in a decision: %+v", rec)
	}
	wantState(t, tr.Admin(), StateDecided, unscoped, false, 1)
}

// The state follows binding order: a fallback shows while it is the latest, and
// the cached verdict is the latest again as soon as a session binds to it.
func TestStateFollowsBindingOrder(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Bind(scoped("a", unscoped, "r1"))
	pending := scoped("a", unscoped, "")
	pending.Fallback = CatalogPending
	tr.Bind(pending)
	wantState(t, tr.Admin(), string(CatalogPending), unscoped, false, 0)
	if s := tr.Caller("a", reachesAll); s.State != string(CatalogPending) {
		t.Fatalf("%+v", s)
	}
	tr.Bind(scoped("a", unscoped, "r1"))
	wantState(t, tr.Admin(), StateDecided, unscoped, false, 0)
}

// A scoped caller gets its own record or one answer that says nothing about
// who else connected.
func TestCallerSeesOnlyItsOwnScope(t *testing.T) {
	tr, clock := newTestTracker()
	empty := tr.Caller("t", reachesAll)
	if empty.State != StateNoCurrentAuthorized || empty.Decision != nil {
		t.Fatalf("%+v", empty)
	}
	tr.Bind(scoped("a", unscoped, "r1"))
	tr.Bind(scoped("p", work, "r2"))
	if got := tr.Caller("t", reachesAll); got != empty {
		t.Fatalf("other sessions changed the answer: %+v", got)
	}
	tr.Bind(scoped("t", byToken, "r3"))
	tr.Release("t")
	if got := tr.Caller("t", reachesAll); got.State != StateDecided || got.Decision == nil || got.Decision.Scope != byToken {
		t.Fatalf("%+v", got)
	}
	clock.t = clock.t.Add(25 * time.Hour)
	if got := tr.Caller("t", reachesAll); got != empty {
		t.Fatalf("an expired record was shown: %+v", got)
	}
}

func TestStatusShapes(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Bind(scoped("t", byToken, "r1"))
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	admin := tr.Admin()
	full := encode(Status{Applied: true, Projection: admin.Projection, AdminView: &admin.AdminView})
	for _, key := range []string{`"latest":[`, `"recent":[`, `"other_scopes":0`, `"decision":{"rung"`} {
		if !strings.Contains(full, key) {
			t.Errorf("the administrator view lacks %s: %s", key, full)
		}
	}
	own := encode(Status{Applied: true, Projection: tr.Caller("t", reachesAll)})
	for _, key := range []string{"latest", "recent", "other_scopes"} {
		if strings.Contains(own, key) {
			t.Errorf("a scoped caller was sent %s: %s", key, own)
		}
	}

	// The summary carries a whole record only when it is not the expected one.
	sum := (&Status{Projection: admin.Projection, AdminView: &admin.AdminView}).Summary()
	if sum.State != StateNoUnscoped || sum.Rung != DirectFull || sum.Reason != Fitted || sum.Decision == nil {
		t.Fatalf("%+v", sum)
	}
	if sum := (&Status{Projection: tr.Caller("t", reachesAll)}).Summary(); sum.State != StateDecided || sum.Rung != DirectFull || sum.Decision != nil {
		t.Fatalf("%+v", sum)
	}
}
