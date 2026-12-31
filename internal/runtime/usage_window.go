package runtime

import (
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/callerr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// UsageOutcomes splits tool call attempts by how they ended. Every attempt is
// in exactly one field.
type UsageOutcomes struct {
	Success       int64
	UpstreamError int64
	ProxyError    int64
	ClientError   int64
	Cancelled     int64
	Unclassified  int64
	Blocked       int64
	Rejected      int64
}

// WindowToolStats is what a windowed read knows about one tool beyond its
// ToolUsage row.
type WindowToolStats struct {
	Outcomes UsageOutcomes
	// Measured is the number of executed calls with a measured run time. Only
	// they are in the latency histogram.
	Measured int64
}

// UsageWindow folds the activity records of one time window (#2435). Usage is
// filled by the same Apply as the lifetime aggregate, so both count the same
// calls; Stats adds the outcome split and is keyed like Usage.Tools.
type UsageWindow struct {
	Usage   *UsageAggregate
	Stats   map[string]*WindowToolStats
	Scanned int64
	// Oldest is the time of the oldest record folded in.
	Oldest time.Time
}

// NewUsageWindow returns an empty window.
func NewUsageWindow() *UsageWindow {
	return &UsageWindow{Usage: NewUsageAggregate(), Stats: map[string]*WindowToolStats{}}
}

// StatsFor returns the extra figures of a tool; zero when it has none.
func (w *UsageWindow) StatsFor(server, tool string) WindowToolStats {
	if s := w.Stats[toolKey(server, tool)]; s != nil {
		return *s
	}
	return WindowToolStats{}
}

// Apply folds one record.
func (w *UsageWindow) Apply(rec *storage.ActivityRecord) {
	if rec == nil {
		return
	}
	w.Scanned++
	if w.Oldest.IsZero() || rec.Timestamp.Before(w.Oldest) {
		w.Oldest = rec.Timestamp
	}

	key := toolKey(rec.ServerName, rec.ToolName)
	var before ToolUsage
	if tu := w.Usage.Tools[key]; tu != nil {
		before = *tu
	}
	w.Usage.Apply(rec)
	tu := w.Usage.Tools[key]
	if tu == nil {
		return
	}
	executed := tu.Calls > before.Calls
	blocked := tu.Blocked > before.Blocked
	rejected := tu.Rejected > before.Rejected
	if !executed && !blocked && !rejected {
		return
	}
	s := w.Stats[key]
	if s == nil {
		s = &WindowToolStats{}
		w.Stats[key] = s
	}
	switch {
	case executed:
		s.Outcomes.addExecuted(rec)
		// Apply files the call by its whole milliseconds, rounded down, and
		// one with no run time under the fastest bucket. Here a bucket is a
		// true upper bound and holds measured calls only.
		tu.LatencyBuckets[latencyBucketIndex(rec.DurationMs)]--
		if ms, ok := measuredMs(rec); ok {
			s.Measured++
			tu.LatencyBuckets[latencyBucketIndex(ms)]++
		}
	case rejected:
		s.Outcomes.Rejected++
	default:
		s.Outcomes.Blocked++
	}
}

// measuredMs is the record's run time in milliseconds, rounded up; ok is false
// when it has none. Rows stored before duration_us existed have one only when
// it reached a millisecond.
func measuredMs(rec *storage.ActivityRecord) (ms int64, ok bool) {
	if rec.DurationUs != nil {
		return (*rec.DurationUs + 999) / 1000, true
	}
	return rec.DurationMs, rec.DurationMs > 0
}

// addExecuted files a tool_call row that is neither blocked nor rejected.
func (o *UsageOutcomes) addExecuted(rec *storage.ActivityRecord) {
	switch {
	case rec.Status != storage.ActivityStatusError:
		o.Success++
	case storage.IsPolicyBlock(rec):
		o.Blocked++
	case rec.ErrorClass == string(callerr.ClassCancelled):
		o.Cancelled++
	case rec.FaultDomain == string(callerr.DomainClient):
		o.ClientError++
	case rec.FaultDomain == string(callerr.DomainProxy):
		o.ProxyError++
	case rec.FaultDomain == string(callerr.DomainUpstream):
		o.UpstreamError++
	default:
		o.Unclassified++
	}
}

// Add folds another split into o.
func (o *UsageOutcomes) Add(other UsageOutcomes) {
	o.Success += other.Success
	o.UpstreamError += other.UpstreamError
	o.ProxyError += other.ProxyError
	o.ClientError += other.ClientError
	o.Cancelled += other.Cancelled
	o.Unclassified += other.Unclassified
	o.Blocked += other.Blocked
	o.Rejected += other.Rejected
}
