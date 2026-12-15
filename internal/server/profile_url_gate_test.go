package server

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// newProfileGateTestServer builds a Server whose logger is observed, with two
// configured servers and two single-server profiles, so profileMiddleware
// can be driven directly with a hand-built AuthContext (auth already ran).
func newProfileGateTestServer(t *testing.T) (*Server, *observer.ObservedLogs) {
	t.Helper()

	core, logs := observer.New(zap.DebugLevel)
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.Listen = "127.0.0.1:0"
	cfg.Servers = []*config.ServerConfig{{Name: "research-srv"}, {Name: "deploy-srv"}}
	cfg.Profiles = []config.ProfileConfig{
		{Name: "research", Servers: []string{"research-srv"}},
		{Name: "deploy", Servers: []string{"deploy-srv"}},
	}

	srv, err := NewServer(cfg, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown() })
	// Background initialization writes the search index under DataDir; let it
	// finish before the test body runs, or its writes race the TempDir
	// cleanup (a "directory not empty" / open-handle failure on CI).
	require.Eventually(t, func() bool {
		return srv.runtime.CurrentPhase() == runtime.PhaseReady
	}, 10*time.Second, 10*time.Millisecond, "runtime never reached PhaseReady")
	return srv, logs
}

// TestProfileMiddleware_ScopedRefusalIsLoggedForOperator (Spec 105 PR D
// critique round 1, finding S1): the uniform FR-004 refusal is deliberately
// silent towards the AGENT, but it must not be silent towards the OPERATOR.
// The gate answers before the request reaches the logging handler mounted
// inside it, so without its own log line a scoped token walking the slug
// space of /mcp/p/ leaves no trace at all. One structured line per refusal,
// naming the agent, the slug it asked for and where it came from — and none
// on admission.
func TestProfileMiddleware_ScopedRefusalIsLoggedForOperator(t *testing.T) {
	srv, logs := newProfileGateTestServer(t)

	reached := false
	handler := srv.profileMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		reached = true
	}))
	agent := &auth.AuthContext{Type: auth.AuthTypeAgent, AgentName: "a-only", AllowedServers: []string{"research-srv"}}

	req := httptest.NewRequest(http.MethodPost, "/mcp/p/deploy", http.NoBody)
	req.RemoteAddr = "203.0.113.7:4242"
	req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.False(t, reached, "a non-selectable slug must not reach the MCP handler")

	refusals := logs.FilterMessage("profile URL refused for scoped caller").All()
	require.Len(t, refusals, 1, "exactly one operator-facing line per refusal")
	fields := refusals[0].ContextMap()
	require.Equal(t, "a-only", fields["agent_name"])
	require.Equal(t, "deploy", fields["profile"])
	require.Equal(t, "203.0.113.7:4242", fields["remote_addr"])

	// Admission through a selectable profile is not a refusal and logs none.
	logs.TakeAll()
	req = httptest.NewRequest(http.MethodPost, "/mcp/p/research", http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.True(t, reached, "the selectable profile must be admitted")
	require.Empty(t, logs.FilterMessage("profile URL refused for scoped caller").All())
}

func TestProfileURLGate_ConfinedAnonymousHonorsSwitchableTo(t *testing.T) {
	switchTo := []string{"target"}
	cfg := &config.Config{
		AnonymousProfile: "base",
		Servers:          []*config.ServerConfig{{Name: "base-srv"}, {Name: "target-srv"}, {Name: "other-srv"}},
		Profiles: []config.ProfileConfig{
			{Name: "base", Servers: []string{"base-srv"}, SwitchableTo: &switchTo},
			{Name: "target", Servers: []string{"target-srv"}},
			{Name: "other", Servers: []string{"other-srv"}},
		},
	}
	handler := (profileGateFleet{srv: &Server{logger: zap.NewNop()}, cfg: cfg}).handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, tc := range []struct {
		name, path string
		wantStatus int
	}{
		{name: "bound base remains selectable", path: "/mcp/p/base", wantStatus: http.StatusOK},
		{name: "declared switchable target is selectable", path: "/mcp/p/target", wantStatus: http.StatusOK},
		{name: "undeclared target is refused", path: "/mcp/p/other", wantStatus: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, http.NoBody)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tc.wantStatus, rec.Code)
		})
	}
}

// A locked client binding makes the otherwise-unprofiled anonymous identity
// deny-all. The URL gate must carry that confinement through as well: both an
// existing profile and a nonexistent one receive the same refusal before the
// MCP handler, so the URL cannot be used to inventory profile names.
func TestProfileURLGate_BindingGuardedAnonymousRefusesExistingAndMissingSlugs(t *testing.T) {
	proxy, profiles := bindingGuardTestProxy(t, "", []config.ProfileConfig{
		{Name: "locked", Servers: []string{"a"}},
	}, auth.ProfileModeLocked, "locked")
	srv := proxy.mainServer
	srv.logger = zap.NewNop()
	srv.mcpProxy = proxy
	require.True(t, proxy.ResolveProfileV3(context.Background(), profiles).BindingGuarded)

	reached := false
	handler := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		reached = true
	})
	for _, slug := range []string{"locked", "does-not-exist"} {
		req := httptest.NewRequest(http.MethodPost, "/mcp/p/"+slug, http.NoBody)
		rec := httptest.NewRecorder()
		srv.serveProfileURL(rec, req, profiles, handler)
		require.Equal(t, http.StatusNotFound, rec.Code, slug)
		require.JSONEq(t, fmt.Sprintf(`{"error":"unknown profile '%s'"}`, slug), rec.Body.String())
	}

	require.False(t, reached, "a binding-guarded anonymous request must not reach MCP")
}

// profileGateFleetConfig builds a config over a fleet of 1+n profiles: "pin"
// (reaching "pin-srv") followed by n profiles "p0".."p<n-1>" that reach only
// "other-srv". With n == -1 the fleet has no profiles at all. hidden further
// servers "hidden0".."hidden<hidden-1>" are configured but declared by no
// profile and granted to no test token — the server population an operator
// runs and a scoped token must not be able to measure (codex round 4).
func profileGateFleetConfig(n, hidden int) *config.Config {
	cfg := &config.Config{Servers: []*config.ServerConfig{{Name: "pin-srv"}, {Name: "other-srv"}}}
	for i := 0; i < hidden; i++ {
		cfg.Servers = append(cfg.Servers, &config.ServerConfig{Name: fmt.Sprintf("hidden%d", i)})
	}
	if n >= 0 {
		cfg.Profiles = []config.ProfileConfig{{Name: "pin", Servers: []string{"pin-srv"}}}
		for i := 0; i < n; i++ {
			cfg.Profiles = append(cfg.Profiles, config.ProfileConfig{Name: fmt.Sprintf("p%d", i), Servers: []string{"other-srv"}})
		}
	}
	return cfg
}

