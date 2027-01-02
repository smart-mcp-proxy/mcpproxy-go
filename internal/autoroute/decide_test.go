package autoroute

import "testing"

func measured(full, deferred, compact int) [3]Candidate {
	return [3]Candidate{
		{Rung: DirectFull, Tokens: Int(full)},
		{Rung: DirectDeferred, Tokens: Int(deferred)},
		{Rung: RetrieveCompact, Tokens: Int(compact)},
	}
}

func TestDecide(t *testing.T) {
	hist := func(prev Rung, full, deferred, compact bool) *History {
		return &History{Rung: prev, Eligible: Eligibility{full, deferred, compact}}
	}
	tests := []struct {
		name       string
		candidates [3]Candidate
		history    *History
		rung       Rung
		reason     Reason
		held       bool
	}{
		{"richest that fits", measured(900, 500, 300), nil, DirectFull, Fitted, false},
		{"exactly the budget fits without history", measured(1000, 500, 300), nil, DirectFull, Fitted, false},
		{"one over the budget does not", measured(1001, 500, 300), nil, DirectDeferred, Fitted, false},
		{"floor when no direct rung fits", measured(5000, 3000, 300), nil, RetrieveCompact, Fitted, false},
		{"order is preference, not size", measured(100, 90, 800), nil, DirectFull, Fitted, false},
		{"everything over budget", measured(5000, 3000, 1500), nil, RetrieveCompact, BudgetBelowAll, false},

		{"kept at exactly 110%", measured(1100, 500, 300), hist(DirectFull, true, true, true), DirectFull, HeldByHysteresis, true},
		{"dropped above 110%", measured(1101, 500, 300), hist(DirectFull, true, true, true), DirectDeferred, Fitted, false},
		{"not promoted at exactly 90%", measured(900, 500, 300), hist(DirectDeferred, false, true, true), DirectDeferred, HeldByHysteresis, true},
		{"promoted below 90%", measured(899, 500, 300), hist(DirectDeferred, false, true, true), DirectFull, Fitted, false},
		{"held although every measurement is over budget", measured(1090, 1080, 1500), hist(DirectFull, true, true, true), DirectFull, HeldByHysteresis, true},

		// Spec FR-020: same previous rung, different prior eligibility.
		{"deferred was eligible", measured(1150, 950, 300), hist(DirectFull, true, true, true), DirectDeferred, Fitted, false},
		{"deferred was not eligible", measured(1150, 950, 300), hist(DirectFull, true, false, true), RetrieveCompact, Fitted, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Decide(tt.candidates, 1000, tt.history, 0)
			if got.Rung != tt.rung || got.Reason != tt.reason || got.Held != tt.held {
				t.Fatalf("got %s/%s held=%v, want %s/%s held=%v", got.Rung, got.Reason, got.Held, tt.rung, tt.reason, tt.held)
			}
		})
	}
}

// #2569: a direct surface leaves room for the unavailable-server list. The
// floor does not, and a reserve of zero leaves the configured budget alone.
func TestDecide_ReservesRoomForUnavailableServers(t *testing.T) {
	// 1000 tokens, one reachable server: the direct limit is 960.
	one := Decide(measured(970, 500, 300), 1000, nil, 1)
	if one.Rung != DirectDeferred {
		t.Fatalf("one server: got %s, want %s", one.Rung, DirectDeferred)
	}
	none := Decide(measured(970, 500, 300), 1000, nil, 0)
	if none.Rung != DirectFull {
		t.Fatalf("outcomes off: got %s, want %s", none.Rung, DirectFull)
	}
	// Twenty is the cap, so a twenty-first server reserves nothing more: the
	// direct limit stays at 200, and would be 160 without the cap.
	capped := Decide(measured(200, 100, 50), 1000, nil, 21)
	if capped.Rung != DirectFull {
		t.Fatalf("over the cap: got %s, want %s", capped.Rung, DirectFull)
	}
	under := Decide(measured(200, 100, 50), 800, nil, 14)
	if under.Rung != DirectFull {
		t.Fatalf("fourteen servers: got %s, want %s", under.Rung, DirectFull)
	}
	// The reserve can use the whole budget. The floor still fits.
	gone := Decide(measured(10, 10, 10), 40, nil, 1)
	if gone.Rung != RetrieveCompact || gone.Reason != Fitted {
		t.Fatalf("reserve uses the budget: got %s/%s", gone.Rung, gone.Reason)
	}
	// The 10% band is around the reduced limit: 960 holds up to 1056, and takes
	// a surface back below 864.
	fitted := &History{Rung: DirectFull, Eligible: Eligibility{DirectFull: true, DirectDeferred: true, RetrieveCompact: true}}
	missed := &History{Rung: DirectDeferred, Eligible: Eligibility{DirectDeferred: true, RetrieveCompact: true}}
	for _, tt := range []struct {
		tokens  int
		history *History
		rung    Rung
	}{{1056, fitted, DirectFull}, {1057, fitted, DirectDeferred}, {864, missed, DirectDeferred}, {863, missed, DirectFull}} {
		if got := Decide(measured(tt.tokens, 500, 300), 1000, tt.history, 1); got.Rung != tt.rung {
			t.Fatalf("band at %d tokens: got %s, want %s", tt.tokens, got.Rung, tt.rung)
		}
	}
	// A negative count is not a reach; it reserves nothing.
	bad := Decide(measured(970, 500, 300), 1000, nil, -3)
	if bad.Rung != DirectFull {
		t.Fatalf("negative reach: got %s, want %s", bad.Rung, DirectFull)
	}
}

// The band is exact for budgets that are not a multiple of ten: 1.10*15 = 16.5
// and 0.90*15 = 13.5.
func TestEligibleBandIsExact(t *testing.T) {
	yes, no := true, false
	for _, tt := range []struct {
		tokens int
		prior  *bool
		want   bool
	}{
		{16, &yes, true}, {17, &yes, false},
		{13, &no, true}, {14, &no, false},
		{15, nil, true}, {16, nil, false},
	} {
		if got := eligible(tt.tokens, 15, tt.prior); got != tt.want {
			t.Errorf("eligible(%d, 15, %v) = %v", tt.tokens, tt.prior, got)
		}
	}
}
