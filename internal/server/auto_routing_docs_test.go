package server

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// docTable returns the cells of the table that follows marker on the routing
// modes page, without its header.
func docTable(t *testing.T, marker string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "features", "routing-modes.md"))
	require.NoError(t, err)
	_, rest, found := strings.Cut(strings.ReplaceAll(string(raw), "\r\n", "\n"), marker)
	require.Truef(t, found, "routing-modes.md has no %q", marker)

	var rows [][]string
	for _, line := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(line, "|") {
			if len(rows) > 0 {
				break
			}
			continue
		}
		var cells []string
		for _, cell := range strings.Split(strings.Trim(line, "|"), "|") {
			cells = append(cells, strings.Trim(strings.TrimSpace(cell), "`"))
		}
		rows = append(rows, cells)
	}
	require.Greater(t, len(rows), 2)
	return rows[2:]
}

func docNumber(t *testing.T, cell string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.ReplaceAll(cell, ",", ""))
	require.NoError(t, err)
	return n
}

// FR-024: the worked figures are those of the frozen corpora. Token counts may
// drift by 5% before the page has to change; the outcome may not.
func TestAutoRouting_DocumentedFigures(t *testing.T) {
	corpora := map[int][]*config.ToolMetadata{45: loadDeferredCorpus(t), 527: loadDeferredLargeCorpus(t)}
	measured := map[int]autoroute.Record{}
	for size, tools := range corpora {
		f := newAutoFixture(t, tools, func(c *config.Config) { c.EnableCodeExecution = false })
		measured[size] = f.decide(t, adminRequest())
	}

	rows := docTable(t, "### Worked figures")
	require.Len(t, rows, 6)
	for _, row := range rows {
		t.Run(row[0]+" at "+row[2], func(t *testing.T) {
			rec, ok := measured[docNumber(t, row[0])]
			require.True(t, ok)
			assert.Equal(t, *rec.Candidates[0].ListedServers, docNumber(t, row[1]))
			for i, c := range rec.Candidates {
				got := float64(*c.Tokens)
				assert.LessOrEqualf(t, math.Abs(got-float64(docNumber(t, row[3+i]))), got*0.05, "%s measures %d tokens", c.Rung, *c.Tokens)
			}
			v := autoroute.Decide(rec.Candidates, docNumber(t, row[2]), nil, docNumber(t, row[1]))
			assert.Equal(t, row[6], string(v.Rung))
			assert.Equal(t, row[7], string(v.Reason))
		})
	}
}

// FR-024: each row of the 10% band example follows from the one before it.
func TestAutoRouting_DocumentedBand(t *testing.T) {
	const budget = 12000
	var history *autoroute.History
	for _, row := range docTable(t, "Example at the default budget") {
		var candidates [3]autoroute.Candidate
		for i, rung := range autoroute.Rungs {
			candidates[i] = autoroute.Candidate{Rung: rung, Tokens: autoroute.Int(docNumber(t, row[1+i]))}
		}
		// The page says that this example leaves the reserve out.
		v := autoroute.Decide(candidates, budget, history, 0)
		assert.Equalf(t, row[4], string(v.Rung), "session %s", row[0])
		assert.Equalf(t, row[5], string(v.Reason), "session %s", row[0])
		history = &autoroute.History{Rung: v.Rung, Eligible: v.Eligible}
	}
}
