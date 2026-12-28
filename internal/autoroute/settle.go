package autoroute

import (
	"sync"
	"time"
)

// AdmissionWindow is how long a session waits, by getting the floor, for a
// newly admitted server to publish its tools.
const AdmissionWindow = 15 * time.Second

// Admittable is a server that may connect: its connection configuration, and
// whether it still waits for a service before it tries.
type Admittable[C any] struct {
	Config  C
	Waiting bool
}

type admission[C any] struct {
	config C
	at     time.Time // first connection attempt; zero while it waits to try
}

// Admissions remembers when each server was admitted: added, enabled,
// unquarantined, or given another connection configuration.
type Admissions[C any] struct {
	now  func() time.Time
	same func(a, b C) bool

	mu      sync.Mutex
	servers map[string]admission[C]
}

// NewAdmissions returns an empty clock reading time from now. same reports
// whether two configurations make the same connection.
func NewAdmissions[C any](now func() time.Time, same func(a, b C) bool) *Admissions[C] {
	return &Admissions[C]{now: now, same: same, servers: map[string]admission[C]{}}
}

// Observe takes the servers that may connect now, by name.
// New or changed ones open a window; missing ones are forgotten.
func (a *Admissions[C]) Observe(servers map[string]Admittable[C]) {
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
		if !ok || !a.same(known.config, s.Config) {
			known = admission[C]{config: s.Config}
		}
		if known.at.IsZero() && !s.Waiting {
			known.at = now
		}
		a.servers[name] = known
	}
}

// Elapsed reports whether the server's window is over.
func (a *Admissions[C]) Elapsed(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	known, ok := a.servers[name]
	return ok && !known.at.IsZero() && a.now().Sub(known.at) >= AdmissionWindow
}
