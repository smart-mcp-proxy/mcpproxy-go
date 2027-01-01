package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 137 FR-012: `mcpproxy review approve` approves tool titles only with
// --approve-titles, names exactly the titles it printed, and prints them
// also under --yes. --yes alone never approves a title.

func titleReviewDaemon(t *testing.T) *bindingDaemon {
	t.Helper()
	d := &bindingDaemon{}
	d.setReview("gh", false, [3]string{"create", "approved", "rv3-c"}, [3]string{"edit", "pending", "rv3-e"})
	d.reviews["gh"] = `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"approved_title":"Create","pending_title":"Create issue","title_evidence":{"reason":"manual"}},` +
		`{"name":"edit","tier":"write","approval_status":"pending","description":"Edits","current_hash":"rv3-e"},` +
		`{"name":"blocked","tier":"write","approval_status":"approved","disabled":true,"description":"Off","current_hash":"rv3-b","title_pending":true,"pending_title":"Never"},` +
		`{"name":"denied","tier":"write","approval_status":"approved","config_denied":true,"description":"Denied","current_hash":"rv3-d","title_pending":true,"pending_title":"Denied title"}]}`
	d.start(t)
	return d
}

func TestReviewApproveTitles_YesAloneApprovesNoTitle(t *testing.T) {
	d := titleReviewDaemon(t)
	out, err := runReviewApprove(t, "table", nil, "gh", "--yes")
	require.NoError(t, err)
	body := lastBody(t, d)
	assert.NotContains(t, body, "approve_titles")
	assert.NotContains(t, out, "Create issue", "no title is printed or approved without the flag")
}

