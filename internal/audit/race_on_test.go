//go:build race

package audit_test

// raceSlowdown scales wall-clock bounds in tests: the race detector makes the
// masking pass roughly 20x slower.
const raceSlowdown = 10
