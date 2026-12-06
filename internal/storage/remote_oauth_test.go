package storage

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var remoteT0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func remoteGrantFor(id, client string) RemoteOAuthGrant {
	return RemoteOAuthGrant{
		GrantID: id, RegistrationID: "reg-1", Client: client, RedirectURI: "https://chatgpt.com/cb",
		Resource: "https://mcp.example.com/mcp/oauth/" + client, Issuer: "https://mcp.example.com",
		RefreshHash: "rh-" + id, AccessHash: "ah-" + id, AccessExpiresAt: remoteT0.Add(time.Hour),
		RefreshExpiresAt: remoteT0.Add(30 * 24 * time.Hour), AbsoluteExpiresAt: remoteT0.Add(90 * 24 * time.Hour),
		ApprovedAt: remoteT0,
	}
}

// FR-037: nothing remote touches the loopback state, and a database that
// never saw a remote write is unchanged by reads.
func TestRemoteOAuth_ReadsWriteNothing(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	before := dumpDB(t, m)
	c, err := m.GetRemoteOAuthClient("x")
	require.NoError(t, err)
	assert.Nil(t, c)
	list, err := m.ListRemoteOAuthGrants("")
	require.NoError(t, err)
	assert.Empty(t, list)
	_, err = m.AuthenticateRemoteOAuthAccess("nope", remoteT0)
	assert.ErrorIs(t, err, ErrOAuthGrantNotFound)
	live, err := m.ResetRemoteOAuthState()
	require.NoError(t, err)
	assert.Empty(t, live)
	assert.Equal(t, before, dumpDB(t, m))
}

// FR-020: remote and local client ids never collide, in either direction.
func TestRemoteOAuth_ClientNamespaceIsExclusive(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "chatgpt", Profile: "dot", CreatedAt: remoteT0}))
	assert.ErrorIs(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "chatgpt", Profile: "dot"}), ErrRemoteClientIDTaken)

	// An API key can never be minted for a remote client.
	_, err := m.MintClientCredentialWith("chatgpt", "mcp_cli_x", []byte("k"), ClientMintOptions{
		Mode: "locked", Pin: "dot", ExpiresAt: time.Now().Add(time.Hour)})
	assert.ErrorIs(t, err, ErrRemoteClientIDTaken)

	// A loopback browser login can never create or use a remote client.
	require.NoError(t, m.CreateOAuthRegistration(OAuthRegistration{ClientID: "regL", RedirectURIs: []string{"http://127.0.0.1/cb"}, CreatedAt: time.Now()}))
	_, err = m.CommitOAuthLogin(CommitLoginInput{
		Grant:  OAuthGrant{GrantID: "g1", RegistrationID: "regL", Client: "chatgpt", AccessHash: "a", RefreshHash: "r"},
		Client: "chatgpt", NewClient: true, Pin: "dot", Mode: "locked", ExpectedBindingRevision: OAuthBindingAbsent,
	})
	assert.ErrorIs(t, err, ErrOAuthClientExists)
	used, err := m.OAuthLoginEverUsed()
	require.NoError(t, err)
	assert.False(t, used)

	// A local client's id cannot become a remote client.
	_, err = m.MintClientCredentialWith("cursor", "mcp_cli_y", []byte("k"), ClientMintOptions{
		Mode: "locked", Pin: "dot", ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	assert.ErrorIs(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "cursor", Profile: "dot"}), ErrRemoteClientIDTaken)
}

