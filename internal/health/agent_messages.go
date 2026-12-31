package health

// AgentMessages is the one sentence an agent gets for a server that is not
// ready (Spec 128 FR-002). It is fixed text beside StatusLabels: nothing an
// upstream said may reach the agent this way. Every status except ready needs
// an entry; a test enforces it.
var AgentMessages = map[string]string{
	StatusConnecting:     "This server is still connecting. Try again in a few seconds.",
	StatusSignInRequired: "Ask the user to sign in to this server in MCPProxy.",
	StatusNeedsReview:    "Ask the user to review this server in MCPProxy.",
	StatusNeedsSecret:    "Ask the user to add this server's missing secret in MCPProxy.",
	StatusNeedsConfig:    "Ask the user to fix this server's configuration in MCPProxy.",
	StatusError:          "This server is not working. Ask the user to check it in MCPProxy.",
	StatusDisabled:       "This server is turned off in MCPProxy.",
}
