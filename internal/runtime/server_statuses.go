package runtime

// ServerStatus is one server's display status and its first suggested action
// (empty when there is none).
type ServerStatus struct {
	Name   string
	Status string
	Action string
}

// ServerStatuses returns the status GetAllServers gives, for the configured
// servers include accepts (Spec 128). include is asked before anything else is
// read about a server, so one it rejects costs nothing and cannot influence
// the result. It writes nothing and connects nothing. The order is undefined.
func (r *Runtime) ServerStatuses(include func(name string) bool) []ServerStatus {
	sup := r.Supervisor()
	if sup == nil || sup.StateView() == nil {
		return nil
	}
	// Before the state view, as in GetAllServers.
	committed := r.committedSnapshot()
	var warningHours float64
	if cfg, err := r.GetConfig(); err == nil && cfg != nil {
		warningHours = cfg.OAuthExpiryWarningHours
	}
	var out []ServerStatus
	for _, st := range sup.StateView().Snapshot().Servers {
		if st == nil || !include(st.Name) || committed.absent(st.Name) {
			continue
		}
		h := r.serverHealth(committed.pairStatus(st), warningHours).health
		out = append(out, ServerStatus{Name: st.Name, Status: h.Status, Action: h.Action})
	}
	return out
}
