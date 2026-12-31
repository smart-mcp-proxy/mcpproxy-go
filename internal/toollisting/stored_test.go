package toollisting

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const secretTitle = "UNREVIEWED"

func TestStoredBuiltinBody(t *testing.T) {
	listing := `{"tools":[{"name":"a:x","title":"UNREVIEWED","annotations":{"title":"UNREVIEWED","readOnlyHint":true},"inputSchema":{"properties":{"title":{"title":"Issue title"}}}}],"total":1}`
	page := func(kind string) string {
		return `{"records":[{"name":"a:x","title":"UNREVIEWED"}],"page_type":"` + kind + `"}`
	}
	inspect := `{"tools":[{"tool_name":"x","annotations":{"title":"UNREVIEWED"},"diff":{"description":"-a\n+b","annotations":"+{\"title\":\"UNREVIEWED\"}"}}]}`
	for name, tc := range map[string]struct {
		tool, op, body string
		keeps          []string
		omitted        bool
		unchanged      bool
	}{
		"listing":               {tool: "retrieve_tools", body: listing, keeps: []string{`"readOnlyHint":true`, "Issue title", `"total":1`}},
		"describe":              {tool: "describe_tool", body: listing, keeps: []string{"Issue title"}},
		"cut body":              {tool: "retrieve_tools", body: listing[:60] + "...[truncated]", omitted: true},
		"inspect_tools":         {tool: "quarantine_security", op: "inspect_tools", body: inspect, keeps: []string{`-a\n+b`}},
		"scan report":           {tool: "quarantine_security", op: "get_scan_report", body: inspect, omitted: true},
		"listing page":          {tool: "read_cache", body: page(PageRetrieveToolsFull), keeps: []string{`"a:x"`}},
		"upstream page":         {tool: "read_cache", body: page(PageToolResult), unchanged: true},
		"page of an older row":  {tool: "read_cache", body: `{"records":[{"title":"UNREVIEWED"}]}`, omitted: true},
		"another built-in":      {tool: "code_execution", body: `{"title":"mine"}`, unchanged: true},
		"no body":               {tool: "retrieve_tools", unchanged: true},
		"trailing second value": {tool: "retrieve_tools", body: `{} {"title":"UNREVIEWED"}`, omitted: true},
	} {
		t.Run(name, func(t *testing.T) {
			got := StoredBuiltinBody(tc.tool, tc.op, tc.body)
			if tc.unchanged {
				if got != tc.body {
					t.Errorf("changed to %s", got)
				}
				return
			}
			if strings.Contains(got, secretTitle) {
				t.Errorf("title kept: %s", got)
			}
			if omitted := strings.HasPrefix(got, `{"omitted":`); omitted != tc.omitted {
				t.Errorf("omitted = %v: %s", omitted, got)
			}
			if !json.Valid([]byte(got)) {
				t.Errorf("not JSON: %s", got)
			}
			for _, k := range tc.keeps {
				if !strings.Contains(got, k) {
					t.Errorf("lost %s: %s", k, got)
				}
			}
		})
	}
}

func TestMetadataWithoutTitles(t *testing.T) {
	in := map[string]any{
		"old_annotations": `{"title":"UNREVIEWED","readOnlyHint":true}`,
		"new_annotations": map[string]any{"title": secretTitle},
		"tool_name":       "x",
	}
	before, _ := json.Marshal(in)
	got := MetadataWithoutTitles(in)
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), secretTitle) || got["old_annotations"] != `{"readOnlyHint":true}` || got["tool_name"] != "x" {
		t.Errorf("got %s", raw)
	}
	if after, _ := json.Marshal(in); string(after) != string(before) {
		t.Error("the input was modified")
	}
	// A cut snapshot cannot be projected.
	if _, ok := MetadataWithoutTitles(map[string]any{"old_annotations": `{"title":"UNREV`})["old_annotations"]; ok {
		t.Error("an undecodable snapshot was kept")
	}
	plain := map[string]any{"title": "not an annotation"}
	if !reflect.DeepEqual(MetadataWithoutTitles(plain), plain) {
		t.Error("metadata without a snapshot changed")
	}
}
