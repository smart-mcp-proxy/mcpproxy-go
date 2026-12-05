package upstream

// SetSignInObserver registers the callback told when a server's own sign-in
// request (an MCP URL elicitation) appears, moves to another page or ends:
// its health changes with no connection-state event to carry it.
func (m *Manager) SetSignInObserver(observer func(server string)) {
	m.signInObserver.Store(&observer)
}

// noteSignIn tells the observer, off the caller's goroutine: the managed
// client may hold its own lock (a disconnect clears the sign-in).
func (m *Manager) noteSignIn(server string) {
	if o := m.signInObserver.Load(); o != nil && *o != nil {
		go (*o)(server)
	}
}
