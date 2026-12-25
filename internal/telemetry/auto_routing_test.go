package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 104 FR-026, FR-027: the aggregate auto-routing record of schema 18.

const validAutoRouting = `{"bindings_by_rung":{"direct_full":2,"direct_deferred":0,"retrieve_compact":1},` +
	`"bindings_by_reason":{"fitted":2,"held_by_hysteresis":0,"budget_below_all":0,"catalog_pending":1,"tokenizer_unavailable":0,"measurement_error":0},` +
	`"verdict_decisions":2,"held_by_hysteresis":0,"budget_bucket":"le_12k","unscoped_measurement_bucket":"unavailable","distinct_scope_labels":"2_3"}`

func autoState(budget int, tokens ...int) func() AutoRoutingState {
	return func() AutoRoutingState {
		s := AutoRoutingState{BudgetTokens: budget, UnscopedVerdict: len(tokens) > 0}
		if s.UnscopedVerdict {
			s.UnscopedTokens = &tokens[0]
		}
		return s
	}
}

func TestAutoRouting_AbsentUnlessServed(t *testing.T) {
	reg := NewCounterRegistry()
	RecordAutoBindingOn(reg, AutoBinding{Rung: "direct_full", Reason: "fitted", Decided: true})
	assert.False(t, reg.HasPendingCounters())
	assert.Nil(t, reg.Snapshot().AutoRouting)
	assert.Nil(t, reg.Drain().AutoRouting)
	RecordAutoBindingOn(nil, AutoBinding{})
	var none *CounterRegistry
	none.ServeAutoRouting(autoState(1))
}

func TestAutoRouting_CountsAWindow(t *testing.T) {
	reg := NewCounterRegistry()
	reg.ServeAutoRouting(autoState(12_000, 7_000))

	idle := reg.Snapshot().AutoRouting
	require.NotNil(t, idle)
	assert.Equal(t, map[string]int64{"direct_full": 0, "direct_deferred": 0, "retrieve_compact": 0}, idle.BindingsByRung)
	assert.Len(t, idle.BindingsByReason, 6)
	assert.Equal(t, "1", idle.DistinctScopeLabels)
	assert.False(t, reg.HasPendingCounters())

	for _, b := range []AutoBinding{
		{Rung: "direct_full", Reason: "fitted", ScopeKey: "x", Decided: true},
		{Rung: "direct_full", Reason: "fitted", ScopeKey: "x"},
		{Rung: "direct_deferred", Reason: "held_by_hysteresis", ScopeKey: "y", Decided: true},
		{Rung: "direct_deferred", Reason: "held_by_hysteresis", ScopeKey: "y"},
		{Rung: "retrieve_compact", ScopeKey: "z"}, // no verdict: not one of auto's
	} {
		RecordAutoBindingOn(reg, b)
	}
	assert.True(t, reg.HasPendingCounters())
	got := reg.Drain().AutoRouting
	assert.Equal(t, map[string]int64{"direct_full": 2, "direct_deferred": 2, "retrieve_compact": 0}, got.BindingsByRung)
	assert.EqualValues(t, 2, got.BindingsByReason["fitted"])
	assert.EqualValues(t, 2, got.BindingsByReason["held_by_hysteresis"])
	assert.EqualValues(t, 2, got.VerdictDecisions)
	assert.EqualValues(t, 1, got.HeldByHysteresis)
	assert.Equal(t, "2_3", got.DistinctScopeLabels)

	// The next window starts at zero and keeps the state.
	assert.Equal(t, idle, reg.Snapshot().AutoRouting)
	assert.Equal(t, "le_12k", idle.BudgetBucket)
	assert.Equal(t, "le_12k", idle.UnscopedMeasurementBucket)

	RecordAutoBindingOn(reg, AutoBinding{Rung: "direct_full", Reason: "fitted"})
	reg.Reset()
	assert.Equal(t, idle, reg.Snapshot().AutoRouting)
}

func TestAutoRouting_Buckets(t *testing.T) {
	for n, want := range map[int]string{1: "le_4k", 4000: "le_4k", 4001: "le_8k", 8001: "le_12k", 12001: "le_24k", 24001: "le_48k", 48000: "le_48k", 48001: "gt_48k"} {
		reg := NewCounterRegistry()
		reg.ServeAutoRouting(autoState(n))
		got := reg.Snapshot().AutoRouting
		assert.Equal(t, want, got.BudgetBucket, n)
		assert.Equal(t, "none", got.UnscopedMeasurementBucket)
	}
	for n, want := range map[int]string{0: "le_2k", 2001: "le_6k", 6001: "le_12k", 12001: "le_24k", 24001: "le_50k", 50001: "le_100k", 100001: "le_200k", 200000: "le_200k", 200001: "gt_200k"} {
		reg := NewCounterRegistry()
		reg.ServeAutoRouting(autoState(1, n))
		assert.Equal(t, want, reg.Snapshot().AutoRouting.UnscopedMeasurementBucket, n)
	}
	reg := NewCounterRegistry()
	reg.ServeAutoRouting(func() AutoRoutingState { return AutoRoutingState{UnscopedVerdict: true} })
	assert.Equal(t, "unavailable", reg.Snapshot().AutoRouting.UnscopedMeasurementBucket)

	for n, want := range map[int]string{1: "1", 2: "2_3", 3: "2_3", 4: "4_9", 9: "4_9", 10: "ge_10", 40: "ge_10"} {
		reg.Reset()
		for i := range n {
			RecordAutoBindingOn(reg, AutoBinding{Rung: "direct_full", Reason: "fitted", ScopeKey: strings.Repeat("k", i+1)})
		}
		assert.Equal(t, want, reg.Snapshot().AutoRouting.DistinctScopeLabels, n)
	}
}

