package telemetry

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
)

// Schema v18 (Spec 104 FR-026): what routing_mode "auto" decided, in total over
// all scopes. Sent only while /mcp serves auto.

// AutoRouting is the wire form of one window. The histograms carry every key.
type AutoRouting struct {
	// BindingsByRung and BindingsByReason count the sessions opened, those that
	// reused a verdict included.
	BindingsByRung   map[string]int64 `json:"bindings_by_rung"`
	BindingsByReason map[string]int64 `json:"bindings_by_reason"`
	// VerdictDecisions counts the verdicts decided, HeldByHysteresis those of
	// them that kept a rung the plain comparison would have changed.
	VerdictDecisions int64 `json:"verdict_decisions"`
	HeldByHysteresis int64 `json:"held_by_hysteresis"`
	// The buckets below are state, read when the window is detached for sending.
	BudgetBucket              string `json:"budget_bucket"`
	UnscopedMeasurementBucket string `json:"unscoped_measurement_bucket"`
	// DistinctScopeLabels buckets how many labels had a session, "1" when idle.
	DistinctScopeLabels string `json:"distinct_scope_labels"`
}

// AutoRoutingState is what the record reports as of now.
type AutoRoutingState struct {
	BudgetTokens int
	// UnscopedVerdict: an unscoped verdict exists and has not expired.
	// UnscopedTokens is its direct_full measurement, nil when it has none.
	UnscopedVerdict bool
	UnscopedTokens  *int
}

// AutoBinding is one session that was given a rung.
type AutoBinding struct {
	Rung   autoroute.Rung
	Reason autoroute.Reason
	// ScopeKey tells scope labels apart. It is only counted, never sent.
	ScopeKey string
	// Decided: the verdict was made for this session, not reused.
	Decided bool
}

type sizeBucket struct {
	max  int
	name string
}

var (
	autoBudgetBuckets   = []sizeBucket{{4_000, "le_4k"}, {8_000, "le_8k"}, {12_000, "le_12k"}, {24_000, "le_24k"}, {48_000, "le_48k"}}
	autoMeasuredBuckets = []sizeBucket{{2_000, "le_2k"}, {6_000, "le_6k"}, {12_000, "le_12k"}, {24_000, "le_24k"}, {50_000, "le_50k"}, {100_000, "le_100k"}, {200_000, "le_200k"}}
	autoScopeBuckets    = []sizeBucket{{1, "1"}, {3, "2_3"}, {9, "4_9"}}
)

const (
	autoBudgetOver     = "gt_48k"
	autoMeasuredOver   = "gt_200k"
	autoScopesOver     = "ge_10"
	autoNoVerdict      = "none"
	autoNoMeasurement  = "unavailable"
	autoMaxScopeLabels = 10 // more fall in the same bucket
)

func bucketOf(n int, buckets []sizeBucket, over string) string {
	for _, b := range buckets {
		if n <= b.max {
			return b.name
		}
	}
	return over
}

func bucketNames(buckets []sizeBucket, others ...string) []string {
	for _, b := range buckets {
		others = append(others, b.name)
	}
	return others
}

// autoWindow counts the current window. state is nil until auto is served.
type autoWindow struct {
	mu        sync.Mutex
	state     func() AutoRoutingState
	rungs     map[autoroute.Rung]int64
	reasons   map[autoroute.Reason]int64
	decisions int64
	held      int64
	scopes    map[string]struct{}
}

func (w *autoWindow) record(b AutoBinding) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A session without a verdict, such as one through the tunnel, has no reason.
	if w.state == nil || b.Reason == "" {
		return
	}
	if w.rungs == nil {
		w.clearLocked()
	}
	w.rungs[b.Rung]++
	w.reasons[b.Reason]++
	if b.Decided {
		w.decisions++
		if b.Reason == autoroute.HeldByHysteresis {
			w.held++
		}
	}
	if b.ScopeKey != "" && len(w.scopes) < autoMaxScopeLabels {
		w.scopes[b.ScopeKey] = struct{}{}
	}
}

func (w *autoWindow) clearLocked() {
	w.rungs, w.reasons = map[autoroute.Rung]int64{}, map[autoroute.Reason]int64{}
	w.scopes = map[string]struct{}{}
	w.decisions, w.held = 0, 0
}

