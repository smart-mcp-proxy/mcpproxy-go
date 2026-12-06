//go:build !server

package httpapi

func editionGetRouteScopes() map[string]routeScope {
	return map[string]routeScope{
		"/api/v1/clients":                       {scopeRefused, "MCP client/session presence; TestClientsPresence_AdministratorOnly"},
		"/api/v1/clients/{client}":              {scopeRefused, "MCP client/session presence detail; TestClientsPresence_AdministratorOnly"},
		"/api/v1/oauth/authorizations":          {scopeRefused, "pending browser sign-in requests; TestOAuthLoginREST_AdministratorOnly"},
		"/api/v1/oauth/authorizations/{id}":     {scopeRefused, "one browser sign-in request; TestOAuthLoginREST_AdministratorOnly"},
		"/api/v1/oauth/remote/clients":          {scopeRefused, "remote sign-in clients; TestRemoteOAuthREST_AdministratorOnly"},
		"/api/v1/oauth/remote/clients/{client}": {scopeRefused, "one remote sign-in client; TestRemoteOAuthREST_AdministratorOnly"},
		"/api/v1/oauth/remote/status":           {scopeRefused, "remote sign-in status and warnings; TestRemoteOAuthREST_AdministratorOnly"},
		"/api/v1/oauth/remote/requests":         {scopeRefused, "pending remote sign-in requests; TestRemoteOAuthREST_AdministratorOnly"},
		"/api/v1/oauth/remote/requests/{id}":    {scopeRefused, "one remote sign-in request; TestRemoteOAuthREST_AdministratorOnly"},
	}
}

func editionRouteDenialMarkers() map[string]string {
	return map[string]string{
		"/api/v1/clients":                       "Admin credentials required to read clients",
		"/api/v1/clients/{client}":              "Admin credentials required to read clients",
		"/api/v1/oauth/authorizations":          "Admin credentials required to read sign-in requests",
		"/api/v1/oauth/authorizations/{id}":     "Admin credentials required to read sign-in requests",
		"/api/v1/oauth/remote/clients":          "Admin credentials required to read remote sign-in state",
		"/api/v1/oauth/remote/clients/{client}": "Admin credentials required to read remote sign-in state",
		"/api/v1/oauth/remote/status":           "Admin credentials required to read remote sign-in state",
		"/api/v1/oauth/remote/requests":         "Admin credentials required to read remote sign-in state",
		"/api/v1/oauth/remote/requests/{id}":    "Admin credentials required to read remote sign-in state",
	}
}

func editionAbsentGetRoutes() map[string]string { return nil }
