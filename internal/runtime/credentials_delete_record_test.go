package runtime

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 133 T067: a permanent delete wrote its token.delete audit line but no
// activity row, so the line's request_id had nothing to join.

func TestCredentialsService_DeleteToken_WritesRecord(t *testing.T) {
	h := newCredHarness(t)
	issued := issueRESTToken(t, h, "ci-bot")
	before := len(h.changes())

	actor := Actor{Kind: "api_key", Surface: profile.SurfaceCLI}
	_, err := h.cs.DeleteToken(context.Background(), actor, "ci-bot")
	require.NoError(t, err)

	ch := h.changes()
	require.Len(t, ch, before+1)
	row := ch[before]
	// Not "delete": that kind says a profile was deleted.
	assert.Equal(t, "credential_delete", row["change"])
	assert.Equal(t, "ci-bot", row["token_name"])
	assert.Equal(t, "", row["client_id"])
	assert.Equal(t, "api_key", row["actor_kind"])
	assert.Equal(t, "cli", row["surface"])
	diff, _ := row["diff"].(map[string]interface{})
	require.NotNil(t, diff)
	assert.Equal(t, CredentialKindToken, diff["credential_kind"])
	assert.Equal(t, issued.View.TokenPrefix, diff["token_prefix"])
	assert.Equal(t, issued.View.State, diff["state"], "a live token was cut off")
	assert.NotContains(t, fmt.Sprint(row), issued.Secret)

	// A second delete finds nothing and writes nothing.
	_, err = h.cs.DeleteToken(context.Background(), actor, "ci-bot")
	require.Error(t, err)
	assert.Len(t, h.changes(), before+1)
}

func TestCredentialsService_DeleteToken_RevokedAndClientRecords(t *testing.T) {
	h := newCredHarness(t)
	ctx := context.Background()
	issueRESTToken(t, h, "old-bot")
	_, err := h.cs.Revoke(ctx, h.actor(), CredentialRef{Token: "old-bot"}, false)
	require.NoError(t, err)
	_, err = h.cs.DeleteToken(ctx, h.actor(), "old-bot")
	require.NoError(t, err)
	ch := h.changes()
	row := ch[len(ch)-1]
	assert.Equal(t, "credential_delete", row["change"])
	assert.Equal(t, "revoked", row["diff"].(map[string]interface{})["state"], "the token had stopped working before")

	_, err = h.cs.IssueClient(ctx, mcpActor(), mcpClientReq("my-worker", "ro", "1h"))
	require.NoError(t, err)
	_, err = h.cs.DeleteToken(ctx, h.actor(), auth.ClientTokenName("my-worker"))
	require.NoError(t, err)
	ch = h.changes()
	row = ch[len(ch)-1]
	assert.Equal(t, "credential_delete", row["change"])
	assert.Equal(t, "my-worker", row["client_id"])
	assert.Equal(t, "ro", row["profile"], "the row keeps the profile the key was pinned to")
	assert.Equal(t, CredentialKindClient, row["diff"].(map[string]interface{})["credential_kind"])
}
