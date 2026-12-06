package server

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Spec 146 FR-020: on the default endpoints an approved copy goes out at most
// once per MCP session per (server, approved hash); a session-less caller gets
// it every time.
func TestInstructionsDelivery_OncePerSessionPerHash(t *testing.T) {
	var d instructionsDelivery
	texts := map[string]string{"a": "use a", "b": "use b"}
	hashes := map[string]string{"a": "h1", "b": "h2"}

	assert.Equal(t, texts, d.unsent("s1", texts, hashes), "first time in the session")
	d.markSent("s1", hashes)
	assert.Nil(t, d.unsent("s1", texts, hashes), "already sent in this session")
	assert.Equal(t, texts, d.unsent("s2", texts, hashes), "another session gets it")

	changed := map[string]string{"a": "h1-new", "b": "h2"}
	assert.Equal(t, map[string]string{"a": "use a"}, d.unsent("s1", texts, changed),
		"a newly approved copy is sent again")

	assert.Equal(t, texts, d.unsent("", texts, hashes), "session-less caller")
	d.markSent("", hashes)
	assert.Equal(t, texts, d.unsent("", texts, hashes), "session-less caller, every time")

	d.forget("s1")
	assert.Equal(t, texts, d.unsent("s1", texts, hashes), "a forgotten session is sent it again")
	assert.Nil(t, d.unsent("s1", nil, nil))
}

// The tracker is bounded: forgetting a session only costs a resend.
func TestInstructionsDelivery_Bounded(t *testing.T) {
	var d instructionsDelivery
	hashes := map[string]string{"a": "h1"}
	for i := range maxInstructionsDeliverySessions + 50 {
		d.markSent(fmt.Sprintf("s%d", i), hashes)
	}
	d.mu.Lock()
	n := len(d.sessions)
	d.mu.Unlock()
	assert.LessOrEqual(t, n, maxInstructionsDeliverySessions)
	last := fmt.Sprintf("s%d", maxInstructionsDeliverySessions+49)
	assert.Nil(t, d.unsent(last, map[string]string{"a": "x"}, hashes), "the newest session is kept")
}