// profileGateFleet is one fleet shape driven through serveProfileURL — the
// whole gate after the (index, snapshot) pair is taken — on a bare Server.
// No runtime stands behind it on purpose: a live runtime over thousands of
// profiles spends the test building per-profile indexes in the background,
// which both inflates allocation readings and races the TempDir cleanup. The
// pair comes from the bare Server's cache (For: the warm slot when a test
// stored an instrumented index there, else the lazily built one).
type profileGateFleet struct {
	srv *Server
	cfg *config.Config
}

func (f profileGateFleet) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.srv.serveProfileURL(w, r, f.srv.profileIndexes.For(f.cfg), next)
	})
}

// profileGateFleets builds the fleet shapes the gate tests replay: the
// profile population (none / the pin alone / 4 096 hidden profiles) and the
// server population (two servers / 4 096 hidden servers behind the same two).
func profileGateFleets() map[string]profileGateFleet {
	fleets := map[string]profileGateFleet{}
	for name, shape := range map[string][2]int{
		"no profiles":         {-1, 0},
		"pin only":            {0, 0},
		"4096 others":         {4096, 0},
		"4096 hidden servers": {0, 4096},
	} {
		fleets[name] = profileGateFleet{srv: &Server{logger: zap.NewNop()}, cfg: profileGateFleetConfig(shape[0], shape[1])}
	}
	return fleets
}

// profileGateRefusalCases enumerates every scoped refusal branch of the
// /mcp/p/<slug> gate. Each one is a refusal in EVERY fleet shape the tests
// below build (p0 is absent in a one-profile fleet, present but disjoint or
// pin-mismatched in a larger one), so the same table can be replayed against
// fleets of different population and the results compared.
var profileGateRefusalCases = map[string]struct {
	agent *auth.AuthContext
	path  string
}{
	"pin mismatch, absent slug":    {&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "pin", AllowedServers: []string{"pin-srv"}}, "/mcp/p/nope"},
	"pin mismatch, existing slug":  {&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "pin", AllowedServers: []string{"pin-srv"}}, "/mcp/p/p0"},
	"deleted pin":                  {&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "gone", AllowedServers: []string{"pin-srv"}}, "/mcp/p/gone"},
	"zero-reach pin":               {&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "pin", AllowedServers: []string{"other-srv"}}, "/mcp/p/pin"},
	"scoped, absent slug":          {&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"pin-srv"}}, "/mcp/p/nope"},
	"scoped, disjoint slug":        {&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"pin-srv"}}, "/mcp/p/p0"},
	"scoped, empty allowlist":      {&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{}}, "/mcp/p/pin"},
	"pinned, slug-less /mcp/p":     {&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "pin", AllowedServers: []string{"pin-srv"}}, "/mcp/p"},
	"scoped wildcard, absent slug": {&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"*"}}, "/mcp/p/nope"},
}

// profileGateRefusal drives one request through the gate and returns the
// recorder, asserting the uniform refusal shape.
func profileGateRefusal(t *testing.T, handler http.Handler, agent *auth.AuthContext, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, "%s must be refused", path)
	return rec
}

// settleBackgroundGoroutines waits for the process's live goroutine count to
// stop moving before an allocation-parity measurement starts. internal/server
// runs its tests in one shared binary; a goroutine still winding down from an
// earlier test (a runtime fixture's shutdown, an SSE/HTTP client closing
// against an already-stopped httptest server) can still be allocating when a
// later, unrelated test opens its testing.AllocsPerRun window — AllocsPerRun
// counts every goroutine's mallocs process-wide, not just the calling one's.
// This is a SINGLE settle pass before measurement begins, not one per sample:
// a prior attempt forced runtime.GC() between every measurement instead and
// made the flakiness worse, not better — each GC is itself a stop-the-world
// synchronization point that hands other goroutines a fresh chance to run
// right as the next window opens, and doing that hundreds of times over a
// run added churn rather than removing it.
func settleBackgroundGoroutines(t *testing.T) {
	t.Helper()
	last := goruntime.NumGoroutine()
	stable := 0
	deadline := time.Now().Add(2 * time.Second)
	for stable < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		n := goruntime.NumGoroutine()
		if n == last {
			stable++
		} else {
			stable = 0
			last = n
		}
	}
}

// retryUntilAllocsMatch takes one fresh testing.AllocsPerRun reading of every
// case in "cases" and returns as soon as all of them agree with "baseline"
// on the SAME attempt, sleeping a real 20ms between attempts otherwise (up
// to "attempts" tries) — the shape TestProfileMiddleware_RefusalWorkIndepen-
// dentOfFleet originally used inline, now shared with its sibling
// TestSelectableProfileNames_PinOutcomesDoSameWork.
//
// A round-robin MINIMUM-of-many-samples was tried first (keep, per case, the
// lowest reading seen over several back-to-back rounds) on the theory that
// process-wide noise only ever ADDS allocations. It does not work here:
// measured directly under `go test -race`, two fleets of different size can
// differ by exactly one allocation on EVERY back-to-back call, with no
// fluctuation at all across dozens of tight-loop rounds — go's race build
// disables the tiny-object allocator (objects that would normally share one
// heap slot each get their own; see runtime/malloc.go's raceenabled checks),
// and which case's measurement window absorbs the resulting off-by-one comes
// down to incidental free-list/size-class state that repeated sampling with
// no gap in between never disturbs, so the minimum converges on two
// different, both "clean," values instead of one shared value. A REAL sleep
// between attempts does let it move: confirmed by direct comparison in
// isolation under -race, requiring an exact match across every case on one
// shared attempt (this function) passes reliably where round-robin-minimum
// sampling with the identical total sleep budget fails on every run. Forcing
// this with runtime.GC() between measurements instead of sleeping was tried
// even earlier and made the flakiness worse, not better — see
// settleBackgroundGoroutines above, which handles the OTHER, independent
// noise source (a goroutine leftover from an earlier test in this package's
// shared binary) with a single settle pass before measurement starts.
//
// tol is the largest absolute allocation-count difference from the baseline
// still treated as agreement (see allocsMismatch). The -race artifact above
// moves one allocation between measurement windows in either direction (33 vs
// 34) and no amount of retrying can guarantee the counts converge exactly, so
// the check is bounded rather than exact. It is deliberately an absolute
// count, not a percentage: a fleet-proportional gate differs by ~4 096
// allocations (the fleets hold 4 096 profiles/servers), so a tolerance of a
// couple of allocations still catches any O(n) regression, whereas a
// percentage would scale with the fleet.
func retryUntilAllocsMatch(attempts, runs int, tol float64, baseline string, cases map[string]func()) map[string]float64 {
	restore := goruntime.GOMAXPROCS(1)
	defer goruntime.GOMAXPROCS(restore)

	allocs := make(map[string]float64, len(cases))
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		for name, fn := range cases {
			allocs[name] = testing.AllocsPerRun(runs, fn)
		}
		if allocsMismatch(allocs, baseline, tol) == "" {
			break
		}
	}
	return allocs
}