// view returns the window, nil when auto is not served, and starts a new one
// when drain is set.
func (w *autoWindow) view(drain bool) *AutoRouting {
	w.mu.Lock()
	read := w.state
	w.mu.Unlock()
	if read == nil {
		return nil
	}
	state := read() // takes the router's locks, so not under ours

	w.mu.Lock()
	defer w.mu.Unlock()
	out := &AutoRouting{
		BindingsByRung:            make(map[string]int64, len(autoroute.Rungs)),
		BindingsByReason:          make(map[string]int64, len(autoroute.Reasons)),
		VerdictDecisions:          w.decisions,
		HeldByHysteresis:          w.held,
		BudgetBucket:              bucketOf(state.BudgetTokens, autoBudgetBuckets, autoBudgetOver),
		UnscopedMeasurementBucket: autoNoVerdict,
		DistinctScopeLabels:       bucketOf(len(w.scopes), autoScopeBuckets, autoScopesOver),
	}
	for _, rung := range autoroute.Rungs {
		out.BindingsByRung[string(rung)] = w.rungs[rung]
	}
	for _, reason := range autoroute.Reasons {
		out.BindingsByReason[string(reason)] = w.reasons[reason]
	}
	switch {
	case state.UnscopedTokens != nil:
		out.UnscopedMeasurementBucket = bucketOf(*state.UnscopedTokens, autoMeasuredBuckets, autoMeasuredOver)
	case state.UnscopedVerdict:
		out.UnscopedMeasurementBucket = autoNoMeasurement
	}
	if drain {
		w.clearLocked()
	}
	return out
}

func (w *autoWindow) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clearLocked()
}

func (w *autoWindow) pending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reasons) > 0
}

// ServeAutoRouting makes every heartbeat from now on carry the auto-routing
// record. state is called while one is built.
func (r *CounterRegistry) ServeAutoRouting(state func() AutoRoutingState) {
	if r == nil {
		return
	}
	r.auto.mu.Lock()
	defer r.auto.mu.Unlock()
	r.auto.state = state
}

// RecordAutoBindingOn counts one session. It does nothing on a nil registry or
// while auto is not served.
func RecordAutoBindingOn(r *CounterRegistry, b AutoBinding) {
	if r != nil {
		r.auto.record(b)
	}
}

// Shape of the record on the wire (FR-027).
var autoRoutingFields = map[string]func(raw json.RawMessage, field string) *AnonymityViolation{
	"bindings_by_rung":            scanAutoHistogram(names(autoroute.Rungs[:])),
	"bindings_by_reason":          scanAutoHistogram(names(autoroute.Reasons[:])),
	"verdict_decisions":           scanAutoCount,
	"held_by_hysteresis":          scanAutoCount,
	"budget_bucket":               scanAutoEnum(bucketNames(autoBudgetBuckets, autoBudgetOver)),
	"unscoped_measurement_bucket": scanAutoEnum(bucketNames(autoMeasuredBuckets, autoMeasuredOver, autoNoVerdict, autoNoMeasurement)),
	"distinct_scope_labels":       scanAutoEnum(bucketNames(autoScopeBuckets, autoScopesOver)),
}

func names[T ~string](in []T) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = string(v)
	}
	return out
}

// autoRoutingViolation never carries a key or value read from the payload.
func autoRoutingViolation(field, reason string) *AnonymityViolation {
	return &AnonymityViolation{
		Rule:    "auto_routing_field_invalid",
		Pattern: field,
		Reason:  fmt.Sprintf("schema-18 field %s %s", field, reason),
	}
}

// scanAutoRouting asserts that the record, if present, has exactly its own
// keys, whole non-negative counts and the values of its enums.
func scanAutoRouting(raw json.RawMessage) *AnonymityViolation {
	if len(raw) == 0 {
		return nil
	}
	obj, v := scanExactKeys(raw, "auto_routing", slices.Collect(maps.Keys(autoRoutingFields)))
	if v != nil {
		return v
	}
	for key, scan := range autoRoutingFields {
		if v := scan(obj[key], "auto_routing."+key); v != nil {
			return v
		}
	}
	return nil
}

func scanExactKeys(raw json.RawMessage, field string, keys []string) (map[string]json.RawMessage, *AnonymityViolation) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, autoRoutingViolation(field, "must be an object")
	}
	for _, key := range keys {
		if _, ok := obj[key]; !ok {
			return nil, autoRoutingViolation(field+"."+key, "is required")
		}
	}
	if len(obj) != len(keys) {
		return nil, autoRoutingViolation(field, "carries a key outside the closed key set")
	}
	return obj, nil
}

func scanAutoCount(raw json.RawMessage, field string) *AnonymityViolation {
	return scanNonNegativeInt(&raw, field, autoRoutingViolation)
}

func scanAutoHistogram(keys []string) func(json.RawMessage, string) *AnonymityViolation {
	return func(raw json.RawMessage, field string) *AnonymityViolation {
		obj, v := scanExactKeys(raw, field, keys)
		if v != nil {
			return v
		}
		for _, key := range keys {
			if v := scanAutoCount(obj[key], field+"."+key); v != nil {
				return v
			}
		}
		return nil
	}
}

func scanAutoEnum(values []string) func(json.RawMessage, string) *AnonymityViolation {
	return func(raw json.RawMessage, field string) *AnonymityViolation {
		var got *string
		if err := json.Unmarshal(raw, &got); err == nil && got != nil {
			if slices.Contains(values, *got) {
				return nil
			}
		}
		return autoRoutingViolation(field, "must be a value of its closed enum")
	}
}
