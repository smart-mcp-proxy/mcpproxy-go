//go:build !race

package audit_test

// raceSlowdown scales wall-clock bounds in tests (see race_on_test.go).
const raceSlowdown = 1
