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
