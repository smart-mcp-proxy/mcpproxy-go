package configimport

import (
	"encoding/json"
	"fmt"
	"sort"
)

// lenientMap is the env or headers object of one server in a foreign config
// file. A number or boolean ("PORT": 3000) is read as the text in the file. An
// object or array is left out and reported by warnings. Neither fails every
// server in the file.
type lenientMap struct {
	values    map[string]string
	skipped   []string // names whose value is an object or an array
	malformed bool     // the whole field is not an object
}

// UnmarshalJSON implements json.Unmarshaler.
func (m *lenientMap) UnmarshalJSON(data []byte) error {
	*m = lenientMap{}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		m.malformed = true // the syntax was checked before this is called
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	m.values = make(map[string]string, len(raw))
	for name, value := range raw {
		switch value[0] {
		case '{', '[':
			m.skipped = append(m.skipped, name)
		case '"', 'n': // null reads as empty
			var s string
			if err := json.Unmarshal(value, &s); err != nil {
				return err
			}
			m.values[name] = s
		default: // number, true, false
			m.values[name] = string(value)
		}
	}
	sort.Strings(m.skipped)
	return nil
}

// warnings names what was left out. The values are not repeated, because they
// can be secrets.
func (m lenientMap) warnings(field string) []string {
	if m.malformed {
		return []string{fmt.Sprintf("%s was not imported: it is not an object", field)}
	}
	var warnings []string
	for _, name := range m.skipped {
		warnings = append(warnings, fmt.Sprintf("%s %q was not imported: its value is not text, a number or a boolean", field, name))
	}
	return warnings
}
