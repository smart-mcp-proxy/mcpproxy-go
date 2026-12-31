package scanner

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHoldBundlePublication(t *testing.T) {
	gen := ServingGeneration()
	check, info := activeBundleSnapshot()
	t.Cleanup(func() { storeBundle(check, info) })

	status := info
	status.LastRejection = &BundleRejection{Reason: "test"}
	storeBundle(check, status)
	require.Equal(t, gen, ServingGeneration(), "a status update is not a new generation")

	other := info
	other.FullDigest = "other"
	release, ok := HoldBundlePublication(gen)
	require.True(t, ok)

	published := make(chan struct{})
	go func() { storeBundle(check, other); close(published) }()
	select {
	case <-published:
		t.Fatal("published while held")
	case <-time.After(50 * time.Millisecond):
	}
	// Readers are not held up by a waiting publication.
	_, _ = activeBundleSnapshot()

	release()
	<-published
	assert.NotEqual(t, gen, ServingGeneration())
	_, ok = HoldBundlePublication(gen)
	assert.False(t, ok, "a superseded generation cannot be held")
}
