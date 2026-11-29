package server

// resourceServerServedSkills reports whether the server has skill records
// (Spec 139 FR-017): such a server contributes no resources even after it
// stops announcing the skills extension, until its records are gone (they go
// with the server when it is removed). A storage error keeps it out (fail
// closed).
func (p *MCPProxyServer) resourceServerServedSkills(server string) bool {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return false
	}
	has, err := p.mainServer.runtime.HasSkillRecords(server)
	return err != nil || has
}
