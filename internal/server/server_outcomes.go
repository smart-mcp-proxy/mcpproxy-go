package server

import (
	"cmp"
	"slices"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// maxServerOutcomes caps the list an agent gets; the rest is only counted.
const maxServerOutcomes = 20

// serverOutcome tells an agent why one server it can reach is not usable now
// (Spec 128). The message is fixed text per status: nothing an upstream said
// goes into it.
type serverOutcome struct {
	Server  string `json:"server"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// serverOutcomes lists the servers inReach admits that are not usable now, the
// ones a user can fix first, and how many more there are beyond the cap.
// inReach is the caller's own reach: this function resolves no profile.
func (p *MCPProxyServer) serverOutcomes(inReach func(name string) bool) (entries []serverOutcome, more int) {
	cfg := p.currentConfig()
	// Without advertised names there is nothing to attach an outcome to.
	if !cfg.AgentServerOutcomesEnabled() || !cfg.AdvertiseUpstreamServersEnabled() {
		return nil, 0
	}
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return nil, 0
	}
	rt := p.mainServer.runtime
	discovered := rt.DiscoveryReady
	if p.discoveryReady != nil {
		discovered = p.discoveryReady
	}
	return outcomesFrom(rt.ServerStatuses(inReach), discovered)
}

func outcomesFrom(statuses []runtime.ServerStatus, discovered func(name string) bool) (entries []serverOutcome, more int) {
	statuses = slices.DeleteFunc(statuses, func(s runtime.ServerStatus) bool {
		return s.Status == health.StatusReady && discovered(s.Name)
	})
	rank := func(s runtime.ServerStatus) int {
		if i := slices.Index(health.ActionPriority, s.Action); i >= 0 {
			return i
		}
		return len(health.ActionPriority)
	}
	slices.SortFunc(statuses, func(a, b runtime.ServerStatus) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.Name, b.Name))
	})
	if len(statuses) > maxServerOutcomes {
		more = len(statuses) - maxServerOutcomes
		statuses = statuses[:maxServerOutcomes]
	}
	for _, s := range statuses {
		status := s.Status
		if status == health.StatusReady {
			// Connected, but a search cannot find its tools yet.
			status = health.StatusConnecting
		}
		entries = append(entries, serverOutcome{Server: s.Name, Status: status, Message: health.AgentMessages[status]})
	}
	return entries, more
}
