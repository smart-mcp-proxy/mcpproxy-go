package secureenv

import (
	"slices"
	"sort"
)

// formerDefaultAllowedSystemVars are the allowed_system_vars lists earlier
// releases shipped as their default, for Windows and for every other OS.
// Releases before the sparse config save wrote the default into the config
// file, where it froze: variables added to the default later never reached
// those installs. Add the current default here when it changes.
var formerDefaultAllowedSystemVars = func() [][]string {
	base := []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SHELL", "TERM", "LANG", "USER", "USERNAME"}
	windows := []string{"USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMFILES", "SYSTEMROOT", "COMSPEC"}
	unix := []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"}
	locale := []string{"LC_ALL", "LC_CTYPE", "LC_NUMERIC", "LC_TIME", "LC_COLLATE", "LC_MONETARY",
		"LC_MESSAGES", "LC_PAPER", "LC_NAME", "LC_ADDRESS", "LC_TELEPHONE", "LC_MEASUREMENT", "LC_IDENTIFICATION"}
	// MCP-2751 (#701, v0.40.0): container and tool-home variables.
	toolHomes := []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY",
		"NVM_DIR", "ASDF_DIR", "PYENV_ROOT", "VOLTA_HOME", "HOMEBREW_PREFIX", "COLIMA_HOME"}
	return [][]string{
		// v0.4.2 (12a767315) through v0.39.x.
		slices.Concat(base, windows, locale),
		slices.Concat(base, unix, locale),
		// v0.40.0 (90f6e7f32) until the sparse config save (#2122).
		slices.Concat(base, windows, locale, toolHomes),
		slices.Concat(base, unix, locale, toolHomes),
	}
}()

// IsFormerDefaultAllowedSystemVars reports whether vars, in any order, is a
// list an earlier release shipped as its default: a config that saved it
// never chose it, so it gets the current default instead.
func IsFormerDefaultAllowedSystemVars(vars []string) bool {
	got := sorted(vars)
	for _, former := range formerDefaultAllowedSystemVars {
		if slices.Equal(got, sorted(former)) {
			return true
		}
	}
	return false
}

func sorted(vars []string) []string {
	s := slices.Clone(vars)
	sort.Strings(s)
	return s
}
