package mcptasks

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

var (
	upstreamTasks   = Support{Era: EraCore2025, ToolCalls: true, Cancel: true}
	upstreamNoTasks = Support{}
)

// Every row of the route table in specs/138-tasks-extension/plan.md (D-A).
func TestDecideTable(t *testing.T) {
	type row struct {
		enabled, eligible bool
		tool              ToolSupport
		upstream          Support
		forwarding        bool
		requested         bool
		want              RouteKind
		refusal           RefusalKind
	}
	all := []ToolSupport{ToolSupportAbsent, ToolSupportForbidden, ToolSupportOptional, ToolSupportRequired, ToolSupportUnknown}
	var rows []row

	// Disabled: synchronous without an opt-in, refused with one.
	for _, tool := range all {
		for _, up := range []Support{upstreamTasks, upstreamNoTasks} {
			for _, fwd := range []bool{false, true} {
				for _, eligible := range []bool{false, true} {
					rows = append(rows, row{false, eligible, tool, up, fwd, false, RouteSync, RefusalNone})
					rows = append(rows, row{false, eligible, tool, up, fwd, true, RouteRefuse, RefusalProtocol})
				}
			}
		}
	}
	// Enabled but not an eligible tool: synchronous without an opt-in,
	// refused with one.
	for _, tool := range all {
		rows = append(rows, row{true, false, tool, upstreamTasks, true, false, RouteSync, RefusalNone})
		rows = append(rows, row{true, false, tool, upstreamTasks, true, true, RouteRefuse, RefusalProtocol})
	}
	rows = append(rows,
		// forbidden
		row{true, true, ToolSupportForbidden, upstreamTasks, true, true, RouteRefuse, RefusalProtocol},
		row{true, true, ToolSupportForbidden, upstreamNoTasks, false, true, RouteRefuse, RefusalProtocol},
		row{true, true, ToolSupportForbidden, upstreamTasks, true, false, RouteSync, RefusalNone},
		// upstream task
		row{true, true, ToolSupportOptional, upstreamTasks, true, true, RouteUpstreamTask, RefusalNone},
		row{true, true, ToolSupportRequired, upstreamTasks, true, true, RouteUpstreamTask, RefusalNone},
		row{true, true, ToolSupportRequired, upstreamTasks, true, false, RouteAwaitUpstreamTask, RefusalNone},
		row{true, true, ToolSupportOptional, upstreamTasks, true, false, RouteSync, RefusalNone},
		// required on an upstream without task support, once forwarding exists
		row{true, true, ToolSupportRequired, upstreamNoTasks, true, true, RouteRefuse, RefusalProtocol},
		row{true, true, ToolSupportRequired, upstreamNoTasks, true, false, RouteRefuse, RefusalTool},
		// before forwarding exists (PR-2): a required tool behaves as today
		// (Spec 137 FR-031) without an opt-in and is refused with one; it is
		// never a proxy-run task, since a plain call is what the tool disallows.
		row{true, true, ToolSupportRequired, upstreamTasks, false, true, RouteRefuse, RefusalProtocol},
		row{true, true, ToolSupportRequired, upstreamTasks, false, false, RouteSync, RefusalNone},
		row{true, true, ToolSupportRequired, upstreamNoTasks, false, true, RouteRefuse, RefusalProtocol},
		row{true, true, ToolSupportRequired, upstreamNoTasks, false, false, RouteSync, RefusalNone},
		row{true, true, ToolSupportOptional, upstreamTasks, false, true, RouteProxyTask, RefusalNone},
		// optional on an upstream without task support
		row{true, true, ToolSupportOptional, upstreamNoTasks, true, true, RouteProxyTask, RefusalNone},
		row{true, true, ToolSupportOptional, upstreamNoTasks, true, false, RouteSync, RefusalNone},
		// absent and unknown are never sent upstream as tasks
		row{true, true, ToolSupportAbsent, upstreamTasks, true, true, RouteProxyTask, RefusalNone},
		row{true, true, ToolSupportAbsent, upstreamTasks, true, false, RouteSync, RefusalNone},
		row{true, true, ToolSupportUnknown, upstreamTasks, true, true, RouteProxyTask, RefusalNone},
		row{true, true, ToolSupportUnknown, upstreamTasks, true, false, RouteSync, RefusalNone},
		// an upstream that declared tasks but not for tools/call
		row{true, true, ToolSupportOptional, Support{Era: EraCore2025, Cancel: true}, true, true, RouteProxyTask, RefusalNone},
		row{true, true, ToolSupportRequired, Support{Era: EraCore2025, Cancel: true}, true, false, RouteRefuse, RefusalTool},
		row{true, true, ToolSupportRequired, Support{Era: EraCore2025, Cancel: true}, true, true, RouteRefuse, RefusalProtocol},
	)

	// Over every input combination, Decide never sends a required tool as a
	// proxy-run task.
	for _, enabled := range []bool{false, true} {
		for _, eligible := range []bool{false, true} {
			for _, up := range []Support{upstreamTasks, upstreamNoTasks, {Era: EraCore2025, Cancel: true}} {
				for _, fwd := range []bool{false, true} {
					for _, req := range []bool{false, true} {
						got := Decide(RouteInput{Enabled: enabled, Eligible: eligible, Tool: ToolSupportRequired, Upstream: up, ForwardingAvailable: fwd, TaskRequested: req})
						assert.NotEqual(t, RouteProxyTask, got.Kind)
					}
				}
			}
		}
	}

	for i, r := range rows {
		name := fmt.Sprintf("%d/enabled=%v/eligible=%v/%s/up=%v/fwd=%v/req=%v", i, r.enabled, r.eligible, r.tool, r.upstream.ToolCalls, r.forwarding, r.requested)
		got := Decide(RouteInput{
			Enabled:             r.enabled,
			Eligible:            r.eligible,
			Tool:                r.tool,
			Upstream:            r.upstream,
			ForwardingAvailable: r.forwarding,
			TaskRequested:       r.requested,
		})
		assert.Equal(t, r.want, got.Kind, name)
		assert.Equal(t, r.refusal, got.Refusal, name)
		if got.Kind == RouteRefuse {
			assert.NotEmpty(t, got.Message, name)
		}
		if got.Refusal == RefusalProtocol {
			assert.Equal(t, -32601, got.Code, name)
		} else {
			assert.Zero(t, got.Code, name)
		}
	}
}

