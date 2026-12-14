package httpapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// A SARIF result the scanner says is not a problem (#2217) does not mark its
// file suspicious.
func TestFileTreeSkipsInformationalFindings(t *testing.T) {
	job := &scanner.ScanJob{ScanContext: &scanner.ScanContext{ScannedFiles: []string{"a.js", "b.js"}}}
	report := &scanner.AggregatedReport{Findings: []scanner.ScanFinding{
		{Location: "a.js:3", Title: "passed", Informational: true, SARIFKind: "pass"},
		{Location: "b.js:9", Title: "real"},
	}}
	resp := buildFileTreePaginated(job, report, 100, 0, true)
	require.Equal(t, 1, resp.SuspiciousCount)
	require.Len(t, resp.Files, 1)
	assert.Equal(t, "b.js", resp.Files[0].Path)
}