// allocsParityTolerance is the absolute allocation-count slack the fleet-
// independence witnesses allow around the baseline case. See
// retryUntilAllocsMatch for why it is a small constant and not a percentage.
const allocsParityTolerance = 2

// allocsMismatch returns "" when every case is within tol allocations of the
// baseline case, otherwise a description of the first offending case.
func allocsMismatch(allocs map[string]float64, baseline string, tol float64) string {
	base := allocs[baseline]
	for _, name := range slices.Sorted(maps.Keys(allocs)) {
		if math.Abs(allocs[name]-base) > tol {
			return fmt.Sprintf("%q allocates %v vs baseline %q %v (tolerance %v)", name, allocs[name], baseline, base, tol)
		}
	}
	return ""
}

// TestAllocsMismatch_CatchesFleetProportionalWork proves the bounded
// tolerance still bites: a closure doing one allocation per fleet item (the
// regression the witnesses guard against) is rejected, while the +/-1 drift
// of the -race allocator artifact is accepted.
func TestAllocsMismatch_CatchesFleetProportionalWork(t *testing.T) {
	var sink []*int
	perItem := func(n int) func() {
		return func() {
			sink = sink[:0]
			for i := 0; i < n; i++ {
				sink = append(sink, new(int))
			}
		}
	}
	allocs := retryUntilAllocsMatch(2, 5, allocsParityTolerance, "small", map[string]func(){
		"small": perItem(1),
		"large": perItem(4097),
	})
	require.NotEmpty(t, allocsMismatch(allocs, "small", allocsParityTolerance), "O(n) work must exceed the tolerance: %v", allocs)

	require.Empty(t, allocsMismatch(map[string]float64{"a": 33, "b": 34, "c": 35}, "b", allocsParityTolerance))
	require.NotEmpty(t, allocsMismatch(map[string]float64{"a": 33, "b": 36}, "a", allocsParityTolerance))
}

// TestProfileMiddleware_RefusalWorkIndependentOfFleet (Spec 105 PR D codex
// round 2, finding 1): the uniform refusal must not cost work proportional to
// the number of OTHER profiles the operator has configured. A gate that
// computed the whole selectable-profile list before refusing did zero
// iterations over an empty fleet and one EffectiveServers per profile over a
// populated one — same status and body, fleet-sized difference in work, so a
// scoped token could learn whether hidden profiles exist from how long its
// own refusal took (FR-004; spec Definitions: non-disclosing = status, body
// AND timing class).
//
// The witness is deterministic, not wall-clock: the allocation profile of one
// refusal is identical over a fleet with no profiles, one profile and 4 097
// profiles, for every refusal branch. (HEAD before the fix: 31 allocations
// over the empty fleet, ~4 129 over the large one — 1.7 µs vs 0.9 ms at
// 10 000 profiles.) AllocsPerRun counts every goroutine's mallocs and the
// package's other tests may leave background work behind, plus a `-race`-
// only allocator artifact independent of that (see retryUntilAllocsMatch),
// so a reading is retried into an attempt where the four fleets agree —
// noise only ever adds, and a fleet-proportional gate is off by thousands,
// so it can never pass regardless of how the noise is filtered. The pure
// predicate is pinned at zero allocations the same way in
// TestProfileIndex_SelectableAllocatesNothing.
func TestProfileMiddleware_RefusalWorkIndependentOfFleet(t *testing.T) {
	if runInFreshProcess(t) {
		return
	}
	fleets := profileGateFleets()
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s must not reach the MCP handler", r.URL.Path)
	})
	// Build every index up front: on a bare Server the first request pays the
	// one-off lazy build, which is not part of a refusal's cost (over a
	// runtime the warm path pays it before publication).
	for _, f := range fleets {
		f.srv.profileIndexes.For(f.cfg)
	}
	settleBackgroundGoroutines(t)

	for name, c := range profileGateRefusalCases {
		t.Run(name, func(t *testing.T) {
			cases := make(map[string]func(), len(fleets))
			for fleet, f := range fleets {
				handler := f.handler(next)
				cases[fleet] = func() { profileGateRefusal(t, handler, c.agent, c.path) }
			}
			allocs := retryUntilAllocsMatch(15, 20, allocsParityTolerance, "no profiles", cases)
			require.Empty(t, allocsMismatch(allocs, "no profiles", allocsParityTolerance),
				"%s must allocate like the empty fleet on every fleet (within %d): %v", name, allocsParityTolerance, allocs)
		})
	}
}

// TestProfileMiddleware_GateTouchesOnlyRequestedSlugAndPin is the traversal-
// counter seam behind the allocation parity above: through the index's lookup
// hook, every scoped request to the gate — refused or admitted, over any fleet
// — resolves at most the slug it asked for and the caller's pin, never a
// third profile. (Admission resolves the slug twice: once to decide, once to
// build the scope.)
func TestProfileMiddleware_GateTouchesOnlyRequestedSlugAndPin(t *testing.T) {
	fleets := profileGateFleets()
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {})

	cases := map[string]struct {
		agent *auth.AuthContext
		path  string
	}{}
	for name, c := range profileGateRefusalCases {
		cases[name] = c
	}
	cases["admitted pin"] = struct {
		agent *auth.AuthContext
		path  string
	}{&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "pin", AllowedServers: []string{"pin-srv"}}, "/mcp/p/pin"}
	cases["admitted scoped"] = struct {
		agent *auth.AuthContext
		path  string
	}{&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"*"}}, "/mcp/p/pin"}

	for fleet, f := range fleets {
		var touched []string
		idx := newProfileIndex(f.cfg)
		idx.lookupHook = func(slug string) { touched = append(touched, slug) }
		f.srv.profileIndexes.warm.Store(idx)
		handler := f.handler(next)

		for name, c := range cases {
			touched = nil
			req := httptest.NewRequest(http.MethodPost, c.path, http.NoBody)
			req = req.WithContext(auth.WithAuthContext(req.Context(), c.agent))
			handler.ServeHTTP(httptest.NewRecorder(), req)

			slug := strings.Trim(strings.TrimPrefix(c.path, "/mcp/p"), "/")
			allowed := map[string]bool{slug: true}
			if c.agent.ProfilePin != "" {
				allowed[c.agent.ProfilePin] = true
			}
			require.NotEmpty(t, touched, "%s/%s: the gate must resolve through the index", fleet, name)
			require.LessOrEqual(t, len(touched), 3, "%s/%s: at most slug, pin and the admission re-lookup: %v", fleet, name, touched)
			for _, got := range touched {
				require.True(t, allowed[got], "%s/%s: the gate touched profile %q, outside {slug, pin}: %v", fleet, name, got, touched)
			}
		}
		require.Same(t, idx, f.srv.profileIndexes.For(f.cfg), "%s: the cached index must be reused for the same snapshot", fleet)
	}
}

