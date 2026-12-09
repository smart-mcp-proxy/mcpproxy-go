package scanner

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// sarifOneResult builds a one-run, one-result SARIF document. ruleDefault is
// the rule's defaultConfiguration.level ("" = the rule has no default). The
// message and category are neutral so ClassifyThreat lands in the
// uncategorized branch, the same shape as the #2217 reproduction.
func sarifOneResult(level, kind, ruleDefault, message string) []byte {
	result := map[string]any{
		"ruleId":     "H3.1",
		"message":    map[string]any{"text": message},
		"properties": map[string]any{"category": "quality"},
	}
	if level != "" {
		result["level"] = level
	}
	if kind != "" {
		result["kind"] = kind
	}
	rule := map[string]any{"id": "H3.1"}
	if ruleDefault != "" {
		rule["defaultConfiguration"] = map[string]any{"level": ruleDefault}
	}
	doc := map[string]any{
		"version": "2.1.0",
		"runs": []any{map[string]any{
			"tool":    map[string]any{"driver": map[string]any{"name": "ext", "rules": []any{rule}}},
			"results": []any{result},
		}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return b
}

func scoreSARIF(t *testing.T, data []byte) (int, []ScanFinding) {
	t.Helper()
	e := &Engine{logger: zap.NewNop()}
	report, err := e.parseResults(data, "ext")
	require.NoError(t, err)
	return report.RiskScore, report.Findings
}

// TestSARIFLevelKindScore pins the risk score for every SARIF level crossed
// with every SARIF kind (#2217). A missing kind (or "fail") keeps today's
// scores exactly; level "none", and the not-a-problem kinds pass,
// notApplicable and informational, score 0. review and open score 0 when the
// level is absent or "none" (SARIF's default for a non-fail kind) and keep
// their level's score when a level is stated, because they mean "a person
// should look", not "passed".
func TestSARIFLevelKindScore(t *testing.T) {
	// Today's score per level for a failing result (the #2217 table).
	failScore := map[string]int{"error": 6, "warning": 2, "note": 2, "none": 0, "": 2}
	levels := []string{"error", "warning", "note", "none", ""}
	kinds := []string{"", "fail", "pass", "notApplicable", "informational", "review", "open", "PASS", "something-new"}

	for _, level := range levels {
		for _, kind := range kinds {
			t.Run(fmt.Sprintf("level=%q/kind=%q", level, kind), func(t *testing.T) {
				var want int
				switch kind {
				case "", "fail", "something-new":
					want = failScore[level]
				case "pass", "notApplicable", "informational", "PASS":
					want = 0
				case "review", "open":
					if level == "" {
						want = 0
					} else {
						want = failScore[level]
					}
				}
				score, findings := scoreSARIF(t, sarifOneResult(level, kind, "", "H3.1 check result"))
				require.Len(t, findings, 1, "the result stays in the report")
				assert.Equal(t, want, score)
				f := findings[0]
				if want == 0 {
					assert.True(t, f.Informational, "a not-scored result is marked informational")
					assert.Equal(t, SeverityInfo, f.Severity)
					assert.Equal(t, ThreatLevelInfo, f.ThreatLevel)
				} else {
					assert.False(t, f.Informational)
				}
				assert.Equal(t, kind, f.SARIFKind, "the reported kind is kept for display")
			})
		}
	}
}

// TestSARIFRuleDefaultLevel pins the fallback to
// rules[].defaultConfiguration.level when the result has no level of its own.
func TestSARIFRuleDefaultLevel(t *testing.T) {
	cases := []struct {
		ruleDefault, kind string
		want              int
	}{
		{"error", "", 6},
		{"error", "fail", 6},
		{"warning", "", 2},
		{"note", "", 2},
		{"none", "", 0}, // effective level none
		{"none", "fail", 0},
		// SARIF 3.27.10: a result with a non-fail kind and no level has level
		// "none", whatever the rule default says.
		{"error", "pass", 0},
		{"error", "review", 0},
		{"error", "open", 0},
	}
	for _, c := range cases {
		t.Run(c.ruleDefault+"/"+c.kind, func(t *testing.T) {
			score, findings := scoreSARIF(t, sarifOneResult("", c.kind, c.ruleDefault, "H3.1 check result"))
			require.Len(t, findings, 1)
			assert.Equal(t, c.want, score)
			assert.Equal(t, c.want == 0, findings[0].Informational)
		})
	}
}

// TestSARIFPassNeverClassifiedDangerous: the keyword classifier must not read
// "no malicious code" in a passing result as a malicious-code finding.
func TestSARIFPassNeverClassifiedDangerous(t *testing.T) {
	score, findings := scoreSARIF(t, sarifOneResult("none", "pass", "", "No malicious code or tool poisoning found"))
	require.Len(t, findings, 1)
	assert.Equal(t, 0, score)
	assert.Equal(t, ThreatLevelInfo, findings[0].ThreatLevel)
	assert.Equal(t, ThreatUncategorized, findings[0].ThreatType)

	// Re-classifying stored findings (every read path does) keeps it so.
	ClassifyAllFindings(findings)
	assert.Equal(t, ThreatLevelInfo, findings[0].ThreatLevel)
	assert.Equal(t, 0, CalculateRiskScore(findings))
}

// TestSARIFInformationalMergeNeverHidesRealFinding: a passing result and a
// failing one for the same (rule_id, location) merge into one finding that
// scores like the failing one, in either order.
func TestSARIFInformationalMergeNeverHidesRealFinding(t *testing.T) {
	pass := ScanFinding{RuleID: "R1", Location: "tool:x", Scanner: "a", Severity: SeverityInfo, Informational: true, SARIFKind: "pass", Title: "ok"}
	fail := ScanFinding{RuleID: "R1", Location: "tool:x", Scanner: "b", Severity: SeverityHigh, Title: "bad"}

	alone := []ScanFinding{fail}
	ClassifyAllFindings(alone)
	want := CalculateRiskScore(alone)
	require.Equal(t, 6, want)

	for name, order := range map[string][]ScanFinding{
		"pass-first": {pass, fail},
		"fail-first": {fail, pass},
	} {
		t.Run(name, func(t *testing.T) {
			agg := AggregateReports("job", "srv", []*ScanReport{{Findings: order[:1]}, {Findings: order[1:]}})
			require.Len(t, agg.Findings, 1)
			assert.False(t, agg.Findings[0].Informational)
			assert.Equal(t, ThreatLevelWarning, agg.Findings[0].ThreatLevel)
			assert.Equal(t, want, agg.RiskScore)
			assert.Equal(t, 1, agg.Summary.Warnings)
		})
	}
}

// TestSARIFInformationalNoConsensusBoost: an informational result agreeing on
// (location, threat_type) is not a second source confirming a problem.
func TestSARIFInformationalNoConsensusBoost(t *testing.T) {
	findings := MergeFindings([]ScanFinding{
		{RuleID: "R1", Location: "tool:x", Scanner: "a", ThreatType: ThreatUncategorized, ThreatLevel: ThreatLevelInfo, Confidence: 0.5},
		{RuleID: "R2", Location: "tool:x", Scanner: "b", ThreatType: ThreatUncategorized, ThreatLevel: ThreatLevelInfo, Informational: true},
	})
	require.Len(t, findings, 2)
	assert.InDelta(t, 0.5, findings[0].Confidence, 1e-9)
}

// TestGenericJSONCannotClaimInformational: the informational mark is derived
// from SARIF only; a generic-JSON scanner report cannot set it off the wire.
func TestGenericJSONCannotClaimInformational(t *testing.T) {
	data := []byte(`{"findings":[{"rule_id":"X","severity":"high","threat_level":"warning","title":"t","informational":true,"sarif_kind":"pass"}]}`)
	score, findings := scoreSARIF(t, data)
	require.Len(t, findings, 1)
	assert.False(t, findings[0].Informational)
	assert.Empty(t, findings[0].SARIFKind)
	assert.Equal(t, 6, score)
}

// TestScanCompletedSummarySkipsInformational: the settled scan event and the
// telemetry sample count problems; a passing result is not one.
func TestScanCompletedSummarySkipsInformational(t *testing.T) {
	svc, _, em := newTestService(t)
	adapter := &scanCallbackAdapter{service: svc, scanPass: ScanPassSecurityScan}
	job := &ScanJob{ID: "job-1", ServerName: "srv", ScanPass: ScanPassSecurityScan}
	adapter.OnScanCompleted(job, []*ScanReport{{Findings: []ScanFinding{
		{Severity: SeverityHigh},
		{Severity: SeverityInfo, Informational: true, SARIFKind: "pass"},
	}}})

	samples := telemetrySamples(t, em)
	require.Len(t, samples, 1)
	assert.Equal(t, map[string]int{"high": 1}, samples[0].data["findings"])
}
