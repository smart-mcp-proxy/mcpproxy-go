package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tools list --status used to accept any string. The filter switch has no
// default, so `--status Enabled` or a typo such as `--status enabeld` left
// the list unfiltered and still exited 0.
func TestValidateToolsStatusFilter_RejectsUnknownValue(t *testing.T) {
	for _, value := range []string{"enabled", "disabled", "config-denied", ""} {
		assert.NoError(t, validateToolsStatusFilter(value), "valid value %q must be accepted", value)
	}

	err := validateToolsStatusFilter("Enabled")
	require.Error(t, err, "status values are case-sensitive, matching the filter")
	assert.Contains(t, err.Error(), "Enabled")
	assert.Contains(t, err.Error(), "--status")

	err = validateToolsStatusFilter("enabeld")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "enabeld")
}

func TestValidateToolsApprovalFilter_RejectsUnknownValue(t *testing.T) {
	for _, value := range []string{"approved", "pending", "changed", "PENDING", ""} {
		assert.NoError(t, validateToolsApprovalFilter(value), "valid value %q must be accepted", value)
	}

	err := validateToolsApprovalFilter("aproved")
	require.Error(t, err, "a typo must be rejected, not matched against nothing")
	assert.Contains(t, err.Error(), "aproved")
	assert.Contains(t, err.Error(), "--approval")
}

func TestRunToolsList_RejectsUnknownStatusBeforeDaemon(t *testing.T) {
	prev := toolsStatusFilter
	t.Cleanup(func() { toolsStatusFilter = prev })
	toolsStatusFilter = "enabeld"

	err := runToolsList(nil, nil)
	require.Error(t, err, "an unknown --status must be refused, not ignored")
	assert.Contains(t, err.Error(), "enabeld")
	assert.NotContains(t, err.Error(), "daemon",
		"validation must fail before tools list tries to reach the daemon")
}
