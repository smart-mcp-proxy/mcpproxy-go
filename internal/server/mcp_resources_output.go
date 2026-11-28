package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"sync"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// resourceDetectorCache holds the secret detector resource reads use. It is
// built from the LIVE detection settings, so a policy switched to block or
// redact after start works at once, and rebuilt whenever the live
// configuration snapshot changes.
type resourceDetectorCache struct {
	mu       sync.Mutex
	cfg      *config.Config
	detector *security.Detector
}

func (p *MCPProxyServer) resourceSecretDetector() *security.Detector {
	c := &p.resourceAgg.detector
	live := p.currentConfig()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.detector != nil && c.cfg == live {
		return c.detector
	}
	var detection *config.SensitiveDataDetectionConfig
	if live != nil {
		detection = live.SensitiveDataDetection
	}
	c.cfg, c.detector = live, security.NewDetector(detection)
	return c.detector
}

// resourceScanLimit is how many bytes of text the block decision can check:
// the detector's own payload limit (max_payload_size_kb, 1 MiB by default).
// Scanning costs seconds per MiB, so the limit is not raised for resources;
// text beyond it is refused under a blocking policy instead (fail closed).
func (p *MCPProxyServer) resourceScanLimit() int {
	var detection *config.SensitiveDataDetectionConfig
	if live := p.currentConfig(); live != nil {
		detection = live.SensitiveDataDetection
	}
	return detection.GetMaxPayloadSize()
}

// resourceUncheckableReason is the block reason for text too large to check.
const resourceUncheckableReason = "resource text larger than the sensitive-data scan limit cannot be checked under a blocking output policy"

// applyResourceResultSanitisation is the output policy for one resource read
// (Spec 139 FR-019/020), the resource analogue of
// applyPromptResultSanitisation: resource content is untrusted upstream
// output. Text items and blobs that are text (blobText, whatever MIME type
// they declare) are checked for a block decision one item at a time, and are
// redacted, stripped and spotlighted; rewritten text blobs are encoded again.
// Binary blobs pass unchanged.
//
// Returns (result, blocked). On block it records the policy decision (as the
// companion of the resource_read row, so work-session counters do not count
// the read) and returns (nil, true).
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

	var detector *security.Detector
	if cfg.IsBlock() || cfg.IsRedact() {
		detector = p.resourceSecretDetector()
	}

	sessionID := ""
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}

	criticalDetected := false
	if cfg.IsBlock() && detector != nil {
		texts := resourceTexts(result)
		total := 0
		for _, txt := range texts {
			total += len(txt)
		}
		if total > p.resourceScanLimit() {
			// The detector would stop at its limit and the rest would pass
			// unchecked: refuse instead.
			p.emitActivityCompanionDecision(ctx, server, uri, sessionID, requestID,
				"blocked", resourceUncheckableReason, telemetry.BlockReasonOutputSanitisation)
			return nil, true
		}
		for _, txt := range texts {
			if hasCriticalDetection(detector, txt) {
				criticalDetected = true
				break
			}
		}
	}
	d := evaluateOutputSanitisation(cfg, contracts.ContentTrustUntrusted, criticalDetected)

	if d.block {
		p.emitActivityCompanionDecision(ctx, server, uri, sessionID, requestID,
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
		if d.redact && detector != nil {
			if redacted, dets := detector.Redact(txt); len(dets) > 0 {
				txt = redacted
				redactedCount += len(dets)
				for _, det := range dets {
					redactedCats[det.Category] = struct{}{}
				}
			}
		}
		if d.strip {
			stripped, classes := security.StripControlSequences(txt, stripSet)
			txt = stripped
			for _, cl := range classes {
				strippedClasses[cl] = struct{}{}
			}
		}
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
			if txt, ok := blobText(item); ok {
				item.Blob = base64.StdEncoding.EncodeToString([]byte(apply(txt)))
				result.Contents[i] = item
			}
		}
	}
	if redactedCount > 0 || len(strippedClasses) > 0 {
		action, reason := summariseSanitisation(redactedCount, redactedCats, strippedClasses)
		p.emitActivityCompanionDecision(ctx, server, uri, sessionID, requestID,
			action, reason, telemetry.BlockReasonOutputSanitisation)
	}
	return result, false
}

// resourceTexts returns the text of every text item and every blob that is
// text, one entry per item.
func resourceTexts(r *mcp.ReadResourceResult) []string {
	var out []string
	for _, c := range r.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			if item.Text != "" {
				out = append(out, item.Text)
			}
		case mcp.BlobResourceContents:
			if txt, ok := blobText(item); ok {
				out = append(out, txt)
			}
		}
	}
	return out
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
