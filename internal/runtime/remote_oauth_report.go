package runtime

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpx"
)

// RemoteIngressProbe is the ingress state the server keeps for remote mode
// (Spec 145 PR-1): the marker and the per-minute counters.
type RemoteIngressProbe struct {
	MarkerPresent bool
	// OnSince is when this process last saw remote mode switched on; zero
	// while it is off.
	OnSince time.Time
	// EverClassified: some request was classified remote since remote mode
	// was last switched on in this process.
	EverClassified bool
	Classified     map[string]int // last 24 hours, by signal
	Refused        map[string]int // last 24 hours, by "<reason>/<signal>"
}

const (
	remoteCapHitsKept    = 64
	remoteNoTrafficAfter = time.Hour
	remoteCapHitsWindow  = time.Hour
)

// RemoteOAuthReport is the doctor's remote sign-in section (FR-035).
func (r *Runtime) RemoteOAuthReport() *contracts.RemoteOAuthReport {
	if r == nil {
		return nil
	}
	return r.remoteOAuthService.Report()
}

// SetIngressProbe installs the reader of the server's ingress state.
func (s *RemoteOAuthService) SetIngressProbe(fn func() RemoteIngressProbe) {
	if s == nil || fn == nil {
		return
	}
	s.probe.Store(&fn)
}

func (s *RemoteOAuthService) noteCapHit() {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	s.capHits = append(s.capHits, s.now())
	if len(s.capHits) > remoteCapHitsKept {
		s.capHits = s.capHits[len(s.capHits)-remoteCapHitsKept:]
	}
}

func (s *RemoteOAuthService) capHitsSince(t time.Time) int {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	n := 0
	for _, h := range s.capHits {
		if h.After(t) {
			n++
		}
	}
	return n
}

// Report builds the remote sign-in section of doctor and of
// GET /api/v1/oauth/remote/status (FR-035). It returns nil while remote mode
// is off and its marker absent (FR-003: nothing is shown).
func (s *RemoteOAuthService) Report() *contracts.RemoteOAuthReport {
	if s == nil {
		return nil
	}
	cfg := s.cfg()
	var probe RemoteIngressProbe
	if fn := s.probe.Load(); fn != nil {
		probe = (*fn)()
	}
	origin := remoteOrigin(cfg)
	enabled := origin != ""
	var allowRemote []string
	if cfg != nil {
		for _, p := range cfg.Profiles {
			if p.RemoteAllowed() {
				allowRemote = append(allowRemote, p.Name)
			}
		}
	}
	sort.Strings(allowRemote)
	if !enabled && !probe.MarkerPresent {
		return nil
	}
	rep := &contracts.RemoteOAuthReport{
		Enabled:             enabled,
		PublicOrigin:        configuredRemoteOrigin(cfg),
		MarkerPresent:       probe.MarkerPresent,
		ClassifiedLast24h:   nonNilCounts(probe.Classified),
		RefusedLast24h:      nonNilCounts(probe.Refused),
		PendingRequests:     len(s.ListRequests()),
		AllowRemoteProfiles: nonNilStrings(allowRemote),
		Warnings:            []contracts.RemoteOAuthWarning{},
	}
	now := s.now()
	if s.store != nil {
		// usable: clients whose binding resolves to a profile with
		// allow_remote on; only their logins count as active.
		usable := map[string]bool{}
		if cs, err := s.store.ListRemoteOAuthClients(); err == nil {
			rep.RemoteClients = len(cs)
			var dangling []string
			for i := range cs {
				err := checkRemoteProfile(cfg, cs[i].ClientID, cs[i].Profile)
				if err == nil {
					usable[cs[i].ClientID] = true
					continue
				}
				var ie *RemoteIneligibleError
				if errors.As(err, &ie) && (ie.Reason == RemoteIneligibleProfileGone || ie.Reason == RemoteIneligibleNoBinding) {
					dangling = append(dangling, cs[i].ClientID)
				}
			}
			if len(dangling) > 0 {
				sort.Strings(dangling)
				rep.Warnings = append(rep.Warnings, contracts.RemoteOAuthWarning{Code: contracts.RemoteOAuthWarnClientProfileMissing,
					Message: fmt.Sprintf("Remote client(s) %s are bound to no profile or to a profile that no longer exists, so they are refused; bind them with `mcpproxy oauth remote clients bind` or remove them.", strings.Join(dangling, ", "))})
			}
		}
		if gs, err := s.store.ListRemoteOAuthGrants(""); err == nil {
			stale := 0
			for i := range gs {
				g := &gs[i]
				if g.Revoked || !g.RefreshExpiresAt.After(now) || !g.AbsoluteExpiresAt.After(now) {
					continue
				}
				if configured := configuredRemoteOrigin(cfg); configured != "" && g.Issuer != configured {
					stale++
					continue
				}
				if !usable[g.Client] {
					continue
				}
				rep.ActiveLogins++
			}
			if stale > 0 {
				rep.Warnings = append(rep.Warnings, contracts.RemoteOAuthWarning{Code: contracts.RemoteOAuthWarnStaleGrants,
					Message: fmt.Sprintf("%d remote login(s) were issued for another public origin and can no longer be used; revoke them or run `mcpproxy oauth remote reset`.", stale)})
			}
		}
	}
	rep.Warnings = append(rep.Warnings, remoteReportWarnings(cfg, probe, enabled, now, s.capHitsSince(now.Add(-remoteCapHitsWindow)))...)
	return rep
}