// TestProfileMiddleware_RefusalReachCostsTheGrantNotTheFleet (Spec 105 PR D
// codex round 4, finding 1): the reach test behind every scoped refusal must
// cost the READER's grant, never the fleet. A reach that walked every
// configured server and ran the credential check on each did one iteration
// over a fleet of one server and 4 096 over an otherwise identical fleet with
// 4 095 hidden servers behind it — same 404, same zero allocations (so the
// allocation-parity test above was blind to it), 36 ns vs 25 µs — a timing
// oracle on the number of servers the operator runs (FR-004; spec
// Definitions: non-disclosing = status, body AND timing class).
//
// Traversal-counter seam, not a clock: through the index's reach hook, every
// scoped refusal branch over every fleet shape performs exactly one
// membership test per entry of the token's own allowed_servers — a size the
// agent controls and already knows — and the count is identical across the
// two-server and the 4 098-server fleet.
func TestProfileMiddleware_RefusalReachCostsTheGrantNotTheFleet(t *testing.T) {
	fleets := profileGateFleets()
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s must not reach the MCP handler", r.URL.Path)
	})

	for name, c := range profileGateRefusalCases {
		t.Run(name, func(t *testing.T) {
			steps := map[string]int{}
			for fleet, f := range fleets {
				idx := newProfileIndex(f.cfg)
				idx.reachHook = func() { steps[fleet]++ }
				f.srv.profileIndexes.warm.Store(idx)
				profileGateRefusal(t, f.handler(next), c.agent, c.path)
			}
			for fleet, got := range steps {
				require.Equal(t, len(c.agent.AllowedServers), got,
					"%s over fleet %q: reach must test exactly one membership per granted server, never per configured server: %v", name, fleet, steps)
			}
			require.Equal(t, steps["no profiles"], steps["4096 hidden servers"],
				"%s: 4 096 hidden servers must cost exactly what an empty fleet costs: %v", name, steps)
		})
	}
}

// TestProfileMiddleware_RefusesThroughTheSnapshotSeam pins the production
// wiring the fleet tests bypass: profileMiddleware over a live runtime reaches
// the same gate (serveProfileURL) with the warm (index, snapshot) pair — a
// scoped refusal and an admission behave identically through either entry.
func TestProfileMiddleware_RefusesThroughTheSnapshotSeam(t *testing.T) {
	srv, _ := newProfileGateTestServer(t)
	require.Eventually(t, func() bool {
		idx := srv.profileIndexes.warm.Load()
		return idx != nil && idx.cfg == srv.runtime.Config()
	}, 5*time.Second, 10*time.Millisecond)
	agent := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"research-srv"}}
	reached := 0
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reached++ })

	for _, entry := range []struct {
		name    string
		handler http.Handler
	}{
		{"profileMiddleware", srv.profileMiddleware(next)},
		{"serveProfileURL", profileGateFleet{srv: srv, cfg: srv.runtime.Config()}.handler(next)},
	} {
		rec := profileGateRefusal(t, entry.handler, agent, "/mcp/p/deploy")
		require.JSONEq(t, `{"error":"unknown profile 'deploy'"}`, rec.Body.String(), entry.name)

		before := reached
		req := httptest.NewRequest(http.MethodPost, "/mcp/p/research", http.NoBody)
		req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
		rec = httptest.NewRecorder()
		entry.handler.ServeHTTP(rec, req)
		require.Equal(t, before+1, reached, "%s must admit the selectable profile", entry.name)
	}
}

// TestProfileIndex_WarmedBeforeFirstRequest (Spec 105 PR D codex round 3,
// prior item): the per-snapshot index must not be built by the first request
// after startup or a hot reload — that request would pay one insertion per
// configured profile (4 096 over a hidden fleet, none over an empty one),
// the fleet-population cost the index exists to remove (FR-004). The Server
// builds it when it is constructed and again on every config event (and,
// since round 5, before every publication — TestProfileIndex_BuiltBefore-
// Publication), so the gate's lazy build never serves a live runtime.
func TestProfileIndex_WarmedBeforeFirstRequest(t *testing.T) {
	srv, _ := newProfileGateTestServer(t)

	// Construction indexes the constructor's snapshot; background
	// initialization then publishes its own (followed by its config event),
	// so "covers the current snapshot" is reached, never requested.
	require.NotNil(t, srv.profileIndexes.warm.Load(), "the index must be built at construction, not by the first request")
	covered := func() bool {
		idx := srv.profileIndexes.warm.Load()
		return idx != nil && idx.cfg == srv.runtime.Config()
	}
	require.Eventually(t, covered, 5*time.Second, 10*time.Millisecond, "the startup snapshot must be indexed without a request")
	first := srv.runtime.Config()

	// A hot reload publishes a new snapshot; its config event rebuilds the
	// index before any request arrives.
	next := *first
	next.Profiles = append(slices.Clone(first.Profiles), config.ProfileConfig{Name: "extra", Servers: []string{"research-srv"}})
	_, err := srv.ApplyConfig(&next, filepath.Join(t.TempDir(), "mcp_config.json"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return srv.runtime.Config() != first && covered() },
		5*time.Second, 10*time.Millisecond, "the reloaded snapshot must be indexed without a request")
	require.NotNil(t, srv.profileIndexes.warm.Load().lookup("extra"))
}

// TestProfileIndex_BuiltBeforePublication (Spec 105 PR D codex round 5,
// prior item P): warming from the config EVENT left a window — snapshot
// stored, event not yet delivered — in which a request built the fleet-sized
// index inline, and a token with server-write permission can open that
// window itself (upstream_servers add, then probe). The index is now built
// by a configsvc pre-publish observer, on the exact snapshot pointer, before
// it is stored: across N reloads over a live runtime, the request that
// follows each publication immediately — no event delivered, no wait —
// finds its index ready, and the request-path build seam never fires.
func TestProfileIndex_BuiltBeforePublication(t *testing.T) {
	srv, _ := newProfileGateTestServer(t)
	agent := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"research-srv"}}
	reached := 0
	handler := srv.profileMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reached++ }))

	// Let background initialization publish its startup snapshots first, so
	// the loop below measures the reloads it drives, not startup.
	require.Eventually(t, func() bool {
		idx := srv.profileIndexes.warm.Load()
		return idx != nil && idx.cfg == srv.runtime.Config()
	}, 5*time.Second, 10*time.Millisecond)

	// Deterministic seam, since the event listener may win the race on a
	// quiet machine: observers run in registration order, so this one sees
	// the warm slot right after the Server's observer and before the snapshot
	// is stored — the index for the config being published must already
	// cover that exact pointer.
	var unindexed atomic.Int32
	srv.runtime.ConfigService().AddPrePublishObserver(func(cfg *config.Config) {
		if idx := srv.profileIndexes.warm.Load(); idx == nil || idx.cfg != cfg {
			unindexed.Add(1)
		}
	})

	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	for i := 0; i < 5; i++ {
		before := srv.runtime.Config()
		slug := fmt.Sprintf("extra-%d", i)
		next := *before
		next.Profiles = append(slices.Clone(before.Profiles), config.ProfileConfig{Name: slug, Servers: []string{"research-srv"}})
		_, err := srv.ApplyConfig(&next, cfgPath)
		require.NoError(t, err)
		require.NotSame(t, before, srv.runtime.Config(), "ApplyConfig publishes synchronously")

		req := httptest.NewRequest(http.MethodPost, "/mcp/p/"+slug, http.NoBody)
		req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, i+1, reached, "reload %d: the new profile must be admitted through the freshly published snapshot: %s", i, rec.Body.String())
	}
	require.Zero(t, unindexed.Load(), "every published snapshot must be indexed before it is stored")
	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "no request may build the index")
}