func TestReviewApproveTitles_FlagNamesPrintedTitles(t *testing.T) {
	d := titleReviewDaemon(t)
	out, err := runReviewApprove(t, "table", nil, "gh", "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, `"create" title: "Create" -> "Create issue"`, "printed also under --yes")
	assert.NotContains(t, out, "Never", "a blocked tool's title is not named")
	assert.NotContains(t, out, "Denied title", "a config-denied tool's title is not named")
	body := lastBody(t, d)
	assert.Equal(t, true, body["approve_all"])
	assert.Equal(t, []any{"create"}, body["approve_titles"])
	assert.Equal(t, map[string]any{"create": "rv3-c", "edit": "rv3-e"}, body["expected_hashes"], "each named title is bound by its fingerprint")
}

func TestReviewApproveTitles_ToolsLimitsTitles(t *testing.T) {
	d := titleReviewDaemon(t)
	_, err := runReviewApprove(t, "table", nil, "gh", "--tools", "edit", "--approve-titles", "--yes")
	require.NoError(t, err)
	body := lastBody(t, d)
	assert.Equal(t, []any{"edit"}, body["tools"])
	assert.NotContains(t, body, "approve_titles", "titles are named only for tools the request approves")
}

// quarantinedTitleReview: "a" and "b" have pending titles, "c" has none.
const quarantinedTitleReview = `{"server":{"name":"q","quarantined":true,"incarnation":7,"definitions_captured":true},"tools":[` +
	`{"name":"a","tier":"read","approval_status":"pending","default_allowed":true,"current_hash":"rv3-a","title_pending":true,"title_approvable_with_server":true,"pending_title":"Alpha"},` +
	`{"name":"b","tier":"write","approval_status":"pending","current_hash":"rv3-b","title_pending":true,"title_approvable_with_server":true,"pending_title":"Beta"},` +
	`{"name":"c","tier":"read","approval_status":"pending","default_allowed":true,"current_hash":"rv3-c"}]}`

func quarantinedTitleDaemon(t *testing.T) *bindingDaemon {
	t.Helper()
	d := &bindingDaemon{}
	d.setReview("q", true, [3]string{"a", "pending", "rv3-a"}, [3]string{"b", "pending", "rv3-b"}, [3]string{"c", "pending", "rv3-c"})
	d.reviews["q"] = quarantinedTitleReview
	d.start(t)
	return d
}

// On a quarantined server the printed titles of the allowed tools travel in
// the server approval itself; a blocked tool's title is neither printed nor
// named.
func TestReviewApproveTitles_QuarantinedServer(t *testing.T) {
	d := quarantinedTitleDaemon(t)
	out, err := runReviewApprove(t, "table", nil, "q", "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, `"a" title: "(none)" -> "Alpha"`)
	assert.NotContains(t, out, "Beta")
	require.Len(t, d.posts(), 1, "one atomic call")
	assert.True(t, strings.HasSuffix(d.posts()[0].path, "/security/approve"))
	body := lastBody(t, d)
	assert.Equal(t, []any{"a"}, body["approve_titles"])
	assert.Equal(t, []any{"b"}, body["block"])

	_, err = runReviewApprove(t, "table", nil, "q", "--all", "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Equal(t, []any{"a", "b"}, lastBody(t, d)["approve_titles"])

	_, err = runReviewApprove(t, "table", nil, "q", "--all", "--yes")
	require.NoError(t, err)
	assert.NotContains(t, lastBody(t, d), "approve_titles", "--yes alone approves no title")
}

// A pending title that cannot be approved with the server (or a core that
// predates it) refuses the command: the server is not approved without what
// the flag asked for.
func TestReviewApproveTitles_QuarantinedServerRefusesUnapprovable(t *testing.T) {
	d := quarantinedTitleDaemon(t)
	d.reviews["q"] = strings.ReplaceAll(quarantinedTitleReview, `"title_approvable_with_server":true,`, "")
	_, err := runReviewApprove(t, "table", nil, "q", "--approve-titles", "--yes")
	require.ErrorContains(t, err, "cannot be approved together with server")
	assert.Empty(t, d.posts(), "nothing is written")
}

// A changed tool stays held after a server approval, so its pending title is
// left out and does not stop the approval of the others.
func TestReviewApproveTitles_QuarantinedServerSkipsChanged(t *testing.T) {
	d := quarantinedTitleDaemon(t)
	d.reviews["q"] = strings.Replace(quarantinedTitleReview,
		`"name":"b","tier":"write","approval_status":"pending","current_hash":"rv3-b","title_pending":true,"title_approvable_with_server":true`,
		`"name":"b","tier":"write","approval_status":"changed","current_hash":"rv3-b","title_pending":true`, 1)
	require.Contains(t, d.reviews["q"], `"changed"`)
	_, err := runReviewApprove(t, "table", nil, "q", "--all", "--approve-titles", "--yes")
	require.NoError(t, err)
	body := lastBody(t, d)
	assert.Equal(t, []any{"a"}, body["approve_titles"])
	assert.NotContains(t, body, "block", "the changed tool is not blocked either")
}

func TestReviewApproveTitles_QuarantinedFromReview(t *testing.T) {
	d := quarantinedTitleDaemon(t)
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(quarantinedTitleReview), 0o600))
	_, err := runReviewApprove(t, "table", nil, "q", "--from-review", file, "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Equal(t, []any{"a"}, lastBody(t, d)["approve_titles"])

	before := len(d.posts())
	d.reviews["q"] = strings.Replace(quarantinedTitleReview, `"quarantined":true`, `"quarantined":false`, 1)
	_, err = runReviewApprove(t, "table", nil, "q", "--from-review", file, "--approve-titles", "--yes")
	require.ErrorContains(t, err, "no longer quarantined")
	assert.Len(t, d.posts(), before, "nothing is written")
}

// A tool the core does not mark title_approvable (its tool is no longer
// listed, or it is suppressed) is not named.
func TestReviewApproveTitles_OnlyApprovableNamed(t *testing.T) {
	d := &bindingDaemon{}
	d.setReview("gh", false, [3]string{"gone", "changed", "rv3-g"})
	d.reviews["gh"] = `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"gone","tier":"write","approval_status":"changed","description":"Gone","current_hash":"rv3-g","title_pending":true,"pending_title":"Unlisted"}]}`
	d.start(t)
	out, err := runReviewApprove(t, "table", nil, "gh", "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.NotContains(t, out, "Unlisted")
	assert.NotContains(t, lastBody(t, d), "approve_titles")
}

func TestCLISafeTextEscapesControls(t *testing.T) {
	assert.Equal(t, `a\u{001B}[2Jb\u{202E}`, cliSafeText("a\x1b[2Jb\u202e"))
}

// A saved review that lost a pending title field still prints (and binds)
// the titles the core will approve: they come from the current review, and a
// fingerprint that moved since the save refuses the request.
func TestReviewApproveTitles_FromReviewPrintsLiveTitles(t *testing.T) {
	d := titleReviewDaemon(t)
	saved := `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"approved_title":"Create","pending_title":"Create issue"}]}`
	d.reviews["gh"] = `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"approved_title":"Create","pending_title":"Create issue","pending_annotations_title":"Hidden ann title"}]}`
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(saved), 0o600))
	out, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "Hidden ann title", "the core's pending annotations title is printed")
	assert.Equal(t, []any{"create"}, lastBody(t, d)["approve_titles"])

	before := len(d.posts())
	d.reviews["gh"] = strings.Replace(d.reviews["gh"], "rv3-c", "rv3-moved", 1)
	_, err = runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of date")
	assert.Len(t, d.posts(), before, "nothing is written")
}

// A tool blocked after the review was saved keeps its fingerprint but its
// title is no longer approvable: the CLI refuses instead of naming it.
func TestReviewApproveTitles_FromReviewRefusesBlockedTarget(t *testing.T) {
	d := titleReviewDaemon(t)
	saved := `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"pending_title":"Create issue"}]}`
	d.reviews["gh"] = `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","disabled":true,"description":"Creates","current_hash":"rv3-c","title_pending":true,"pending_title":"Create issue"}]}`
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(saved), 0o600))
	_, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "can no longer be approved")
	assert.Empty(t, d.posts(), "nothing is written")
}

