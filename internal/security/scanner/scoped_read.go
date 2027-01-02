package scanner

import (
	"encoding/json"
	"maps"
	"strings"
)

// Tool titles and scanners (Spec 137 FR-020a). A title that was never approved
// must not reach a caller that is not an administrator, so scanners are given
// tool definitions without titles, and output of a scanner that may have read
// one elsewhere (a source tree, an earlier version's input) is shown to such a
// caller as counts and fixed severities only. The decision is made per scanner
// output, never per job, and an output without the mark counts as unmarked.

// WithheldScannerError replaces scanner error text a scoped caller may not
// read.
const WithheldScannerError = "scanner_failed"

// titleFreeToolDefinitions returns tools without the two titles of a tool. The
// input is not modified and the result is never nil. Titles inside a schema
// are contract text and stay.
func titleFreeToolDefinitions(tools []map[string]interface{}) []map[string]interface{} {
	out := make([]map[string]interface{}, len(tools))
	for i, tool := range tools {
		out[i] = withoutTitleKey(tool)
		for k, v := range out[i] {
			if strings.EqualFold(k, "annotations") && v != nil {
				out[i][k] = titleFreeAnnotations(v)
			}
		}
	}
	return out
}

func titleFreeAnnotations(v interface{}) interface{} {
	m, ok := v.(map[string]interface{})
	if !ok {
		// A typed annotation set: take its wire shape.
		raw, err := json.Marshal(v)
		if err != nil || json.Unmarshal(raw, &m) != nil {
			return nil
		}
	}
	return withoutTitleKey(m)
}

func withoutTitleKey(m map[string]interface{}) map[string]interface{} {
	out := maps.Clone(m)
	if out == nil {
		return map[string]interface{}{}
	}
	maps.DeleteFunc(out, func(k string, _ interface{}) bool { return isTitleKey(k) })
	return out
}

// isTitleKey ignores case, as the JSON decoders that read the definitions do.
func isTitleKey(k string) bool { return strings.EqualFold(k, "title") }

// definitionsTitleFree reports whether neither the exported definitions nor
// the peer definitions of a scan hold a tool title.
func definitionsTitleFree(data []byte, peers map[string][]map[string]interface{}) bool {
	var doc struct {
		Tools []map[string]interface{} `json:"tools"`
	}
	if json.Unmarshal(data, &doc) != nil || !toolsTitleFree(doc.Tools) {
		return false
	}
	for _, tools := range peers {
		if !toolsTitleFree(tools) {
			return false
		}
	}
	return true
}

func toolsTitleFree(tools []map[string]interface{}) bool {
	for _, tool := range tools {
		for k, v := range tool {
			if isTitleKey(k) {
				return false
			}
			if !strings.EqualFold(k, "annotations") || v == nil {
				continue
			}
			annotations, ok := v.(map[string]interface{})
			if !ok {
				return false // not a shape this can check
			}
			for ak := range annotations {
				if isTitleKey(ak) {
					return false
				}
			}
		}
	}
	return true
}

// bucketSeverity maps a severity, which may be scanner-provided text, to the
// fixed set. An unknown one is info.
func bucketSeverity(severity string) string {
	switch s := strings.ToLower(strings.TrimSpace(severity)); s {
	case SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow:
		return s
	default:
		return SeverityInfo
	}
}

func bucketSeverityCounts(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for severity, n := range counts {
		out[bucketSeverity(severity)] += n
	}
	return out
}

// oneOf returns v when it is one of the allowed values, else "".
func oneOf(v string, allowed ...string) string {
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	return ""
}

// reportsForScopedReader projects each report by its own mark. It must run
// before the reports are merged. The input is not modified.
func reportsForScopedReader(reports []*ScanReport) []*ScanReport {
	out := make([]*ScanReport, len(reports))
	for i, r := range reports {
		if r == nil || r.InputTitleFree {
			out[i] = r
			continue
		}
		c := *r
		c.SarifRaw = nil
		c.Findings = make([]ScanFinding, len(r.Findings))
		for j, f := range r.Findings {
			ClassifyThreat(&f) // from its text, before the text goes
			c.Findings[j] = ScanFinding{
				Severity:      bucketSeverity(f.Severity),
				ThreatLevel:   oneOf(f.ThreatLevel, ThreatLevelDangerous, ThreatLevelWarning, ThreatLevelInfo),
				Tier:          oneOf(f.Tier, TierHard, TierSoft),
				Scanner:       r.ScannerID,
				ScanPass:      f.ScanPass,
				Informational: f.Informational,
				withheld:      true,
			}
		}
		out[i] = &c
	}
	return out
}

