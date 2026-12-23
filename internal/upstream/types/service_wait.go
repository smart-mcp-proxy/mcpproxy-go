package types

import "fmt"

// ServiceWait says why a server may not connect yet: a service it needs
// (config.ServerConfig.DependsOn) is not ready. It is the error Connect returns
// while the wait lasts, and the fact health reports for the server.
type ServiceWait struct {
	Service string // the service the server waits for
	Detail  string // what the service is doing, e.g. "starting"
	// Problem is set when the wait will not end on its own: the service is
	// disabled or keeps failing.
	Problem bool
	// NeedsConfigChange is set when the service cannot start as configured: it
	// is disabled or does not exist. Other problems can still end by themselves.
	NeedsConfigChange bool
}

func (w *ServiceWait) Error() string {
	return fmt.Sprintf("waiting for service %q: %s", w.Service, w.Detail)
}
