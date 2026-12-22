package config

import (
	"testing"
	"time"
)

// TestMergeServerConfig_IdleSleepTimeout is the Spec 144 FR-033/FR-037 table:
// absent = keep, an explicit null = clear (carried as a remove marker by the
// MCP door), a value = set, and an explicit 0s is a value, not "unset".
func TestMergeServerConfig_IdleSleepTimeout(t *testing.T) {
	cases := []struct {
		name     string
		base     *IdleSleepDuration
		patch    *IdleSleepDuration
		remove   bool
		want     *IdleSleepDuration
		wantDiff bool
		wantDrop bool
	}{
		{"absent keeps base", idleSleepDur(15 * time.Minute), nil, false, idleSleepDur(15 * time.Minute), false, false},
		{"absent keeps unset", nil, nil, false, nil, false, false},
		{"value replaces", idleSleepDur(15 * time.Minute), idleSleepDur(5 * time.Minute), false, idleSleepDur(5 * time.Minute), true, false},
		{"value creates", nil, idleSleepDur(5 * time.Minute), false, idleSleepDur(5 * time.Minute), true, false},
		{"explicit zero is a value", idleSleepDur(15 * time.Minute), idleSleepDur(0), false, idleSleepDur(0), true, false},
		{"null clears", idleSleepDur(15 * time.Minute), nil, true, nil, false, true},
		{"null on unset stays unset", nil, nil, true, nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultMergeOptions()
			if tc.remove {
				opts = opts.WithRemoveMarker("idle_sleep_timeout")
			}
			base := &ServerConfig{Name: "s", IdleSleepTimeout: tc.base}
			patch := &ServerConfig{Name: "s", IdleSleepTimeout: tc.patch}

			merged, diff, err := MergeServerConfig(base, patch, opts)
			if err != nil {
				t.Fatalf("MergeServerConfig: %v", err)
			}
			if !sameDurationPtr(merged.IdleSleepTimeout, tc.want) {
				t.Errorf("merged timeout = %v, want %v", fmtDuration(merged.IdleSleepTimeout), fmtDuration(tc.want))
			}
			if !sameDurationPtr(base.IdleSleepTimeout, tc.base) {
				t.Errorf("merge mutated the base: %v", fmtDuration(base.IdleSleepTimeout))
			}
			if got := diff.Modified["idle_sleep_timeout"].Path != ""; got != tc.wantDiff {
				t.Errorf("diff modified = %v, want %v (%+v)", got, tc.wantDiff, diff.Modified)
			}
			removed := false
			for _, f := range diff.Removed {
				if f == "idle_sleep_timeout" {
					removed = true
				}
			}
			if removed != tc.wantDrop {
				t.Errorf("diff removed = %v, want %v (%v)", removed, tc.wantDrop, diff.Removed)
			}
		})
	}
}

func sameDurationPtr(a, b *IdleSleepDuration) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func fmtDuration(d *IdleSleepDuration) string {
	if d == nil {
		return "unset"
	}
	return d.Duration().String()
}