// withholdJobText projects the parts of a report that come from its job. The
// findings were projected before the merge.
func (r *AggregatedReport) withholdJobText() {
	r.ScanContext = r.ScanContext.forScopedReader()
	r.ScannerStatuses = statusesForScopedReader(r.ScannerStatuses)
	r.DeepScan = r.DeepScan.forScopedReader()
}

// ForScopedReader returns the job as a caller that is not an administrator may
// read it. The job is not modified.
func (j *ScanJob) ForScopedReader() *ScanJob {
	if j == nil {
		return nil
	}
	c := *j
	c.Error = withheldError(j.Error, false)
	c.ScannerStatuses = statusesForScopedReader(j.ScannerStatuses)
	c.ScanContext = j.ScanContext.forScopedReader()
	return &c
}

func (j *ScanJob) scannerInputTitleFree(scannerID string) bool {
	for _, st := range j.ScannerStatuses {
		if st.ScannerID == scannerID {
			return st.InputTitleFree
		}
	}
	return false
}

func statusesForScopedReader(statuses []ScannerJobStatus) []ScannerJobStatus {
	if statuses == nil {
		return nil
	}
	out := make([]ScannerJobStatus, len(statuses))
	for i, st := range statuses {
		if !st.InputTitleFree {
			st.Error = withheldError(st.Error, false)
			st.Stdout, st.Stderr = "", ""
		}
		out[i] = st
	}
	return out
}

// forScopedReader is an allow-list: paths, file and tool names are text the
// upstream controls.
func (c *ScanContext) forScopedReader() *ScanContext {
	if c == nil {
		return nil
	}
	return &ScanContext{
		SourceMethod:    c.SourceMethod,
		SourceMayDiffer: c.SourceMayDiffer,
		DockerIsolation: c.DockerIsolation,
		ServerProtocol:  c.ServerProtocol,
		ToolsExported:   c.ToolsExported,
		ToolsExportedAt: c.ToolsExportedAt,
		TotalFiles:      c.TotalFiles,
		TotalSizeBytes:  c.TotalSizeBytes,
	}
}

func (s *ScanSummary) forScopedReader() *ScanSummary {
	if s == nil || s.DeepScan == nil {
		return s
	}
	c := *s
	c.DeepScan = s.DeepScan.forScopedReader()
	return &c
}

// forScopedReader withholds every reason: only external scanners are listed,
// and their output is never marked.
func (d *DeepScanDescriptor) forScopedReader() *DeepScanDescriptor {
	if d == nil || len(d.ScannersFailed) == 0 {
		return d
	}
	c := *d
	c.ScannersFailed = make([]DeepScanScannerFailure, len(d.ScannersFailed))
	for i, f := range d.ScannersFailed {
		c.ScannersFailed[i] = DeepScanScannerFailure{ID: f.ID, Reason: withheldError(f.Reason, false)}
	}
	return &c
}

func withheldError(text string, inputTitleFree bool) string {
	if text == "" || inputTitleFree {
		return text
	}
	return WithheldScannerError
}

// ScanOutcomeForScopedReader projects a published scan outcome, whatever
// version wrote it: the metadata of a security_scan activity row (or the
// payload of the live event) and its error text. metadata is not modified.
func ScanOutcomeForScopedReader(metadata map[string]interface{}, errText string) (map[string]interface{}, string) {
	titleFree, _ := metadata["input_title_free"].(bool)
	errText = withheldError(errText, titleFree)
	raw := metadata["findings_summary"]
	if m, ok := raw.(map[string]int); raw == nil || (ok && m == nil) {
		return metadata, errText // no rollup, which is not an empty one
	}
	out := maps.Clone(metadata)
	counts := map[string]int{}
	switch m := raw.(type) {
	case map[string]int:
		counts = m
	case map[string]interface{}:
		for k, v := range m {
			switch n := v.(type) {
			case int:
				counts[k] = n
			case float64:
				counts[k] = int(n)
			}
		}
	default:
		delete(out, "findings_summary")
		return out, errText
	}
	summary := make(map[string]interface{}, len(counts))
	for k, n := range bucketSeverityCounts(counts) {
		summary[k] = n
	}
	out["findings_summary"] = summary
	return out, errText
}
