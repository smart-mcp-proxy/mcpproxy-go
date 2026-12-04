package server

import "testing"

func TestParseDependsOnJSON(t *testing.T) {
	for raw, want := range map[string]int{`["searxng","browser"]`: 2, `[]`: 0} {
		got, err := parseDependsOnJSON(raw)
		if err != nil || got == nil || len(got) != want {
			t.Errorf("parseDependsOnJSON(%s) = %#v, %v; want %d names", raw, got, err, want)
		}
	}
	for _, raw := range []string{`null`, `"searxng"`, `{"a":1}`, `[1]`} {
		if _, err := parseDependsOnJSON(raw); err == nil {
			t.Errorf("parseDependsOnJSON(%s) accepted it", raw)
		}
	}
}
