package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// stripServerRenameDelta validates the upstream_servers additions of the
// server rename operation on cur (the optional new_name parameter, "rename"
// in the operation enum right after "remove", and the operation and name
// prose that document it) and then puts pre's values back, so the surface
// gates compare everything else unchanged.
func stripServerRenameDelta(t *testing.T, surface string, pre, cur map[string]interface{}) {
	t.Helper()
	curProps, preProps := schemaProps(cur), schemaProps(pre)
	if assert.Contains(t, curProps, "new_name", "surface %s: upstream_servers exposes new_name for rename", surface) {
		prop, _ := curProps["new_name"].(map[string]interface{})
		assert.Equal(t, "string", prop["type"], "surface %s: new_name is a string", surface)
		assert.NotContains(t, requiredParams(cur), "new_name", "surface %s: new_name is optional", surface)
		delete(curProps, "new_name")
	}
	curOp, _ := curProps["operation"].(map[string]interface{})
	preOp, _ := preProps["operation"].(map[string]interface{})
	if curOp == nil || preOp == nil {
		return
	}
	preEnum, _ := preOp["enum"].([]interface{})
	want := slices.Clone(preEnum)
	if i := slices.Index(want, interface{}("remove")); i >= 0 {
		want = slices.Insert(want, i+1, interface{}("rename"))
	}
	assert.Equal(t, want, curOp["enum"], "surface %s: the operation enum gains exactly \"rename\"", surface)
	curOp["enum"] = preEnum
	desc, _ := curOp["description"].(string)
	assert.Contains(t, desc, "'rename' renames server 'name' to 'new_name'", "surface %s: rename is documented", surface)
	curOp["description"] = preOp["description"]
	if curName, ok := curProps["name"].(map[string]interface{}); ok {
		if preName, ok := preProps["name"].(map[string]interface{}); ok {
			d, _ := curName["description"].(string)
			assert.True(t, strings.Contains(d, "add/remove/rename/update"), "surface %s: name documents rename", surface)
			curName["description"] = preName["description"]
		}
	}
}
