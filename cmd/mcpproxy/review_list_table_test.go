package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The core leaves a zero count out of a review row and sends tiers and the
// scan as objects; the table prints numbers and words for them.
func TestReviewListTableCells(t *testing.T) {
	cells := func(t *testing.T, row string) map[string]string {
		t.Helper()
		out := captureReviewOutput(t, func() error {
			return formatReviewResponse("table", []byte(`{"data":{"count":1,"servers":[`+row+`]}}`), false)
		})
		require.NotContains(t, out, "<nil>")
		require.NotContains(t, out, "map[")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		got := map[string]string{}
		for _, column := range []string{"PENDING", "CHANGED", "TIERS", "SCAN"} {
			start := strings.Index(lines[0], column)
			require.GreaterOrEqual(t, start, 0, out)
			if start < len(lines[len(lines)-1]) {
				got[column], _, _ = strings.Cut(lines[len(lines)-1][start:], "  ")
			}
		}
		return got
	}

	got := cells(t, `{"server":"s","kind":"server_review","quarantined":true,"enabled":true,
		"tier_counts":{"destructive":0,"read":13,"unannotated":0,"unknown":0,"write":1},
		"scan":{"coverage":"current","risk_score":0,"tools_scanned":14,"verdict":"clean"}}`)
	require.Equal(t, map[string]string{"PENDING": "0", "CHANGED": "0", "TIERS": "13 read, 1 write", "SCAN": "clean"}, got)

	got = cells(t, `{"server":"s","kind":"server_review","quarantined":true,"enabled":true,"pending":2,"changed":11,
		"tier_counts":{"destructive":1,"read":0,"unannotated":3,"unknown":4,"write":0}}`)
	require.Equal(t, map[string]string{"PENDING": "2", "CHANGED": "11", "TIERS": "1 destructive, 3 unannotated, 4 unknown", "SCAN": "-"}, got)

	got = cells(t, `{"server":"s","kind":"tool_review","quarantined":false,"enabled":true,"changed":1}`)
	require.Equal(t, map[string]string{"PENDING": "0", "CHANGED": "1", "TIERS": "-", "SCAN": "-"}, got)

	for scan, want := range map[string]string{
		`{"coverage":"current","risk_score":80,"verdict":"dangerous"}`:                          "dangerous (risk 80/100)",
		`{"coverage":"stale","risk_score":0,"verdict":"clean","unscanned_tools":["a"]}`:         "out of date (1 tool not scanned)",
		`{"coverage":"stale","risk_score":9,"verdict":"dangerous","unscanned_tools":["a","b"]}`: "out of date (2 tools not scanned; was dangerous)",
		`{"coverage":"scanning","verdict":"clean"}`:                                             "in progress",
		`{"coverage":"none","verdict":"not_scanned"}`:                                           "not scanned",
		`{"coverage":"not_captured","verdict":"clean"}`:                                         "tools not captured",
		`{"coverage":"tools_not_scanned","verdict":"clean"}`:                                    "tools not analysed",
		`{"verdict":"clean"}`: "none",
	} {
		got := cells(t, `{"server":"s","kind":"server_review","quarantined":true,"enabled":true,"scan":`+scan+`}`)
		require.Equal(t, want, got["SCAN"], scan)
	}
}

func TestCLIVerbForms(t *testing.T) {
	for verb, want := range map[string][2]string{
		"enable":  {"enabled", "enabling"},
		"disable": {"disabled", "disabling"},
		"restart": {"restarted", "restarting"},
	} {
		require.Equal(t, want, [2]string{verbPast(verb), verbProgressive(verb)})
	}
}
