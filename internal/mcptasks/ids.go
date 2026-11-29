package mcptasks

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// TaskIDPrefix starts every proxy task id.
const TaskIDPrefix = "mcp_tsk_"

// taskIDBytes is the random part of an id: 128 bits.
const taskIDBytes = 16

// NewTaskID returns a proxy task id: the prefix and 128 bits from crypto/rand
// in lower-case hex. It encodes nothing else (Spec 138 FR-006).
func NewTaskID() (string, error) {
	var b [taskIDBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("mcptasks: task id: %w", err)
	}
	return TaskIDPrefix + hex.EncodeToString(b[:]), nil
}

// ValidTaskID reports whether id has the shape NewTaskID produces.
func ValidTaskID(id string) bool {
	rest, ok := strings.CutPrefix(id, TaskIDPrefix)
	if !ok || len(rest) != 2*taskIDBytes {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// TaskRef is the non-authorising reference to a task that logs and activity
// rows carry instead of its id (Spec 138 FR-022): the first 16 hex characters
// of the SHA-256 of the id. A client that holds the id can compute it; a
// reader of the record cannot recover the id from it.
func TaskRef(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// Poll interval bounds (Spec 138 FR-010).
const (
	MinPollInterval     = time.Second
	MaxPollInterval     = 30 * time.Second
	DefaultPollInterval = 5 * time.Second
)

// ClampTTL turns a requested TTL in milliseconds into the TTL a task gets:
// absent or not positive gives def, more than maxTTL gives maxTTL. def is
// capped at maxTTL too. Callers pass a validated configuration: def and
// maxTTL both positive (the tasks config rejects anything else).
func ClampTTL(requestedMs *int64, def, maxTTL time.Duration) time.Duration {
	if def > maxTTL {
		def = maxTTL
	}
	if requestedMs == nil || *requestedMs <= 0 {
		return def
	}
	if *requestedMs > int64(maxTTL/time.Millisecond) {
		return maxTTL
	}
	return time.Duration(*requestedMs) * time.Millisecond
}

// ClampPollInterval turns an upstream's suggested poll interval in
// milliseconds into the one mcpproxy uses: absent gives the default, a
// supplied value (zero included) is kept within MinPollInterval and
// MaxPollInterval.
func ClampPollInterval(ms *int64) time.Duration {
	if ms == nil {
		return DefaultPollInterval
	}
	if *ms <= 0 {
		return MinPollInterval
	}
	if *ms > int64(MaxPollInterval/time.Millisecond) {
		return MaxPollInterval
	}
	d := time.Duration(*ms) * time.Millisecond
	if d < MinPollInterval {
		return MinPollInterval
	}
	return d
}
