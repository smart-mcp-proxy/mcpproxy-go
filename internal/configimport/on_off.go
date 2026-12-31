package configimport

import "encoding/json"

// onOff holds the keys that turn a server off in a client's JSON file:
// "disabled": true in Cline, "enabled": false in mcpproxy's own shape. Files of
// both can be detected as any of the other JSON formats. Raw, so that a value
// of another type leaves the server on instead of failing the whole file.
type onOff struct {
	Disabled json.RawMessage `json:"disabled,omitempty"`
	Enabled  json.RawMessage `json:"enabled,omitempty"`
}

// on reports whether neither key turns the server off.
func (o onOff) on() bool {
	return string(o.Disabled) != "true" && string(o.Enabled) != "false"
}
