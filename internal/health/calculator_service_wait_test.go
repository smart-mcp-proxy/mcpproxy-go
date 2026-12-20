package health

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCalculateHealth_WaitingForService(t *testing.T) {
	in := HealthCalculatorInput{Name: "search", Enabled: true, State: "error", LastError: "connection refused", WaitingForService: "searxng", ServiceWaitDetail: "searxng is starting"}

	got := CalculateHealth(in, nil)
	assert.Equal(t, LevelHealthy, got.Level)
	assert.Equal(t, StatusConnecting, got.Status)
	assert.Equal(t, "Waiting for service searxng", got.Summary)
	assert.Equal(t, "searxng is starting", got.Detail)
	assert.Equal(t, ActionNone, got.Action)

	in.ServiceWaitProblem = true
	got = CalculateHealth(in, nil)
	assert.Equal(t, LevelDegraded, got.Level)
	assert.Equal(t, StatusError, got.Status)

	// A connected server is judged as usual.
	in.Connected, in.State = true, "ready"
	assert.NotEqual(t, "Waiting for service searxng", CalculateHealth(in, nil).Summary)
}

// TestCalculateHealth_WaitingForServiceWhileSleeping is Spec 144 FR-044: the
// service wait is applied before sleeping, unchanged, and neither changes the
// underlying sleeping state. The scoped projection names no service (FR-044a).
func TestCalculateHealth_WaitingForServiceWhileSleeping(t *testing.T) {
	in := HealthCalculatorInput{
		Name: "search", Enabled: true, Sleeping: true,
		WaitingForService: "searxng", ServiceWaitDetail: "searxng is starting",
	}

	got := CalculateHealth(in, nil)
	assert.Equal(t, LevelHealthy, got.Level)
	assert.Equal(t, StatusConnecting, got.Status)
	assert.Equal(t, "Waiting for service searxng", got.Summary)
	assert.Equal(t, "searxng is starting", got.Detail)
	assert.Equal(t, ActionNone, got.Action)
	assert.False(t, got.Usable)

	scoped := ForScopedCaller(got)
	assert.Equal(t, "Waiting for a service", scoped.Summary)
	assert.Empty(t, scoped.Detail)
	assert.Equal(t, StatusConnecting, scoped.Status, "level and status stay")

	in.ServiceWaitProblem = true
	got = CalculateHealth(in, nil)
	assert.Equal(t, LevelDegraded, got.Level)
	assert.Equal(t, StatusError, got.Status)

	// The wait does not change the sleeping state: with the service ready
	// again the same server reads sleeping, with no connect in between.
	in.WaitingForService, in.ServiceWaitDetail, in.ServiceWaitProblem = "", "", false
	got = CalculateHealth(in, nil)
	assert.Equal(t, StatusSleeping, got.Status)
	assert.Equal(t, "Sleeping — starts on the next call", got.Summary)
	assert.True(t, got.Usable)

	// Disabled still wins over both.
	in.Enabled = false
	in.WaitingForService = "searxng"
	assert.Equal(t, StatusDisabled, CalculateHealth(in, nil).Status)
}