// The window is one with the others: frozen until it is accepted.
func TestAutoRouting_ARetryIsByteIdentical(t *testing.T) {
	srv, received, setStatus := newOutcomeCaptureServer(t) // answers 500
	svc := newOutcomeService(t, srv.URL, "personal")
	budget := 12_000
	svc.Registry().ServeAutoRouting(func() AutoRoutingState { return AutoRoutingState{BudgetTokens: budget} })
	bind := func() {
		RecordAutoBindingOn(svc.Registry(), AutoBinding{Rung: "direct_full", Reason: "fitted", ScopeKey: "x", Decided: true})
	}
	bind()
	svc.sendHeartbeat(context.Background())
	bind()
	budget = 90_000
	setStatus(http.StatusNoContent)
	svc.sendHeartbeat(context.Background())
	svc.sendHeartbeat(context.Background())

	got := received()
	require.Len(t, got, 3)
	assert.Equal(t, string(got[0].raw["auto_routing"]), string(got[1].raw["auto_routing"]))
	next := got[2].payload.AutoRouting
	assert.EqualValues(t, 1, next.VerdictDecisions)
	assert.Equal(t, "gt_48k", next.BudgetBucket)
}

func TestScanForPII_AutoRouting(t *testing.T) {
	payload := func(record string) []byte {
		return []byte(`{"anonymous_id":"abc","schema_version":18,"auto_routing":` + record + `}`)
	}
	require.NoError(t, ScanForPII(payload(validAutoRouting)))

	swap := func(old, repl string) string {
		out := strings.Replace(validAutoRouting, old, repl, 1)
		require.NotEqual(t, validAutoRouting, out)
		return out
	}
	for name, record := range map[string]string{
		"null":                  `null`,
		"a list":                `[]`,
		"empty":                 `{}`,
		"unknown key":           swap(`{"bindings_by_rung"`, `{"acme-corp":1,"bindings_by_rung"`),
		"missing key":           swap(`"verdict_decisions":2,`, ``),
		"unknown rung":          swap(`"direct_full":2`, `"direct_full":2,"acme-corp":2`),
		"missing rung":          swap(`"direct_full":2,`, ``),
		"unknown reason":        swap(`"fitted":2`, `"fitted":2,"acme-corp":2`),
		"rungs null":            swap(`{"direct_full":2,"direct_deferred":0,"retrieve_compact":1}`, `null`),
		"negative rung":         swap(`"direct_full":2`, `"direct_full":-2`),
		"fractional reason":     swap(`"fitted":2`, `"fitted":2.5`),
		"string count":          swap(`"verdict_decisions":2`, `"verdict_decisions":"acme-corp"`),
		"negative decisions":    swap(`"verdict_decisions":2`, `"verdict_decisions":-1`),
		"null held":             swap(`"held_by_hysteresis":0,"budget_bucket"`, `"held_by_hysteresis":null,"budget_bucket"`),
		"budget out of enum":    swap(`"le_12k"`, `"le_13k"`),
		"budget number":         swap(`"le_12k"`, `12000`),
		"measured out of enum":  swap(`"unavailable"`, `"acme-corp"`),
		"scope label as a name": swap(`"2_3"`, `"acme-corp"`),
	} {
		t.Run(name, func(t *testing.T) {
			err := ScanForPII(payload(record))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "auto_routing")
			assert.NotContains(t, err.Error(), "acme-corp")
		})
	}
}

func TestPayloadV18(t *testing.T) {
	assert.Equal(t, 18, SchemaVersion)
	svc := newOutcomeService(t, "http://127.0.0.1:1", "personal")
	data, err := json.Marshal(svc.BuildPayload())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "auto_routing", "absent, not zero-filled")

	svc.Registry().ServeAutoRouting(autoState(12_000))
	data, err = json.Marshal(svc.BuildPayload())
	require.NoError(t, err)
	assert.Contains(t, string(data), `"auto_routing":{`)
	require.NoError(t, ScanForPII(data))
}
