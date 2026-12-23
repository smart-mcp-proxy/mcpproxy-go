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
			got := Decide(tt.candidates, 1000, tt.history)
			if got.Rung != tt.rung || got.Reason != tt.reason || got.Held != tt.held {
				t.Fatalf("got %s/%s held=%v, want %s/%s held=%v", got.Rung, got.Reason, got.Held, tt.rung, tt.reason, tt.held)
			}
		})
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
