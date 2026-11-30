package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 FR-024: the set of tool _meta keys mcpproxy writes is a single list
// (toollisting.OwnedMetaKeys). Every *MetaKey constant declared in this
// package that is written on a TOOL must be in it, so an upstream value under
// the same key can never be forwarded. Prompt-only keys are listed here
// explicitly; a new constant fails until it is classified.
func TestToolMetaKeysAreOwned(t *testing.T) {
	for _, k := range []string{directToolStampMetaKey, maxResultSizeCharsMetaKey} {
		if !toollisting.IsOwnedMetaKey(k) {
			t.Errorf("tool _meta key %q is written by mcpproxy but missing from toollisting.OwnedMetaKeys", k)
		}
	}

	notToolKeys := map[string]bool{
		"aggregatedPromptServerMetaKey": true, // stamped on prompts, never on tools
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range vs.Names {
				if !strings.HasSuffix(name.Name, "MetaKey") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					t.Errorf("%s: %s must be a string literal", f, name.Name)
					continue
				}
				val, _ := strconv.Unquote(lit.Value)
				seen++
				if notToolKeys[name.Name] {
					continue
				}
				if !toollisting.IsOwnedMetaKey(val) {
					t.Errorf("%s: %s = %q is not in toollisting.OwnedMetaKeys (or classify it as prompt-only here)", f, name.Name, val)
				}
			}
			return true
		})
	}
	if seen < 3 {
		t.Fatalf("found only %d *MetaKey constants; the scan is broken", seen)
	}
}
