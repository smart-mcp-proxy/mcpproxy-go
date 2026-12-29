package configimport

import "encoding/json"

// lenientString is a string field of a foreign config file. A value of another
// JSON type reads as empty instead of failing every server in the file.
type lenientString string

// UnmarshalJSON implements json.Unmarshaler.
func (s *lenientString) UnmarshalJSON(data []byte) error {
	*s = ""
	if len(data) == 0 || data[0] != '"' {
		return nil
	}
	return json.Unmarshal(data, (*string)(s))
}
