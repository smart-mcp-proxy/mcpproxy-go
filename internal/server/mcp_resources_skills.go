package server

import "errors"

// errResourceServerSkillHistory refuses a listing or read of a server with
// skill history.
var errResourceServerSkillHistory = errors.New("server has served skills")

// resourceServerServedSkills reports whether the server has skill history
// (Spec 139 FR-017): it announced the skills extension in some session, or
// has skill records. Such a server contributes no resources even after it
// stops announcing the extension; the history goes with the server when it
// is removed. A storage error keeps it out (fail closed).
func (p *MCPProxyServer) resourceServerServedSkills(server string) bool {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return false
	}
	has, err := p.mainServer.runtime.HasSkillHistory(server)
	return err != nil || has
}
