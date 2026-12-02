package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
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

func (p *MCPProxyServer) resourceSecretDetector(live *config.Config) *security.Detector {
	c := &p.resourceAgg.detector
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
func resourceScanLimit(live *config.Config) int {
	var detection *config.SensitiveDataDetectionConfig
	if live != nil {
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
// Returns (result, blocked, err). On block it records the policy decision (as
// the companion of the resource_read row, so work-session counters do not
// count the read) and returns (nil, true, nil). A rewrite that would grow the
// result past maxResourceOutputBytes is refused with a
// *core.ResourceTooLargeError before the larger result is built further.
//
// The final result is measured whatever the policy did: every item's
// namespaced address, MIME type and text or encoded blob counts, so a result
// of many small items cannot grow past the limit through the address prefix
// alone, even when no rewrite applies.
func (p *MCPProxyServer) applyResourceResultSanitisation(
	ctx context.Context, server, uri, requestID string, result *mcp.ReadResourceResult,
) (*mcp.ReadResourceResult, bool, error) {
	return p.applyResourceResultSanitisationDeferred(ctx, server, uri, requestID, result, func(emit func()) { emit() })
}

// applyResourceResultSanitisationDeferred is applyResourceResultSanitisation
// with the policy's companion decision rows handed to record instead of
// emitted: the read path emits them only once its last reach check passed, so
// a caller who lost reach while the policy ran leaves no policy row either.
func (p *MCPProxyServer) applyResourceResultSanitisationDeferred(
	ctx context.Context, server, uri, requestID string, result *mcp.ReadResourceResult, record func(func()),
) (*mcp.ReadResourceResult, bool, error) {
	out, blocked, err := p.sanitiseResourceResult(ctx, server, uri, requestID, result, record)
	if err != nil || blocked || out == nil {
		return out, blocked, err
	}
	if resourceOutputSize(server, out) > maxResourceOutputBytes {
		return nil, false, &core.ResourceTooLargeError{URI: uri, Limit: maxResourceOutputBytes}
	}
	return out, false, nil
}

// resourceOutputSize is the size of the result as it will be answered.
func resourceOutputSize(server string, result *mcp.ReadResourceResult) int {
	total := 0
	for _, c := range result.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			total += len(item.Text) + len(item.MIMEType) + len(resourceaddr.Encode(server, item.URI))
		case mcp.BlobResourceContents:
			total += len(item.Blob) + len(item.MIMEType) + len(resourceaddr.Encode(server, item.URI))
		}
	}
	return total
}

func (p *MCPProxyServer) sanitiseResourceResult(
	ctx context.Context, server, uri, requestID string, result *mcp.ReadResourceResult, record func(func()),
) (*mcp.ReadResourceResult, bool, error) {
	if result == nil {
		return result, false, nil
	}
	// One configuration snapshot decides the whole read: policy, detector
	// and scan limit, so a reload landing meanwhile cannot pair a new limit
	// with a detector built for the old one.
	live := p.currentConfig()
	var cfg *config.OutputSanitisationConfig
	if live != nil {
		cfg = live.OutputSanitisation
	}
	if cfg == nil {
		cfg = config.DefaultOutputSanitisationConfig()
	}
	if !cfg.IsBlock() && !cfg.IsRedact() && !cfg.IsStripEnabled() && !cfg.IsSpotlightEnabled() {
		return result, false, nil
	}

	var detector *security.Detector
	if cfg.IsBlock() || cfg.IsRedact() {
		detector = p.resourceSecretDetector(live)
	}

	sessionID := ""
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}
	emit := func(decision, reason string) {
		record(func() {
			p.emitActivityCompanionDecision(ctx, server, auditPlainResourceURI(uri), sessionID, requestID,
				decision, reason, telemetry.BlockReasonOutputSanitisation)
		})
	}

	criticalDetected := false
	if cfg.IsBlock() && detector != nil {
		texts := resourceTexts(result)
		total := 0
		for _, txt := range texts {
			total += len(txt)
		}
		if total > resourceScanLimit(live) {
			// The detector would stop at its limit and the rest would pass
			// unchecked: refuse instead.
			emit("blocked", resourceUncheckableReason)
			return nil, true, nil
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
		emit("blocked", d.reason)
		return nil, true, nil
	}
	if !d.redact && !d.strip && !d.spotlight {
		return result, false, nil
	}

	redactedCount := 0
	redactedCats := map[string]struct{}{}
	strippedClasses := map[string]struct{}{}
	stripSet := cfg.EnabledStripClasses()
	// The label is built from the scrubbed address: the fence goes around
	// redacted text, so a signed URL's credential must not come back in it.
	label := spotlightLabel(auditPlainResourceURI(uri), maxSpotlightLabelBytes)
	labelServer := spotlightLabel(server, skillServerMax)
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
		return txt
	}
	// The output is measured as it is built: spotlight adds a fence per item
	// and escapes every guillemet, so a result of many small items, or one
	// item full of guillemets, could otherwise grow far past the response
	// limit it was read under. The size spotlight will produce is computed
	// before it runs, so an oversized item is refused without being built.
	// Item addresses count at their namespaced length and MIME types as
	// sent; JSON escaping is not counted.
	total := 0
	over := func(n int) bool { return total+n > maxResourceOutputBytes }
	tooLarge := &core.ResourceTooLargeError{URI: uri, Limit: maxResourceOutputBytes}
	rewrite := func(txt string) (string, bool) {
		txt = apply(txt)
		if d.spotlight {
			if over(spotlightSize(txt, labelServer, label)) {
				return "", false
			}
			txt = security.SpotlightUntrusted(txt, labelServer, label)
		}
		return txt, true
	}
	for i, c := range result.Contents {
		switch item := c.(type) {
		case mcp.TextResourceContents:
			txt, ok := rewrite(item.Text)
			if !ok {
				return nil, false, tooLarge
			}
			item.Text = txt
			result.Contents[i] = item
			total += len(item.Text) + len(item.MIMEType) + len(resourceaddr.Encode(server, item.URI))
		case mcp.BlobResourceContents:
			if raw, ok := blobText(item); ok {
				txt, ok := rewrite(raw)
				if !ok || over(base64.StdEncoding.EncodedLen(len(txt))) {
					return nil, false, tooLarge
				}
				item.Blob = base64.StdEncoding.EncodeToString([]byte(txt))
				result.Contents[i] = item
			}
			total += len(item.Blob) + len(item.MIMEType) + len(resourceaddr.Encode(server, item.URI))
		}
		if total > maxResourceOutputBytes {
			return nil, false, tooLarge
		}
	}
	if redactedCount > 0 || len(strippedClasses) > 0 {
		action, reason := summariseSanitisation(redactedCount, redactedCats, strippedClasses)
		emit(action, reason)
	}
	return result, false, nil
}

// spotlightSize is the length security.SpotlightUntrusted(txt, server, label)
// returns, computed without building it.
func spotlightSize(txt, server, label string) int {
	if txt == "" {
		return 0
	}
	n := len(txt) + 5*(strings.Count(txt, "«")+strings.Count(txt, "»"))
	return n + len("«untrusted:/»\n") + len("\n«/untrusted:/»") + 2*(len(server)+len(label))
}

// maxResourceOutputBytes bounds a result after the output policy rewrote it:
// twice the upstream response limit, room for the fences of any reasonable
// result.
const maxResourceOutputBytes = 2 * core.MaxResourceResponseBytes

// maxSpotlightLabelBytes bounds the provenance label spotlight repeats in
// both fences of every item (the escaped, one-line form of the skills path,
// spotlightLabel).
const maxSpotlightLabelBytes = 200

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
