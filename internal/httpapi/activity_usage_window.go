package httpapi

import (
	"context"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

const (
	usageBasisLifetime = "lifetime"
	usageBasisWindow   = "window"
)

// The two bounds of one basis=window scan. Records are read newest first, so a
// scan that hits a bound still has every record from covered_from to now.
// Variables so that tests can make them small.
var (
	usageWindowMaxRecords = 200000
	usageWindowTimeLimit  = 10 * time.Second
)

// windowUsageResponse answers /activity/usage?basis=window (#2435): every
// figure is counted from the activity records of the window itself, for the
// administrator and for a scoped caller alike. ok is false when the client went
// away mid-scan; the result is then incomplete and must not be cached.
func (s *Server) windowUsageResponse(ctx context.Context, p usageParams, now time.Time) (resp *contracts.UsageAggregateResponse, ok bool) {
	filter := s.usageScanFilter(p, now)
	// server and tool select records here, so the totals and the timeline
	// describe the same calls as the tool rows.
	filter.Server = p.server
	filter.Tool = p.tool
	filter.Limit = usageWindowMaxRecords + 1
	filter.EndTime = now
	// The three types Apply counts. The others carry no call, and an upstream
	// event can be hidden from the caller, so none may show in a count.
	filter.Types = []string{
		string(storage.ActivityTypeToolCall),
		string(storage.ActivityTypeInternalToolCall),
		string(storage.ActivityTypePolicyDecision),
	}

	scanCtx, cancel := context.WithTimeout(ctx, usageWindowTimeLimit)
	defer cancel()
	window := internalRuntime.NewUsageWindow()
	overLimit := false
	for rec := range s.controller.StreamActivities(scanCtx, filter) {
		if window.Scanned >= int64(usageWindowMaxRecords) {
			overLimit = true
			break
		}
		window.Apply(rec)
	}
	if ctx.Err() != nil {
		return nil, false
	}
	timedOut := !overLimit && scanCtx.Err() != nil

	window.Usage.UpdatedAt = now
	resp = buildUsageResponse(window.Usage, nil, p, now)
	resp.Basis = usageBasisWindow

	stats := &contracts.UsageWindowStats{WindowEnd: now, RecordsMatched: window.Scanned}
	start, bounded := p.windowStart(now)
	if bounded {
		stats.WindowStart = &start
	}
	for i := range resp.Tools {
		row := &resp.Tools[i]
		ts := window.StatsFor(row.Server, row.Tool)
		measured := ts.Measured
		row.LatencySamples = &measured
		row.Outcomes = usageOutcomes(ts.Outcomes)
	}
	// Totals over every tool the row filters admit, the ones folded into
	// `other` included.
	var total internalRuntime.UsageOutcomes
	for _, tu := range window.Usage.Tools {
		if !p.canSee(tu.Server) || !usageMatchesStatus(tu, p.status) {
			continue
		}
		stats.ToolCalls += tu.Calls
		ts := window.StatsFor(tu.Server, tu.Tool)
		stats.LatencySamples += ts.Measured
		total.Add(ts.Outcomes)
	}
	stats.Outcomes = *usageOutcomes(total)

	if overLimit {
		stats.CoverageReasons = append(stats.CoverageReasons, contracts.UsageCoverageScanLimit)
	}
	if timedOut {
		stats.CoverageReasons = append(stats.CoverageReasons, contracts.UsageCoverageTimeLimit)
	}
	if (overLimit || timedOut) && !window.Oldest.IsZero() {
		oldest := window.Oldest
		stats.CoveredFrom = &oldest
	}
	// The removal mark covers the whole log, so it could tell a scoped caller
	// about activity it may not see. It gets "unknown" instead.
	var retention, known bool
	if !p.scoped {
		retention, known = s.usageRetentionGap(start)
	}
	if retention {
		stats.CoverageReasons = append(stats.CoverageReasons, contracts.UsageCoverageRetention)
	}
	switch {
	case len(stats.CoverageReasons) > 0:
		stats.Coverage = contracts.UsageCoveragePartial
	case !known:
		stats.Coverage = contracts.UsageCoverageUnknown
	default:
		stats.Coverage = contracts.UsageCoverageComplete
	}
	resp.WindowStats = stats
	return resp, true
}

// activityCompleteness is implemented by the server: the time after which
// retention has removed no activity record.
type activityCompleteness interface {
	ActivityCompleteSince() (since time.Time, known bool, err error)
}

// usageRetentionGap reports whether retention may have removed records newer
// than start (zero for window=all). known is false when that cannot be read.
func (s *Server) usageRetentionGap(start time.Time) (gap, known bool) {
	src, ok := s.controller.(activityCompleteness)
	if !ok {
		return false, false
	}
	since, known, err := src.ActivityCompleteSince()
	if err != nil || !known {
		return false, false
	}
	return since.After(start), true
}

// usageScanFilter selects the records of the requested window the caller may
// count. Both record-scan paths use it, so they share one reach rule.
func (s *Server) usageScanFilter(p usageParams, now time.Time) storage.ActivityFilter {
	filter := storage.ActivityFilter{
		// Every record Apply may admit, including the call_tool_* mirrors it
		// drops itself: the population a cold-start rebuild scans.
		ExcludeCallToolSuccess: false,
		Profile:                p.profile,
		ClientID:               p.client,
		TokenName:              p.token,
		IdentityOwner:          p.owner,
	}
	if start, bounded := p.windowStart(now); bounded {
		filter.StartTime = start
	}
	if p.scoped {
		filter.AllowedServers = p.allowed
		filter.ExcludeAdminOnlyTypes = true
	}
	return filter
}

func usageOutcomes(o internalRuntime.UsageOutcomes) *contracts.UsageOutcomes {
	return &contracts.UsageOutcomes{
		Success:       o.Success,
		UpstreamError: o.UpstreamError,
		ProxyError:    o.ProxyError,
		ClientError:   o.ClientError,
		Cancelled:     o.Cancelled,
		Unclassified:  o.Unclassified,
		Blocked:       o.Blocked,
		Rejected:      o.Rejected,
	}
}