// TestProfileIndexCache_StaleRequestCannotEvictTheWarmIndex (Spec 105 PR D
// codex round 5, finding 1): the single-slot cache could be rolled back by a
// request — R1 captures snapshot A and stalls; a reload publishes and warms
// B; R1 resumes, builds A and overwrites the cached B; the next request under
// B rebuilds the whole fleet inline. The warm slot is written only by the
// warm path; For's fallback build lands in the lazy slot and leaves the warm
// index where it is. Since round 6 no request over a runtime reaches For at
// all (it holds the pair Current handed it); this pins the defence in depth
// for a caller that would.
func TestProfileIndexCache_StaleRequestCannotEvictTheWarmIndex(t *testing.T) {
	older := &config.Config{Profiles: []config.ProfileConfig{{Name: "a"}}}
	current := &config.Config{Profiles: []config.ProfileConfig{{Name: "b"}}}

	var c profileIndexCache
	warmed := c.warmPublishing(current)
	require.Same(t, warmed, c.For(current), "the warmed index serves the current snapshot")

	stale := c.For(older) // an in-flight request that captured the previous snapshot
	require.Same(t, older, stale.cfg)
	require.Equal(t, int64(1), c.lazyBuilds.Load(), "the stale request builds for itself")

	require.Same(t, warmed, c.For(current), "the stale request must not have evicted the warm index")
	require.Same(t, stale, c.For(older), "the stale request's own index is retained beside it")
	require.Equal(t, int64(1), c.lazyBuilds.Load(), "and nothing was rebuilt")
}

// TestProfileRequests_ServeThePublishedSnapshotDuringObserverWindow (Spec 105
// PR D review round 8, MUST-FIX; supersedes round 6's
// TestProfileRequests_ServeTheIndexAboutToBePublished, which pinned the
// opposite — and wrong — behaviour): the request-visible (index, snapshot)
// pair must track the PUBLISHED snapshot exactly, with runtime.Config() as
// the one atomic publication boundary every reader agrees on — never a pair
// merely prepared ahead of it. Taking the cache's unconditional latest pair
// let a request be admitted (and, for a pinned caller, scoped) against the
// config about to be published while resolveActiveProfileIn's pin tier,
// reading runtime.Config() independently a moment later, still answered the
// previous one: admission and the effective scope could disagree within one
// request (codex round 7).
//
// During the observer-to-Store window a request must instead be served from
// the PUBLISHED pair — the old index, the old cfg — so a profile that exists
// only in the config about to be published is refused exactly as it would be
// a moment before or after the reload (not admitted early), and a profile
// being WIDENED reports its still-published, narrower server set through
// BOTH the URL gate's injected scope and a pinned caller's downstream
// resolveActiveProfile — proving admission and pin resolution decide over the
// same snapshot rather than splitting across it. After Store, the very next
// request gets the new pair — admitted, widened — with zero index builds
// throughout.
func TestProfileRequests_ServeThePublishedSnapshotDuringObserverWindow(t *testing.T) {
	srv, _ := newProfileGateTestServer(t)
	require.Eventually(t, func() bool {
		idx := srv.profileIndexes.warm.Load()
		return idx != nil && idx.cfg == srv.runtime.Config()
	}, 5*time.Second, 10*time.Millisecond)

	pinnedAgent := &auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "deploy", AllowedServers: []string{"*"}}
	scopedAgent := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"research-srv"}}
	var scopedFromURL, scopedFromResolver []string
	handler := srv.profileMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		scopedFromURL = profile.ProfileScopeFromContext(r.Context()).AllowedServerNames()
		_, resolved := srv.mcpProxy.resolveActiveProfile(r.Context())
		scopedFromResolver = resolved.AllowedServerNames()
	}))

	// Registered after the Server's own observer, so it runs on the same
	// publication with the warm slot already covering the NEXT cfg and the
	// snapshot not yet stored.
	type observation struct {
		stored           bool
		onlyInNextStatus int
		onlyInNextResult *mcp.CallToolResult
		deployStatus     int
		deployURLScope   []string
		deployResolved   []string
		lazyBuilds       int64
		proxyBuilds      int64
	}
	observed := make(chan observation, 1)
	// Act once, on the publication of the applied config: a first start also
	// publishes the policy's own generations (the migration's mirror, and the
	// fold of the applied profile change into a revision, Spec 149).
	var seen atomic.Bool
	srv.runtime.ConfigService().AddPrePublishObserver(func(cfg *config.Config) {
		if !slices.ContainsFunc(cfg.Profiles, func(p config.ProfileConfig) bool { return p.Name == "only-in-next" }) ||
			!seen.CompareAndSwap(false, true) {
			return
		}
		o := observation{stored: srv.runtime.Config() == cfg}

		// A slug that exists ONLY in the config about to be published must
		// not be admitted before it actually is.
		req := httptest.NewRequest(http.MethodPost, "/mcp/p/only-in-next", http.NoBody)
		req = req.WithContext(auth.WithAuthContext(req.Context(), scopedAgent))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		o.onlyInNextStatus = rec.Code
		o.onlyInNextResult = callSetProfileTool(t, srv.mcpProxy, setProfileScopedCtx("s", "research-srv"), "only-in-next")

		// "deploy" exists in both snapshots but is being WIDENED in the next
		// one; during this window a pinned request must see the still-
		// published (narrow) set through both the URL gate and the resolver.
		scopedFromURL, scopedFromResolver = nil, nil
		req2 := httptest.NewRequest(http.MethodPost, "/mcp/p/deploy", http.NoBody)
		req2 = req2.WithContext(auth.WithAuthContext(req2.Context(), pinnedAgent))
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		o.deployStatus = rec2.Code
		o.deployURLScope = scopedFromURL
		o.deployResolved = scopedFromResolver

		o.lazyBuilds = srv.profileIndexes.lazyBuilds.Load()
		o.proxyBuilds = srv.mcpProxy.profileIndexes.lazyBuilds.Load()
		observed <- o
	})

	before := srv.runtime.Config()
	next := *before
	next.Profiles = append(slices.Clone(before.Profiles), config.ProfileConfig{Name: "only-in-next", Servers: []string{"research-srv"}})
	for i := range next.Profiles {
		if next.Profiles[i].Name == "deploy" {
			next.Profiles[i].Servers = []string{"deploy-srv", "research-srv"}
		}
	}
	_, err := srv.ApplyConfig(&next, filepath.Join(t.TempDir(), "mcp_config.json"))
	require.NoError(t, err)

	o := <-observed
	require.False(t, o.stored, "the observer runs before the snapshot is stored")

	require.Equal(t, http.StatusNotFound, o.onlyInNextStatus,
		"a profile that exists only in the config about to be published must not be admitted before it is published")
	require.True(t, o.onlyInNextResult.IsError,
		"set_profile must not admit a profile that exists only in the config about to be published: %s", setProfileResultText(t, o.onlyInNextResult))

	require.Equal(t, http.StatusOK, o.deployStatus, "the still-published 'deploy' profile stays admitted through the window")
	require.Equal(t, []string{"deploy-srv"}, o.deployURLScope,
		"the URL gate must scope by the still-published (narrow) snapshot, not the one about to replace it")
	require.Equal(t, []string{"deploy-srv"}, o.deployResolved,
		"downstream pin resolution must agree with the URL gate's own snapshot, not an independently-read one")

	require.Zero(t, o.lazyBuilds, "no request may build the index")
	require.Zero(t, o.proxyBuilds, "set_profile over a runtime decides with the main Server's index")

	// After Store, the very next request gets the NEW pair: "only-in-next" is
	// admitted and "deploy" reports its widened set, with zero further builds.
	req := httptest.NewRequest(http.MethodPost, "/mcp/p/only-in-next", http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), scopedAgent))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "after Store the next request must be admitted through the newly published snapshot: %s", rec.Body.String())

	scopedFromURL, scopedFromResolver = nil, nil
	req2 := httptest.NewRequest(http.MethodPost, "/mcp/p/deploy", http.NoBody)
	req2 = req2.WithContext(auth.WithAuthContext(req2.Context(), pinnedAgent))
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)
	require.ElementsMatch(t, []string{"deploy-srv", "research-srv"}, scopedFromURL, "the next request must see the newly published, widened snapshot")
	require.ElementsMatch(t, []string{"deploy-srv", "research-srv"}, scopedFromResolver)

	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "no request may build the index")
	require.Zero(t, srv.mcpProxy.profileIndexes.lazyBuilds.Load())
}

