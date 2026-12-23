package autoroute

import (
	"testing"
	"time"
)

func TestAdmissions(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	a := NewAdmissions(clock.now)

	a.Observe(map[string]string{"s": "cfg1"})
	if a.Elapsed("s") {
		t.Fatal("settled at admission")
	}
	clock.t = clock.t.Add(14 * time.Second)
	a.Observe(map[string]string{"s": "cfg1"}) // a retry does not restart the window
	if a.Elapsed("s") {
		t.Fatal("settled before 15s")
	}
	clock.t = clock.t.Add(time.Second)
	if !a.Elapsed("s") {
		t.Fatal("not settled at 15s")
	}

	a.Observe(map[string]string{"s": "cfg2"})
	if a.Elapsed("s") {
		t.Fatal("a replaced connection config must open a new window")
	}
	clock.t = clock.t.Add(time.Minute)
	a.Observe(map[string]string{})
	a.Observe(map[string]string{"s": "cfg2"})
	if a.Elapsed("s") {
		t.Fatal("a re-enabled server must open a new window")
	}
	if a.Elapsed("never-seen") {
		t.Fatal("an unobserved server is not settled")
	}
}
