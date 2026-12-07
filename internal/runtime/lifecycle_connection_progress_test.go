package runtime

import "testing"

// A sleeping server is settled, not pending. The retry loop must
// still run for a non-sleeping disconnected server, and must skip when every
// unconnected server is asleep.
func TestConnectionProgress_SleepingCountsAsSettled(t *testing.T) {
	stats := map[string]interface{}{
		"up":       map[string]interface{}{"connected": true},
		"sleepy":   map[string]interface{}{"connected": false},
		"erroring": map[string]interface{}{"connected": false},
		"disabled": map[string]interface{}{"connected": false},
	}
	sleeping := func(name string) bool { return name == "sleepy" }

	connected, sleepingCount, total := connectionProgress(stats, sleeping)
	if connected != 1 || sleepingCount != 1 || total != 4 {
		t.Fatalf("connectionProgress = (%d, %d, %d), want (1, 1, 4)", connected, sleepingCount, total)
	}
	if connected+sleepingCount >= total {
		t.Fatal("a non-sleeping disconnected server must still trigger ConnectAll")
	}
}

func TestConnectionProgress_AllUnconnectedAreSleeping(t *testing.T) {
	stats := map[string]interface{}{
		"up":     map[string]interface{}{"connected": true},
		"sleepy": map[string]interface{}{"connected": false},
	}
	sleeping := func(name string) bool { return name == "sleepy" }

	connected, sleepingCount, total := connectionProgress(stats, sleeping)
	if connected+sleepingCount != total {
		t.Fatalf("settled = %d, total = %d; all unconnected servers are asleep, ConnectAll must be skipped", connected+sleepingCount, total)
	}
}

func TestConnectionProgress_NilSleepingPredicate(t *testing.T) {
	stats := map[string]interface{}{"down": map[string]interface{}{"connected": false}}
	connected, sleepingCount, total := connectionProgress(stats, nil)
	if connected != 0 || sleepingCount != 0 || total != 1 {
		t.Fatalf("connectionProgress = (%d, %d, %d), want (0, 0, 1)", connected, sleepingCount, total)
	}
}
