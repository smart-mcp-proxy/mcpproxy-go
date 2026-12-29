package configimport

import (
	"fmt"
	"slices"
	"strings"
)

// dockerRunEnvWarning returns a warning when variables assigned in front of a
// "docker run" line will reach further than in a shell, or "" when there is
// nothing to say. A shell gives them only to the docker CLI. mcpproxy also
// passes a server's env vars into the container (injectEnvVarsIntoDockerArgs in
// internal/upstream/core). Names the line already passes with -e or --env are
// left out, because they reach the container either way.
func dockerRunEnvWarning(command string, args []string, env map[string]string) string {
	if len(args) == 0 || args[0] != "run" {
		return ""
	}
	base := strings.ToLower(command[strings.LastIndexAny(command, `/\`)+1:])
	if base != "docker" && base != "docker.exe" {
		return ""
	}

	passed := make(map[string]bool)
	for i, arg := range args {
		var spec string
		switch {
		case arg == "-e" || arg == "--env":
			if i+1 < len(args) {
				spec = args[i+1]
			}
		case strings.HasPrefix(arg, "--env="):
			spec = strings.TrimPrefix(arg, "--env=")
		case strings.HasPrefix(arg, "-e"):
			spec = strings.TrimPrefix(strings.TrimPrefix(arg, "-e"), "=")
		}
		name, _, _ := strings.Cut(spec, "=")
		passed[name] = true
	}

	var names []string
	for name := range env {
		if !passed[name] {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return fmt.Sprintf("%s will also be passed into the container; in a shell, a variable in front of docker run reaches only the docker command", strings.Join(names, ", "))
}
