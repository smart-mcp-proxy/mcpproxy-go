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
	keys, rawKeys, values, err := topLevelMembers(data)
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
		name, err := json.Marshal(key)
		if err != nil {
			return err
		}
		keys = append(keys, key)
		rawKeys = append(rawKeys, name)
		values = append(values, encoded)
	}

	var out bytes.Buffer
	out.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			out.WriteString(",")
		}
		name := rawKeys[i] // the key as written in the file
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

// topLevelMembers returns the members of the JSON object data holds, in file
// order: each key decoded and as its raw text, and each value as its raw
// text. Anything but one valid JSON object followed by white space is an
// error, as it is for the config file loader, so a file the loader rejects is
// never rewritten into one it accepts.
func topLevelMembers(data []byte) (keys []string, rawKeys, values []json.RawMessage, err error) {
	fail := func(err error) ([]string, []json.RawMessage, []json.RawMessage, error) {
		return nil, nil, nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	if !json.Valid(data) {
		return fail(fmt.Errorf("not valid JSON"))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return fail(err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fail(fmt.Errorf("not a JSON object"))
	}
	for dec.More() {
		start := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			return fail(err)
		}
		k, ok := tok.(string)
		if !ok {
			return fail(fmt.Errorf("object key expected"))
		}
		// Between the previous value and the end of this key: white space,
		// the comma, white space, then the key string as written.
		raw := bytes.TrimLeft(data[start:dec.InputOffset()], " \t\r\n,")
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return fail(err)
		}
		keys = append(keys, k)
		rawKeys = append(rawKeys, append(json.RawMessage(nil), raw...))
		values = append(values, v)
	}
	if _, err := dec.Token(); err != nil {
		return fail(err)
	}
	return keys, rawKeys, values, nil
}