// A server quarantined after its review was saved refuses --approve-titles.
func TestReviewApproveTitles_FromReviewRefusesRequarantined(t *testing.T) {
	d := titleReviewDaemon(t)
	saved := d.reviews["gh"]
	d.reviews["gh"] = strings.Replace(saved, `"quarantined":false`, `"quarantined":true`, 1)
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(saved), 0o600))
	_, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quarantined")
	assert.Empty(t, d.posts(), "nothing is written")
}

// The quarantine check runs for every --from-review --approve-titles request,
// also when the saved review names no title: the flag says the operator
// meant a trusted server's review.
func TestReviewApproveTitles_FromReviewRefusesRequarantinedWithoutTitles(t *testing.T) {
	d := titleReviewDaemon(t)
	saved := strings.Replace(d.reviews["gh"], `"title_approvable":true`, `"title_approvable":false`, 1)
	d.reviews["gh"] = strings.Replace(saved, `"quarantined":false`, `"quarantined":true`, 1)
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(saved), 0o600))
	_, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quarantined")
	assert.Empty(t, d.posts(), "nothing is written")
}

// A saved review that lost every pending title text still names its
// approvable targets: the text printed comes from the core's live review.
func TestReviewApproveTitles_FromReviewWithoutPendingTextUsesLive(t *testing.T) {
	d := titleReviewDaemon(t)
	saved := `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"approved_title":"Create"}]}`
	d.reviews["gh"] = `{"server":{"name":"gh","quarantined":false,"incarnation":7,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"approved_title":"Create","pending_title":"Create issue"}]}`
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(saved), 0o600))
	out, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "Create issue")
	assert.Equal(t, []any{"create"}, lastBody(t, d)["approve_titles"])
}

// The core's stale-review message names upstream tools: it is printed as
// one escaped line (no newline, tab or bidi control from upstream), and only
// the CLI's own newline separates it from the hint (review round 26).
func TestReviewOutOfDateError_EscapesUpstreamText(t *testing.T) {
	body := []byte(`{"error":"tool \"a\nOK: approved\u202e\tx\u009b\" is out of date","error_code":"review_out_of_date"}`)
	err := reviewOutOfDateError("gh", http.StatusConflict, body)
	require.Error(t, err)
	lines := strings.Split(err.Error(), "\n")
	require.Len(t, lines, 2, err.Error())
	assert.Equal(t, `tool "a\u{000A}OK: approved\u{202E}\u{0009}x\u{009B}" is out of date`, lines[0])
	assert.Equal(t, reviewOutOfDateHint("gh"), lines[1])
}

// Spec 137: a title-only queue row says why it is queued.
func TestFormatReviewResponseTableQueueShowsPendingTitles(t *testing.T) {
	raw := []byte(`{"data":{"servers":[` +
		`{"server":"titled","kind":"tool_review","enabled":true,"pending":0,"changed":0,"titles_pending":1},` +
		`{"server":"plain","kind":"tool_review","enabled":true,"changed":1}]}}`)
	output := captureReviewOutput(t, func() error { return formatReviewResponse("table", raw, false) })
	lines := strings.Split(output, "\n")
	header := strings.Fields(lines[0])
	col := -1
	for i, h := range header {
		if h == "TITLES" {
			col = i
		}
	}
	require.GreaterOrEqual(t, col, 0, "a TITLES column")
	cells := map[string]string{}
	for _, line := range lines[1:] {
		if fields := strings.Fields(line); len(fields) == len(header) {
			cells[fields[0]] = fields[col]
		}
	}
	require.Equal(t, "1", cells["titled"], "the title-only row is listed with its count")
	require.Equal(t, "0", cells["plain"])
}

// Review round 27: a saved review with a negative incarnation is malformed.
// The CLI refuses it instead of dropping the binding (which would let the
// approval land on a same-name replacement).
func TestReviewApprove_FromReviewRefusesNegativeIncarnation(t *testing.T) {
	d := titleReviewDaemon(t)
	review := `{"server":{"name":"gh","quarantined":false,"incarnation":-1,"definitions_captured":true},"tools":[` +
		`{"name":"create","tier":"write","approval_status":"approved","description":"Creates","current_hash":"rv3-c","title_pending":true,"title_approvable":true,"pending_title":"Create issue"}]}`
	d.reviews["gh"] = strings.Replace(review, `"incarnation":-1`, `"incarnation":7`, 1)
	file := filepath.Join(t.TempDir(), "r.json")
	require.NoError(t, os.WriteFile(file, []byte(review), 0o600))
	_, err := runReviewApprove(t, "table", nil, "gh", "--from-review", file, "--approve-titles", "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incarnation")
	assert.Empty(t, d.posts(), "nothing is written")
}