// TestProfileIndexCache_PausedRequestKeepsTheIndexItWasHanded (Spec 105 PR D
// codex round 6, finding 1): a request holds the index it took from the warm
// slot, so however many publications pass while it is paused it decides with
// that index and builds nothing — the two-slot cache of round 5 still rebuilt
// snapshot A inline for a request that captured A and resumed after warm had
// moved to C (lazy B). Cache level: Current() hands out the warm index and
// later publications leave the handed one untouched; gate level: the gate
// decides with the index it is handed — A's profile is admitted from A's
// index while the warm slot already holds C — and the build seam stays 0.
func TestProfileIndexCache_PausedRequestKeepsTheIndexItWasHanded(t *testing.T) {
	cfgA := &config.Config{Servers: []*config.ServerConfig{{Name: "srv"}}, Profiles: []config.ProfileConfig{{Name: "only-in-a", Servers: []string{"srv"}}}}
	cfgB := &config.Config{Servers: []*config.ServerConfig{{Name: "srv"}}, Profiles: []config.ProfileConfig{{Name: "only-in-b", Servers: []string{"srv"}}}}
	cfgC := &config.Config{Servers: []*config.ServerConfig{{Name: "srv"}}, Profiles: []config.ProfileConfig{{Name: "only-in-c", Servers: []string{"srv"}}}}

	srv := &Server{logger: zap.NewNop()}
	require.Nil(t, srv.profileIndexes.Current(), "no warm index before the first publication")
	idxA := srv.profileIndexes.warmPublishing(cfgA)
	held := srv.profileIndexes.Current() // the request takes its (index, snapshot) pair here and pauses
	require.Same(t, idxA, held)
	require.Same(t, cfgA, held.cfg)

	srv.profileIndexes.warmPublishing(cfgB)
	idxC := srv.profileIndexes.warmPublishing(cfgC)
	require.Same(t, idxC, srv.profileIndexes.Current(), "later publications move the warm slot")
	require.Same(t, idxA, held, "and leave the handed index where it is")
	require.Same(t, cfgA, held.cfg)

	agent := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"srv"}}
	var scoped []string
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		scoped = append(scoped, profile.ProfileScopeFromContext(r.Context()).Name)
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp/p/only-in-a", http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), agent))
	rec := httptest.NewRecorder()
	srv.serveProfileURL(rec, req, held, next)
	require.Equal(t, http.StatusOK, rec.Code, "the resumed request decides with the index it was handed: %s", rec.Body.String())
	require.Equal(t, []string{"only-in-a"}, scoped)

	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "the resumed request builds nothing")
	require.Same(t, idxC, srv.profileIndexes.Current(), "and moves nothing")
}

// TestProfileMiddleware_InjectsAdmittedSnapshotForDownstreamResolution (Spec
// 105 PR D review round 8, MUST-FIX): serveProfileURL must pin the request to
// the exact snapshot admission decided with, so a pinned caller's downstream
// resolveActiveProfile (tier 1, pin resolution) decides over that same
// snapshot rather than an independent runtime.Config() read — one a reload
// landing strictly BETWEEN admission and the handler running could otherwise
// have already moved past. The bare MCPProxyServer here has no runtime, so
// currentConfig() falls back to reading p.config directly; mutating it inside
// the downstream handler simulates exactly that landing.
func TestProfileMiddleware_InjectsAdmittedSnapshotForDownstreamResolution(t *testing.T) {
	cfgOld := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "deploy-srv"}, {Name: "research-srv"}},
		Profiles: []config.ProfileConfig{{Name: "deploy", Servers: []string{"deploy-srv"}}},
	}
	cfgNew := &config.Config{
		Servers:  cfgOld.Servers,
		Profiles: []config.ProfileConfig{{Name: "deploy", Servers: []string{"deploy-srv", "research-srv"}}},
	}

	p := &MCPProxyServer{logger: zap.NewNop(), sessionStore: NewSessionStore(zap.NewNop())}
	srv := &Server{logger: zap.NewNop(), mcpProxy: p}
	p.mainServer = srv

	idx := srv.profileIndexes.warmPublishing(cfgOld)
	pin := &auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "deploy", AllowedServers: []string{"*"}}

	var resolvedServers []string
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// A reload "lands" here, strictly after admission: without the
		// context injection, resolveActiveProfile's fresh currentConfig()
		// read would see the widened profile instead of the one the gate
		// admitted this request against.
		p.config = cfgNew
		_, scope := p.resolveActiveProfile(r.Context())
		resolvedServers = scope.AllowedServerNames()
	})

	req := httptest.NewRequest(http.MethodPost, "/mcp/p/deploy", http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), pin))
	rec := httptest.NewRecorder()
	srv.serveProfileURL(rec, req, idx, next)
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	require.Equal(t, []string{"deploy-srv"}, resolvedServers,
		"downstream pin resolution must decide over the snapshot the gate admitted against, not a config that changed after admission")
}

