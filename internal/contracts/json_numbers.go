package contracts

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// CheckJSONNumbersInRange reports an error for the first json.Number in v
// (maps and slices walked) that a float64 cannot hold. Argument objects are
// decoded with json.Decoder.UseNumber so a policy rule and the upstream see
// the exact literal a caller sent (Spec 149 FR-014); a literal beyond the
// float64 range was refused by the plain decode those doors used before, and
// a stored activity row holding one could not be read back, so it stays
// refused, with the error json.Unmarshal gives.
func CheckJSONNumbersInRange(v any) error {
	switch x := v.(type) {
	case json.Number:
		if _, err := strconv.ParseFloat(string(x), 64); err != nil {
			return fmt.Errorf("json: cannot unmarshal number %s into Go value of type float64", string(x))
		}
	case map[string]any:
		for _, e := range x {
			if err := CheckJSONNumbersInRange(e); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range x {
			if err := CheckJSONNumbersInRange(e); err != nil {
				return err
			}
		}
	}
	return nil
}
