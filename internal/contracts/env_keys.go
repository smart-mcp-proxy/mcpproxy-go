package contracts

import (
	"fmt"
	"sort"
	"strings"
)

// ValidateEnvKeys refuses environment variable names that cannot be set as
// written: an empty name, or one containing `=` or a NUL. The process
// environment is split at the first `=`, so a key such as
// `SEARXNG_URL=http://elsewhere` would set (and override) SEARXNG_URL.
// The error names only the part of the key before the first '=' or NUL.
func ValidateEnvKeys(env map[string]string) error {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch {
		case k == "":
			return fmt.Errorf("env variable names must not be empty")
		case strings.ContainsAny(k, "=\x00"):
			// Name only what comes before the first '=' or NUL: what
			// follows may be a value pasted into the name, a credential.
			return fmt.Errorf("env variable name starting %q must not contain '=' or a NUL character", k[:strings.IndexAny(k, "=\x00")])
		}
	}
	return nil
}
