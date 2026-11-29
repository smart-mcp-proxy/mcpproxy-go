package server

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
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
		got, blocked, _ := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r", in)
		require.False(t, blocked)
		assert.Equal(t, "k "+awsKeyFixture, got.Contents[0].(mcp.TextResourceContents).Text)
	})

	t.Run("redact masks text and text blobs, leaves binary unchanged", func(t *testing.T) {
		p := newSanProxy(t, promptRedactCfg(), true)
		textBlob := blob("application/octet-stream", "raw "+awsKeyFixture) // mislabelled text
		binary := mcp.BlobResourceContents{URI: "x://c", MIMEType: "text/plain",
			Blob: base64.StdEncoding.EncodeToString([]byte{0xff, 0x00, 'A', 'K', 'I', 'A'})}
		in := resourceResult(mcp.TextResourceContents{URI: "x://a", Text: "key " + awsKeyFixture + " ok"}, textBlob, binary)
		got, blocked, _ := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r", in)
		require.False(t, blocked)
		assert.NotContains(t, got.Contents[0].(mcp.TextResourceContents).Text, awsKeyFixture)
		decoded, err := base64.StdEncoding.DecodeString(got.Contents[1].(mcp.BlobResourceContents).Blob)
		require.NoError(t, err)
		assert.NotContains(t, string(decoded), awsKeyFixture, "a text blob is redacted whatever its MIME type")
		assert.Equal(t, binary, got.Contents[2], "binary content is passed unchanged")
	})

	t.Run("block on critical text", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		got, blocked, _ := p.applyResourceResultSanitisation(context.Background(), "srv", "x://a", "r",
			resourceResult(mcp.TextResourceContents{URI: "x://a", Text: "leak " + awsKeyFixture}))
		assert.True(t, blocked)
		assert.Nil(t, got)
	})

	t.Run("block on critical textual blob", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		_, blocked, _ := p.applyResourceResultSanitisation(context.Background(), "srv", "x://b", "r",
			resourceResult(blob("application/json; charset=utf-8", `{"k":"`+awsKeyFixture+`"}`)))
		assert.True(t, blocked)
	})

	t.Run("mislabelled text blob is checked for block", func(t *testing.T) {
		p := newSanProxy(t, promptBlockCfg(), true)
		_, blocked, _ := p.applyResourceResultSanitisation(context.Background(), "srv", "x://b", "r",
			resourceResult(blob("image/png", awsKeyFixture)))
		assert.True(t, blocked)
	})

	t.Run("spotlight label is bounded and the output is capped", func(t *testing.T) {
		c := config.DefaultOutputSanitisationConfig()
		c.SpotlightUntrusted = true
		p := newSanProxy(t, c, false)
		long := "x://" + strings.Repeat("u", 4096)
		got, blocked, err := p.applyResourceResultSanitisation(context.Background(), "srv", long, "r",
			resourceResult(mcp.TextResourceContents{URI: long, Text: "hello"}))
		require.NoError(t, err)
		require.False(t, blocked)
		assert.Less(t, len(got.Contents[0].(mcp.TextResourceContents).Text), 1024,
			"the URI is not repeated whole in the fences")

		items := make([]mcp.ResourceContents, 0, 40000)
		for i := 0; i < 40000; i++ {
			items = append(items, mcp.TextResourceContents{URI: "x://a", Text: strings.Repeat("t", 400)})
		}
		_, _, err = p.applyResourceResultSanitisation(context.Background(), "srv", "x://"+strings.Repeat("u", 300), "r",
			resourceResult(items...))
		var tooLarge *core.ResourceTooLargeError
		require.ErrorAs(t, err, &tooLarge, "fences may not grow a result past the output cap")

		// One item full of guillemets: spotlight would escape each to seven
		// bytes, so the item is refused before the escaped text is built.
		_, _, err = p.applyResourceResultSanitisation(context.Background(), "srv", "x://g", "r",
			resourceResult(mcp.TextResourceContents{URI: "x://g", Text: strings.Repeat("«", 3<<20)}))
		require.ErrorAs(t, err, &tooLarge, "one expanding item may not pass the output cap")
	})

	t.Run("spotlightSize matches the fence", func(t *testing.T) {
		for _, txt := range []string{"a", "«x»", strings.Repeat("»", 10) + "\n"} {
			assert.Equal(t, len(security.SpotlightUntrusted(txt, "srv", "lab")), spotlightSize(txt, "srv", "lab"), txt)
		}
	})
}
