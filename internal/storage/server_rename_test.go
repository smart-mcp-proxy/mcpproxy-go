package storage_test

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage/purgetest"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
)

const renameURL = "https://acme.example/mcp"

var renameHMACKey = []byte("rename-test-hmac-key-0123456789ab")

func renameBatch(from, to string) *storage.ServerCommitBatch {
	return &storage.ServerCommitBatch{
		Generation: 2,
		Removes:    []string{from},
		Saves: []storage.ServerSave{{
			Config: &config.ServerConfig{Name: to, URL: renameURL, Protocol: "http"},
			Stamp:  commitview.ServerGen{Gen: 2, Incarnation: 2, OAuthEpoch: 2},
		}},
		Renames: map[string]string{from: to},
	}
}

func mintToken(t *testing.T, m *storage.Manager, name, owner string, servers ...string) {
	t.Helper()
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	require.NoError(t, m.CreateAgentToken(auth.AgentToken{
		Name: name, UserID: owner, AllowedServers: servers, Permissions: []string{auth.PermRead},
	}, raw, renameHMACKey))
}

// A rename moves the trust and credential state to the new name in the
// commit's transaction, purges what it does not move, leaves nothing under the
// old name and touches no other server.
func TestRename_MovesTrustStateAndPurgesTheRest(t *testing.T) {
	m := newPurgeTestManager(t)
	seedRows(t, m, 1, "acme", "acme_x")
	purgetest.Seed(t, m, "acme")
	purgetest.Seed(t, m, "acme_x")
	neighbour := purgetest.Counts(t, m, "acme_x")
	mintToken(t, m, "scoped", "", "acme", "acme_x")
	mintToken(t, m, "owned", "tenant", "acme")

	reports, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
	require.NoError(t, err)

	purgetest.AssertPurged(t, m, "acme", "rename")
	moved := purgetest.Counts(t, m, "acme2")
	for _, bucket := range []string{
		purgetest.ToolApprovals, purgetest.SkillApprovals, purgetest.SkillFiles, purgetest.SkillsAnnounced,
		purgetest.OAuthTokens, purgetest.Baselines, purgetest.ScanReports, purgetest.ScanJobs,
		purgetest.ScanJobIndex, purgetest.ToolHash, purgetest.ToolBaseline, purgetest.Upstream,
		purgetest.Instructions, purgetest.OAuthSecrets,
	} {
		assert.Equal(t, 1, moved[bucket], "%s must move to the new name", bucket)
	}
	assert.Equal(t, 2, moved[purgetest.PromptApprovals], "both prompt approvals move")
	for _, bucket := range []string{purgetest.Identities, purgetest.ToolCalls, purgetest.OAuthCompletion} {
		assert.Zero(t, moved[bucket], "%s is history and is purged, not moved", bucket)
	}
	assert.Equal(t, neighbour, purgetest.Counts(t, m, "acme_x"), "acme_x keeps every record")

	rep := reports["acme"]
	assert.Equal(t, "acme2", rep.RenamedTo)
	assert.Equal(t, 1, rep.Moved[storage.RenameReportKey], "one ownerless token scope rewritten")
	assert.Equal(t, 1, rep.Deleted[purgetest.Identities], "the identity is purged")

	// Spec 146 FR-002: the instructions record moves and is re-bound to the
	// destination's incarnation.
	ins, err := m.GetInstructionsRecord("acme2")
	require.NoError(t, err)
	assert.Equal(t, "acme2", ins.ServerName)
	assert.Equal(t, storage.InstructionsStatusApproved, ins.Status)
	assert.Equal(t, int64(2), ins.Incarnation, "the record takes the destination's incarnation")

	rec, err := m.GetToolApproval("acme2", "echo")
	require.NoError(t, err)
	assert.Equal(t, "acme2", rec.ServerName)
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
	assert.Equal(t, "h1", rec.ApprovedHash, "the approval is kept, not reset")

	// The OAuth record sits under the key oauth.GenerateServerKey computes for
	// the new name, bound to the new row's epoch.
	tok, err := m.GetBoltDB().GetOAuthToken(oauth.GenerateServerKey("acme2", renameURL))
	require.NoError(t, err)
	assert.Equal(t, "at-acme", tok.AccessToken)
	assert.Equal(t, "secret-acme", tok.ClientSecret, "the DCR client moves with the token")
	assert.Equal(t, "acme2", tok.DisplayName)
	assert.Equal(t, int64(2), tok.OAuthEpoch)

	scoped, err := m.GetAgentTokenByName("scoped")
	require.NoError(t, err)
	assert.Equal(t, []string{"acme2", "acme_x"}, scoped.AllowedServers)
	owned, err := m.GetAgentTokenByOwnerAndName("tenant", "owned")
	require.NoError(t, err)
	assert.Equal(t, []string{"acme"}, owned.AllowedServers, "an owned token is tenant state and is not rewritten")
}

// A sealed OAuth row is re-sealed for its new key: the envelope's AAD binds
// the bucket key, so a raw byte move would make it undecryptable.
func TestRename_ResealsOAuthRow(t *testing.T) {
	k, err := tokenseal.ParseKey(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	require.NoError(t, err)
	m, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar(), storage.WithOAuthTokenKey(k))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	seedRows(t, m, 1, "acme")
	oldKey := oauth.GenerateServerKey("acme", renameURL)
	require.NoError(t, m.GetBoltDB().SaveOAuthToken(&storage.OAuthTokenRecord{ServerName: oldKey, DisplayName: "acme", AccessToken: "sealed-at"}))

	require.NoError(t, m.ApplyServerCommit(renameBatch("acme", "acme2")))

	tok, err := m.GetBoltDB().GetOAuthToken(oauth.GenerateServerKey("acme2", renameURL))
	require.NoError(t, err)
	assert.Equal(t, "sealed-at", tok.AccessToken)
	_, err = m.GetBoltDB().GetOAuthToken(oldKey)
	assert.Error(t, err, "the old key is gone")
}

