package stdiobridge

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A fatal cause recorded after stdin reached EOF does not decide the exit
// code (FR-015): EOF came first.
func TestRun_FatalAfterEOFExitsZero(t *testing.T) {
	for i := 0; i < 20; i++ {
		b := New(defaultOptions())
		b.inputEnded.Store(true)
		b.terminate(&ExitError{Code: 1, Line: msgLostLine})
		err := b.Run(context.Background(), strings.NewReader(""), io.Discard)
		assert.NoError(t, err)
	}
}

// A fatal cause recorded before EOF still wins.
func TestRun_FatalBeforeEOFExitsOne(t *testing.T) {
	b := New(defaultOptions())
	b.terminate(&ExitError{Code: 1, Line: msgLostLine})
	err := b.Run(context.Background(), strings.NewReader(""), io.Discard)
	assert.Error(t, err)
}
