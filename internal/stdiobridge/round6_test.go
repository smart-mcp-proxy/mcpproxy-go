package stdiobridge

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLooksLikeInitialize_AnyMethodMember(t *testing.T) {
	assert.True(t, looksLikeInitialize([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","method":"ping"}`)))
	assert.True(t, looksLikeInitialize([]byte(`{"method":"ping","method":"initialize"}`)))
	assert.False(t, looksLikeInitialize([]byte(`{"params":{"method":"initialize"},"method":"ping"}`)))
	assert.False(t, looksLikeInitialize([]byte(`[{"method":"initialize"}]`)))
}

func TestSessionHeadersBounded_EveryValue(t *testing.T) {
	h := http.Header{}
	h.Add(headerSession, "short")
	assert.True(t, sessionHeadersBounded(h))
	h.Add(headerSession, strings.Repeat("x", 2048))
	assert.False(t, sessionHeadersBounded(h), "a second value is checked")
	h = http.Header{}
	h.Set(headerInstance, strings.Repeat("i", maxInstanceID+1))
	assert.False(t, sessionHeadersBounded(h))
}

func TestParseFrame_CompactDropsPaddingCapacity(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","method":"x"` + strings.Repeat(" ", 1<<20) + `}`)
	m, err := parseFrame(raw, "")
	require.NoError(t, err)
	assert.Less(t, cap(m.raw), 8<<10, "the padded size is not retained")
}

// The gate runs under its lock together with the commitment: a retirement
// made under that lock either fences the exchange or comes after the first
// byte was committed.
func TestExchangeCommit_GateAtomicWithLock(t *testing.T) {
	var mu sync.Mutex
	live := true
	ex := &exchange{gate: func() bool { return live }, lock: &mu}
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	mu.Lock()
	live = false // retired while holding the lock
	mu.Unlock()
	assert.ErrorIs(t, ex.commit(c1), errFenced)
	assert.False(t, ex.possiblyWritten())

	ex2 := &exchange{gate: func() bool { return live }, lock: &mu}
	live = true
	require.NoError(t, ex2.commit(c1))
	assert.True(t, ex2.possiblyWritten())
	mu.Lock()
	assert.False(t, ex2.fenceIfUnwritten(), "a committed exchange cannot be fenced")
	mu.Unlock()
}

func TestSSE_BareDataLineCountsTowardCap(t *testing.T) {
	full := strings.Repeat("a", maxFrame)
	sr := newSSEReader(strings.NewReader("data: " + full + "\ndata\n\n"))
	_, err := sr.next()
	assert.ErrorIs(t, err, errFrameTooLarge)
}

func TestParseFrame_SmallPaddingNotRetained(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","method":"x"` + strings.Repeat(" ", 4000) + `}`)
	m, err := parseFrame(raw, "")
	require.NoError(t, err)
	assert.LessOrEqual(t, cap(m.raw)-len(m.raw), len(m.raw)/8+8)
}

func TestLooksLikeInitialize_CaseVariant(t *testing.T) {
	assert.True(t, looksLikeInitialize([]byte(`{"Method":"initialize"}`)))
}

func TestEscapeControl_BidiAndSeparators(t *testing.T) {
	out := EscapeControl("a\u2028b\u202ec\u2066d")
	assert.Equal(t, `a\u2028b\u202ec\u2066d`, out)
}

// An oversized "data:" line without a space fails before its line ends.
func TestSSE_OversizedNoSpaceDataFailsEarly(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("data:" + strings.Repeat("a", maxFrame+1)))
		// The line never ends.
	}()
	sr := newSSEReader(pr)
	_, err := sr.next()
	assert.ErrorIs(t, err, errFrameTooLarge)
	_ = pw.Close()
}

func TestSSE_ExactLimitNoSpaceAccepted(t *testing.T) {
	sr := newSSEReader(strings.NewReader("data:" + strings.Repeat("a", maxFrame) + "\n\n"))
	d, err := sr.next()
	require.NoError(t, err)
	assert.Len(t, d, maxFrame)
	sr = newSSEReader(strings.NewReader("data: " + strings.Repeat("a", maxFrame) + "\n\n"))
	d, err = sr.next()
	require.NoError(t, err)
	assert.Len(t, d, maxFrame)
}

func TestSSE_TrailingSpaceAtExactLimitAccepted(t *testing.T) {
	sr := newSSEReader(strings.NewReader("data:" + strings.Repeat("a", maxFrame-1) + "\ndata: \n\n"))
	d, err := sr.next()
	require.NoError(t, err)
	assert.Len(t, d, maxFrame)
}
