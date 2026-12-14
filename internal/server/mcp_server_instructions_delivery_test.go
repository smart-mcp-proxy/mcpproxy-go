package server

import (
	"context"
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

	assert.Equal(t, texts, d.unsent("s1", "p", texts, hashes), "first time in the session")
	d.markSent("s1", "p", hashes)
	assert.Nil(t, d.unsent("s1", "p", texts, hashes), "already sent in this session")
	assert.Equal(t, texts, d.unsent("s2", "p", texts, hashes), "another session gets it")

	changed := map[string]string{"a": "h1-new", "b": "h2"}
	assert.Equal(t, map[string]string{"a": "use a"}, d.unsent("s1", "p", texts, changed),
		"a newly approved copy is sent again")

	d.markSent("s1", "p", map[string]string{"a": changed["a"]})
	assert.Nil(t, d.unsent("s1", "p", texts, hashes), "rolling back to an already sent copy does not resend it")

	assert.Equal(t, texts, d.unsent("", "p", texts, hashes), "session-less caller")
	d.markSent("", "p", hashes)
	assert.Equal(t, texts, d.unsent("", "p", texts, hashes), "session-less caller, every time")

	d.forget("s1")
	assert.Equal(t, texts, d.unsent("s1", "p", texts, hashes), "a forgotten session is sent it again")
	assert.Nil(t, d.unsent("s1", "p", nil, nil))
}

// The tracker is bounded: forgetting a session only costs a resend.
func TestInstructionsDelivery_Bounded(t *testing.T) {
	var d instructionsDelivery
	hashes := map[string]string{"a": "h1"}
	for i := range maxInstructionsDeliverySessions + 50 {
		d.markSent(fmt.Sprintf("s%d", i), "p", hashes)
	}
	d.mu.Lock()
	n := len(d.sessions)
	d.mu.Unlock()
	assert.LessOrEqual(t, n, maxInstructionsDeliverySessions)
	last := fmt.Sprintf("s%d", maxInstructionsDeliverySessions+49)
	assert.Nil(t, d.unsent(last, "p", map[string]string{"a": "x"}, hashes), "the newest session is kept")
}

// A long-lived session whose upstream gets a new approved copy on every
// reconnect keeps a bounded record, and still knows the copy it got last.
func TestInstructionsDelivery_CopiesPerSessionBounded(t *testing.T) {
	var d instructionsDelivery
	for i := range maxDeliveredInstructionsCopies * 4 {
		d.markSent("s1", "p", map[string]string{"a": fmt.Sprintf("h%d", i)})
	}
	d.mu.Lock()
	n := len(d.sessions["s1"].byPrincipal["p"])
	d.mu.Unlock()
	assert.LessOrEqual(t, n, maxDeliveredInstructionsCopies)
	last := map[string]string{"a": fmt.Sprintf("h%d", maxDeliveredInstructionsCopies*4-1)}
	assert.Nil(t, d.unsent("s1", "p", map[string]string{"a": "use a"}, last), "the copy sent last is still recorded")
}

// Up to the cap every recorded copy is remembered, recording a copy again does
// not count twice, and the copy past the cap starts the record over: the
// earlier copies are sent again. Only that principal's record starts over.
func TestInstructionsDelivery_CopiesCapStartsOver(t *testing.T) {
	var d instructionsDelivery
	texts := map[string]string{"a": "use a"}
	copyN := func(i int) map[string]string { return map[string]string{"a": fmt.Sprintf("h%d", i)} }

	d.markSent("s1", "other", copyN(0))
	for i := range maxDeliveredInstructionsCopies - 1 {
		d.markSent("s1", "p", copyN(i))
	}
	d.markSent("s1", "p", copyN(0))
	d.markSent("s1", "p", copyN(maxDeliveredInstructionsCopies-1))
	for i := range maxDeliveredInstructionsCopies {
		assert.Nil(t, d.unsent("s1", "p", texts, copyN(i)), "copy %d is recorded up to the cap", i)
	}

	d.markSent("s1", "p", copyN(maxDeliveredInstructionsCopies))
	assert.Nil(t, d.unsent("s1", "p", texts, copyN(maxDeliveredInstructionsCopies)), "the copy past the cap is recorded")
	assert.Equal(t, texts, d.unsent("s1", "p", texts, copyN(0)), "an earlier copy is sent again")
	assert.Equal(t, texts, d.unsent("s1", "p", texts, copyN(maxDeliveredInstructionsCopies-1)), "the copy at the cap is sent again")
	assert.Nil(t, d.unsent("s1", "other", texts, copyN(0)), "another principal on the session keeps its record")
}

// A session id is not bound to a credential on the default endpoints, so
// delivery is per (session, principal): another caller presenting the same
// session id is not denied text it never received. Unregistering the session
// forgets every principal's deliveries on it.
func TestInstructionsDelivery_PerPrincipal(t *testing.T) {
	var d instructionsDelivery
	texts := map[string]string{"a": "use a"}
	hashes := map[string]string{"a": "h1"}
	d.markSent("s1", "token-1", hashes)
	assert.Nil(t, d.unsent("s1", "token-1", texts, hashes))
	assert.Equal(t, texts, d.unsent("s1", "token-2", texts, hashes), "another principal on the same session id")
	d.markSent("s1", "token-2", hashes)
	d.forget("s1")
	assert.Equal(t, texts, d.unsent("s1", "token-1", texts, hashes))
	assert.Equal(t, texts, d.unsent("s1", "token-2", texts, hashes))
}

// A request whose context is already canceled (the client gave up) records
// nothing, so a retry in the same session gets the text.
func TestInstructionsDelivery_CanceledRequestNotRecorded(t *testing.T) {
	p := &MCPProxyServer{}
	texts := map[string]string{"a": "use a"}
	hashes := map[string]string{"a": "h1"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.recordInstructionsDelivered(ctx, "s1", hashes)
	assert.Equal(t, texts, p.instrDelivery.unsent("s1", resourcePrincipalKeyFor(ctx), texts, hashes))
	p.recordInstructionsDelivered(context.Background(), "s1", hashes)
	assert.Nil(t, p.instrDelivery.unsent("s1", resourcePrincipalKeyFor(context.Background()), texts, hashes))
}
