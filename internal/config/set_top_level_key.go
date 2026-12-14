package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/tailscale/hujson"
)

// SetTopLevelBoolInFile sets one top-level boolean key in the config file at
// path and leaves everything else in the file as written: every other byte,
// comments included, stays (a "${env:...}" or "${file:...}" reference stays a
// reference, nothing is expanded, no default is added). Key spellings that
// encoding/json would decode into the same field (any letter case) are all
// set, so the file decodes to value; with none present the key is appended.
// The write is atomic and keeps the file's mode, like every config save.
func SetTopLevelBoolInFile(path, key string, value bool) error {
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}
	// What the file loader rejects, this must not repair: one object only.
	doc, err := hujson.Parse(data)
	if err != nil {
		return fmt.Errorf("failed to parse config file: %w", err)
	}
	obj := asObject(&doc)
	if obj == nil {
		return fmt.Errorf("failed to parse config file: not a JSON object")
	}
	found := false
	for i := range obj.Members {
		if strings.EqualFold(memberName(obj.Members[i]), key) {
			obj.Members[i].Value.Value = hujson.Bool(value)
			found = true
		}
	}
	if !found {
		e := &docEditor{doc: &doc, unit: indentUnit(&doc)}
		if err := e.insert("/"+escapePointer(key), 1, &hujson.Value{Value: hujson.Bool(value)}); err != nil {
			return err
		}
	}

	perm, keepGroupOf := configFileSaveMode(path)
	if err := atomicWriteFileMode(path, matchLineEndings(data, doc.Pack()), perm, keepGroupOf != nil, keepGroupOf); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	return nil
}
