package server

import (
	"context"
	"encoding/base64"
	"strings"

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
	for i, c := range result.Contents {
		item, ok := c.(mcp.TextResourceContents)
		if !ok {
			continue // blobs are passed unchanged (FR-020)
		}
		txt, n := p.sanitiseTextValue(item.Text, d, stripSet, redactedCats, strippedClasses)
		redactedCount += n
		if d.spotlight {
			txt = security.SpotlightUntrusted(txt, server, uri)
		}
		item.Text = txt
		result.Contents[i] = item
	}
	if redactedCount > 0 || len(strippedClasses) > 0 {
		action, reason := summariseSanitisation(redactedCount, redactedCats, strippedClasses)
		p.emitActivityPolicyDecision(ctx, server, uri, sessionID, requestID,
			action, reason, telemetry.BlockReasonOutputSanitisation)
	}
	return result, false
}

// resourceTextForPolicy joins every text item and every decodable textual
// blob of a read, for the block decision.
func resourceTextForPolicy(r *mcp.ReadResourceResult) string {
	var parts []string
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		case mcp.BlobResourceContents:
			if !isTextualMIME(item.MIMEType) {
				continue
			}
			if b, err := base64.StdEncoding.DecodeString(item.Blob); err == nil && len(b) > 0 {
				parts = append(parts, string(b))
			}
		}
	}
	return strings.Join(parts, "\n")
}

// isTextualMIME reports MIME types whose blob is text: text/*, JSON and XML
// (including +json / +xml suffixes). Parameters are ignored.
func isTextualMIME(mime string) bool {
	m := strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(m, ';'); i >= 0 {
		m = strings.TrimSpace(m[:i])
	}
	switch {
	case strings.HasPrefix(m, "text/"):
		return true
	case m == "application/json", m == "application/xml":
		return true
	case strings.HasSuffix(m, "+json"), strings.HasSuffix(m, "+xml"):
		return true
	}
	return false
}
