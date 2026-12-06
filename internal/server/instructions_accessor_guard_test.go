package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Spec 146 SC-004 / plan D4: no agent surface in internal/server reads the
// live upstream instructions. Every read goes through
// Runtime.ApprovedInstructions. The guard fails on any selector
// `<x>.Instructions` whose receiver is a GetServerInfo() call, or any
// `.Instructions` read of a value bound from GetServerInfo().
func TestNoLiveUpstreamInstructionsRead(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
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
		infoVars := map[string]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, rhs := range x.Rhs {
					if isGetServerInfoCall(rhs) && i < len(x.Lhs) {
						if id, ok := x.Lhs[i].(*ast.Ident); ok {
							infoVars[id.Name] = true
						}
					}
				}
			case *ast.SelectorExpr:
				if x.Sel.Name != "Instructions" {
					return true
				}
				if isGetServerInfoCall(x.X) {
					t.Errorf("%s: reads GetServerInfo().Instructions; use Runtime.ApprovedInstructions", fset.Position(x.Pos()))
				}
				if id, ok := x.X.(*ast.Ident); ok && infoVars[id.Name] {
					t.Errorf("%s: reads the live upstream instructions; use Runtime.ApprovedInstructions", fset.Position(x.Pos()))
				}
			}
			return true
		})
	}
}

func isGetServerInfoCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "GetServerInfo"
}
