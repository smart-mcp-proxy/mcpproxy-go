package contracts

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCheckJSONNumbersInRange(t *testing.T) {
	for raw, wantErr := range map[string]bool{
		`{"n": 1}`:                    false,
		`{"n": 9007199254740993}`:     false,
		`{"n": -0.0, "m": [1e308]}`:   false,
		`{"n": 1e999999}`:             true,
		`{"a": {"b": [1, -1e400]}}`:   true,
		`{"s": "1e999999", "n": 2.5}`: false,
	} {
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		if got := CheckJSONNumbersInRange(v) != nil; got != wantErr {
			t.Errorf("%s: error = %v, want %v", raw, got, wantErr)
		}
		// Same answer as the plain decode the doors used before.
		var plain any
		if plainErr := json.Unmarshal([]byte(raw), &plain) != nil; plainErr != wantErr {
			t.Errorf("%s: plain decode error = %v", raw, plainErr)
		}
	}
}
