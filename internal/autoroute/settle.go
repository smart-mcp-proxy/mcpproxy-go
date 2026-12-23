package autoroute

import (
	"sync"
	"time"
)

// AdmissionWindow is how long a session waits, by getting the floor, for a
// newly admitted server to publish its tools.
const AdmissionWindow = 15 * time.Second

// Admittable is a server that may connect: a fingerprint of its connection
// configuration, and whether it still waits for a service before it tries.
type Admittable struct {
	Config  string
	Waiting bool
}

type admission struct {
	config string
	at     time.Time // first connection attempt; zero while it waits to try
}

// Admissions remembers when each server was admitted: added, enabled,
// unquarantined, or given another connection configuration.
type Admissions struct {
	now func() time.Time

	mu      sync.Mutex
	servers map[string]admission
}

// NewAdmissions returns an empty clock reading time from now.
func NewAdmissions(now func() time.Time) *Admissions {
	return &Admissions{now: now, servers: map[string]admission{}}
}

// Observe takes the servers that may connect now, name to connection
// fingerprint. New or changed ones open a window; missing ones are forgotten.
func (a *Admissions) Observe(servers map[string]Admittable) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for name := range a.servers {
		if _, ok := servers[name]; !ok {
			delete(a.servers, name)
		}
	}
	for name, s := range servers {
		known, ok := a.servers[name]
		if !ok || known.config != s.Config {
			known = admission{config: s.Config}
		}
		if known.at.IsZero() && !s.Waiting {
			known.at = now
		}
		a.servers[name] = known
	}
}

// Elapsed reports whether the server's window is over.
func (a *Admissions) Elapsed(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	known, ok := a.servers[name]
	return ok && !known.at.IsZero() && a.now().Sub(known.at) >= AdmissionWindow
}