// TestProfileMiddleware_SetProfileDecidesWithTheAdmittedIndexNotAFreshRead
// (Spec 105 PR D review round 9, MUST-FIX 1): handleSetProfile must decide
// with the SAME (index, snapshot) pair serveProfileURL already admitted this
// request against, not an independent profileIndexCurrent() build — which
// re-reads currentConfig() and can therefore land on a DIFFERENT snapshot
// than the one the URL gate used, even within the one request the gate
// admitted. Sibling of
// TestProfileMiddleware_InjectsAdmittedSnapshotForDownstreamResolution
// above, but for the set_profile TOOL call inside the request rather than
// resolveActiveProfile's pin tier.
//
// Both directions of the split are proven with one admin session (SC-005
// lets an administrator select any configured profile, so the reach
// predicate is not in play — only which SNAPSHOT the decision reads):
//   - "existing" is configured in the admitted snapshot (A) only; a reload
//     that removes it must not retroactively refuse it mid-request.
//   - "new-profile" is configured in the reloaded snapshot (B) only; it must
//     not become selectable mid-request just because a reload happened to
//     land before set_profile ran.
func TestProfileMiddleware_SetProfileDecidesWithTheAdmittedIndexNotAFreshRead(t *testing.T) {
	cfgOld := &config.Config{
		Servers: []*config.ServerConfig{{Name: "deploy-srv"}, {Name: "research-srv"}},
		Profiles: []config.ProfileConfig{
			{Name: "deploy", Servers: []string{"deploy-srv"}},
			{Name: "existing", Servers: []string{"research-srv"}},
		},
	}
	cfgNew := &config.Config{
		Servers: cfgOld.Servers,
		Profiles: []config.ProfileConfig{
			{Name: "deploy", Servers: []string{"deploy-srv"}},
			{Name: "new-profile", Servers: []string{"research-srv"}},
		},
	}

	p := &MCPProxyServer{logger: zap.NewNop(), sessionStore: NewSessionStore(zap.NewNop()), config: cfgOld}
	srv := &Server{logger: zap.NewNop(), mcpProxy: p}
	p.mainServer = srv

	idx := srv.profileIndexes.warmPublishing(cfgOld)

	var removedRes, addedRes *mcp.CallToolResult
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// A reload "lands" here, strictly after admission — before the fix
		// profileIndexCurrent() would re-read currentConfig() (now cfgNew)
		// instead of the pair the gate injected.
		p.config = cfgNew

		removedRes = callSetProfileTool(t, p, r.Context(), "existing")
		addedRes = callSetProfileTool(t, p, r.Context(), "new-profile")
	})

	req := httptest.NewRequest(http.MethodPost, "/mcp/p/deploy", http.NoBody)
	req = req.WithContext(setProfileAdminCtx("sess-admitted"))
	rec := httptest.NewRecorder()
	srv.serveProfileURL(rec, req, idx, next)
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())

	require.False(t, removedRes.IsError,
		"a profile present in the admitted snapshot must stay selectable for the rest of the request, even after a reload removes it live: %s", setProfileResultText(t, removedRes))
	require.True(t, addedRes.IsError,
		"a profile that exists only in a reload landing after admission must not become selectable mid-request: %s", setProfileResultText(t, addedRes))
}

// TestProfileRequests_NeverBuildTheIndexOverARuntime (Spec 105 PR D codex
// round 6, finding 1): over a live runtime, no request entry — every scoped
// refusal branch and an admission through the URL gate, scoped and
// administrator set_profile refusals and admissions — builds a profile index,
// before or after reloads it drives itself. The request path takes the
// (index, snapshot) pair the pre-publish observer prepared; the build seam on
// both caches (the Server's and the proxy's own) stays at zero.
func TestProfileRequests_NeverBuildTheIndexOverARuntime(t *testing.T) {
	srv, _ := newProfileGateTestServer(t)
	require.Eventually(t, func() bool {
		idx := srv.profileIndexes.warm.Load()
		return idx != nil && idx.cfg == srv.runtime.Config()
	}, 5*time.Second, 10*time.Millisecond)

	reached := 0
	handler := srv.profileMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reached++ }))
	admin := auth.AdminContext()
	drive := func(round int) {
		t.Helper()
		for _, c := range profileGateRefusalCases {
			profileGateRefusal(t, handler, c.agent, c.path)
		}
		for _, c := range []struct {
			agent *auth.AuthContext
			path  string
			code  int
		}{
			{&auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"research-srv"}}, "/mcp/p/research", http.StatusOK},
			{&auth.AuthContext{Type: auth.AuthTypeAgent, ProfilePin: "deploy", AllowedServers: []string{"*"}}, "/mcp/p/deploy", http.StatusOK},
			{admin, "/mcp/p/research", http.StatusOK},
			{admin, "/mcp/p/nope", http.StatusNotFound},
		} {
			req := httptest.NewRequest(http.MethodPost, c.path, http.NoBody)
			req = req.WithContext(auth.WithAuthContext(req.Context(), c.agent))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, c.code, rec.Code, "round %d: %s: %s", round, c.path, rec.Body.String())
		}
		for _, c := range []struct {
			ctx   context.Context
			slug  string
			isErr bool
		}{
			{setProfileScopedCtx("s", "research-srv"), "research", false},
			{setProfileScopedCtx("s", "research-srv"), "deploy", true},
			{setProfileScopedCtx("s", "research-srv"), "nope", true},
			{setProfilePinnedCtx("s", "deploy", "deploy-srv"), "deploy", false},
			{setProfilePinnedCtx("s", "gone", "deploy-srv"), "gone", true},
			{setProfileAdminCtx("s"), "deploy", false},
			{setProfileAdminCtx("s"), "nope", true},
			{setProfileAdminCtx("s"), "", false},
		} {
			res := callSetProfileTool(t, srv.mcpProxy, c.ctx, c.slug)
			require.Equal(t, c.isErr, res.IsError, "round %d: set_profile %q: %s", round, c.slug, setProfileResultText(t, res))
		}
	}

	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	for round := 0; round < 3; round++ {
		drive(round)
		before := srv.runtime.Config()
		next := *before
		next.Profiles = append(slices.Clone(before.Profiles), config.ProfileConfig{Name: fmt.Sprintf("extra-%d", round), Servers: []string{"research-srv"}})
		_, err := srv.ApplyConfig(&next, cfgPath)
		require.NoError(t, err)
		drive(round) // immediately after the publication, before any config event
	}
	require.Positive(t, reached)
	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "no request over a runtime may build the index")
	require.Zero(t, srv.mcpProxy.profileIndexes.lazyBuilds.Load(), "set_profile over a runtime decides with the main Server's index, never its own")
}

