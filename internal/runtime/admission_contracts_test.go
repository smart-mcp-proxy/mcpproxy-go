package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func TestCheckAdmissionContractsReachability(t *testing.T) {
	rt := newReviewRuntime(t, true)
	capture(t, rt, rvTool("read_note", "Read", readOnlyHints()))
	rec := rvRecord(t, rt, "read_note")
	digest := hash.ToolAdmissionDigest(rec.CurrentDescription, rec.CurrentSchema, rec.CurrentOutputSchema,
		safetyHintsFingerprint(rec.CurrentAnnotations))
	for _, tc := range []struct {
		name      string
		prepare   func(*storage.ToolApprovalRecord)
		reachable bool
	}{
		{"pending", func(r *storage.ToolApprovalRecord) { r.Status = storage.ToolApprovalStatusPending }, true},
		{"approved", func(r *storage.ToolApprovalRecord) { r.Status = storage.ToolApprovalStatusApproved }, true},
		{"disabled", func(r *storage.ToolApprovalRecord) {
			r.Status = storage.ToolApprovalStatusApproved
			r.Disabled = true
		}, false},
		{"changed", func(r *storage.ToolApprovalRecord) { r.Status = storage.ToolApprovalStatusChanged }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := *rec
			tc.prepare(&r)
			require.NoError(t, rt.storageManager.SaveToolApproval(&r))
			err := rt.CheckAdmissionContracts(rvServer, map[string][]string{"READ_NOTE": {digest}})
			if tc.reachable {
				require.ErrorIs(t, err, scanner.ErrAdmissionOutdated)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, rt.CheckAdmissionContracts(rvServer, map[string][]string{r.ToolName: {"old", digest}}))
		})
	}
	require.Error(t, (&Runtime{}).CheckAdmissionContracts(rvServer, nil))
}

func TestScanAdmissionHoldCoversStorageAndReleasesOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		rt := newReviewRuntime(t, true)
		_, err := rt.Commit("prepare_admission", func(tx *CommitTx) error {
			return tx.UpdateServer(rvServer, func(sc *config.ServerConfig) error {
				sc.TrustMode = string(config.TrustModeScan)
				return nil
			})
		})
		require.NoError(t, err)
		inc, ok := rt.ServerIncarnation(rvServer)
		require.True(t, ok)
		held, seen := false, false
		rt.testHooks.storageFault = func(reason string) error {
			if reason == "security_approve" {
				seen = held
				if fail {
					return scanner.ErrAdmissionOutdated
				}
			}
			return nil
		}
		save, _ := baselineSave(t, rt)
		err = rt.CommitScanAdmissionAt(rvServer, inc, func() (func(), error) {
			held = true
			return func() { held = false }, nil
		}, save)
		rt.testHooks.storageFault = nil
		require.True(t, seen)
		require.False(t, held)
		require.Equal(t, fail, rt.serverQuarantinedInStorage(rvServer))
		if fail {
			require.ErrorIs(t, err, scanner.ErrAdmissionOutdated)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestAdmissionCaptureRefusesStaleInspection(t *testing.T) {
	sc := &config.ServerConfig{Name: "srv", Enabled: true, Quarantined: true, Protocol: "http", URL: "http://127.0.0.1:1/mcp"}
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{sc})
	require.NoError(t, rt.upstreamManager.AddServerConfig(sc.Name, sc))
	inc, ok := rt.ServerIncarnation(sc.Name)
	require.True(t, ok)
	err := rt.CaptureScanReviewAt(context.Background(), sc.Name, inc+1)
	require.ErrorAs(t, err, new(*commitview.ServerReplacedError))
	records, err := rt.storageManager.ListToolApprovals(sc.Name)
	require.NoError(t, err)
	require.Empty(t, records)
}
