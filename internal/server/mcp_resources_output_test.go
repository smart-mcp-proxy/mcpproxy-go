package server

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func resourceResult(items ...mcp.ResourceContents) *mcp.ReadResourceResult {
	return &mcp.ReadResourceResult{Contents: items}
}

// Spec 139 FR-019/020: resource content goes through the output policy as
// untrusted upstream output.
func TestApplyResourceResultSanitisation(t *testing.T) {
	blob := func(mime, s string) mcp.BlobResourceContents {
		return mcp.BlobResourceContents{URI: "x://b", MIMEType: mime, Blob: base64.StdEncoding.EncodeToString([]byte(s))}
	}

	t.Run("default config is inert", func(t *testing.T) {
		p := newSanProxy(t, config.DefaultOutputSanitisationConfig(), false)
		in := resourceResult(mcp.TextResourceContents{URI: "x://a", Text: "k " + awsKeyFixture})
		got, blocked := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r", in)
		require.False(t, blocked)
		assert.Equal(t, "k "+awsKeyFixture, got.Contents[0].(mcp.TextResourceContents).Text)
	})

	t.Run("redact masks text and text blobs, leaves binary unchanged", func(t *testing.T) {
		p := newSanProxy(t, promptRedactCfg(), true)
		textBlob := blob("application/octet-stream", "raw "+awsKeyFixture) // mislabelled text
		binary := mcp.BlobResourceContents{URI: "x://c", MIMEType: "text/plain",
			Blob: base64.StdEncoding.EncodeToString([]byte{0xff, 0x00, 'A', 'K', 'I', 'A'})}
		in := resourceResult(mcp.TextResourceContents{URI: "x://a", Text: "key " + awsKeyFixture + " ok"}, textBlob, binary)
		got, blocked := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r", in)
		require.False(t, blocked)
		assert.NotContains(t, got.Contents[0].(mcp.TextResourceContents).Text, awsKeyFixture)
		decoded, err := base64.StdEncoding.DecodeString(got.Contents[1].(mcp.BlobResourceContents).Blob)
		require.NoError(t, err)
		assert.NotContains(t, string(decoded), awsKeyFixture, "a text blob is redacted whatever its MIME type")
		assert.Equal(t, binary, got.Contents[2], "binary content is passed unchanged")
	})

	t.Run("block on critical text", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		got, blocked := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r",
			resourceResult(mcp.TextResourceContents{URI: "x://a", Text: "leak " + awsKeyFixture}))
		assert.True(t, blocked)
		assert.Nil(t, got)
	})

	t.Run("block on critical textual blob", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		_, blocked := p.applyResourceResultSanitisation(context.Background(), "srv", "x://b", "r",
			resourceResult(blob("application/json; charset=utf-8", `{"k":"`+awsKeyFixture+`"}`)))
		assert.True(t, blocked)
	})

	t.Run("mislabelled text blob is checked for block", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		_, blocked := p.applyResourceResultSanitisation(context.Background(), "srv", "x://b", "r",
			resourceResult(blob("image/png", awsKeyFixture)))
		assert.True(t, blocked)
	})
}
