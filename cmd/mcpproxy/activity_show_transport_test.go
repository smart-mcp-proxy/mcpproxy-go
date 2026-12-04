package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestActivityShow_HTTPRequestLine: `activity show` prints the REST
// X-Request-Id only when it adds information: present and different from the
// attempt's request_id.
func TestActivityShow_HTTPRequestLine(t *testing.T) {
	cases := []struct {
		name string
		rest string
		want string // expected id on the "HTTP request:" line; "" = no such line
	}{
		{name: "distinct ids", rest: `"request_id": "attempt-1", "transport_request_id": "xrid-1"`, want: "xrid-1"},
		{name: "equal ids", rest: `"request_id": "same-1", "transport_request_id": "same-1"`},
		{name: "empty transport id", rest: `"request_id": "attempt-1"`},
		{name: "empty transport id explicit", rest: `"request_id": "attempt-1", "transport_request_id": ""`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newRESTRecorder(t, map[string]cannedResponse{
				"GET /api/v1/activity/01HTTP": okResp(`{"activity": ` +
					callActivity("01HTTP", "2026-11-26T22:00:01Z", "github", "list_issues", "success", tc.rest) + `}`),
			})
			out, _, err := runCLI(t, func() *cobra.Command {
				root := &cobra.Command{Use: "activity"}
				root.AddCommand(&cobra.Command{Use: "show", Args: cobra.ExactArgs(1), RunE: runActivityShow})
				return root
			}, "table", "show", "01HTTP")
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(out, "Request ID:"), "the attempt id line stays")
			if tc.want == "" {
				assert.NotContains(t, out, "HTTP request:")
				return
			}
			assert.Equal(t, 1, strings.Count(out, "HTTP request:"), out)
			assert.Contains(t, out, "HTTP request: "+tc.want+"\n")
		})
	}
}
