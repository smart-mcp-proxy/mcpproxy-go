package autoroute

import (
	"testing"
	"time"
)

func TestAdmissions(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	a := NewAdmissions(clock.now, func(a, b string) bool { return a == b })

	a.Observe(map[string]Admittable[string]{"s": {Config: "cfg1"}})
	if a.Elapsed("s") {
		t.Fatal("settled at admission")
	}
	clock.t = clock.t.Add(14 * time.Second)
	a.Observe(map[string]Admittable[string]{"s": {Config: "cfg1"}}) // a retry does not restart the window
	if a.Elapsed("s") {
		t.Fatal("settled before 15s")
	}
	clock.t = clock.t.Add(time.Second)
	if !a.Elapsed("s") {
		t.Fatal("not settled at 15s")
	}

	a.Observe(map[string]Admittable[string]{"s": {Config: "cfg2"}})
	if a.Elapsed("s") {
		t.Fatal("a replaced connection config must open a new window")
	}
	clock.t = clock.t.Add(time.Minute)
	a.Observe(map[string]Admittable[string]{})
	a.Observe(map[string]Admittable[string]{"s": {Config: "cfg2"}})
	if a.Elapsed("s") {
		t.Fatal("a re-enabled server must open a new window")
	}
	if a.Elapsed("never-seen") {
		t.Fatal("an unobserved server is not settled")
	}
}

// The window is counted from the first connection attempt, and a server that
// waits for a service has made none.
func TestAdmissionsStartWhenTheServerMayConnect(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	a := NewAdmissions(clock.now, func(a, b string) bool { return a == b })
	waiting := map[string]Admittable[string]{"s": {Config: "c", Waiting: true}}
	ready := map[string]Admittable[string]{"s": {Config: "c"}}

	a.Observe(waiting)
	clock.t = clock.t.Add(time.Minute)
	if a.Elapsed("s") {
		t.Fatal("the window ran while the server was waiting")
	}
	a.Observe(ready)
	clock.t = clock.t.Add(14 * time.Second)
	if a.Elapsed("s") {
		t.Fatal("settled 14s after the first attempt")
	}
	a.Observe(waiting) // the service restarts: not a new admission
	clock.t = clock.t.Add(time.Second)
	if !a.Elapsed("s") {
		t.Fatal("not settled 15s after the first attempt")
	}
}
