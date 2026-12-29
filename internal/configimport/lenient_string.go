package configimport

import "encoding/json"

// lenientString is a string field of a foreign config file. A value of another
// JSON type reads as empty instead of failing every server in the file.
type lenientString string

// UnmarshalJSON implements json.Unmarshaler.
func (s *lenientString) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	str, _ := v.(string)
	*s = lenientString(str)
	return nil
}
