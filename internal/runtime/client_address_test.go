package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 145 FR-053: the address is stored with the sighting, follows its
// one-minute throttle, and a sighting without one clears the older value.
func TestRecordClientSeenStoresAddressWithTheSighting(t *testing.T) {
	mgr, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	r := &Runtime{storageManager: mgr, logger: zap.NewNop()}
	state := func() *storage.OnboardingState {
		st, err := mgr.GetOnboardingState()
		require.NoError(t, err)
		return st
	}
	age := func() {
		require.NoError(t, mgr.UpdateOnboardingState(func(st *storage.OnboardingState) error {
			st.ClientLastSeen["cursor"] = time.Now().Add(-2 * time.Minute)
			return nil
		}))
	}
	a := &clientaddr.Info{Kind: clientaddr.KindForwarded, Address: "203.0.113.7", Header: "CF-Connecting-IP"}
	b := &clientaddr.Info{Kind: clientaddr.KindNetwork, Address: "192.168.1.20"}

	r.RecordClientSeen("cursor", a)
	require.Equal(t, *a, state().ClientLastFrom["cursor"].Info)
	r.RecordClientSeen("cursor", b)
	require.Equal(t, *a, state().ClientLastFrom["cursor"].Info, "throttled with the sighting")
	age()
	r.RecordClientSeen("cursor", b)
	require.Equal(t, *b, state().ClientLastFrom["cursor"].Info)
	age()
	r.RecordClientSeen("cursor", nil)
	require.NotContains(t, state().ClientLastFrom, "cursor")

	// An address never outlives its sighting.
	r.RecordClientSeen("zed", a)
	require.NoError(t, mgr.UpdateOnboardingState(func(st *storage.OnboardingState) error {
		delete(st.ClientLastSeen, "zed")
		return nil
	}))
	r.RecordClientSeen("windsurf", b)
	require.NotContains(t, state().ClientLastFrom, "zed")
}