// TestProfileIndexCache_Acquire_RecoversAfterConfigMovesBetweenReads (Spec 105
// PR D review round 11, MUST-FIX): profileMiddleware and set_profile's
// base-endpoint path used to read runtime.Config() ONCE and only then call
// Published against that frozen read — a request paused across two
// publications between those two steps found neither the latest nor the
// previous prepared pair and fell back to For, which builds the whole fleet
// inline. Acquire closes the window structurally by re-reading readCfg() on
// EVERY retry instead of matching one frozen read: here the first call
// observes A, but by the time Acquire checks Published(A) two publications
// have already landed (B, then C) so the match misses; the retry re-reads
// readCfg(), which now answers the settled C, and Acquire returns C's own
// pair — without ever falling through to a build.
func TestProfileIndexCache_Acquire_RecoversAfterConfigMovesBetweenReads(t *testing.T) {
	cfgA := &config.Config{Profiles: []config.ProfileConfig{{Name: "a"}}}
	cfgB := &config.Config{Profiles: []config.ProfileConfig{{Name: "b"}}}
	cfgC := &config.Config{Profiles: []config.ProfileConfig{{Name: "c"}}}

	var c profileIndexCache
	c.warmPublishing(cfgA)

	calls := 0
	readCfg := func() *config.Config {
		calls++
		if calls == 1 {
			// Simulate two publications racing between this request's own
			// runtime.Config() read (which returned A) and Acquire's match
			// against it: by the time the caller's first read is used, warm
			// and previous have already moved past A entirely.
			c.warmPublishing(cfgB)
			c.warmPublishing(cfgC)
			return cfgA
		}
		return cfgC
	}

	idx := c.Acquire(readCfg)
	require.NotNil(t, idx, "Acquire must recover once readCfg answers a snapshot the cache still has a pair for")
	require.Same(t, cfgC, idx.cfg)
	require.Equal(t, 2, calls, "the first (stale) read misses; the second (fresh) read hits")
	require.Zero(t, c.lazyBuilds.Load(), "a recovered match must never fall through to a build")
}

// TestProfileIndexCache_Acquire_ExhaustsBoundedRetriesWithoutBuilding (Spec
// 105 PR D review round 11, MUST-FIX): when readCfg keeps answering a
// snapshot the cache never warmed a pair for — a publication storm that
// outruns the retry loop entirely — Acquire gives up after its bounded
// budget and returns nil. It must NEVER fall through to For: a miss is for
// the caller to fail closed (scoped) or rebuild explicitly (administrator),
// never something Acquire itself pays fleet-sized cost for.
func TestProfileIndexCache_Acquire_ExhaustsBoundedRetriesWithoutBuilding(t *testing.T) {
	neverWarmed := &config.Config{Profiles: []config.ProfileConfig{{Name: "never-published"}}}

	var c profileIndexCache
	c.warmPublishing(&config.Config{Profiles: []config.ProfileConfig{{Name: "other"}}})

	calls := 0
	idx := c.Acquire(func() *config.Config {
		calls++
		return neverWarmed
	})

	require.Nil(t, idx, "Acquire must give up, not build, once its retry budget is exhausted")
	require.Equal(t, profileIndexAcquireRetries, calls, "Acquire must retry exactly its bounded budget, no more and no less")
	require.Zero(t, c.lazyBuilds.Load(), "Acquire must never build — a miss is the caller's to handle")
}

// TestProfileMiddleware_AcquireMissFailsClosedForScopedFallsBackForAdmin
// (Spec 105 PR D review round 11, MUST-FIX): when Acquire cannot pair a
// config with its index at all (profiles == nil reaching serveProfileURL —
// the same shape as a publication storm outrunning it), a scoped caller must
// be refused with the uniform, fleet-independent, zero-build refusal; only
// an administrator-shaped caller — not timing-contract-bound, SC-005 —
// falls back to a fresh build so its pre-105 behaviour (including the "no
// profiles configured" branch here, since the bare Server this test drives
// has no runtime config to build from) is unchanged.
func TestProfileMiddleware_AcquireMissFailsClosedForScopedFallsBackForAdmin(t *testing.T) {
	srv := &Server{logger: zap.NewNop()}
	reached := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reached = true })

	scoped := &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"srv"}}
	req := httptest.NewRequest(http.MethodPost, "/mcp/p/anything", http.NoBody)
	req = req.WithContext(auth.WithAuthContext(req.Context(), scoped))
	rec := httptest.NewRecorder()
	srv.serveProfileURL(rec, req, nil, next)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.False(t, reached, "a scoped caller must fail closed when no (index, snapshot) pair could be acquired")
	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "the fail-closed refusal must never build an index")

	admin := auth.AdminContext()
	req2 := httptest.NewRequest(http.MethodPost, "/mcp/p/anything", http.NoBody)
	req2 = req2.WithContext(auth.WithAuthContext(req2.Context(), admin))
	rec2 := httptest.NewRecorder()
	srv.serveProfileURL(rec2, req2, nil, next)
	require.Equal(t, http.StatusNotFound, rec2.Code)
	require.Contains(t, rec2.Body.String(), "no profiles configured",
		"an administrator falls back to a fresh build (pre-105 behaviour), not the uniform scoped refusal")
}

// TestHandleSetProfile_AcquireMissFailsClosedForScopedFallsBackForAdmin
// (Spec 105 PR D review round 11, MUST-FIX): the base /mcp endpoint's
// set_profile mirrors the URL gate's fail-closed/fall-back split when
// profileIndexCurrent's Acquire call cannot pair a config with its index — a
// scoped caller gets nil back and refuses uniformly (no build), while an
// administrator falls back to a fresh build and proceeds normally.
func TestHandleSetProfile_AcquireMissFailsClosedForScopedFallsBackForAdmin(t *testing.T) {
	cfg := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "research-srv"}},
		Profiles: []config.ProfileConfig{{Name: "research", Servers: []string{"research-srv"}}},
	}
	p := &MCPProxyServer{logger: zap.NewNop(), sessionStore: NewSessionStore(zap.NewNop()), config: cfg}
	srv := &Server{logger: zap.NewNop()} // no runtime: currentConfig() falls back to p.config
	p.mainServer = srv
	// srv.profileIndexes is never warmed for cfg, so Acquire(p.currentConfig)
	// misses on every one of its bounded retries — the exhaustion path.

	scopedRes := callSetProfileTool(t, p, setProfileScopedCtx("s-scoped", "research-srv"), "research")
	require.True(t, scopedRes.IsError, "a scoped caller must fail closed when Acquire cannot pair a config with its index")
	require.Contains(t, setProfileResultText(t, scopedRes), "unknown profile",
		"the fail-closed refusal must be the same uniform wording any other non-selectable slug gets")
	require.Zero(t, srv.profileIndexes.lazyBuilds.Load(), "the scoped fail-closed path must never build an index")

	adminRes := callSetProfileTool(t, p, setProfileAdminCtx("s-admin"), "research")
	require.False(t, adminRes.IsError, "an administrator falls back to a fresh build (pre-105 behaviour), not the uniform scoped refusal")
	require.Positive(t, srv.profileIndexes.lazyBuilds.Load(), "the administrator fallback builds explicitly, distinct from the scoped path above")
}
