package secret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ExpandSecretRefs used to ReplaceAll each reference in turn. When an earlier
// secret resolved to the text of a later reference, that inserted text was
// expanded too, even though it was never a reference in the original string.
func TestExpandSecretRefs_DoesNotReexpandResolvedSibling(t *testing.T) {
	t.Setenv("EXPAND_A", "${env:EXPAND_B}")
	t.Setenv("EXPAND_B", "secret-b")

	got, err := NewTestWildcardResolver().ExpandSecretRefs(
		context.Background(),
		"left=${env:EXPAND_A};right=${env:EXPAND_B}",
	)
	require.NoError(t, err)
	assert.Equal(t, "left=${env:EXPAND_B};right=secret-b", got)
}

func TestExpandSecretRefs_ReplacesEveryOriginalOccurrence(t *testing.T) {
	t.Setenv("EXPAND_ONCE", "value")

	got, err := NewTestWildcardResolver().ExpandSecretRefs(
		context.Background(),
		"${env:EXPAND_ONCE} and ${env:EXPAND_ONCE}",
	)
	require.NoError(t, err)
	assert.Equal(t, "value and value", got)
}
