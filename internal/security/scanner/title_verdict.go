package scanner

import "github.com/smart-mcp-proxy/mcpproxy-go/internal/config"

// titleScanToolName is the neutral tool name of the view a title is scanned
// in. The tool's real name is part of its contract, which the contract scan
// already covered; using it here would let a name-based finding be blamed on
// the title.
const titleScanToolName = "tool_title"

// ScanTitleVerdict is the title-only scan of Spec 137 FR-009: the title is
// scanned on its own, as a tool view whose only text field is the title (no
// description, no schemas, no peers), with the same detectors, normalisation
// and tiers a description gets. A title finding is therefore attributed to
// the title by construction, and the contract scan never sees titles. The
// result reads like ScanToolMetadataVerdict: a title may be adopted only when
// coverageOK is true and verdict is "clean".
func ScanTitleVerdict(serverName, title string) (verdict string, findings []ScanFinding, coverageOK bool) {
	if title == "" {
		return "clean", nil, false
	}
	return ScanToolMetadataVerdict(serverName, []*config.ToolMetadata{{
		ServerName:  serverName,
		Name:        titleScanToolName,
		Description: title,
	}}, nil)
}
