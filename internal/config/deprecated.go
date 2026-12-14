package config

import (
	"fmt"
	"os"

	"github.com/tailscale/hujson"
)

// DeprecatedField describes a deprecated configuration field.
type DeprecatedField struct {
	JSONKey     string `json:"json_key"`
	Message     string `json:"message"`
	Replacement string `json:"replacement,omitempty"`
}

// deprecatedFields is the list of known deprecated config keys.
var deprecatedFields = []DeprecatedField{
	{
		JSONKey:     "top_k",
		Message:     "top_k is deprecated and has no effect",
		Replacement: "Use tools_limit instead",
	},
	{
		JSONKey:     "enable_tray",
		Message:     "enable_tray is deprecated and has no effect",
		Replacement: "Remove from config (tray is managed by the tray application)",
	},
	{
		JSONKey:     "features",
		Message:     "features is deprecated and has no effect",
		Replacement: "Remove from config (all feature flags are unused)",
	},
}

// CheckDeprecatedFields reads the raw JSON config file and returns which
// deprecated keys are present. It does not validate or parse the full config.
func CheckDeprecatedFields(configPath string) []DeprecatedField {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}

	doc, err := hujson.Parse(data)
	if err != nil {
		return nil
	}
	return deprecatedIn(&doc)
}

func deprecatedIn(doc *hujson.Value) []DeprecatedField {
	var found []DeprecatedField
	for _, df := range deprecatedFields {
		if findMember(asObject(doc), df.JSONKey) != nil {
			found = append(found, df)
		}
	}
	return found
}

// CleanDeprecatedFields removes deprecated keys from the config file on disk.
// It creates a .bak backup before modifying the file. If no deprecated fields
// are found, the file is not touched and no backup is created.
// Returns the list of removed fields, or nil if nothing was changed.
func CleanDeprecatedFields(configPath string) ([]DeprecatedField, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading config: %w", err)
	}

	doc, err := hujson.Parse(data)
	if err != nil || asObject(&doc) == nil {
		return nil, nil // unparseable config — leave it alone
	}
	found := deprecatedIn(&doc)
	if len(found) == 0 {
		return nil, nil
	}

	// Preserve original file permissions.
	info, err := os.Stat(configPath)
	if err != nil {
		return nil, fmt.Errorf("stat config: %w", err)
	}
	perm := info.Mode().Perm()

	// Create backup before modifying.
	backupPath := configPath + ".bak"
	if err := os.WriteFile(backupPath, data, perm); err != nil {
		return nil, fmt.Errorf("creating backup: %w", err)
	}

	// Remove deprecated keys; everything else, comments included, stays.
	e := &docEditor{doc: &doc}
	for _, df := range found {
		for findMember(asObject(&doc), df.JSONKey) != nil {
			if err := e.patch("remove", "/"+escapePointer(df.JSONKey), nil); err != nil {
				return nil, err
			}
		}
	}

	// Atomic, and through a symlink to the file it points to.
	if err := atomicWriteFileMode(configPath, doc.Pack(), perm, false, nil); err != nil {
		return nil, fmt.Errorf("replacing config: %w", err)
	}

	return found, nil
}
