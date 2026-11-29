package callerr_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/callerr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// storage cannot import callerr, so it mirrors the two values its counting
// rule reads. A validation refusal is a plain failure, every other proxy
// refusal is a policy block (spec 124 FR-016; QA of v0.76.0-rc.2).
func TestStorageMirrorsTheRefusalTaxonomy(t *testing.T) {
	assert.Equal(t, string(callerr.ClassProxyPolicy), storage.ErrorClassProxyPolicy)
	assert.Equal(t, string(callerr.DomainClient), storage.FaultDomainClient)

	row := func(o callerr.Outcome) *storage.ActivityRecord {
		return &storage.ActivityRecord{Type: storage.ActivityTypeToolCall, Status: storage.ActivityStatusError,
			ErrorClass: string(o.Class), FaultDomain: string(o.Domain)}
	}
	validation := row(callerr.ValidationOutcome())
	assert.True(t, storage.IsValidationRefusal(validation))
	assert.False(t, storage.AttemptRoleOf(validation).Block)
	assert.True(t, storage.AttemptRoleOf(validation).Failed)

	policy := row(callerr.Outcome{Class: callerr.ClassProxyPolicy, Domain: callerr.DomainProxy})
	assert.False(t, storage.IsValidationRefusal(policy))
	assert.True(t, storage.AttemptRoleOf(policy).Block)
}