// A rename never merges into records the new name already has: the whole
// transaction is refused and nothing changes.
func TestRename_RefusesTakenKeys(t *testing.T) {
	t.Run("stored row", func(t *testing.T) {
		m := newPurgeTestManager(t)
		seedRows(t, m, 1, "acme", "acme2")
		purgetest.Seed(t, m, "acme")
		before := purgetest.Counts(t, m, "acme")
		_, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
		require.Error(t, err)
		assert.Equal(t, before, purgetest.Counts(t, m, "acme"), "nothing moved or purged")
	})
	t.Run("leftover record", func(t *testing.T) {
		m := newPurgeTestManager(t)
		seedRows(t, m, 1, "acme")
		purgetest.Seed(t, m, "acme")
		require.NoError(t, m.SaveToolHash("acme2:echo", "other"))
		before := purgetest.Counts(t, m, "acme")
		_, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
		require.ErrorContains(t, err, "already taken")
		assert.Equal(t, before, purgetest.Counts(t, m, "acme"), "nothing moved or purged")
	})
}

func TestRename_BatchInvariants(t *testing.T) {
	m := newPurgeTestManager(t)
	seedRows(t, m, 1, "acme")
	b := renameBatch("acme", "acme2")
	b.Removes = nil
	_, err := m.ApplyServerCommitWithReport(b)
	require.ErrorIs(t, err, storage.ErrInvariant, "a rename must also remove the old name")

	b = renameBatch("acme", "acme2")
	b.Saves = nil
	_, err = m.ApplyServerCommitWithReport(b)
	require.ErrorIs(t, err, storage.ErrInvariant, "a rename must save the new name")
}

// A token that already names the new name would silently gain the renamed
// server: the rename is refused.
func TestRename_RefusesTokenThatNamesTarget(t *testing.T) {
	m := newPurgeTestManager(t)
	seedRows(t, m, 1, "acme")
	purgetest.Seed(t, m, "acme")
	mintToken(t, m, "stale", "", "acme2")
	_, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
	require.ErrorIs(t, err, storage.ErrRenameTargetReferenced)
	purgetest.AssertSeeded(t, m, "acme")
}

// Moved scan evidence is re-bound to the new row's incarnation: the approval
// flow only counts a scan whose job carries the server's current incarnation,
// so evidence left on the old one would make a clean scan count for nothing.
func TestRename_RebindsScanEvidenceToNewIncarnation(t *testing.T) {
	m := newPurgeTestManager(t)
	seedRows(t, m, 1, "acme")
	purgetest.Seed(t, m, "acme")
	// A finished scan of an earlier incarnation of the name must not become
	// approval evidence of the renamed server.
	now := time.Now().UTC()
	for _, j := range []*scanner.ScanJob{
		{ID: "stale", ServerName: "acme", Status: scanner.ScanJobStatusCompleted, StartedAt: now, CompletedAt: now, Incarnation: 7},
	} {
		require.NoError(t, m.SaveScanJob(j))
		require.NoError(t, m.SaveScanReport(&scanner.ScanReport{ID: "report-" + j.ID, JobID: j.ID, ServerName: "acme", ScannedAt: now, Incarnation: j.Incarnation}))
	}

	_, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
	require.NoError(t, err)

	jobs, err := m.ListScanJobs("acme2")
	require.NoError(t, err)
	require.Len(t, jobs, 1, "only the finished scan of the current incarnation moves")
	assert.Equal(t, int64(2), jobs[0].Incarnation, "the job is bound to the new incarnation")
	reports, err := m.ListScanReports("acme2")
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, jobs[0].ID, reports[0].JobID)
	assert.Equal(t, int64(2), reports[0].Incarnation, "the report is bound to the new incarnation")
	for _, id := range []string{"stale"} {
		_, err := m.GetScanJob(id)
		assert.Error(t, err, "%s is purged with the old name", id)
	}
	left, err := m.ListScanReports("acme")
	require.NoError(t, err)
	assert.Empty(t, left)
}

// A rename waits for the server's running scan: the scan's worker writes under
// the old name, and purging the job would let an older verdict decide the
// next approval.
func TestRename_RefusedWhileScanRuns(t *testing.T) {
	m := newPurgeTestManager(t)
	seedRows(t, m, 1, "acme")
	purgetest.Seed(t, m, "acme")
	before := purgetest.Counts(t, m, "acme")
	require.NoError(t, m.SaveScanJob(&scanner.ScanJob{ID: "running", ServerName: "acme", Status: scanner.ScanJobStatusRunning, StartedAt: time.Now().UTC(), Incarnation: 1}))

	_, err := m.ApplyServerCommitWithReport(renameBatch("acme", "acme2"))
	require.ErrorIs(t, err, storage.ErrRenameScanInProgress)
	after := purgetest.Counts(t, m, "acme")
	after[purgetest.ScanJobs]--
	after[purgetest.ScanJobIndex]--
	assert.Equal(t, before, after, "a refused rename changes nothing")
}