func TestRouteKindHelpers(t *testing.T) {
	assert.True(t, RouteProxyTask.CreatesTask())
	assert.True(t, RouteUpstreamTask.CreatesTask())
	assert.False(t, RouteAwaitUpstreamTask.CreatesTask())
	assert.False(t, RouteSync.CreatesTask())
	assert.False(t, RouteRefuse.CreatesTask())

	assert.True(t, RouteUpstreamTask.UsesUpstreamTask())
	assert.True(t, RouteAwaitUpstreamTask.UsesUpstreamTask())
	assert.False(t, RouteProxyTask.UsesUpstreamTask())
}

// When several refusals apply, the first in the plan's precedence wins:
// disabled, then ineligible, then forbidden.
func TestDecideRefusalPrecedence(t *testing.T) {
	got := Decide(RouteInput{Enabled: false, Eligible: false, Tool: ToolSupportForbidden, TaskRequested: true})
	assert.Equal(t, msgDisabled, got.Message)
	got = Decide(RouteInput{Enabled: true, Eligible: false, Tool: ToolSupportForbidden, TaskRequested: true})
	assert.Equal(t, msgNotEligible, got.Message)
	got = Decide(RouteInput{Enabled: true, Eligible: true, Tool: ToolSupportForbidden, TaskRequested: true})
	assert.Equal(t, msgForbidden, got.Message)
	got = Decide(RouteInput{Enabled: true, Eligible: true, Tool: ToolSupportRequired, ForwardingAvailable: false, TaskRequested: true})
	assert.Equal(t, msgRequiredNoForwarding, got.Message)
}

func TestDecideTransportIneligible(t *testing.T) {
	base := RouteInput{Enabled: true, Eligible: true, TransportIneligible: true, Upstream: upstreamTasks, ForwardingAvailable: true}
	for _, tool := range []ToolSupport{ToolSupportAbsent, ToolSupportOptional, ToolSupportRequired, ToolSupportUnknown, ToolSupportForbidden} {
		in := base
		in.Tool = tool
		in.TaskRequested = true
		got := Decide(in)
		assert.Equal(t, RouteRefuse, got.Kind, tool)
		assert.Equal(t, RefusalProtocol, got.Refusal, tool)
	}
	in := base
	in.Tool = ToolSupportRequired
	got := Decide(in)
	assert.Equal(t, RouteRefuse, got.Kind)
	assert.Equal(t, RefusalTool, got.Refusal)
	in.ForwardingAvailable = false
	assert.Equal(t, RouteSync, Decide(in).Kind, "before PR-3: Spec 137 FR-031")
	in = base
	in.Tool = ToolSupportOptional
	assert.Equal(t, RouteSync, Decide(in).Kind)
}

func TestDecideTransportRefusalDetails(t *testing.T) {
	got := Decide(RouteInput{Enabled: true, Eligible: true, TransportIneligible: true, Tool: ToolSupportForbidden, TaskRequested: true})
	assert.Equal(t, RouteRefuse, got.Kind)
	assert.Equal(t, RefusalProtocol, got.Refusal)
	assert.Equal(t, -32601, got.Code)
	assert.Equal(t, msgTransport, got.Message, "transport wins over forbidden")
	// Disabled and built-in ineligibility win over the transport branch.
	got = Decide(RouteInput{Enabled: false, Eligible: true, TransportIneligible: true, TaskRequested: true})
	assert.Equal(t, msgDisabled, got.Message)
	got = Decide(RouteInput{Enabled: true, Eligible: false, TransportIneligible: true, TaskRequested: true})
	assert.Equal(t, msgNotEligible, got.Message)
	got = Decide(RouteInput{Enabled: true, Eligible: true, TransportIneligible: true, Tool: ToolSupportRequired, ForwardingAvailable: true})
	assert.Equal(t, RefusalTool, got.Refusal)
	assert.Equal(t, msgRequiredTransport, got.Message)
	assert.Zero(t, got.Code)
}

// Every refusal of an opt-in is a JSON-RPC error; tool-error refusals are
// only for calls without one.
func TestDecideOptInRefusalsAreProtocolErrors(t *testing.T) {
	tools := []ToolSupport{ToolSupportAbsent, ToolSupportForbidden, ToolSupportOptional, ToolSupportRequired, ToolSupportUnknown}
	for _, enabled := range []bool{false, true} {
		for _, eligible := range []bool{false, true} {
			for _, ineligibleTransport := range []bool{false, true} {
				for _, tool := range tools {
					for _, up := range []Support{upstreamTasks, upstreamNoTasks} {
						for _, fwd := range []bool{false, true} {
							got := Decide(RouteInput{Enabled: enabled, Eligible: eligible, TransportIneligible: ineligibleTransport, Tool: tool, Upstream: up, ForwardingAvailable: fwd, TaskRequested: true})
							if got.Kind.CreatesTask() {
								continue
							}
							assert.Equal(t, RouteRefuse, got.Kind, got)
							assert.Equal(t, RefusalProtocol, got.Refusal, got)
							assert.Equal(t, -32601, got.Code, got)
						}
					}
				}
			}
		}
	}
}
