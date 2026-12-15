package server

import (
	"encoding/json"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 149 T055: while a policy is in force the `profiles` tool's writes are
// classified; a widening one returns a proposal and changes nothing, a
// narrowing one applies (FR-032).

func TestProfilesTool_WideningCreateBecomesProposal(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	base := f.head()
	out, isErr, text := f.call(apiKeyCtx(), map[string]any{"operation": "create", "name": "new-one", "servers": []any{"alpha"}})
	require.False(t, isErr, text)
	require.NotEmpty(t, out["proposal"], text)
	assert.Equal(t, base, f.head())
	assert.Nil(t, f.profileByName("new-one"), "nothing changed")
}

func TestProfilesTool_WideningUpdateBecomesProposal(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	before := *f.profileByName("work-readonly")
	base := f.head()
	args := map[string]any{"operation": "update", "name": "work-readonly", "servers": []any{"alpha", "beta", "gamma"}}
	out, isErr, text := f.call(apiKeyCtx(), args)
	require.False(t, isErr, text)
	require.NotEmpty(t, out["proposal"], text)
	assert.Equal(t, base, f.head())
	assert.Equal(t, before.Servers, f.profileByName("work-readonly").Servers)
}

func TestProfilesTool_NarrowingUpdateApplies(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	cur := f.profileByName("work-full")
	require.NotNil(t, cur)
	require.NotEmpty(t, cur.Servers)
	base := f.head()
	// update is a full replace: send the profile as it is, one server fewer.
	raw, err := json.Marshal(cur)
	require.NoError(t, err)
	args := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &args))
	args["operation"], args["servers"] = "update", []any{cur.Servers[0]}
	out, isErr, text := f.call(apiKeyCtx(), args)
	require.False(t, isErr, text)
	assert.Nil(t, out["proposal"], text)
	assert.Equal(t, base+1, f.head())
	assert.Equal(t, []string{cur.Servers[0]}, f.profileByName("work-full").Servers)
}

func TestProfilesTool_AssignBecomesProposal(t *testing.T) {
	if !clientsEdition {
		t.Skip("the server edition has no client credentials to assign")
	}
	f := newPolicyToolFixture(t, nil)
	f.mintClient("cursor", "", auth.ProfileModeSwitchable) // on All servers
	base := f.head()

	// An unknown client is refused, as Spec 108 refuses it.
	_, isErr, text := f.call(apiKeyCtx(), map[string]any{"operation": "assign", "client": "no-such-client", "profile": "work-full"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "no_client_credential")

	out, isErr, text := f.call(apiKeyCtx(), map[string]any{"operation": "assign", "client": "cursor", "profile": "work-full"})
	require.False(t, isErr, text)
	require.NotEmpty(t, out["proposal"], text)
	assert.Equal(t, base, f.head())
	// The unbound client keeps the mode its record holds.
	stored, err := f.rt.StorageManager().GetPolicyProposal(out["proposal"].(string))
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Contains(t, string(stored.Document), "switchable")

	// Bulk from "All servers" proposes the move of every unbound client.
	out, isErr, text = f.call(apiKeyCtx(), map[string]any{"operation": "assign", "from_profile": "", "to_profile": "work-full"})
	require.False(t, isErr, text)
	require.NotEmpty(t, out["proposal"], text)
	assert.Equal(t, base, f.head())
}