func TestRemoteOAuth_GrantLifecycle(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "chatgpt", Profile: "dot", CreatedAt: remoteT0}))
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-1", RedirectURIs: []string{"https://chatgpt.com/cb"}, CreatedAt: remoteT0}))

	// The binding changed since approval: nothing stored.
	assert.ErrorIs(t, m.CommitRemoteOAuthGrant(remoteGrantFor("g1", "chatgpt"), "other"), ErrRemoteBindingChanged)
	require.NoError(t, m.CommitRemoteOAuthGrant(remoteGrantFor("g1", "chatgpt"), "dot"))

	g, err := m.AuthenticateRemoteOAuthAccess("ah-g1", remoteT0.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "chatgpt", g.Client)
	// The loopback index never sees a remote token.
	_, err = m.AuthenticateOAuthAccess("ah-g1", remoteT0.Add(time.Minute))
	assert.ErrorIs(t, err, ErrOAuthGrantNotFound)

	// Rotation: the old access hash stops working, the new one works.
	out, ng, err := m.RotateRemoteOAuthRefresh("g1", "rh-g1", "rh-2", "p", "ah-2", "d", remoteT0.Add(2*time.Minute), time.Hour, 30*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, RefreshRotated, out)
	assert.Equal(t, "ah-2", ng.AccessHash)
	_, err = m.AuthenticateRemoteOAuthAccess("ah-g1", remoteT0.Add(3*time.Minute))
	assert.ErrorIs(t, err, ErrOAuthGrantNotFound)
	_, err = m.AuthenticateRemoteOAuthAccess("ah-2", remoteT0.Add(3*time.Minute))
	require.NoError(t, err)

	// Replay of the old refresh secret revokes the grant.
	out, _, err = m.RotateRemoteOAuthRefresh("g1", "rh-g1", "rh-3", "p", "ah-3", "d", remoteT0.Add(4*time.Minute), time.Hour, 30*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, RefreshReplay, out)
	_, err = m.AuthenticateRemoteOAuthAccess("ah-2", remoteT0.Add(5*time.Minute))
	assert.ErrorIs(t, err, ErrOAuthGrantNotFound)

	used, err := m.OAuthLoginEverUsed()
	require.NoError(t, err)
	assert.False(t, used, "a remote grant never writes the loopback marker")
}

func TestRemoteOAuth_AbsoluteLifetimeCapsRefresh(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "c", Profile: "dot"}))
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-1", CreatedAt: remoteT0}))
	g := remoteGrantFor("g1", "c")
	g.AbsoluteExpiresAt = remoteT0.Add(2 * time.Hour)
	require.NoError(t, m.CommitRemoteOAuthGrant(g, "dot"))
	_, ng, err := m.RotateRemoteOAuthRefresh("g1", "rh-g1", "rh-2", "p", "ah-2", "d", remoteT0.Add(90*time.Minute), time.Hour, 30*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, g.AbsoluteExpiresAt, ng.RefreshExpiresAt)
	assert.Equal(t, g.AbsoluteExpiresAt, ng.AccessExpiresAt)
	out, _, err := m.RotateRemoteOAuthRefresh("g1", "rh-2", "rh-3", "p", "ah-3", "d", remoteT0.Add(3*time.Hour), time.Hour, 30*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, RefreshInvalid, out)
}

func TestRemoteOAuth_RegistrationPoolLRU(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "c", Profile: "dot"}))
	for i := range MaxUngrantedRemoteRegistrations {
		require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{
			ClientID: "reg-" + strconv.Itoa(i), CreatedAt: remoteT0.Add(time.Duration(i) * time.Second)}))
	}
	// reg-0 is used recently, reg-1 becomes the least recently used.
	require.NoError(t, m.TouchRemoteOAuthRegistration("reg-0", remoteT0.Add(time.Hour)))
	// A granted registration leaves the pool and is never dropped.
	require.NoError(t, m.CommitRemoteOAuthGrant(remoteGrantFor("g", "c"), "dot")) // reg-1 in remoteGrantFor
	// 49 ungranted now: one more fits, the next one evicts.
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-new", CreatedAt: remoteT0.Add(2 * time.Hour)}))
	r2, err := m.GetRemoteOAuthRegistration("reg-2")
	require.NoError(t, err)
	require.NotNil(t, r2)
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-newer", CreatedAt: remoteT0.Add(3 * time.Hour)}))
	for _, id := range []string{"reg-0", "reg-1", "reg-new", "reg-newer"} {
		r, err := m.GetRemoteOAuthRegistration(id)
		require.NoError(t, err)
		assert.NotNil(t, r, id)
	}
	gone, err := m.GetRemoteOAuthRegistration("reg-2")
	require.NoError(t, err)
	assert.Nil(t, gone, "the least recently used ungranted registration is dropped")
}

