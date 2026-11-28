package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// SetTopLevelBoolInFile sets one top-level boolean key in the config file at
// path and leaves everything else in the file as written: every other key
// keeps its position and its value text (a "${env:...}" or "${file:...}"
// reference stays a reference, nothing is expanded, no default is added). Key
// spellings that encoding/json would decode into the same field (any letter
// case) are all set, so the file decodes to value; with none present the key
// is appended. Only the whitespace around values may change. The write is
// atomic and keeps the file's mode, like every config save.
func SetTopLevelBoolInFile(path, key string, value bool) error {
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}
	keys, values, err := topLevelMembers(data)
	if err != nil {
		return err
	}
	encoded := json.RawMessage(fmt.Sprintf("%t", value))
	found := false
	for i, k := range keys {
		if strings.EqualFold(k, key) {
			values[i] = encoded
			found = true
		}
	}
	if !found {
		keys = append(keys, key)
		values = append(values, encoded)
	}

	var out bytes.Buffer
	out.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			out.WriteString(",")
		}
		name, err := json.Marshal(k)
		if err != nil {
			return err
		}
		var v bytes.Buffer
		if err := json.Indent(&v, values[i], "  ", "  "); err != nil {
			return fmt.Errorf("failed to format config value %q: %w", k, err)
		}
		out.WriteString("\n  ")
		out.Write(name)
		out.WriteString(": ")
		out.Write(v.Bytes())
	}
	if len(keys) > 0 {
		out.WriteString("\n")
	}
	out.WriteString("}\n")

	perm, keepGroupOf := configFileSaveMode(path)
	if err := atomicWriteFileMode(path, out.Bytes(), perm, keepGroupOf != nil, keepGroupOf); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	return nil
}

// topLevelMembers returns the members of a JSON object in file order, each
// value as its raw text.
func topLevelMembers(data []byte) ([]string, []json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, nil, fmt.Errorf("failed to parse config file: not a JSON object")
	}
	var keys []string
	var values []json.RawMessage
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse config file: %w", err)
		}
		k, ok := tok.(string)
		if !ok {
			return nil, nil, fmt.Errorf("failed to parse config file: object key expected")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, fmt.Errorf("failed to parse config file: %w", err)
		}
		keys = append(keys, k)
		values = append(values, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	return keys, values, nil
}
