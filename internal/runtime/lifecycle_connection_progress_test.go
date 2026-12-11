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

// The status line must move on when the sleeper wakes: the old "(1 sleeping)"
// text used to stay forever because no branch ran once everything was up.
func TestConnectionPhaseMessage(t *testing.T) {
	cases := []struct {
		name                            string
		connected, sleepingCount, total int
		want                            string
	}{
		{"retrying", 1, 1, 4, "Connected to 1/4 servers, retrying..."},
		{"sleeper settled, nothing pending", 3, 1, 4, "Connected to 3/4 servers (1 sleeping)"},
		{"sleeper woke", 4, 0, 4, "Connected to 4/4 servers"},
		{"sleeper left", 3, 0, 3, "Connected to 3/3 servers"},
		{"no servers", 0, 0, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := connectionPhaseMessage(tc.connected, tc.sleepingCount, tc.total); got != tc.want {
				t.Fatalf("connectionPhaseMessage(%d, %d, %d) = %q, want %q",
					tc.connected, tc.sleepingCount, tc.total, got, tc.want)
			}
		})
	}
}
