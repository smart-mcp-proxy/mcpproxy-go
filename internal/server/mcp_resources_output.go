package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// applyResourceResultSanitisation is the output policy for one resource read
// (Spec 139 FR-019/020), the resource analogue of
// applyPromptResultSanitisation: resource content is untrusted upstream
// output. Block is decided over every text item and every blob whose MIME
// type is textual (decoded); redact, strip and spotlight rewrite text items
// only, and blobs pass unchanged.
//
// Returns (result, blocked). On block it records the policy decision and
// returns (nil, true).
func (p *MCPProxyServer) applyResourceResultSanitisation(
	ctx context.Context, server, uri, requestID string, result *mcp.ReadResourceResult,
) (*mcp.ReadResourceResult, bool) {
	if result == nil {
		return result, false
	}
	var cfg *config.OutputSanitisationConfig
	if live := p.currentConfig(); live != nil {
		cfg = live.OutputSanitisation
	}
	if cfg == nil {
		cfg = config.DefaultOutputSanitisationConfig()
	}
	if !cfg.IsBlock() && !cfg.IsRedact() && !cfg.IsStripEnabled() && !cfg.IsSpotlightEnabled() {
		return result, false
	}

	criticalDetected := false
	if cfg.IsBlock() && p.sanitisationDetector != nil {
		criticalDetected = hasCriticalDetection(p.sanitisationDetector, resourceTextForPolicy(result))
	}
	d := evaluateOutputSanitisation(cfg, contracts.ContentTrustUntrusted, criticalDetected)

	sessionID := ""
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}
	if d.block {
		p.emitActivityPolicyDecision(ctx, server, uri, sessionID, requestID,
			"blocked", d.reason, telemetry.BlockReasonOutputSanitisation)
		return nil, true
	}
	if !d.redact && !d.strip && !d.spotlight {
		return result, false
	}

	redactedCount := 0
	redactedCats := map[string]struct{}{}
	strippedClasses := map[string]struct{}{}
	stripSet := cfg.EnabledStripClasses()
	apply := func(txt string) string {
		txt, n := p.sanitiseTextValue(txt, d, stripSet, redactedCats, strippedClasses)
		redactedCount += n
		if d.spotlight {
			txt = security.SpotlightUntrusted(txt, server, uri)
		}
		return txt
	}
	for i, c := range result.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			item.Text = apply(item.Text)
			result.Contents[i] = item
		case mcp.BlobResourceContents:
			// A blob that is text (whatever its declared MIME type) is
			// rewritten like text and encoded again; binary passes unchanged.
			if txt, ok := blobText(item); ok {
				item.Blob = base64.StdEncoding.EncodeToString([]byte(apply(txt)))
				result.Contents[i] = item
			}
		}
	}
	if redactedCount > 0 || len(strippedClasses) > 0 {
		action, reason := summariseSanitisation(redactedCount, redactedCats, strippedClasses)
		p.emitActivityPolicyDecision(ctx, server, uri, sessionID, requestID,
			action, reason, telemetry.BlockReasonOutputSanitisation)
	}
	return result, false
}

// resourceTextForPolicy joins every text item and every blob that is text
// (blobText), for the block decision.
func resourceTextForPolicy(r *mcp.ReadResourceResult) string {
	var parts []string
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		case mcp.BlobResourceContents:
			if txt, ok := blobText(item); ok && txt != "" {
				parts = append(parts, txt)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// blobText decodes a blob and reports whether it is text: valid UTF-8 with no
// NUL byte. The declared MIME type is not trusted either way, so a secret
// cannot slip through by being labelled image/png, and binary content
// labelled text/plain is not rewritten into something else.
func blobText(b mcp.BlobResourceContents) (string, bool) {
	raw, err := base64.StdEncoding.DecodeString(b.Blob)
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	return string(raw), true
}