// remoteReportWarnings is the FR-035 warning list, in the spec's order.
func remoteReportWarnings(cfg *config.Config, probe RemoteIngressProbe, enabled bool, now time.Time, capHits int) []contracts.RemoteOAuthWarning {
	var out []contracts.RemoteOAuthWarning
	add := func(code, msg string, info bool) {
		out = append(out, contracts.RemoteOAuthWarning{Code: code, Message: msg, Informational: info})
	}
	if cfg == nil {
		return out
	}
	if enabled {
		// (1) Requests from LAN clients and local reverse proxies are remote now.
		if cfg.Listen != "" && !httpx.IsLoopbackHost(listenHost(cfg.Listen)) {
			add(contracts.RemoteOAuthWarnListenNotLoopback, fmt.Sprintf("listen is %q, not loopback: with remote mode on, requests from other machines on the network are classified remote and reach only the sign-in and /mcp/oauth/<client> routes. Listen on 127.0.0.1 and let the tunnel connect to it.", cfg.Listen), false)
		}
		if len(cfg.TrustedHosts) > 0 {
			add(contracts.RemoteOAuthWarnTrustedHosts, "trusted_hosts is set: requests through a local reverse proxy that sends one of those hosts are classified remote while remote mode is on.", false)
		}
		if len(cfg.TrustedProxies) > 0 {
			add(contracts.RemoteOAuthWarnTrustedProxies, "trusted_proxies is set: requests through a local reverse proxy that adds forwarding headers are classified remote while remote mode is on.", false)
		}
		// (2) On for an hour with nothing ever classified remote.
		if !probe.OnSince.IsZero() && now.Sub(probe.OnSince) > remoteNoTrafficAfter && !probe.EverClassified {
			add(contracts.RemoteOAuthWarnNoRemoteTraffic, "Remote mode has been on for over an hour and no request was classified remote. If a tunnel is running, it may strip every forwarding header and rewrite Host, which makes its traffic local: stop the tunnel and run the setup check in docs/features/remote-oauth.md.", false)
		}
		// (3)
		if !cfg.RequireMCPAuth {
			add(contracts.RemoteOAuthWarnMCPAuthOff, "require_mcp_auth is off: if a tunnel's traffic were ever classified local, /mcp would answer it without a credential. Turn require_mcp_auth on while remote mode is on.", false)
		}
	}
	for _, p := range cfg.Profiles {
		if !p.RemoteAllowed() {
			continue
		}
		// (4) Remote clients can run write or destructive tools.
		if p.MaxTier != config.ProfileTierRead {
			tier := p.MaxTier
			if tier == "" {
				tier = "destructive (no cap)"
			}
			add(contracts.RemoteOAuthWarnProfileWrites, fmt.Sprintf("Profile %q allows remote connections and its max tier is %s: remote clients bound to it can run tools that change things.", p.Name, tier), false)
		}
		// (4a)
		if !enabled {
			add(contracts.RemoteOAuthWarnProfileModeOff, fmt.Sprintf("Profile %q allows remote connections, but remote mode is off.", p.Name), true)
		}
	}
	// (6) also after remote mode was switched off within the hour.
	if capHits > 0 {
		// Only the last remoteCapHitsKept refusals are remembered, so a full
		// list is a lower bound.
		atLeast := ""
		if capHits >= remoteCapHitsKept {
			atLeast = "At least "
		}
		add(contracts.RemoteOAuthWarnPendingCap, fmt.Sprintf("%s%d remote sign-in request(s) were refused in the last hour because too many were waiting for approval.", atLeast, capHits), false)
	}
	// (7)
	if !enabled && probe.MarkerPresent {
		add(contracts.RemoteOAuthWarnMarkerModeOff, "Remote mode is off but was used: tunnel traffic is still refused (404 on every path). Run `mcpproxy oauth remote reset` to remove every remote client and login and restore the previous behaviour.", true)
	}
	return out
}

func listenHost(listen string) string {
	if strings.HasPrefix(listen, ":") {
		return "" // all interfaces
	}
	return listen
}

func nonNilCounts(m map[string]int) map[string]int {
	if m == nil {
		return map[string]int{}
	}
	return m
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
