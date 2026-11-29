package mcptasks

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewTaskID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := NewTaskID()
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(id, TaskIDPrefix), id)
		require.Len(t, id, len(TaskIDPrefix)+32)
		require.True(t, ValidTaskID(id), id)
		require.False(t, seen[id], "duplicate id %s", id)
		seen[id] = true
	}
}

func TestValidTaskID(t *testing.T) {
	assert.False(t, ValidTaskID(""))
	assert.False(t, ValidTaskID(TaskIDPrefix))
	assert.False(t, ValidTaskID("mcp_tsk_0123456789abcdef0123456789abcde"))   // 31 hex
	assert.False(t, ValidTaskID("mcp_tsk_0123456789abcdef0123456789abcdef0")) // 33 hex
	assert.False(t, ValidTaskID("mcp_tsk_0123456789ABCDEF0123456789abcdef"))  // upper case
	assert.False(t, ValidTaskID("mcp_tsk_0123456789abcdef0123456789abcdeg"))  // not hex
	assert.False(t, ValidTaskID("xxx_tsk_0123456789abcdef0123456789abcdef"))
	assert.True(t, ValidTaskID("mcp_tsk_0123456789abcdef0123456789abcdef"))
}

func TestClampTTL(t *testing.T) {
	def, maxTTL := time.Hour, 24*time.Hour
	assert.Equal(t, def, ClampTTL(nil, def, maxTTL))
	assert.Equal(t, def, ClampTTL(ptrInt(0), def, maxTTL))
	assert.Equal(t, def, ClampTTL(ptrInt(-5), def, maxTTL))
	assert.Equal(t, 90*time.Second, ClampTTL(ptrInt(90_000), def, maxTTL))
	assert.Equal(t, maxTTL, ClampTTL(ptrInt(int64(48*time.Hour/time.Millisecond)), def, maxTTL))
	assert.Equal(t, maxTTL, ClampTTL(ptrInt(math.MaxInt64), def, maxTTL))
	// A default above the maximum is capped too.
	assert.Equal(t, maxTTL, ClampTTL(nil, 48*time.Hour, maxTTL))
}

func TestClampPollInterval(t *testing.T) {
	assert.Equal(t, 5*time.Second, ClampPollInterval(nil))
	assert.Equal(t, time.Second, ClampPollInterval(ptrInt(0)), "a supplied zero takes the lower clamp")
	assert.Equal(t, time.Second, ClampPollInterval(ptrInt(-1)))
	assert.Equal(t, time.Second, ClampPollInterval(ptrInt(10)))
	assert.Equal(t, time.Second, ClampPollInterval(ptrInt(1000)))
	assert.Equal(t, 1001*time.Millisecond, ClampPollInterval(ptrInt(1001)))
	assert.Equal(t, 30*time.Second, ClampPollInterval(ptrInt(30_000)))
	assert.Equal(t, 30*time.Second, ClampPollInterval(ptrInt(30_001)))
	assert.Equal(t, 2500*time.Millisecond, ClampPollInterval(ptrInt(2500)))
	assert.Equal(t, 30*time.Second, ClampPollInterval(ptrInt(600_000)))
	assert.Equal(t, 30*time.Second, ClampPollInterval(ptrInt(math.MaxInt64)))
}

func TestTaskRef(t *testing.T) {
	id, err := NewTaskID()
	require.NoError(t, err)
	ref := TaskRef(id)
	assert.Len(t, ref, 16)
	assert.Equal(t, ref, TaskRef(id), "deterministic")
	assert.NotContains(t, id, ref, "the ref is not a slice of the id")
	other, err := NewTaskID()
	require.NoError(t, err)
	assert.NotEqual(t, ref, TaskRef(other))
	// Known vector: the first 8 bytes of SHA-256 of the id, in hex.
	assert.Equal(t, "867f7deadcde1a44", TaskRef("mcp_tsk_00000000000000000000000000000000"))
}