func TestRemoteOAuth_RenameDeleteReset(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "a", Profile: "dot"}))
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "b", Profile: "other"}))
	n, err := m.RenameRemoteOAuthClientsProfile("dot", "dot2", remoteT0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	a, _ := m.GetRemoteOAuthClient("a")
	assert.Equal(t, "dot2", a.Profile)

	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-1", CreatedAt: remoteT0}))
	require.NoError(t, m.CommitRemoteOAuthGrant(remoteGrantFor("g1", "a"), "dot2"))
	revoked, err := m.DeleteRemoteOAuthClient("a", remoteT0)
	require.NoError(t, err)
	require.Len(t, revoked, 1)
	_, err = m.GetRemoteOAuthGrant("g1")
	assert.True(t, errors.Is(err, ErrOAuthGrantNotFound))
	_, err = m.AuthenticateRemoteOAuthAccess("ah-g1", remoteT0)
	assert.ErrorIs(t, err, ErrOAuthGrantNotFound)
	// Its registration went back to the capped, ungranted pool.
	reg, err := m.GetRemoteOAuthRegistration("reg-1")
	require.NoError(t, err)
	require.NotNil(t, reg)
	assert.False(t, reg.Granted)

	before := dumpDB(t, m)
	_, err = m.ResetRemoteOAuthState()
	require.NoError(t, err)
	after := dumpDB(t, m)
	assert.NotEqual(t, before, after)
	for k := range after {
		for _, b := range RemoteOAuthBuckets {
			assert.NotContains(t, k, b)
		}
	}
}

func TestRemoteOAuth_RevokeWhere(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "a", Profile: "dot"}))
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-1", CreatedAt: remoteT0}))
	g1 := remoteGrantFor("g1", "a")
	g2 := remoteGrantFor("g2", "a")
	g2.Issuer = "https://new.example.com"
	require.NoError(t, m.CommitRemoteOAuthGrant(g1, "dot"))
	require.NoError(t, m.CommitRemoteOAuthGrant(g2, "dot"))
	hit, err := m.RevokeRemoteOAuthGrantsWhere(func(g RemoteOAuthGrant) bool { return g.Issuer != "https://new.example.com" }, RemoteRevokeOriginChanged, remoteT0)
	require.NoError(t, err)
	require.Len(t, hit, 1)
	assert.Equal(t, "g1", hit[0].GrantID)
	got, _ := m.GetRemoteOAuthGrant("g1")
	assert.True(t, got.Revoked)
	assert.Equal(t, RemoteRevokeOriginChanged, got.RevokeReason)
}

// Review round 2: a forgotten client's registration rejoins the pool within
// its cap.
func TestRemoteOAuth_ForgetKeepsPoolCap(t *testing.T) {
	m, cleanup := setupTestStorageForAgentTokens(t)
	defer cleanup()
	require.NoError(t, m.CreateRemoteOAuthClient(RemoteOAuthClient{ClientID: "c", Profile: "dot"}))
	require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{ClientID: "reg-1", CreatedAt: remoteT0}))
	require.NoError(t, m.CommitRemoteOAuthGrant(remoteGrantFor("g", "c"), "dot"))
	for i := range MaxUngrantedRemoteRegistrations {
		require.NoError(t, m.CreateRemoteOAuthRegistration(RemoteOAuthRegistration{
			ClientID: "pool-" + strconv.Itoa(i), CreatedAt: remoteT0.Add(time.Duration(i+1) * time.Second)}))
	}
	_, err := m.DeleteRemoteOAuthClient("c", remoteT0)
	require.NoError(t, err)
	n := 0
	for i := range MaxUngrantedRemoteRegistrations {
		if r, _ := m.GetRemoteOAuthRegistration("pool-" + strconv.Itoa(i)); r != nil {
			n++
		}
	}
	if r, _ := m.GetRemoteOAuthRegistration("reg-1"); r != nil {
		n++
	}
	assert.Equal(t, MaxUngrantedRemoteRegistrations, n)
}
